# karpenter-pool-audit.py

Spec for the standalone Karpenter node-pool Deployment audit script.

## Goal

Answer one question, read-only: for every Deployment living in a Karpenter node
pool, did its pods actually rotate to arm64, and is its scheduling spec valid
for that pool?

Pools are selected by name regex, default `system`.

Output is a markdown report: one table row per Deployment, plus the pool
summary, the flagged subset and the flag legend.
Stdout prints a single confirmation line that the report was written.

Nothing is written to the cluster — the script only issues `kubectl get`.

## Shape of the program

- Single file, no install step.
- Dependencies: `kubectl` plus the python3 standard library.
- No `jq`, no YAML parser, no Kubernetes client library.
- Every fact comes from `kubectl -o json`, parsed into plain dicts.

## Data collection

Five `kubectl get` calls, issued from `main()`:

| Call | Scope | Notes |
| --- | --- | --- |
| `nodes` | all | arch and pool labels |
| `deployments` | `-A`, or `-n` | audited objects |
| `replicasets` | `-A`, or `-n` | revision history and per-revision arch |
| `pods` | `-A`, or `-n` | `--field-selector=status.phase=Running` |
| `nodepools.karpenter.sh` | all | `optional=True` |

`kget()` is the only `kubectl` wrapper.

The NodePool call passes `optional=True`, so a cluster without the Karpenter
CRDs returns `None` instead of raising, and the pool list is then derived from
node labels alone.

Every other call is mandatory and raises `KubeError`, which `main()` turns into
exit 2 with `kubectl`'s own stderr.
A failed audit therefore can never be mistaken for a clean one.

```python
def kget(resource, namespace=None, extra=None, optional=False):
    """kubectl get -o json -> dict, or None (optional=True) when the call fails."""
```

## Model

Four indices are built once, then queried per Deployment.

| Index | Key | Value |
| --- | --- | --- |
| `nodes_by_name` | node name | `arch`, `pool`, `itype`, `taints` |
| `pools` | pool name | declared archs, observed archs, taints, source |
| `pods_by_rs` | `(ns, rs-name)` | arch histogram, count, pools, nodes |
| `rs_by_dep` | `(ns, deployment)` | ReplicaSets with revision, replicas, ready, own arch |

`pools` splits arch two ways on purpose: `archs` is what the NodePool CRD
declares in its requirements (the intent), and `observed_archs` is what the
labelled nodes actually are (the reality).
A stray amd64 node inside an arm64 pool shows up instead of being averaged away.

Arch is read from node labels and pod-spec constraints, never guessed from
image names.

## Membership rule

```text
declared_pools(spec) = karpenter.sh/nodepool values from nodeSelector
                       + required nodeAffinity matchExpressions
live_pools           = pools of the nodes carrying the deployment's running pods
                       (pod -> ReplicaSet -> Deployment via ownerReferences)
in_pools             = (declared_pools | live_pools) & target_pools
```

A Deployment is in scope if it pins itself into a matching pool, or is observed
running on one — either condition, not both.

Two cases this deliberately keeps visible:

- Pinned to the pool but no pods scheduled yet — the spec is wrong or
  unsatisfiable.
- No pin at all, but pods drifted onto pool nodes — placement was never
  constrained.

Anything present only in another pool drops out of the report.

## Per-row evaluation

1. Taints: union of the taints of the pools the Deployment is in, checked with
   `untolerated()`.
2. Arch: `declared_arch(spec)` against the live node-arch histogram of its
   running pods.
3. Rollover: current ReplicaSet versus older ReplicaSets still holding replicas.
4. Rollout: `generation` vs `observedGeneration`, `readyReplicas` vs desired.

## Rollover, explicitly

This is the column that answers "hooked to the old ReplicaSet".

Revision history is reconstructed from each ReplicaSet's
`deployment.kubernetes.io/revision` annotation rather than from Deployment
status, because only the ReplicaSets carry both the per-revision
pod-template-hash and the arch that revision was pinned to.

