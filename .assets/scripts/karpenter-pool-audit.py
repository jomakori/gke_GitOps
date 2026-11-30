#!/usr/bin/env python3
"""Audit Deployments running in Karpenter node pools (default: pools matching /system/).

One row per deployment that is *in* a matching pool — either pinned there (nodeSelector /
required nodeAffinity) or observed on nodes carrying karpenter.sh/nodepool:

  DEPLOYMENT | POOL | NODESELECTOR | TOLERATIONS | ARCH-DECL | LIVE-ARCH | ROLLOVER | STATUS

Validations
  * tolerations vs the taints the target NodePool(s) actually apply   -> TAINT flag
  * declared architecture (nodeSelector + required nodeAffinity arch) -> amd64 / arm64 / other
  * live architecture counted over running pods' nodes               -> ARCH-MIX / NO-ARM
  * rollover: current ReplicaSet vs older ReplicaSets still holding replicas
    (the signature of pods hooked to the pre-arch-change RS)         -> OLD-RS
  * rollout state: generation vs observedGeneration, ready vs desired -> ROLLING / NOT-READY

Dependencies: kubectl + python3 stdlib only (no jq, no pip). Read-only (get only).
Exit: 0 clean, 1 issues found, 2 setup error (kubectl failed / no pool matched / report not writable).

Output
  Writes a markdown report (default ./karpenter-pool-audit-report.md) containing the pool
  summary, the results table, the flagged subset and the flag legend. Stdout carries one
  confirmation line only; --json switches stdout to machine-readable rows instead.
  Markdown is the delivery format because table widths in a terminal are not stable — a
  report is meant to be read, diffed and pasted, not aligned on screen.

Known limitations
  * Deployments only — StatefulSets, DaemonSets, Jobs and static/mirror pods are not audited.
  * ARCH comes from node labels (placement) plus the pod spec's own constraints, NOT from the
    container image manifest. A pod from an old ReplicaSet that happens to land on an arm64 node
    still counts as arm64 here, so the staleness signal is ROLLOVER / OLD-RS, not ARCH-MIX.
    Confirm image architecture separately (docker manifest inspect / buildx imagetools).
  * Only pods returned by kubectl with status.phase=Running are counted; a Pending pod adds
    nothing to LIVE_ARCH and its deployment shows NO-PODS.
  * Toleration checks use the NodePool spec.template.spec.taints, falling back to live node
    taints when the CRD is absent. Taints injected at admission time by a webhook are not modelled.
  * Single cluster, current kube-context; nothing is written to the cluster.
"""

import argparse
import json
import os
import re
import subprocess
import sys
from datetime import datetime, timezone

KUBECTL = os.environ.get("KUBECTL", "kubectl")

ARCH_KEYS = ("kubernetes.io/arch", "beta.kubernetes.io/arch")
POOL_KEYS = ("karpenter.sh/nodepool", "karpenter.sh/provisioner-name")


class KubeError(Exception):
    pass


def kget(resource, namespace=None, extra=None, optional=False):
    """kubectl get -o json -> dict, or None (optional=True) when the call fails."""
    cmd = [KUBECTL, "get", resource]
    cmd += ["-n", namespace] if namespace else ["-A"]
    cmd += ["-o", "json"] + (extra or [])
    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        if optional:
            return None
        raise KubeError("kubectl get %s failed: %s" % (resource, proc.stderr.strip()))
    return json.loads(proc.stdout)


# ---------------------------------------------------------------- constraints

def node_selector(spec):
    return dict(spec.get("nodeSelector") or {})


def affinity_requirements(spec):
    """Required nodeAffinity -> {key: {"in": set, "notin": set, "any": bool}}."""
    out = {}
    na = (spec.get("affinity") or {}).get("nodeAffinity") or {}
    terms = (na.get("requiredDuringSchedulingIgnoredDuringExecution") or {}).get(
        "nodeSelectorTerms"
    ) or []
    for term in terms:
        for expr in term.get("matchExpressions") or []:
            key, op, vals = expr.get("key"), expr.get("operator"), expr.get("values") or []
            if not key:
                continue
            slot = out.setdefault(key, {"in": set(), "notin": set(), "any": False})
            if op == "In":
                slot["in"].update(vals)
            elif op == "NotIn":
                slot["notin"].update(vals)
            elif op == "Exists":
                slot["any"] = True
    return out