Every ReplicaSet in the cell is labelled with its revision, its own declared
arch, its ready/replicas counts, and `LIVE-PODS=n` when it still owns running
pods.

```text
cur 5c7d9b8e4(rev6 arm64 1/1); OLD 4b6c8a7d3(rev5 amd64 1/1 LIVE-PODS=1)
```

Reads as: current revision 6 is arm64 and healthy, revision 5 is amd64-pinned
with one live pod still on it — not rotated.

The current ReplicaSet is the highest revision.

An older ReplicaSet counts as stale when it still holds replicas.

## Toleration matching

Standard semantics, hand-rolled in `tol_matches()`:

- Empty toleration effect matches any taint effect.
- Empty key with operator `Exists` matches every taint.
- Otherwise the key must match, and either the operator is `Exists` or the
  values are equal.

Taints are taken from the NodePool's `spec.template.spec.taints` — what the pool
will apply when it provisions a node — not merely from the taints visible on
existing nodes.

When the CRD is absent, live node taints are used as the fallback.

## Output

The script writes a markdown report, default `./karpenter-pool-audit-report.md`,
overridable with `--out`.

Stdout carries one confirmation line and nothing else:

```text
report exported: /path/karpenter-pool-audit-report.md (4 deployments, 2 flagged, 2946 bytes)
```

Markdown is the delivery format because terminal table widths are not stable
across values — width depends on the widest cell, so the same audit renders
differently on different clusters.
A report is meant to be read, diffed and pasted, not aligned on screen.

Report sections: metadata (timestamp, kubectl context, pools audited, target
arch, scope, counts), `## Node pools`, `## Deployments`, `## Flagged`,
`## Flags`, `## Known limitations`.

Deployment columns: `Deployment`, `Pool`, `Node selector`, `Tolerations`,
`Arch (declared)`, `Live arch`, `ReplicaSet rollover`, `Status`.

Pipes inside a value are escaped, so a multi-value affinity such as
`arch in (arm64&#124;amd64)` cannot split its own table row.

`--json` prints the rows as JSON on stdout instead of writing a report, for CI
gates or downstream `jq`.

### Flags

| Flag | Meaning |
| --- | --- |
| `TAINT(...)` | Pool taint not tolerated by this Deployment |
| `ARCH-MIX` | Running pods on a non-target arch node |
| `NO-PODS` | Pinned to the pool but nothing scheduled |
| `DECL-NO-<arch>` | Pod spec pins away from the target arch |
| `ARCH-ANY` | Arch constrained by `Exists` rather than enumerated |
| `ROLLING` | `generation != observedGeneration` |
| `NOT-READY(n/m)` | `readyReplicas < replicas` |
| `OLD-RS(...)` | Older ReplicaSet still holds replicas |
| `OK` | No flag fired |

### Example

````markdown
# Karpenter pool audit

- Generated: 2026-09-16T16:46:05Z
- kubectl context: prod-eks
- Pools audited (regex `system`): system
- Target arch: arm64
- Scope: all namespaces
- Deployments audited: 4 (clean 2, flagged 2)

## Node pools

| Pool | Declared arch | Node arch | Taints | Source |
| --- | --- | --- | --- | --- |
| system | arm64 | arm64 | CriticalAddonsOnly=true:NoSchedule | nodepool-crd |

## Deployments