def declared_arch(spec):
    """(set of arch values, unconstrained) from nodeSelector + required affinity."""
    vals, unconstrained = set(), False
    sel = node_selector(spec)
    for k in ARCH_KEYS:
        if k in sel:
            vals.add(sel[k])
    aff = affinity_requirements(spec)
    for k in ARCH_KEYS:
        if k in aff:
            if aff[k]["any"]:
                unconstrained = True
            vals |= aff[k]["in"]
    return vals, unconstrained


def declared_pools(spec):
    """Pool names this pod spec pins itself to."""
    pools = set()
    sel = node_selector(spec)
    for k in POOL_KEYS:
        if k in sel:
            pools.add(sel[k])
    aff = affinity_requirements(spec)
    for k in POOL_KEYS:
        if k in aff:
            pools |= aff[k]["in"]
    return pools


def selector_summary(spec):
    parts = ["%s=%s" % (k, v) for k, v in sorted(node_selector(spec).items())]
    for key, slot in sorted(affinity_requirements(spec).items()):
        if key in node_selector(spec):
            continue  # already listed
        if slot["in"]:
            parts.append("%s in (%s)" % (key, "|".join(sorted(slot["in"]))))
        elif slot["notin"]:
            parts.append("%s notin (%s)" % (key, "|".join(sorted(slot["notin"]))))
        elif slot["any"]:
            parts.append("%s exists" % key)
    return "; ".join(parts) if parts else "-"


def toleration_summary(tolerations):
    if not tolerations:
        return "-"
    out = []
    for t in tolerations:
        key = t.get("key") or "*"
        op = t.get("operator") or "Equal"
        eff = t.get("effect") or "All"
        if op == "Exists":
            out.append("%s:Exists:%s" % (key, eff))
        else:
            out.append("%s=%s:%s" % (key, t.get("value"), eff))
    return ",".join(out)


def tol_matches(taint, tol):
    eff = tol.get("effect") or ""
    if eff and eff != (taint.get("effect") or ""):
        return False
    key = tol.get("key") or ""
    op = tol.get("operator") or "Equal"
    if not key:  # empty key + Exists tolerates every taint
        return op == "Exists"
    if key != taint.get("key"):
        return False
    if op == "Exists":
        return True
    return (tol.get("value") or "") == (taint.get("value") or "")


def taint_str(t):
    return "%s=%s:%s" % (t.get("key"), t.get("value") or "", t.get("effect") or "")


def untolerated(taints, tolerations):
    return [t for t in taints if not any(tol_matches(t, tol) for tol in tolerations)]


# ---------------------------------------------------------------- cluster view

def node_map(nodes):
    out = {}
    for n in nodes.get("items", []):
        lbl = n["metadata"].get("labels") or {}
        out[n["metadata"]["name"]] = {
            "arch": lbl.get("kubernetes.io/arch") or lbl.get("beta.kubernetes.io/arch") or "?",
            "pool": next((lbl[k] for k in POOL_KEYS if lbl.get(k)), None),
            "itype": lbl.get("node.kubernetes.io/instance-type") or "?",
            "taints": n["spec"].get("taints") or [],
        }
    return out


def pool_map(nodepools, nodes_by_name):
    """{pool: {taints, archs (declared), observed_archs, source}}.

    archs comes from the NodePool CRD requirements (the intent); observed_archs comes from
    the nodes actually labelled with that pool, so drift (a stray amd64 node in an arm64
    pool) is visible instead of being averaged away.
    """
    pools = {}
    for np in (nodepools or {}).get("items", []):
        name = np["metadata"]["name"]
        spec = ((np.get("spec") or {}).get("template") or {}).get("spec") or {}
        archs = set()
        for req in spec.get("requirements") or []:
            if req.get("key") in ARCH_KEYS:
                archs |= set(req.get("values") or [])
        pools[name] = {"taints": spec.get("taints") or [], "archs": archs,
                       "observed_archs": set(), "source": "nodepool-crd"}
    for node in nodes_by_name.values():  # merge observed reality / act as fallback
        p = node["pool"]
        if not p:
            continue
        entry = pools.setdefault(p, {"taints": [], "archs": set(),
                                     "observed_archs": set(), "source": "node-labels"})
        entry["observed_archs"].add(node["arch"])
        if entry["source"] == "node-labels":
            entry["taints"] = node["taints"]
    return pools


def index_pods_by_rs(pods, nodes_by_name):
    """{(ns, rs_name): {live_arch, count, pools, nodes}} from Running pods."""
    out = {}
    for p in pods.get("items", []):
        owner = next((o for o in (p["metadata"].get("ownerReferences") or [])
                      if o.get("kind") == "ReplicaSet"), None)
        if not owner:
            continue
        ns = p["metadata"]["namespace"]
        node = nodes_by_name.get(p["spec"].get("nodeName") or "", {})
        slot = out.setdefault((ns, owner["name"]),
                              {"live_arch": {}, "count": 0, "pools": set(), "nodes": set()})
        arch = node.get("arch", "?")
        slot["live_arch"][arch] = slot["live_arch"].get(arch, 0) + 1
        slot["count"] += 1
        if node.get("pool"):
            slot["pools"].add(node["pool"])
        if p["spec"].get("nodeName"):
            slot["nodes"].add(p["spec"]["nodeName"])
    return out


def index_replicasets(replicasets):
    """{(ns, rs): info} and {(ns, deployment): [info, ...]}."""
    flat, by_dep = {}, {}
    for rs in replicasets.get("items", []):
        ns, name = rs["metadata"]["namespace"], rs["metadata"]["name"]
        owner = next((o for o in (rs["metadata"].get("ownerReferences") or [])
                      if o.get("kind") == "Deployment"), None)
        rev = (rs["metadata"].get("annotations") or {}).get("deployment.kubernetes.io/revision")
        arch_vals, arch_any = declared_arch(rs["spec"]["template"]["spec"])
        info = {
            "name": name,
            "deployment": owner.get("name") if owner else None,
            "revision": int(rev) if rev and rev.isdigit() else 0,
            "replicas": rs.get("status", {}).get("replicas") or 0,
            "ready": rs.get("status", {}).get("readyReplicas") or 0,
            "arch": ",".join(sorted(arch_vals)) or ("any" if arch_any else "-"),
        }
        flat[(ns, name)] = info
        if info["deployment"]:
            by_dep.setdefault((ns, info["deployment"]), []).append(info)
    for rs_list in by_dep.values():
        rs_list.sort(key=lambda r: -r["revision"])
    return flat, by_dep


# ---------------------------------------------------------------- reporting

def rs_label(rs):
    m = re.search(r"-([0-9a-z]{6,10})$", rs["name"])
    return (m.group(1) if m else rs["name"])


def rollover_cell(rs_list, pods_by_rs):
    """Current RS + every older RS still holding replicas/pods."""
    if not rs_list:
        return "-"
    cur = max(rs_list, key=lambda r: r["revision"])
    bits = ["cur %s(rev%d %s %d/%d)" % (rs_label(cur), cur["revision"], cur["arch"],
                                        cur["ready"], cur["replicas"])]
    for r in rs_list:
        if r is cur:
            continue
        live = pods_by_rs.get(r["name"], 0)
        if r["replicas"] or live:
            bits.append("OLD %s(rev%d %s %d/%d%s)"
                        % (rs_label(r), r["revision"], r["arch"], r["ready"], r["replicas"],
                           " LIVE-PODS=%d" % live if live else ""))
    return "; ".join(bits)