| Deployment | Pool | Node selector | Tolerations | Arch (declared) | Live arch | ReplicaSet rollover | Status |
| --- | --- | --- | --- | --- | --- | --- | --- |
| kube-system/cluster-autoscaler | system | karpenter.sh/nodepool=system; kubernetes.io/arch=arm64 | CriticalAddonsOnly=true:NoSchedule | arm64 | arm64:2 | cur 5c7d9b8e4(rev6 arm64 1/1); OLD 4b6c8a7d3(rev5 amd64 1/1 LIVE-PODS=1) | ROLLING OLD-RS(4b6c8a7d3) |
| kube-system/coredns | system | karpenter.sh/nodepool=system; kubernetes.io/arch=arm64 | CriticalAddonsOnly=true:NoSchedule | arm64 | arm64:2 | cur 6b9c7d4f8(rev4 arm64 2/2) | OK |
| kube-system/metrics-server | system | karpenter.sh/nodepool=system; kubernetes.io/arch=arm64 | CriticalAddonsOnly=true:NoSchedule | arm64 | arm64:2 | cur 7f5d8c9b6(rev2 arm64 2/2) | OK |
| monitoring/kube-state-metrics | system | karpenter.sh/nodepool=system; kubernetes.io/arch=arm64 | CriticalAddonsOnly=true:NoSchedule | arm64 | arm64:2 | cur 8d4c7b9a5(rev3 arm64 2/2) | ROLLING |

## Flagged

- `kube-system/cluster-autoscaler` — ROLLING OLD-RS(4b6c8a7d3)
- `monitoring/kube-state-metrics` — ROLLING
````

`coredns` and `metrics-server` are done: one ReplicaSet, arm64, taint tolerated.

`cluster-autoscaler` is the not-rotated case.

`kube-state-metrics` shows `ROLLING` alone, which is generation drift only — a
spec edit whose rollout has not been observed yet, and it settles on re-run.

An out-of-scope Deployment pinned to the `apps` pool is excluded by the
membership rule.

## CLI

| Flag | Default | Purpose |
| --- | --- | --- |
| `--pool-regex` | `system` | Select the NodePool(s) to audit |
| `--target-arch` | `arm64` | Arch pods are expected to have rotated to |
| `--namespace`, `-n` | all | Limit to a single namespace |
| `--out` | `./karpenter-pool-audit-report.md` | Markdown report path |
| `--json` | off | Print rows as JSON on stdout instead of writing a report |

Exit codes: `0` clean, `1` rows flagged, `2` setup error.

Exit 2 covers a failed `kubectl` call, a pool regex that matched nothing, and a
report path that cannot be written.
In the unmatched-pool case the script lists the pools it did see, and says so
explicitly when the Karpenter CRD was missing entirely.

## Known limitations

- Deployments only — StatefulSets, DaemonSets, Jobs and static/mirror pods are
  not audited.
- `LIVE_ARCH` is node placement plus pod-spec constraints, not container image
  architecture.
  A pod from an old amd64 ReplicaSet that lands on an arm64 node still counts as
  arm64 here, so the staleness signal is `ROLLOVER` / `OLD-RS`, not `ARCH-MIX`.
  Image architecture needs its own check (`docker buildx imagetools inspect`,
  `crane`).
- Only pods returned with `status.phase=Running` are counted.
  A `Pending` pod adds nothing to `LIVE_ARCH`, and its Deployment reports
  `NO-PODS`.
- Toleration checks cover NodePool taints and live node taints.
  Taints injected at admission time by a webhook are not modelled.
- Single cluster, current kube-context.

## Verification

No Karpenter cluster was available where the script was written, so it was
tested against two synthetic clusters served by a stub `kubectl`:

1. A fixture with deliberately long values, exercising every flag at once.
2. A realistic fixture — `system` plus `apps` pools, a stale amd64 ReplicaSet
   holding a live pod, generation drift, and one out-of-scope Deployment to
   prove the exclusion rule.

Plus the real CRD-absent cluster for the fallback and error path.

Coverage: taint miss, arch mix, no-pods, pinned-away-from-target, rolling,
old-RS, pool filtering, inverted `--target-arch`, `--json`, md report emission,
markdown pipe escaping, and both error exits.

## Extension points

- StatefulSets and DaemonSets via a second resource loop.
- An image-arch column, resolved per container image rather than per node.
- `--ignore-namespaces` for clusters with noisy namespaces.
- `--fail-on <flag>` so CI fails only on a chosen subset of flags.