def build_rows(pools, target_pools, pods_by_rs, rs_by_dep, deployments, target_arch):
    rows = []
    for dep in deployments.get("items", []):
        ns, name = dep["metadata"]["namespace"], dep["metadata"]["name"]
        spec = dep["spec"]["template"]["spec"]
        decl_pools = declared_pools(spec)
        rs_list = rs_by_dep.get((ns, name), [])

        live_arch, live_pools, live_pod_count = {}, set(), {}
        for rs in rs_list:
            slot = pods_by_rs.get((ns, rs["name"]))
            if not slot:
                continue
            for a, c in slot["live_arch"].items():
                live_arch[a] = live_arch.get(a, 0) + c
            live_pools |= slot["pools"]
            live_pod_count[rs["name"]] = slot["count"]

        in_pools = (decl_pools | live_pools) & target_pools
        if not in_pools:
            continue

        from_pools = in_pools or (decl_pools | live_pools)
        taints = [t for p in from_pools for t in pools.get(p, {}).get("taints", [])]
        missing = untolerated(taints, spec.get("tolerations") or [])
        arch_vals, arch_any = declared_arch(spec)

        gen = dep["metadata"].get("generation")
        obs = dep["status"].get("observedGeneration")
        desired = dep["spec"].get("replicas", 1)
        ready = dep["status"].get("readyReplicas") or 0
        cur = max(rs_list, key=lambda r: r["revision"]) if rs_list else None

        status = []
        if missing:
            status.append("TAINT(%s)" % ",".join(taint_str(t) for t in missing))
        if live_arch and any(a != target_arch for a in live_arch):
            status.append("ARCH-MIX")
        if not live_arch and desired:
            status.append("NO-PODS")
        if arch_vals and target_arch not in arch_vals:
            status.append("DECL-NO-%s" % target_arch)
        if arch_any:
            status.append("ARCH-ANY")
        if obs is not None and gen is not None and obs != gen:
            status.append("ROLLING")
        if desired and ready < desired:
            status.append("NOT-READY(%d/%d)" % (ready, desired))
        old_with_replicas = [r for r in rs_list if cur is not None and r is not cur and r["replicas"]]
        if old_with_replicas:
            status.append("OLD-RS(%s)" % ",".join(rs_label(r) for r in old_with_replicas))

        rows.append({
            "deployment": "%s/%s" % (ns, name),
            "pool": ",".join(sorted(in_pools)) or "-",
            "selector": selector_summary(spec),
            "tolerations": toleration_summary(spec.get("tolerations") or []),
            "arch_decl": ",".join(sorted(arch_vals)) or ("any" if arch_any else "-"),
            "live_arch": " ".join("%s:%d" % (a, c) for a, c in sorted(live_arch.items())) or "-",
            "rollover": rollover_cell(rs_list, live_pod_count),
            "status": " ".join(status) or "OK",
        })
    return sorted(rows, key=lambda r: (r["pool"], r["deployment"]))


COLS = [("deployment", "Deployment"), ("pool", "Pool"), ("selector", "Node selector"),
        ("tolerations", "Tolerations"), ("arch_decl", "Arch (declared)"),
        ("live_arch", "Live arch"), ("rollover", "ReplicaSet rollover"), ("status", "Status")]

FLAG_LEGEND = [
    "TAINT(...) — pool taint not tolerated by this Deployment",
    "ARCH-MIX — running pods on a non-target arch node",
    "NO-PODS — pinned to the pool but nothing scheduled",
    "DECL-NO-<arch> — pod spec pins away from the target arch",
    "ARCH-ANY — arch constrained by Exists rather than an enumeration",
    "ROLLING — generation != observedGeneration",
    "NOT-READY(n/m) — readyReplicas < replicas",
    "OLD-RS(...) — older ReplicaSet still holds replicas",
    "OK — no flag fired",
]

LIMITATIONS = [
    "Deployments only — StatefulSets, DaemonSets, Jobs and static/mirror pods are not audited.",
    "Live arch is node placement plus pod-spec constraints, not container image architecture.",
    "A pod from an old ReplicaSet that lands on a target-arch node counts as that arch, so the "
    "staleness signal is rollover / OLD-RS, not ARCH-MIX. Check images separately "
    "(`docker buildx imagetools inspect`, `crane`).",
    "Only pods returned with `status.phase=Running` are counted; a Pending pod shows as NO-PODS.",
    "Toleration checks cover NodePool taints and live node taints; webhook-injected taints are "
    "not modelled.",
    "Single cluster, current kube-context. Nothing is written to the cluster.",
]


def md_cell(value):
    """Escape a value for a markdown table cell (a raw pipe would split the row)."""
    return str(value).replace("|", "\\|").replace("\n", " ")


def md_table(rows, cols=COLS):
    head = "| " + " | ".join(label for _, label in cols) + " |"
    sep = "| " + " | ".join("---" for _ in cols) + " |"
    body = ["| " + " | ".join(md_cell(r[key]) for key, _ in cols) + " |" for r in rows]
    return "\n".join([head, sep] + body)


def render_report(rows, pools, target_pools, target_arch, context, pool_regex, namespace):
    """Full markdown report: metadata, pool summary, results, flagged subset, legend."""
    problems = [r for r in rows if r["status"] != "OK"]
    stamp = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    out = ["# Karpenter pool audit", "",
           "- Generated: %s" % stamp,
           "- kubectl context: %s" % context,
           "- Pools audited (regex `%s`): %s" % (pool_regex, ", ".join(sorted(target_pools))),
           "- Target arch: %s" % target_arch,
           "- Scope: %s" % ("namespace %s" % namespace if namespace else "all namespaces"),
           "- Deployments audited: %d (clean %d, flagged %d)"
           % (len(rows), len(rows) - len(problems), len(problems)),
           "", "## Node pools", ""]
    pool_rows = [{"pool": p,
                  "declared": ",".join(sorted(pools[p]["archs"])) or "?",
                  "observed": ",".join(sorted(pools[p]["observed_archs"])) or "none",
                  "taints": ",".join(taint_str(t) for t in pools[p]["taints"]) or "none",
                  "source": pools[p]["source"]} for p in sorted(target_pools)]
    out.append(md_table(pool_rows, [("pool", "Pool"), ("declared", "Declared arch"),
                                    ("observed", "Node arch"), ("taints", "Taints"),
                                    ("source", "Source")]))
    out += ["", "## Deployments", ""]
    out.append(md_table(rows) if rows
               else "_No deployments found in the audited pools._")
    out += ["", "## Flagged", ""]
    if problems:
        out.append("\n".join("- `%s` — %s" % (r["deployment"], r["status"]) for r in problems))
    else:
        out.append("_None._")
    out += ["", "## Flags", ""]
    out += ["- %s" % f for f in FLAG_LEGEND]
    out += ["", "`Arch (declared)` of `-` means no arch constraint at all, so the scheduler may "
            "place the pod on any arch.",
            "In `ReplicaSet rollover`, `cur` is the newest revision's ReplicaSet and `OLD` is an "
            "older one still holding replicas.", "", "## Known limitations", ""]
    out += ["- %s" % x for x in LIMITATIONS]
    return "\n".join(out) + "\n"


def main():
    ap = argparse.ArgumentParser(
        description="Audit Deployments in Karpenter node pools (arch / tolerations / rollover).",
        epilog="exit 0 = clean, 1 = issues flagged, 2 = setup error")
    ap.add_argument("--pool-regex", default="system",
                    help="regex selecting the NodePool(s) to audit (default: system)")
    ap.add_argument("--target-arch", default="arm64",
                    help="arch pods are expected to have rotated to (default: arm64)")
    ap.add_argument("--namespace", "-n", help="limit to a single namespace")
    ap.add_argument("--out", default="karpenter-pool-audit-report.md",
                    help="markdown report path (default: ./karpenter-pool-audit-report.md)")
    ap.add_argument("--json", action="store_true",
                    help="print rows as JSON on stdout instead of writing a report")
    args = ap.parse_args()

    try:
        nodes = kget("nodes")
        deployments = kget("deployments", args.namespace)
        replicasets = kget("replicasets", args.namespace)
        pods = kget("pods", args.namespace, extra=["--field-selector=status.phase=Running"])
        nodepools = kget("nodepools.karpenter.sh", optional=True)  # None when CRD absent
    except KubeError as e:
        print("error: %s" % e, file=sys.stderr)
        return 2

    nodes_by_name = node_map(nodes)
    pools = pool_map(nodepools, nodes_by_name)
    target_pools = {p for p in pools if re.search(args.pool_regex, p)}
    if not target_pools:
        print("error: no NodePool matched %r. Pools present: %s"
              % (args.pool_regex, ", ".join(sorted(pools)) or "(none)"), file=sys.stderr)
        if nodepools is None:
            print("hint: karpenter.sh NodePool CRD not found — pools derived from node labels only",
                  file=sys.stderr)
        return 2

    pods_by_rs = index_pods_by_rs(pods, nodes_by_name)
    _, rs_by_dep = index_replicasets(replicasets)
    rows = build_rows(pools, target_pools, pods_by_rs, rs_by_dep, deployments, args.target_arch)
    problems = [r for r in rows if r["status"] != "OK"]

    if args.json:
        print(json.dumps(rows, indent=2))
    else:
        context = "unknown"
        try:
            proc = subprocess.run([KUBECTL, "config", "current-context"],
                                  capture_output=True, text=True)
            if proc.returncode == 0 and proc.stdout.strip():
                context = proc.stdout.strip()
        except OSError:
            pass
        report = render_report(rows, pools, target_pools, args.target_arch, context,
                               args.pool_regex, args.namespace)
        path = os.path.abspath(args.out)
        try:
            with open(path, "w") as f:
                f.write(report)
        except OSError as e:
            print("error: cannot write report to %s: %s" % (path, e), file=sys.stderr)
            return 2
        print("report exported: %s (%d deployments, %d flagged, %d bytes)"
              % (path, len(rows), len(problems), os.path.getsize(path)))
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
