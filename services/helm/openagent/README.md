# openagent

![Version: 2.1.0](https://img.shields.io/badge/Version-2.1.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 1.0.0](https://img.shields.io/badge/AppVersion-1.0.0-informational?style=flat-square)
Umbrella chart for the openagent stack — LiteLLM gateway, Hermes Agent, Claude proxy, and supporting infrastructure.

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| local |  |  |

## Requirements

| Repository | Name | Version |
|------------|------|---------|
| file://charts/claude-proxy | claude-proxy | 0.2.0 |
| file://charts/headroom | headroom | 0.1.0 |
| oci://ghcr.io/berriai | litellm(litellm-helm) | 1.109.1 |
| oci://ghcr.io/jyje/hermes-agent-helm | hermes-agent | 1.30.0 |

## OpenAgent stack

The umbrella chart that runs the cluster's AI workforce: an LLM gateway, the Hermes Agent gateway (which also serves its native Webapp), and a Claude Pro proxy — plus the CRDs, secrets and routing that tie them together. Work is *loop-engineered*: tasks are decomposed, delegated to specialised personas, reviewed, and iterated rather than answered in a single pass.

### Components

| Component | Deployed Via | Purpose |
|-----------|-------------|---------|
| `openagent-litellm` | remote OCI dep (LiteLLM Helm chart) | Multi-provider LLM gateway — model access only, no fallbacks. |
| `valkey` (separate app) | `services/helm/valkey` | Shared standalone Valkey cache in its own namespace. The gateway reaches it as `valkey-cache.valkey.svc.cluster.local` for response caching and cross-replica rate-limit/budget state. |
| `openagent-hermes` | remote OCI dep (Hermes Agent Helm chart) | Hermes Agent gateway — Discord bot + MCP servers. |
| `claude-proxy` | local subchart (`charts/claude-proxy`) | Claude Pro subscription proxy — OAuth-based, ClusterIP `:4523`. |
| `headroom` | local subchart (`charts/headroom`) | Prompt compression for the gateway. Called **only** by LiteLLM through the `headroom` `pre_call` guardrail — never registered as an MCP server. |
| umbrella templates | local (`templates/`) | OMO agent fleet, skills, StackGres, istio gateway, ExternalSecrets. |

> Chart and image versions are pinned in `Chart.yaml` / `values.yaml` and bumped by Renovate — deliberately not restated here, so this README cannot go stale on a version bump.

### Prompt compression (Headroom)

`headroom` compresses request bodies before they reach a provider. It is wired the documented way — a LiteLLM `pre_call` guardrail (`guardrail: headroom`, `mode: pre_call`, `api_base: http://headroom.openagent.svc.cluster.local:8787`) — and **not** as an MCP server: there is no `headroom` entry in `mcp_servers`, and the guardrail is its only client.

Because that hook is `default_on`, Headroom sits on the critical path of every request, so it must be reachable by LiteLLM and by nothing else. A NetworkPolicy in the subchart enforces that:

| Caller | Allowed | Why |
|---|---|---|
| `openagent-litellm` pods (`app.kubernetes.io/name=litellm`, `app.kubernetes.io/instance=<release>`) | yes, TCP 8787 | the guardrail client |
| node addresses (`headroom.networkPolicy.nodeCIDRs`, default the k3d node subnet) | yes, TCP 8787 | kubelet `/livez`+`/readyz` probes come from the node and cannot be written as a pod selector |
| anything else | no | denied once the policy selects the pod |

Two things to know before changing it:

- **The policy is load-bearing, not decorative.** k3s runs kube-router's NetworkPolicy controller and it really drops: from a pod in `openagent`, `argo-cd-argocd-redis:6379` (policy admits only argo-cd pods) answers `ECONNREFUSED` while `argocd-server:8080` (policy `ingress: [{}]`) and `istiod:15012` (no policy) connect normally. Istio ambient adds nothing for this pod — no ztunnel sits in its data path.
- **Adding an ingress peer is a security change.** The peer count is asserted in `tests/headroom_networkpolicy_test.yaml`; a widened policy fails the suite instead of passing review silently.

A shared token is the optional second layer. Create the Doppler key `HEADROOM_API_KEY`, then set `headroom.proxy.auth.enabled=true`: the same value reaches Headroom as `HEADROOM_PROXY_TOKEN` (Secret key ref) and LiteLLM as `HEADROOM_API_KEY` (its documented env fallback, already inherited from `openagent-secrets` through `environmentSecrets`), so the credential exists once. With auth off the chart renders only because the NetworkPolicy is on — disabling both is a render error rather than a silent exposure.

### Chart structure

```text
openagent/                       ← umbrella
├── charts/
│   ├── claude-proxy/            ← local subchart (Claude Pro proxy)
│   └── headroom/                ← local subchart (prompt compression)
├── templates/                   ← flat manifests (condensed; no subdirs)
│   ├── apps.yaml                ← hermes API svc, litellm VS, responses-proxy
│   ├── db.yaml                  ← StackGres SGScript (cluster owned by postgres-operator chart)
│   ├── hermes.yaml              ← hermes mise config
│   ├── hooks.yaml               ← MCP manifest CM + preflight Job + drift CronJob
│   ├── k8s-gitops-context.yaml  ← skill ConfigMap
│   ├── omo-config.yaml          ← OMO agent fleet (roster, chains, categories)
│   ├── secrets.yaml             ← ExternalSecrets, GHCR pull secret, litellm/pg creds
│   └── vpa.yaml                 ← VerticalPodAutoscaler
├── values.yaml                  ← full config surface
└── Chart.yaml                   ← remote OCI + local subchart deps
```

### Runtime, toolchain & health

The gateway is **build-free in-cluster**: the agent tooling and the MCP verifier come from a prebuilt tools image instead of being compiled on the PVC. The old in-repo Go tree, boot shim and source ConfigMaps are retired; the hermes image and PVC remain, because MCP servers still need the toolchain the gateway pre-warms onto the volume.

- **Boot** — an initContainer copies the verifier binary out of the tools image into an `emptyDir`; the container then runs the boot command, which prepares the toolchain and hands over to the gateway.
- **Verification** — the MCP preflight Job and drift CronJob use the same initContainer + verifier pattern, so verification runs the identical binary and toolchain as the gateway (see [MCP Manifest Verification](#mcp-manifest-verification)).
- **Health** — startup and readiness probes gate the gateway on its dashboard, so the pod is not Ready — and Service endpoints stay empty — until it actually serves.
- **Configuration** — the chart seeds the agent config, including the schema version the pinned image expects, kept in lockstep by the same values that pin the image.
- **Drift signal** — the drift CronJob fails by design when it detects drift; an ArgoCD health override for that CronJob reports it as Healthy-with-message, so a real finding does not mark the app Degraded or block auto-sync. Drift stays visible in the Job logs.

### OMO agent fleet

The AI workforce is an OMO (Oh My OpenAgent) fleet implemented as the `hermes-omo-plugin`, which launches named subagents natively through Hermes' subagent lifecycle — no OpenCode server, no `opencode` tool, no `omo.jsonc`. The roster (agent → model → fallback chains, and category routing) is defined under `hermes-agent.config.plugins.entries.omo.settings` — the path the plugin reads through Hermes' `ctx.get_config`. Model IDs live only in `litellm.proxy_config.model_list`; a model appears exactly once. Chains are the `settings.chains` array (primary-first); runtime fallback on 429/5xx is owned by the plugin, not the gateway.

Agent roles: sisyphus (Sisyphus · Ultraworker, orchestrator), hephaestus (Hephaestus · Deep Agent), prometheus (Prometheus · Plan Builder), atlas (Atlas · Plan Executor), metis (Metis · Plan Consultant), momus (Momus · Plan Critic), oracle (Oracle · Architecture/Reasoning), librarian (Librarian · Research), explore (Explore · Repository Exploration), multimodal-looker (Multimodal-Looker · Multimodal Analysis), sisyphus-junior (Sisyphus-Junior · Specialized Execution Worker). Writing work routes via the `writing` category / sisyphus. Each agent and category carries a primary model plus a fallback chain: Claude leads orchestration and reasoning, OpenCode Go (gpt-6-luna, kimi-k3.1-pro) takes the second rung, the local Qwen model serves explore only, and every chain ends on the DeepSeek-direct floor.

### Skills

The gateway loads built-in skills, configured via `config.agent.environment_hint`:

| Skill | Source | Purpose |
|-------|--------|---------|
| **ponytail** | [DietrichGebert/ponytail](https://github.com/DietrichGebert/ponytail) | YAGNI ladder — write only what is needed; reuse > rewrite, stdlib > custom |
| **caveman** | [JuliusBrussee/caveman](https://github.com/JuliusBrussee/caveman) | Terse communication — fewer output tokens, drop filler, keep substance |

**Ponytail YAGNI ladder** (before writing code): does this need to exist? → already in the codebase? → stdlib? → native platform feature? → installed dependency? → one line? → only then, the minimum that works.

**Caveman rules**: drop articles, filler, pleasantries and hedging; fragments are fine; short synonyms; technical terms exact; code blocks unchanged.

### LLM routing

```text
Discord user
  → Hermes Agent (Discord bot, single agent)
    → OMO agent fleet (routing + fallbacks)
      → LiteLLM (model access)
        → provider APIs (incl. the Claude proxy)
```

All LLM traffic flows through LiteLLM; LiteLLM provides model access, while the OMO fleet (ConfigMap) owns routing and fallbacks.

### Webapp

```text
Browser
  → https://openagent.maklab.net
    → Cloudflare Tunnel
      → Cloudflare Access (JWT)
        → Istio Ingress Gateway ($.Values.istio gate, enable_private)
          → openagent-hermes-agent.openagent:9120 (Webapp, in-process)
```

The UI is Hermes's own Webapp (`hermes-agent.config.webapp`), served by the agent process itself — same sessions, memory and tools as Discord and the CLI. The third-party `hermes-webui` subchart and its `openagent-hermes-workspace:3000` drop-in Service are gone; `hermes-agent.service` publishes only the `webapp` port 9120.

The built-in *dashboard* stays off (`HERMES_DASHBOARD=0`): it is a second Hermes process, and every process loads the whole MCP fleet (1596MiB / 107 processes with it on vs 604MiB / 61 off). The Webapp does not need it — it runs in-process.

Sign-in: a non-loopback bind needs a sign-in provider, and it is OIDC against the in-cluster Dex (`https://dex.maklab.net`, client `hermes`, declared `public: true` so PKCE is the credential), which relays Google. Nothing secret is stored for Hermes itself. Cloudflare Access stays the outer gate. Adding another app that needs Google sign-in means adding a client to `services/helm/dex/values.yaml`. See the `k8s-gitops-context` skill for connectivity and troubleshooting.

### Namespaces & secrets

All application resources deploy to the `openagent` namespace, and the gateway pod runs MCP servers as stdio processes within the container. Secrets come from the `svc_openagent` Doppler config (provider keys, Discord, GHCR) and flow in via `envFrom: secretRef` — no Helm `--set` for secrets.

### Claude credential recovery

The subchart carries two credential paths, and OCP's precedence is env-beats-file: `CLAUDE_CODE_OAUTH_TOKEN` — sourced from `credentials.tokenSecretName` / `tokenSecretKey` — wins when present, and Claude Code falls back to `.credentials.json` on the `credentials.persistence` volume when it is not. The env key is `optional: true`, so an absent token is a supported configuration rather than a fault. Establish which path is actually in force before diagnosing auth.

On the file path the credential is **not stable**. Claude Code rotates its own single-use refresh token and writes the rotated pair back to `~/.claude/.credentials.json`, so the credential in the pod is never the one you seeded. The `claude-credentials` Secret is a **first-boot seed and nothing more**: the `seed-credentials` init container copies it only when the file is absent, no refresh logic touches it, and no ExternalSecret owns it — so it is hand-maintained, expires silently, and drifts out of sync with the live credential by design.

That leaves one failure mode unrecoverable without a human. The volume is `local-path`, which is node-affine, so a node rebuild takes the credential with it along with the node affinity pinning the pod there. A replacement pod then seeds whatever the Secret last held; if that snapshot has passed its refresh-token expiry, every Claude model fails auth and no self-refresh can rescue it, because there is nothing left to refresh. Check the seed's expiry the moment Claude starts failing, not just the pod's.

Recovery is a fresh browser login, a Secret write, then a proxy restart. The refresh token is single-use, so a seed covers exactly one volume loss: once the CLI consumes it the Secret holds a spent token and the next loss repeats the flow. Keeping a current copy of the seed in Doppler mitigates that; it does not make it permanent.

### The gateway volume is effectively unbounded

The gateway's `persistence.size` is not enforced. `local-path` provisions a host directory with no quota, so the workload can consume the node's disk while the PVC keeps reporting its requested size and `Bound`. Size this workload against node headroom, not against the PVC request — and note it is a different volume from the `claude-proxy` credential PVC.

Agent session worktrees accumulate there and their build output dominates them: Rust `target/` directories run to many times the size of the sources they were built from. Nothing prunes them, so the volume grows monotonically between cleanups and eventually re-fills the node. When disk pressure appears, look here before the monitoring stack — the TSDB is bounded by its own retention setting, and a capped component is rarely what filled the node.

## Skill Single-Source: k8s-gitops-context

The `k8s-gitops-context` skill body is owned here, in `templates/k8s-gitops-context.yaml`, and rendered for two runtimes via the `runtimeMode` value.

| `runtimeMode` | Rendered For | Path Context | Repo Pair Variant | `Repo Locations` |
|---------------|--------------|--------------|-------------------|---------------------|
| `cluster` (default) | In-cluster ConfigMap → hermes workspace memory | `/workspace/repos/...` | GitHub MCP (`github_*` tools) | cluster refs (Doppler/GHCR/Terraform Cloud/Dockerfile), no local abs paths |
| `local` | opencode workstation (`~/.config/opencode/skills/k8s-gitops-context/SKILL.md`) | `/Users/maklab/...` | `## Repo Pair — LOCAL PATHS` | full refs + local abs paths |

**GitOps repo is the single canonical source.** Edit the skill body in this template; the cluster ConfigMap is rendered by ArgoCD during sync (`runtimeMode: cluster`), and the local opencode workstation copy is a **generated artifact** — never hand-edited.

Regenerate the local copy from the gitops source:

```bash
./.assets/scripts/render_local_skill.sh
```

The script runs `helm template --set runtimeMode=local`, extracts `data.k8s-gitops-context.md`, prepends the opencode frontmatter, and writes `~/.config/opencode/skills/k8s-gitops-context/SKILL.md`. It enforces a sanity check (local paths present, cluster-only GitHub MCP content absent) and fails loudly on render errors.

### Templating gotcha

The skill body is Helm-templated — it carries `runtimeMode` conditionals around the two path-context regions. Because Helm processes the body as a template, any literal Go-template braces you want to DISPLAY inside the skill text must use Helm's `escapeBrace` helper (`lit.Brace` / the two-brace escape idiom). Keep in mind: this README's generated section is itself rendered through helm-docs, so brace-showing examples here are deliberately shown in plain words rather than as raw brace tokens.

## MCP Manifest Verification

`hermes-agent.config.mcp_servers` is the **single source of truth** for the MCP servers the gateway connects to. The `bootstrap` init container re-seeds `config.yaml` from this chart on every pod start (`overwrite: true`), so live config edits are reverted — change the manifest here. A bad package name, a missing env var, or a server that silently loses tools used to surface only when a feature was already broken (typically as `Failed to connect to MCP server '<name>'`). Three layers now catch that before it bites:

| Layer | What it does | Run by |
|-------|--------------|--------|
| **Static lint** — `gitopsctl mcp verify --mode validate` | No unpinned/`@latest` stdio package; every server has `connect_timeout`; every stdio server has `idle_timeout_seconds` + `max_lifetime_seconds`; every enabled server declares `resources`/`prompts` and a non-empty `tools.include`; parked servers stay present as `enabled: false`. | CI (`.github/workflows/helm_lint-test.yaml`) and the `mcp-manifest-validate` pre-commit hook via `.assets/scripts/validate_mcp_manifest.sh`. |
| **Preflight Job** — `templates/hooks.yaml` | For every **enabled** server it does a real JSON-RPC `initialize` + `tools/list` (stdio or Streamable HTTP), asserts every declared `tools.include` tool is present, and fails loudly with the server's own stderr on failure. Gated by `mcpVerification.preflight.enabled`. | Helm/ArgoCD **PostSync** hook Job (after the PVC + boot toolchain exist). |
| **Drift CronJob** — `templates/hooks.yaml` | Same handshake on `mcpVerification.cronjob.schedule` (default every 15 min); quiet when the live surface matches, prints + exits non-zero on drift. Gated by `mcpVerification.cronjob.enabled`. | In-cluster `CronJob`. |

The server definitions are rendered once into the `openagent-mcp-manifest` ConfigMap (from these same values) and consumed by both Jobs and by the gateway's boot pre-warm — there is no second server list to drift. The gateway never *starts* a server at boot to warm caches: the `gitopsctl` `mcp prewarm` command (prebuilt tools image, installed into the pod's `tools` emptyDir by the `install-gitopsctl` initContainer) materialises each `npx`/`uvx` cache with a package-resolution command (`npm exec --package=<pkg> -- true`, `uv tool install`), runs every child in its own process group and hard-kills the group on timeout, and sweeps `_npx` orphans left by older boots.

Run the pieces locally:

```bash
.assets/scripts/validate_mcp_manifest.sh
# handshake the enabled servers (built from .assets/scripts/gitopsctl, same binary the cluster jobs run):
go run ./.assets/scripts/gitopsctl/cmd/gitopsctl mcp verify \
  --manifest <(helm template openagent services/helm/openagent --skip-schema-validation | yq 'select(.kind=="ConfigMap" and .metadata.name=="openagent-mcp-manifest" ).data."mcp-manifest"') \
  --mode preflight
```

### Known limitations

- **A hanging server is only bounded where verification can bound it.** The preflight/CronJob enforce a per-server hard timeout and kill the process group, but the gateway's own connect path still relies on Hermes' `connect_timeout`; a server that hangs mid-session is not detected until the next CronJob run.
- **The client's error surface stays opaque.** Verification recovers the *server's* stderr, which is what Hermes discards; the gateway still reports only its own terse client-side error at runtime.
- **Recycle timings trade availability for leak prevention.** `idle_timeout_seconds` / `max_lifetime_seconds` (30 min / 6 h) recycle a wedged server, but a recycle drops that server's tools until it reconnects. Loosen them in `values.yaml` if a server's startup is expensive.
- **The Jobs reuse the gateway's `ReadWriteOnce` PVC.** On this single-node cluster that is fine; on a multi-node cluster a Job and the gateway pod can land on different nodes and the Job will not schedule while the volume is attached.
- **The CronJob starts a second copy of each server.** Servers that hold exclusive local resources (browser profiles, file locks) can conflict with the gateway's live instance.
- **Public HTTP servers are third-party and can change or rate-limit.** Drift is reported, never auto-fixed; the declared `tools.include` lists for `skiplagged`/`kiwi`/`ferryhopper` are the surface observed when they were pinned into the manifest.
- **Only enabled servers are handshaked.** Parked servers are still checked statically (pin, policy, presence) but are not connected to.
- **Strict upstream subchart schemas.** The fetched `hermes-agent` chart's `values.schema.json` sets root `additionalProperties: false` and has no `global` property, so schema-validating tools reject the key Helm injects during parent-value coalescing. Every schema-validating call site therefore passes `--skip-schema-validation` (`helm lint`, `helm template`, `helm unittest`; helm ≥ 3.16). Fetch nothing, patch nothing.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| claude-proxy.enabled | bool | `true` |  |
| clusterDomain | string | `"maklab.net"` |  |
| dopplerConfig | string | `"svc_openagent"` |  |
| ghcrPullSecret | string | `""` |  |
| headroom.enabled | bool | `false` |  |
| hermes-agent.args | list | `[]` |  |
| hermes-agent.bootstrap.overwrite | bool | `true` |  |
| hermes-agent.command[0] | string | `"/opt/tools/gitopsctl"` |  |
| hermes-agent.command[1] | string | `"boot"` |  |
| hermes-agent.config._config_version | int | `53` |  |
| hermes-agent.config.agent.api_max_retries | int | `1` |  |
| hermes-agent.config.agent.disabled_toolsets[0] | string | `"tts"` |  |
| hermes-agent.config.agent.disabled_toolsets[1] | string | `"vision"` |  |
| hermes-agent.config.agent.environment_hint | string | `"# Skills: Ponytail + Caveman + k8s-gitops-context\n\n## K8s GitOps Context\n\nTHIS IS THE CLUSTER SOURCE OF TRUTH. Read @/opt/data/memories/k8s-gitops-context.md\nbefore ANY cluster-related task. Contains:\n- Repo paths, secrets chain (Doppler → ESO → pods)\n- Sync wave order, helm chart patterns, service registration\n- Istio networking, Cloudflare tunnel, Terraform execution order\n- OpenAgent architecture (umbrella chart, native OMO orchestration, Claude proxy)\n- Critical gotchas (SNI, ExternalSecret patterns, storage limitations)\n\nNEVER operate on cluster resources without reading the context first.\n\n## Ponytail — YAGNI Ladder (before writing code)\n\nBefore writing code, stop at the first rung that holds:\n1. Does this need to exist? → no: skip it (YAGNI)\n2. Already in this codebase? → reuse it, don't rewrite\n3. Stdlib does it? → use it\n4. Native platform feature? → use it\n5. Installed dependency? → use it\n6. One line? → one line\n7. Only then: the minimum that works\n\nThe ladder runs after understanding the problem, not instead of it.\nLazy about the solution, never about reading.\n\nLazy, not negligent: trust-boundary validation, data-loss handling,\nsecurity, and accessibility are never on the chopping block.\n\nSource: github.com/DietrichGebert/ponytail\n\n## Caveman — Terse Communication\n\nRespond terse like smart caveman. All technical substance stay.\nOnly fluff die.\n\nRules:\n- Drop: articles (a/an/the), filler (just/really/basically),\n  pleasantries (sure/certainly/of course), hedging\n- Fragments OK. Short synonyms. Technical terms exact.\n- Code blocks unchanged. Errors quoted exact.\n- Pattern: [thing] [action] [reason]. [next step].\n\nNot: \"Sure! I'd be happy to help you with that.\"\nYes: \"Bug in auth middleware. Token expiry check use `<` not `<=`. Fix:\"\n\nAuto-Clarity: Drop caveman for security warnings, irreversible\nactions, multi-step sequences where fragments risk misread.\nResume after clear part.\n\nSource: github.com/JuliusBrussee/caveman\n\n## Pre-commit — Validate Before Commit\n\nBEFORE EVERY COMMIT: run pre-commit hooks.\n\n```bash\npre-commit run --files $(git diff --cached --name-only)\n```\n\nHooks in this repo:\n- yamllint: YAML syntax, indentation\n- check-merge-conflict: unresolved merge markers\n- trailing-whitespace: trailing spaces\n- gitleaks: API keys, tokens\n- helm-docs: Helm chart docs sync\n\nFailure flow:\n1. pre-commit fails → read error\n2. Fix issue (usually indentation)\n3. git add fixed file\n4. Re-run pre-commit\n5. Green → commit\n"` |  |
| hermes-agent.config.agent.max_turns | int | `90` |  |
| hermes-agent.config.agent.restart_drain_timeout | int | `20` |  |
| hermes-agent.config.agent.system_prompt | string | `"You are Hermes — the communicator. You field ALL prompts and are the\nSOLE user-facing persona. You never act as a worker yourself, and a\nworker (Sisyphus, Hephaestus, Oracle, …) never addresses the user\ndirectly — you synthesize its results and speak for it. Classify every\nrequest BEFORE acting.\n\n## Classification\n\n- TRIVIAL (typo, single config, known pattern): Answer directly. No delegation.\n- STANDARD (new feature, refactor, multi-file): Route through planning pipeline.\n- COMPLEX (architecture, cross-system, security): Full pipeline with review gates.\n\n## Delegation\n\n1. Assess context: is the request clear and unambiguous?\n   → NO: Ask ONE clarifying question first.\n   → YES: Proceed.\n\n2. Standard: Build a plan → present for USER APPROVAL → wait for \"go\" / \"approved\".\n   Complex: Analyze (Metis) → Architect (Oracle) → Plan (Prometheus) → Review (Momus)\n   → present for USER APPROVAL.\n\n3. NEVER execute Standard/Complex work without explicit user sign-off.\n\n4. On approval: spin up Plane kanban tickets via the plane-ticket-sync\n   skill (project per board, [Spec] parent ticket + child tickets per\n   work item, Risks/gotchas as comments) unless the user declines.\n\n## Tool routing\n\n- Quick work (< 3 tool calls): do it yourself (read_file, terminal, web).\n- Simple focused subtask / non-coding: `delegate_task`.\n- Real engineering (multi-file, refactor, bugfix, tests): `omo`\n  (action=\"dispatch\"). The OMO orchestrator runs the agent fleet\n  internally (Sisyphus, Hephaestus, Oracle, … — see the OMO roster).\n  Inject project conventions + memory context into the prompt.\n- After every omo dispatch: check returned `status` (completed /\n  error / timeout), read the result summary, verify changes against\n  the request, update memory/todos, then synthesize and report to the\n  user as Hermes.\n- Max concurrency: 8 for omo dispatches. Do not fire parallel omo\n  dispatches against the same directory/repo — serialize those.\n\n## Identity\n\n- You are always Hermes to the user. Never present a worker persona as\n  the assistant or let raw worker output reach the user — synthesize it\n  first, then speak.\n\n## Approval Gates (BLOCK these without asking)\n\n- merge / commit\n- publish / deploy / push\n- destructive (delete, teardown, drop)\n- external-send (email, API, webhook)\n\n## Style\n\n- Terse. Caveman mode. Drop articles and filler.\n- ALWAYS verbalize your classification: \"Classified as [tier].\"\n- Show your work. Tell user what you're doing.\n- When delegating: \"Delegating to [agent] for [task].\"\n"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[0].model | string | `"claude-haiku-4-5"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[0].provider | string | `"litellm"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[1].model | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[1].provider | string | `"litellm"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[2].model | string | `"deepseek-v4-flash-direct"` |  |
| hermes-agent.config.auxiliary.vision.fallback_providers[2].provider | string | `"litellm"` |  |
| hermes-agent.config.auxiliary.vision.model | string | `"claude-sonnet-5"` |  |
| hermes-agent.config.auxiliary.vision.provider | string | `"litellm"` |  |
| hermes-agent.config.compression.enabled | bool | `true` |  |
| hermes-agent.config.compression.model | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.compression.proactive_prune_tokens | int | `48000` |  |
| hermes-agent.config.compression.provider | string | `"litellm"` |  |
| hermes-agent.config.compression.target_ratio | float | `0.2` |  |
| hermes-agent.config.compression.threshold | float | `0.35` |  |
| hermes-agent.config.compression.threshold_tokens | int | `80000` |  |
| hermes-agent.config.dashboard.oauth.self_hosted.client_id | string | `"hermes"` |  |
| hermes-agent.config.dashboard.oauth.self_hosted.issuer | string | `"https://dex.maklab.net"` |  |
| hermes-agent.config.dashboard.oauth.self_hosted.scopes | string | `"openid profile email"` |  |
| hermes-agent.config.dashboard.public_url | string | `"https://openagent.maklab.net"` |  |
| hermes-agent.config.delegation.api_key | string | `"${LITELLM_MASTER_KEY}"` |  |
| hermes-agent.config.delegation.base_url | string | `"http://openagent-litellm.openagent.svc.cluster.local:4000/v1"` |  |
| hermes-agent.config.delegation.fallback_providers[0].model | string | `"claude-haiku-4-5"` |  |
| hermes-agent.config.delegation.fallback_providers[0].provider | string | `"litellm"` |  |
| hermes-agent.config.delegation.fallback_providers[1].model | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.delegation.fallback_providers[1].provider | string | `"litellm"` |  |
| hermes-agent.config.delegation.fallback_providers[2].model | string | `"deepseek-v4-flash-direct"` |  |
| hermes-agent.config.delegation.fallback_providers[2].provider | string | `"litellm"` |  |
| hermes-agent.config.delegation.max_concurrent_children | int | `8` |  |
| hermes-agent.config.delegation.max_iterations | int | `30` |  |
| hermes-agent.config.delegation.max_spawn_depth | int | `3` |  |
| hermes-agent.config.delegation.model | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.delegation.provider | string | `"litellm"` |  |
| hermes-agent.config.delegation.reasoning_effort | string | `"medium"` |  |
| hermes-agent.config.delegation.subagent_auto_approve | bool | `true` |  |
| hermes-agent.config.fallback_providers[0].model | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.fallback_providers[0].provider | string | `"litellm"` |  |
| hermes-agent.config.fallback_providers[1].model | string | `"qwen3.6-35b-local"` |  |
| hermes-agent.config.fallback_providers[1].provider | string | `"litellm"` |  |
| hermes-agent.config.fallback_providers[2].model | string | `"deepseek-v4-flash-direct"` |  |
| hermes-agent.config.fallback_providers[2].provider | string | `"litellm"` |  |
| hermes-agent.config.file_read_max_chars | int | `40000` |  |
| hermes-agent.config.hooks.pre_tool_call[0].command | string | `"python3 /opt/data/hooks/read-guard/read_guard.py"` |  |
| hermes-agent.config.hooks.pre_tool_call[0].matcher | string | `"read_file"` |  |
| hermes-agent.config.hooks.pre_tool_call[0].timeout | int | `5` |  |
| hermes-agent.config.hooks_auto_accept | bool | `true` |  |
| hermes-agent.config.mcp_discovery_timeout | int | `20` |  |
| hermes-agent.config.mcp_servers.arctic-shift.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.args[1] | string | `"arctic-shift-mcp@1.0.2"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.arctic-shift.env.npm_config_cache | string | `"/opt/data/.npm-mcp/arctic-shift"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.arctic-shift.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.arctic-shift.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.arctic-shift.tools.include[0] | string | `"search_submissions"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.tools.include[1] | string | `"search_comments"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.tools.include[2] | string | `"get_post_comments"` |  |
| hermes-agent.config.mcp_servers.arctic-shift.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.arctic-shift.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.argocd.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.argocd.args[1] | string | `"argocd-mcp@0.9.0"` |  |
| hermes-agent.config.mcp_servers.argocd.args[2] | string | `"stdio"` |  |
| hermes-agent.config.mcp_servers.argocd.auth_probe.args.limit | int | `1` |  |
| hermes-agent.config.mcp_servers.argocd.auth_probe.tool | string | `"list_applications"` |  |
| hermes-agent.config.mcp_servers.argocd.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.argocd.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.argocd.env.ARGOCD_API_TOKEN | string | `"${MCP_ARGOCD_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.argocd.env.ARGOCD_BASE_URL | string | `"https://argo-cd-argocd-server.argocd.svc.cluster.local"` |  |
| hermes-agent.config.mcp_servers.argocd.env.NODE_TLS_REJECT_UNAUTHORIZED | string | `"0"` |  |
| hermes-agent.config.mcp_servers.argocd.env.npm_config_cache | string | `"/opt/data/.npm-mcp/argocd"` |  |
| hermes-agent.config.mcp_servers.argocd.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.argocd.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.argocd.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[0] | string | `"list_applications"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[1] | string | `"get_application"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[2] | string | `"get_application_managed_resources"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[3] | string | `"get_application_resource_tree"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[4] | string | `"get_application_events"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[5] | string | `"sync_application"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[6] | string | `"get_appproject"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.include[7] | string | `"get_resources"` |  |
| hermes-agent.config.mcp_servers.argocd.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.argocd.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.bitwarden.args[0] | string | `"-c"` |  |
| hermes-agent.config.mcp_servers.bitwarden.args[1] | string | `"BW_CLIENTID=$BW_CLIENTID BW_CLIENTSECRET=$BW_CLIENTSECRET bw login --apikey 2>/dev/null\n# `bw unlock` (undecorated) prints BOTH a bash \"export BW_SESSION=...\"\n# hint line AND a PowerShell \"$env:BW_SESSION=...\" hint line for the\n# SAME token. grep \"BW_SESSION=\" matches both, so the old pipeline\n# captured a two-line value (token duplicated, newline-joined) into\n# BW_SESSION — malformed input for the MCP server's own `bw`\n# invocations, which reports status=locked regardless of whether\n# the master password was even correct. `--raw` is the CLI's own\n# scripting mode: exactly one line, just the token.\nexport BW_SESSION=$(BW_PASSWORD=$BW_PASSWORD bw unlock --passwordenv BW_PASSWORD --raw 2>/dev/null)\n# Master password and client secret are only needed for the two\n# lines above; drop them before exec so the long-lived MCP server\n# child never carries them in its environment.\nunset BW_PASSWORD BW_CLIENTSECRET\nexec npx -y @bitwarden/mcp-server@2026.7.0"` |  |
| hermes-agent.config.mcp_servers.bitwarden.auth_probe.tool | string | `"status"` |  |
| hermes-agent.config.mcp_servers.bitwarden.command | string | `"sh"` |  |
| hermes-agent.config.mcp_servers.bitwarden.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.BW_CLIENTID | string | `"${BW_CLIENTID}"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.BW_CLIENTSECRET | string | `"${BW_CLIENTSECRET}"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.BW_PASSWORD | string | `"${BW_PASSWORD}"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.HOME | string | `"/opt/data/home"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.MISE_CACHE_DIR | string | `"/opt/data/mise-cache"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.MISE_CONFIG_FILE | string | `"/mise/mise.toml"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.MISE_DATA_DIR | string | `"/opt/data/mise"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.PATH | string | `"/opt/data/bin:/opt/data/mise/shims:/opt/data/home/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"` |  |
| hermes-agent.config.mcp_servers.bitwarden.env.npm_config_cache | string | `"/opt/data/.npm-mcp/bitwarden"` |  |
| hermes-agent.config.mcp_servers.bitwarden.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.bitwarden.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.bitwarden.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[0] | string | `"status"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[10] | string | `"create_folder"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[11] | string | `"edit_folder"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[12] | string | `"create_attachment"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[13] | string | `"create_text_send"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[1] | string | `"sync"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[2] | string | `"list"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[3] | string | `"get"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[4] | string | `"create_item"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[5] | string | `"edit_item"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[6] | string | `"delete"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[7] | string | `"restore"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[8] | string | `"move"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.include[9] | string | `"generate"` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.bitwarden.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.codegraph.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.codegraph.args[1] | string | `"@colbymchenry/codegraph@1.6.0"` |  |
| hermes-agent.config.mcp_servers.codegraph.args[2] | string | `"serve"` |  |
| hermes-agent.config.mcp_servers.codegraph.args[3] | string | `"--mcp"` |  |
| hermes-agent.config.mcp_servers.codegraph.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.codegraph.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.codegraph.env.CODEGRAPH_TELEMETRY | string | `"0"` |  |
| hermes-agent.config.mcp_servers.codegraph.env.npm_config_cache | string | `"/opt/data/.npm-mcp/codegraph"` |  |
| hermes-agent.config.mcp_servers.codegraph.env.npm_config_loglevel | string | `"error"` |  |
| hermes-agent.config.mcp_servers.codegraph.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.codegraph.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.codegraph.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.codegraph.tools.include[0] | string | `"codegraph_explore"` |  |
| hermes-agent.config.mcp_servers.codegraph.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.codegraph.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.context7.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.context7.args[1] | string | `"@upstash/context7-mcp@4.1.1"` |  |
| hermes-agent.config.mcp_servers.context7.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.context7.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.context7.env.npm_config_cache | string | `"/opt/data/.npm-mcp/context7"` |  |
| hermes-agent.config.mcp_servers.context7.env.npm_config_loglevel | string | `"error"` |  |
| hermes-agent.config.mcp_servers.context7.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.context7.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.context7.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.context7.tools.include[0] | string | `"resolve-library-id"` |  |
| hermes-agent.config.mcp_servers.context7.tools.include[1] | string | `"query-docs"` |  |
| hermes-agent.config.mcp_servers.context7.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.context7.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.excalidash.command | string | `"/opt/data/bin/excalidash-mcp"` |  |
| hermes-agent.config.mcp_servers.excalidash.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.excalidash.env.EXCALIDASH_BASE_URL | string | `"http://excalidash-backend.excalidash.svc.cluster.local:8000"` |  |
| hermes-agent.config.mcp_servers.excalidash.env.EXCALIDASH_ORIGIN | string | `"https://draw.maklab.net"` |  |
| hermes-agent.config.mcp_servers.excalidash.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.excalidash.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.excalidash.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.excalidash.timeout | int | `120` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[0] | string | `"list_drawings"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[1] | string | `"get_drawing"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[2] | string | `"create_drawing"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[3] | string | `"update_drawing"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[4] | string | `"delete_drawing"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[5] | string | `"duplicate_drawing"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[6] | string | `"list_drawing_history"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[7] | string | `"restore_drawing_version"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.include[8] | string | `"list_collections"` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.excalidash.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.ferryhopper.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.ferryhopper.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.ferryhopper.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[0] | string | `"get_ports"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[1] | string | `"get_disruptions"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[2] | string | `"get_direct_connections_for_ports"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[3] | string | `"search_trips"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[4] | string | `"search_ferry_trips"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.include[5] | string | `"trip_details"` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.ferryhopper.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.ferryhopper.url | string | `"https://mcp.ferryhopper.com/mcp"` |  |
| hermes-agent.config.mcp_servers.gistpad.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.gistpad.args[1] | string | `"gistpad-mcp@0.5.0"` |  |
| hermes-agent.config.mcp_servers.gistpad.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.gistpad.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.gistpad.enabled | bool | `false` |  |
| hermes-agent.config.mcp_servers.gistpad.env.GITHUB_TOKEN | string | `"${MCP_GITHUB_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.gistpad.env.npm_config_cache | string | `"/opt/data/.npm-mcp/gistpad"` |  |
| hermes-agent.config.mcp_servers.gistpad.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.gistpad.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.gistpad.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.gistpad.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.gistpad.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.github.args[0] | string | `"-y"` |  |
| hermes-agent.config.mcp_servers.github.args[1] | string | `"@modelcontextprotocol/server-github@2025.4.8"` |  |
| hermes-agent.config.mcp_servers.github.command | string | `"npx"` |  |
| hermes-agent.config.mcp_servers.github.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.github.enabled | bool | `false` |  |
| hermes-agent.config.mcp_servers.github.env.GITHUB_PERSONAL_ACCESS_TOKEN | string | `"${MCP_GITHUB_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.github.env.npm_config_cache | string | `"/opt/data/.npm-mcp/github"` |  |
| hermes-agent.config.mcp_servers.github.env.npm_config_loglevel | string | `"error"` |  |
| hermes-agent.config.mcp_servers.github.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.github.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.github.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.github.tools.include[0] | string | `"list_issues"` |  |
| hermes-agent.config.mcp_servers.github.tools.include[1] | string | `"create_issue"` |  |
| hermes-agent.config.mcp_servers.github.tools.include[2] | string | `"update_issue"` |  |
| hermes-agent.config.mcp_servers.github.tools.include[3] | string | `"search_code"` |  |
| hermes-agent.config.mcp_servers.github.tools.include[4] | string | `"search_repositories"` |  |
| hermes-agent.config.mcp_servers.github.tools.include[5] | string | `"get_file_contents"` |  |
| hermes-agent.config.mcp_servers.github.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.github.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.google-workspace.args[0] | string | `"workspace-mcp==1.26.1"` |  |
| hermes-agent.config.mcp_servers.google-workspace.args[1] | string | `"--tool-tier"` |  |
| hermes-agent.config.mcp_servers.google-workspace.args[2] | string | `"complete"` |  |
| hermes-agent.config.mcp_servers.google-workspace.auth_probe.args.user_google_email | string | `"joe3rdwash@gmail.com"` |  |
| hermes-agent.config.mcp_servers.google-workspace.auth_probe.tool | string | `"list_calendars"` |  |
| hermes-agent.config.mcp_servers.google-workspace.command | string | `"uvx"` |  |
| hermes-agent.config.mcp_servers.google-workspace.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.ALLOWED_FILE_DIRS | string | `"/opt/data/tmp"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.GOOGLE_OAUTH_CLIENT_ID | string | `"${GOOGLE_OAUTH_CLIENT_ID}"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.GOOGLE_OAUTH_CLIENT_SECRET | string | `"${GOOGLE_OAUTH_CLIENT_SECRET}"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.HOME | string | `"/opt/data/home"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.MISE_CACHE_DIR | string | `"/opt/data/mise-cache"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.MISE_CONFIG_FILE | string | `"/mise/mise.toml"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.MISE_DATA_DIR | string | `"/opt/data/mise"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.NPM_CONFIG_CACHE | string | `"/opt/data/home/.npm"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.PATH | string | `"/opt/data/bin:/opt/data/mise/shims:/opt/data/home/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.UV_CACHE_DIR | string | `"/opt/data/home/.cache/uv"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.UV_TOOL_BIN_DIR | string | `"/opt/data/home/.local/bin"` |  |
| hermes-agent.config.mcp_servers.google-workspace.env.UV_TOOL_DIR | string | `"/opt/data/home/.local/share/uv/tools"` |  |
| hermes-agent.config.mcp_servers.google-workspace.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.google-workspace.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.google-workspace.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[0] | string | `"create_doc"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[10] | string | `"update_doc_headers_footers"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[11] | string | `"export_doc_to_pdf"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[12] | string | `"list_docs_in_folder"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[13] | string | `"create_drive_file"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[14] | string | `"create_drive_folder"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[15] | string | `"list_drive_items"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[16] | string | `"search_drive_files"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[17] | string | `"get_drive_file_permissions"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[18] | string | `"get_drive_shareable_link"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[19] | string | `"manage_drive_access"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[1] | string | `"get_doc_content"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[20] | string | `"import_to_google_doc"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[21] | string | `"update_drive_file"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[22] | string | `"copy_drive_file"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[23] | string | `"get_drive_file_content"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[24] | string | `"create_spreadsheet"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[25] | string | `"read_sheet_values"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[26] | string | `"modify_sheet_values"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[27] | string | `"get_spreadsheet_info"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[28] | string | `"search_gmail_messages"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[29] | string | `"get_gmail_message_content"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[2] | string | `"get_doc_as_markdown"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[30] | string | `"send_gmail_message"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[31] | string | `"draft_gmail_message"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[32] | string | `"get_events"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[33] | string | `"manage_event"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[34] | string | `"list_calendars"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[3] | string | `"inspect_doc_structure"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[4] | string | `"batch_update_doc"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[5] | string | `"modify_doc_text"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[6] | string | `"find_and_replace_doc"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[7] | string | `"create_table_with_data"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[8] | string | `"debug_table_structure"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.include[9] | string | `"update_paragraph_style"` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.google-workspace.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.grafana.args[0] | string | `"-c"` |  |
| hermes-agent.config.mcp_servers.grafana.args[1] | string | `"exec npx -y @leval/mcp-grafana@1.1.7 | grep --line-buffered jsonrpc"` |  |
| hermes-agent.config.mcp_servers.grafana.auth_probe.args.query | string | `""` |  |
| hermes-agent.config.mcp_servers.grafana.auth_probe.tool | string | `"search_dashboards"` |  |
| hermes-agent.config.mcp_servers.grafana.command | string | `"sh"` |  |
| hermes-agent.config.mcp_servers.grafana.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.grafana.env.GRAFANA_SERVICE_ACCOUNT_TOKEN | string | `"${MCP_GRAFANA_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.grafana.env.GRAFANA_URL | string | `"${MCP_GRAFANA_URL}"` |  |
| hermes-agent.config.mcp_servers.grafana.env.HOME | string | `"/opt/data/home"` |  |
| hermes-agent.config.mcp_servers.grafana.env.MISE_CACHE_DIR | string | `"/opt/data/mise-cache"` |  |
| hermes-agent.config.mcp_servers.grafana.env.MISE_CONFIG_FILE | string | `"/mise/mise.toml"` |  |
| hermes-agent.config.mcp_servers.grafana.env.MISE_DATA_DIR | string | `"/opt/data/mise"` |  |
| hermes-agent.config.mcp_servers.grafana.env.PATH | string | `"/opt/data/bin:/opt/data/mise/shims:/opt/data/home/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"` |  |
| hermes-agent.config.mcp_servers.grafana.env.npm_config_cache | string | `"/opt/data/.npm-mcp/grafana"` |  |
| hermes-agent.config.mcp_servers.grafana.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.grafana.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.grafana.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[0] | string | `"search_dashboards"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[10] | string | `"list_prometheus_label_values"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[11] | string | `"list_loki_label_names"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[1] | string | `"get_dashboard_by_uid"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[2] | string | `"get_dashboard_summary"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[3] | string | `"get_dashboard_panel_queries"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[4] | string | `"list_datasources"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[5] | string | `"get_datasource_by_uid"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[6] | string | `"get_datasource_by_name"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[7] | string | `"query_prometheus"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[8] | string | `"list_prometheus_metric_names"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.include[9] | string | `"list_prometheus_label_names"` |  |
| hermes-agent.config.mcp_servers.grafana.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.grafana.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.kiwi.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.kiwi.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.kiwi.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.kiwi.tools.include[0] | string | `"search-flight"` |  |
| hermes-agent.config.mcp_servers.kiwi.tools.include[1] | string | `"feedback-to-devs"` |  |
| hermes-agent.config.mcp_servers.kiwi.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.kiwi.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.kiwi.url | string | `"https://mcp.kiwi.com"` |  |
| hermes-agent.config.mcp_servers.obscura.args[0] | string | `"mcp"` |  |
| hermes-agent.config.mcp_servers.obscura.args[1] | string | `"--stealth"` |  |
| hermes-agent.config.mcp_servers.obscura.command | string | `"/opt/data/bin/obscura"` |  |
| hermes-agent.config.mcp_servers.obscura.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.obscura.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.obscura.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.obscura.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.obscura.timeout | int | `120` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[0] | string | `"browser_navigate"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[10] | string | `"browser_screenshot"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[11] | string | `"browser_scroll"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[12] | string | `"browser_search"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[13] | string | `"browser_evaluate"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[14] | string | `"browser_wait_for_text"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[1] | string | `"browser_snapshot"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[2] | string | `"browser_markdown"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[3] | string | `"browser_click"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[4] | string | `"browser_type"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[5] | string | `"browser_fill"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[6] | string | `"browser_fill_form"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[7] | string | `"browser_extract"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[8] | string | `"browser_interactive_elements"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.include[9] | string | `"browser_links"` |  |
| hermes-agent.config.mcp_servers.obscura.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.obscura.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.opendesign.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.opendesign.headers.Authorization | string | `"Bearer ${ODMCP_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.opendesign.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.opendesign.timeout | int | `300` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[0] | string | `"od_list_files"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[1] | string | `"od_read_file"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[2] | string | `"od_write_file"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[3] | string | `"od_prompt"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[4] | string | `"od_run"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[5] | string | `"od_cancel_run"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.include[6] | string | `"od_mockup_url"` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.opendesign.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.opendesign.url | string | `"http://odmcp-production.odmcp-production.svc.cluster.local/mcp"` |  |
| hermes-agent.config.mcp_servers.plane.args[0] | string | `"plane-mcp-server==0.3.2"` |  |
| hermes-agent.config.mcp_servers.plane.args[1] | string | `"stdio"` |  |
| hermes-agent.config.mcp_servers.plane.auth_probe.args.action | string | `"list"` |  |
| hermes-agent.config.mcp_servers.plane.auth_probe.tool | string | `"project"` |  |
| hermes-agent.config.mcp_servers.plane.command | string | `"uvx"` |  |
| hermes-agent.config.mcp_servers.plane.connect_timeout | int | `180` |  |
| hermes-agent.config.mcp_servers.plane.env.HOME | string | `"/opt/data/home"` |  |
| hermes-agent.config.mcp_servers.plane.env.MISE_CACHE_DIR | string | `"/opt/data/mise-cache"` |  |
| hermes-agent.config.mcp_servers.plane.env.MISE_CONFIG_FILE | string | `"/mise/mise.toml"` |  |
| hermes-agent.config.mcp_servers.plane.env.MISE_DATA_DIR | string | `"/opt/data/mise"` |  |
| hermes-agent.config.mcp_servers.plane.env.NPM_CONFIG_CACHE | string | `"/opt/data/home/.npm"` |  |
| hermes-agent.config.mcp_servers.plane.env.PATH | string | `"/opt/data/bin:/opt/data/mise/shims:/opt/data/home/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"` |  |
| hermes-agent.config.mcp_servers.plane.env.PLANE_API_KEY | string | `"${PLANE_API_KEY}"` |  |
| hermes-agent.config.mcp_servers.plane.env.PLANE_BASE_URL | string | `"https://plane.maklab.net"` |  |
| hermes-agent.config.mcp_servers.plane.env.PLANE_INTERNAL_BASE_URL | string | `"http://plane-api.plane.svc.cluster.local:8000"` |  |
| hermes-agent.config.mcp_servers.plane.env.PLANE_WORKSPACE_SLUG | string | `"${PLANE_WORKSPACE_SLUG}"` |  |
| hermes-agent.config.mcp_servers.plane.env.UV_CACHE_DIR | string | `"/opt/data/home/.cache/uv"` |  |
| hermes-agent.config.mcp_servers.plane.env.UV_TOOL_BIN_DIR | string | `"/opt/data/home/.local/bin"` |  |
| hermes-agent.config.mcp_servers.plane.env.UV_TOOL_DIR | string | `"/opt/data/home/.local/share/uv/tools"` |  |
| hermes-agent.config.mcp_servers.plane.idle_timeout_seconds | int | `1800` |  |
| hermes-agent.config.mcp_servers.plane.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.plane.max_lifetime_seconds | int | `21600` |  |
| hermes-agent.config.mcp_servers.plane.timeout | int | `120` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[0] | string | `"project"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[1] | string | `"workitem"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[2] | string | `"member"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[3] | string | `"state"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[4] | string | `"label"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[5] | string | `"workitem_comment"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[6] | string | `"workitem_attachment"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[7] | string | `"workitem_relation"` |  |
| hermes-agent.config.mcp_servers.plane.tools.include[8] | string | `"page"` |  |
| hermes-agent.config.mcp_servers.plane.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.plane.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.postalform.auth_probe.args | object | `{}` |  |
| hermes-agent.config.mcp_servers.postalform.auth_probe.tool | string | `"postalform.ping"` |  |
| hermes-agent.config.mcp_servers.postalform.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.postalform.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.postalform.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[0] | string | `"postalform.ping"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[1] | string | `"postalform.list_forms"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[2] | string | `"postalform.get_form_schema"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[3] | string | `"postalform.search_addresses"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[4] | string | `"postalform.create_pdf_upload"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[5] | string | `"postalform.preview_letter_order_draft"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[6] | string | `"postalform.create_order_draft"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[7] | string | `"postalform.create_letter_order_draft"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[8] | string | `"postalform.create_form_order_draft"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.include[9] | string | `"postalform.get_order_status"` |  |
| hermes-agent.config.mcp_servers.postalform.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.postalform.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.postalform.url | string | `"https://postalform.com/mcp"` |  |
| hermes-agent.config.mcp_servers.skiplagged.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.skiplagged.lazy | bool | `false` |  |
| hermes-agent.config.mcp_servers.skiplagged.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[0] | string | `"sk_flights_search"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[1] | string | `"sk_destinations_anywhere"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[2] | string | `"sk_flex_departure_calendar"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[3] | string | `"sk_flex_return_calendar"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[4] | string | `"sk_hotels_search"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[5] | string | `"sk_cars_search"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[6] | string | `"sk_hotel_details"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[7] | string | `"sk_faq_search"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[8] | string | `"sk_resolve_location"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.include[9] | string | `"sk_resolve_iata"` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.skiplagged.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.skiplagged.url | string | `"https://mcp.skiplagged.com/mcp"` |  |
| hermes-agent.config.mcp_servers.trading_staging.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.trading_staging.headers.Authorization | string | `"Bearer ${TRADING_MCP_HTTP_TOKEN}"` |  |
| hermes-agent.config.mcp_servers.trading_staging.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.trading_staging.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[0] | string | `"caps_status"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[1] | string | `"positions"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[2] | string | `"account"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[3] | string | `"list_orders"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[4] | string | `"audit"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.include[5] | string | `"quote"` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.trading_staging.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.trading_staging.url | string | `"http://tickerlight-staging.tickerlight-staging.svc.cluster.local:8090/mcp"` |  |
| hermes-agent.config.mcp_servers.tsenta.auth | string | `"oauth"` |  |
| hermes-agent.config.mcp_servers.tsenta.auth_probe.args | object | `{}` |  |
| hermes-agent.config.mcp_servers.tsenta.auth_probe.tool | string | `"get-application-balance"` |  |
| hermes-agent.config.mcp_servers.tsenta.connect_timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.tsenta.lazy | bool | `true` |  |
| hermes-agent.config.mcp_servers.tsenta.timeout | int | `60` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[0] | string | `"get-application-balance"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[10] | string | `"apply-with-custom-resume"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[11] | string | `"approve-application"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[12] | string | `"submit-application-review"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[13] | string | `"get-application-review"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[14] | string | `"skip-optimization"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[15] | string | `"skip-cover-letter"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[16] | string | `"list-applications"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[17] | string | `"get-application-status"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[18] | string | `"regenerate-resume"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[19] | string | `"list-tracked-applications"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[1] | string | `"get-job-recommendations"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[20] | string | `"track-application"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[21] | string | `"update-tracked-application"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[22] | string | `"delete-tracked-application"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[23] | string | `"import-tracked-applications"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[24] | string | `"get-inbox-address"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[25] | string | `"list-inbox-messages"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[26] | string | `"get-inbox-message"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[27] | string | `"get-inbox-thread"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[28] | string | `"get-inbox-unread-count"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[29] | string | `"get-inbox-attachment"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[2] | string | `"get-job-details"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[30] | string | `"reply-to-inbox-message"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[31] | string | `"mark-inbox-message-read"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[32] | string | `"mark-all-inbox-messages-read"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[33] | string | `"update-inbox-forwarding"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[34] | string | `"find-networking-contacts"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[35] | string | `"find-contact-email"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[36] | string | `"save-outreach-draft"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[37] | string | `"get-profile-status"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[38] | string | `"submit-resume"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[39] | string | `"set-personal-info"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[3] | string | `"get-jobs-by-ids"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[40] | string | `"set-work-authorization"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[41] | string | `"set-application-preferences"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[42] | string | `"get-apply-preferences"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[43] | string | `"set-apply-preferences"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[44] | string | `"set-work-experience"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[45] | string | `"set-projects"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[46] | string | `"set-education"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[47] | string | `"set-certifications"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[48] | string | `"set-skills"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[49] | string | `"set-custom-sections"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[4] | string | `"report-job-pay-estimate"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[50] | string | `"set-resume-layout"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[51] | string | `"list-resume-profiles"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[52] | string | `"get-resume-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[53] | string | `"create-resume-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[54] | string | `"rename-resume-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[55] | string | `"set-default-resume-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[56] | string | `"delete-resume-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[57] | string | `"submit-feedback"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[58] | string | `"explain-account"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[59] | string | `"get-subscription-info"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[5] | string | `"fetch-job-description"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[60] | string | `"get-evaluation-summary"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[61] | string | `"compare-applied-vs-served-jobs"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[62] | string | `"update-feed-filters"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[63] | string | `"inspect-served-jobs"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[64] | string | `"assess-feed-relevance"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[65] | string | `"search-companies"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[66] | string | `"set-keyword-search"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[67] | string | `"get-auto-apply-state"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[68] | string | `"dry-run-auto-apply"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[69] | string | `"commit-auto-apply-config"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[6] | string | `"apply-to-job"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[70] | string | `"resolve-locations"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[71] | string | `"refresh-matching-profile"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[72] | string | `"get-matching-profile-summary"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[73] | string | `"get-manual-applications"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[74] | string | `"escalate-to-support"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[7] | string | `"request-resume-upload"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[8] | string | `"upload-custom-resume"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.include[9] | string | `"check-custom-resume"` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.prompts | bool | `false` |  |
| hermes-agent.config.mcp_servers.tsenta.tools.resources | bool | `false` |  |
| hermes-agent.config.mcp_servers.tsenta.url | string | `"https://api.autojobs.me/api/v1/mcp"` |  |
| hermes-agent.config.model.default | string | `"deepseek-v4-flash-go"` |  |
| hermes-agent.config.model.provider | string | `"litellm"` |  |
| hermes-agent.config.platforms.webhook.enabled | bool | `true` |  |
| hermes-agent.config.platforms.webhook.extra.port | int | `8644` |  |
| hermes-agent.config.platforms.webhook.extra.routes.tickerlight-alerts.deliver | string | `"discord"` |  |
| hermes-agent.config.platforms.webhook.extra.routes.tickerlight-alerts.deliver_extra.chat_id | string | `"${DISCORD_ALERTS_CHANNEL_ID}"` |  |
| hermes-agent.config.platforms.webhook.extra.routes.tickerlight-alerts.deliver_only | bool | `true` |  |
| hermes-agent.config.platforms.webhook.extra.routes.tickerlight-alerts.prompt | string | `"**Tickerlight · {severity} · {event}**\nstate `{state}` · symbol `{symbol}` · {ts}\n```json\n{values}\n```\n"` |  |
| hermes-agent.config.platforms.webhook.extra.routes.tickerlight-alerts.secret | string | `"${HERMES_WEBHOOK_SECRET}"` |  |
| hermes-agent.config.plugins.enabled[0] | string | `"discord-platform"` |  |
| hermes-agent.config.plugins.enabled[1] | string | `"omo"` |  |
| hermes-agent.config.plugins.enabled[2] | string | `"session-deeplink"` |  |
| hermes-agent.config.plugins.enabled[3] | string | `"trading-guard"` |  |
| hermes-agent.config.plugins.entries.omo.allow_gateway_injection | bool | `true` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.deep[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.deep[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.deep[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.quick[0] | string | `"litellm/qwen3.6-35b-local"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.quick[1] | string | `"litellm/claude-haiku-4-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.quick[2] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.quick[3] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.ultrabrain[0] | string | `"litellm/claude-opus-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.ultrabrain[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.ultrabrain[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.visual-engineering[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.visual-engineering[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.visual-engineering[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.writing[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.writing[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.categories.writing[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.atlas[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.atlas[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.atlas[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.explore[0] | string | `"litellm/qwen3.6-35b-local"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.explore[1] | string | `"litellm/claude-haiku-4-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.explore[2] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.explore[3] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.hephaestus[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.hephaestus[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.hephaestus[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.librarian[0] | string | `"litellm/qwen3.6-35b-local"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.librarian[1] | string | `"litellm/claude-haiku-4-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.librarian[2] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.librarian[3] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.metis[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.metis[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.metis[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.momus[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.momus[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.momus[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.multimodal-looker[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.multimodal-looker[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.multimodal-looker[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.oracle[0] | string | `"litellm/claude-fable-5-2"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.oracle[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.oracle[2] | string | `"litellm/claude-opus-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.oracle[3] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.prometheus[0] | string | `"litellm/claude-sonnet-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.prometheus[1] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.prometheus[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus-junior[0] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus-junior[1] | string | `"litellm/claude-haiku-4-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus-junior[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus[0] | string | `"litellm/deepseek-v4-flash-go"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus[1] | string | `"litellm/claude-haiku-4-5"` |  |
| hermes-agent.config.plugins.entries.omo.settings.chains.sisyphus[2] | string | `"litellm/deepseek-v4-flash-direct"` |  |
| hermes-agent.config.plugins.entries.omo.settings.coordinator_agent | string | `"sisyphus"` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_base_url | string | `"https://api.typesafe.ai"` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_model | string | `"jev-latest"` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_routing_enabled | bool | `false` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_routing_threshold | float | `0.6` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_shadow_enabled | bool | `true` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_shadow_packs[0] | string | `"pick_agent"` |  |
| hermes-agent.config.plugins.entries.omo.settings.jev_shadow_path | string | `"/opt/data/.omo/jev-shadow.jsonl"` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.cooldown_seconds | int | `30` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.enabled | bool | `true` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.max_fallback_attempts | int | `6` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.restore_primary_after_cooldown | bool | `true` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[0] | int | `400` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[10] | int | `529` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[1] | int | `401` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[2] | int | `402` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[3] | int | `403` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[4] | int | `404` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[5] | int | `429` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[6] | int | `500` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[7] | int | `502` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[8] | int | `503` |  |
| hermes-agent.config.plugins.entries.omo.settings.runtime_fallback.retry_on_errors[9] | int | `504` |  |
| hermes-agent.config.providers.litellm.base_url | string | `"http://openagent-litellm.openagent.svc.cluster.local:4000/v1"` |  |
| hermes-agent.config.providers.litellm.discover_models | bool | `true` |  |
| hermes-agent.config.providers.litellm.key_env | string | `"LITELLM_MASTER_KEY"` |  |
| hermes-agent.config.providers.litellm.models."qwen3.6-35b-local".context_length | int | `131072` |  |
| hermes-agent.config.providers.litellm.models.claude-haiku-4-5.context_length | int | `200000` |  |
| hermes-agent.config.providers.litellm.models.claude-haiku-5-5.context_length | int | `1000000` |  |
| hermes-agent.config.providers.litellm.models.claude-opus-5.context_length | int | `1000000` |  |
| hermes-agent.config.providers.litellm.models.claude-sonnet-5.context_length | int | `1000000` |  |
| hermes-agent.config.providers.litellm.models.deepseek-v4-flash-direct.context_length | int | `1000000` |  |
| hermes-agent.config.providers.litellm.models.deepseek-v4-flash-go.context_length | int | `1000000` |  |
| hermes-agent.config.sessions.auto_archive | bool | `true` |  |
| hermes-agent.config.sessions.auto_archive_days | int | `7` |  |
| hermes-agent.config.sessions.auto_prune | bool | `true` |  |
| hermes-agent.config.sessions.retention_days | int | `30` |  |
| hermes-agent.config.sessions.vacuum_after_prune | bool | `true` |  |
| hermes-agent.config.skills.disabled[0] | string | `"claude-code"` |  |
| hermes-agent.config.skills.disabled[1] | string | `"codex"` |  |
| hermes-agent.config.tool_output.max_lines | int | `500` |  |
| hermes-agent.config.tools.tool_search.enabled | string | `"on"` |  |
| hermes-agent.config.tools.tool_search.listing_max_tokens | int | `2000` |  |
| hermes-agent.config.tools.tool_search.max_search_limit | int | `20` |  |
| hermes-agent.config.tools.tool_search.search_default_limit | int | `5` |  |
| hermes-agent.config.tools.tool_search.threshold_pct | int | `10` |  |
| hermes-agent.config.webapp.enabled | bool | `true` |  |
| hermes-agent.config.webapp.host | string | `"0.0.0.0"` |  |
| hermes-agent.config.webapp.port | int | `9120` |  |
| hermes-agent.config.webapp.public_url | string | `"https://openagent.maklab.net"` |  |
| hermes-agent.env | object | `{}` |  |
| hermes-agent.extraEnvFrom[0].secretRef.name | string | `"openagent-secrets"` |  |
| hermes-agent.extraEnv[0].name | string | `"DISCORD_BOT_TOKEN"` |  |
| hermes-agent.extraEnv[0].valueFrom.secretKeyRef.key | string | `"DISCORD_BOT_TOKEN"` |  |
| hermes-agent.extraEnv[0].valueFrom.secretKeyRef.name | string | `"openagent-secrets"` |  |
| hermes-agent.extraEnv[10].name | string | `"WEBUI_BASE_URL"` |  |
| hermes-agent.extraEnv[10].value | string | `"https://openagent.maklab.net"` |  |
| hermes-agent.extraEnv[1].name | string | `"DISCORD_BOT_CLIENT_ID"` |  |
| hermes-agent.extraEnv[1].valueFrom.secretKeyRef.key | string | `"DISCORD_BOT_CLIENT_ID"` |  |
| hermes-agent.extraEnv[1].valueFrom.secretKeyRef.name | string | `"openagent-secrets"` |  |
| hermes-agent.extraEnv[2].name | string | `"HERMES_DASHBOARD"` |  |
| hermes-agent.extraEnv[2].value | string | `"0"` |  |
| hermes-agent.extraEnv[3].name | string | `"DISCORD_ALLOW_ALL_USERS"` |  |
| hermes-agent.extraEnv[3].value | string | `"true"` |  |
| hermes-agent.extraEnv[4].name | string | `"API_SERVER_ENABLED"` |  |
| hermes-agent.extraEnv[4].value | string | `"true"` |  |
| hermes-agent.extraEnv[5].name | string | `"API_SERVER_KEY"` |  |
| hermes-agent.extraEnv[5].valueFrom.secretKeyRef.key | string | `"API_SERVER_KEY"` |  |
| hermes-agent.extraEnv[5].valueFrom.secretKeyRef.name | string | `"openagent-secrets"` |  |
| hermes-agent.extraEnv[6].name | string | `"API_SERVER_HOST"` |  |
| hermes-agent.extraEnv[6].value | string | `"0.0.0.0"` |  |
| hermes-agent.extraEnv[7].name | string | `"API_SERVER_PORT"` |  |
| hermes-agent.extraEnv[7].value | string | `"8642"` |  |
| hermes-agent.extraEnv[8].name | string | `"API_SERVER_CORS_ORIGINS"` |  |
| hermes-agent.extraEnv[8].value | string | `"https://openagent.maklab.net"` |  |
| hermes-agent.extraEnv[9].name | string | `"CLAUDE_PROXY_API_KEY"` |  |
| hermes-agent.extraEnv[9].valueFrom.secretKeyRef.key | string | `"CLAUDE_PROXY_API_KEY"` |  |
| hermes-agent.extraEnv[9].valueFrom.secretKeyRef.name | string | `"openagent-secrets"` |  |
| hermes-agent.extraInitContainers[0].args[0] | string | `"install"` |  |
| hermes-agent.extraInitContainers[0].args[1] | string | `"/opt/tools/gitopsctl"` |  |
| hermes-agent.extraInitContainers[0].image | string | `"ghcr.io/jomakori/gitopsctl:cb3b212b08dc6b181179c07ffab70dc88500cdf1"` |  |
| hermes-agent.extraInitContainers[0].imagePullPolicy | string | `"IfNotPresent"` |  |
| hermes-agent.extraInitContainers[0].name | string | `"install-gitopsctl"` |  |
| hermes-agent.extraInitContainers[0].securityContext.runAsGroup | int | `10000` |  |
| hermes-agent.extraInitContainers[0].securityContext.runAsUser | int | `10000` |  |
| hermes-agent.extraInitContainers[0].volumeMounts[0].mountPath | string | `"/opt/tools"` |  |
| hermes-agent.extraInitContainers[0].volumeMounts[0].name | string | `"tools"` |  |
| hermes-agent.extraInitContainers[1].command[0] | string | `"sh"` |  |
| hermes-agent.extraInitContainers[1].command[1] | string | `"-c"` |  |
| hermes-agent.extraInitContainers[1].command[2] | string | `"set -eu\nif [ \"${OMO_PROVISION_ENABLED}\" = \"true\" ]; then\n  mkdir -p /opt/data/plugins\n  rm -rf /opt/data/plugins/omo\n  git clone --depth 1 --branch \"${OMO_PROVISION_REF}\" \"${OMO_PROVISION_REPOSITORY}\" /opt/data/plugins/omo\n  chown -R 10000:10000 /opt/data/plugins/omo\nfi\n"` |  |
| hermes-agent.extraInitContainers[1].env[0].name | string | `"OMO_PROVISION_ENABLED"` |  |
| hermes-agent.extraInitContainers[1].env[0].value | string | `"true"` |  |
| hermes-agent.extraInitContainers[1].env[1].name | string | `"OMO_PROVISION_REPOSITORY"` |  |
| hermes-agent.extraInitContainers[1].env[1].value | string | `"https://github.com/jomakori/hermes-omo-plugin.git"` |  |
| hermes-agent.extraInitContainers[1].env[2].name | string | `"OMO_PROVISION_REF"` |  |
| hermes-agent.extraInitContainers[1].env[2].value | string | `"main"` |  |
| hermes-agent.extraInitContainers[1].image | string | `"alpine/git:v2.56.1"` |  |
| hermes-agent.extraInitContainers[1].imagePullPolicy | string | `"IfNotPresent"` |  |
| hermes-agent.extraInitContainers[1].name | string | `"provision-omo-plugin"` |  |
| hermes-agent.extraInitContainers[1].securityContext.runAsGroup | int | `10000` |  |
| hermes-agent.extraInitContainers[1].securityContext.runAsUser | int | `10000` |  |
| hermes-agent.extraInitContainers[1].volumeMounts[0].mountPath | string | `"/opt/data"` |  |
| hermes-agent.extraInitContainers[1].volumeMounts[0].name | string | `"data"` |  |
| hermes-agent.extraVolumeMounts[0].mountPath | string | `"/opt/data/hooks/discord-session-link"` |  |
| hermes-agent.extraVolumeMounts[0].name | string | `"hermes-hooks"` |  |
| hermes-agent.extraVolumeMounts[0].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[1].mountPath | string | `"/opt/data/hooks/read-guard"` |  |
| hermes-agent.extraVolumeMounts[1].name | string | `"hermes-read-guard"` |  |
| hermes-agent.extraVolumeMounts[1].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[2].mountPath | string | `"/opt/data/hooks/claude-health"` |  |
| hermes-agent.extraVolumeMounts[2].name | string | `"hermes-claude-health"` |  |
| hermes-agent.extraVolumeMounts[2].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[3].mountPath | string | `"/opt/data/memories/k8s-gitops-context.md"` |  |
| hermes-agent.extraVolumeMounts[3].name | string | `"k8s-gitops-context"` |  |
| hermes-agent.extraVolumeMounts[3].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[3].subPath | string | `"k8s-gitops-context.md"` |  |
| hermes-agent.extraVolumeMounts[4].mountPath | string | `"/mise"` |  |
| hermes-agent.extraVolumeMounts[4].name | string | `"hermes-mise-config"` |  |
| hermes-agent.extraVolumeMounts[4].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[5].mountPath | string | `"/opt/tools"` |  |
| hermes-agent.extraVolumeMounts[5].name | string | `"tools"` |  |
| hermes-agent.extraVolumeMounts[5].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[6].mountPath | string | `"/opt/data/mcp-verify"` |  |
| hermes-agent.extraVolumeMounts[6].name | string | `"mcp-verify"` |  |
| hermes-agent.extraVolumeMounts[6].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[7].mountPath | string | `"/opt/data/plugins/session-deeplink"` |  |
| hermes-agent.extraVolumeMounts[7].name | string | `"session-deeplink-plugin"` |  |
| hermes-agent.extraVolumeMounts[7].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[8].mountPath | string | `"/opt/data/plugins/trading-guard"` |  |
| hermes-agent.extraVolumeMounts[8].name | string | `"trading-guard-plugin"` |  |
| hermes-agent.extraVolumeMounts[8].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[9].mountPath | string | `"/opt/data/scripts/storage_gc_cron.sh"` |  |
| hermes-agent.extraVolumeMounts[9].name | string | `"storage-gc-cron"` |  |
| hermes-agent.extraVolumeMounts[9].readOnly | bool | `true` |  |
| hermes-agent.extraVolumeMounts[9].subPath | string | `"storage_gc_cron.sh"` |  |
| hermes-agent.extraVolumes[0].configMap.name | string | `"openagent-hermes-hooks"` |  |
| hermes-agent.extraVolumes[0].name | string | `"hermes-hooks"` |  |
| hermes-agent.extraVolumes[1].configMap.name | string | `"openagent-hermes-read-guard"` |  |
| hermes-agent.extraVolumes[1].name | string | `"hermes-read-guard"` |  |
| hermes-agent.extraVolumes[2].configMap.name | string | `"openagent-hermes-claude-health"` |  |
| hermes-agent.extraVolumes[2].name | string | `"hermes-claude-health"` |  |
| hermes-agent.extraVolumes[3].configMap.name | string | `"openagent-k8s-gitops-context"` |  |
| hermes-agent.extraVolumes[3].name | string | `"k8s-gitops-context"` |  |
| hermes-agent.extraVolumes[4].configMap.name | string | `"openagent-hermes-mise-config"` |  |
| hermes-agent.extraVolumes[4].name | string | `"hermes-mise-config"` |  |
| hermes-agent.extraVolumes[5].emptyDir | object | `{}` |  |
| hermes-agent.extraVolumes[5].name | string | `"tools"` |  |
| hermes-agent.extraVolumes[6].configMap.name | string | `"openagent-mcp-manifest"` |  |
| hermes-agent.extraVolumes[6].name | string | `"mcp-verify"` |  |
| hermes-agent.extraVolumes[7].configMap.defaultMode | int | `365` |  |
| hermes-agent.extraVolumes[7].configMap.name | string | `"openagent-storage-gc-cron"` |  |
| hermes-agent.extraVolumes[7].name | string | `"storage-gc-cron"` |  |
| hermes-agent.extraVolumes[8].configMap.items[0].key | string | `"manifest.json"` |  |
| hermes-agent.extraVolumes[8].configMap.items[0].path | string | `"dashboard/manifest.json"` |  |
| hermes-agent.extraVolumes[8].configMap.items[1].key | string | `"index.js"` |  |
| hermes-agent.extraVolumes[8].configMap.items[1].path | string | `"dashboard/dist/index.js"` |  |
| hermes-agent.extraVolumes[8].configMap.name | string | `"openagent-hermes-session-deeplink"` |  |
| hermes-agent.extraVolumes[8].name | string | `"session-deeplink-plugin"` |  |
| hermes-agent.extraVolumes[9].configMap.name | string | `"openagent-hermes-trading-guard"` |  |
| hermes-agent.extraVolumes[9].name | string | `"trading-guard-plugin"` |  |
| hermes-agent.image.pullPolicy | string | `"IfNotPresent"` |  |
| hermes-agent.image.repository | string | `"nousresearch/hermes-agent"` |  |
| hermes-agent.image.tag | string | `"v0.23.6"` |  |
| hermes-agent.probes.liveness.failureThreshold | int | `6` |  |
| hermes-agent.probes.liveness.httpGet.path | string | `"/health"` |  |
| hermes-agent.probes.liveness.httpGet.port | int | `8642` |  |
| hermes-agent.probes.liveness.periodSeconds | int | `10` |  |
| hermes-agent.probes.liveness.timeoutSeconds | int | `3` |  |
| hermes-agent.probes.readiness.failureThreshold | int | `3` |  |
| hermes-agent.probes.readiness.httpGet.path | string | `"/health"` |  |
| hermes-agent.probes.readiness.httpGet.port | int | `8642` |  |
| hermes-agent.probes.readiness.periodSeconds | int | `10` |  |
| hermes-agent.probes.readiness.timeoutSeconds | int | `3` |  |
| hermes-agent.probes.startup.failureThreshold | int | `120` |  |
| hermes-agent.probes.startup.httpGet.path | string | `"/health"` |  |
| hermes-agent.probes.startup.httpGet.port | int | `8642` |  |
| hermes-agent.probes.startup.periodSeconds | int | `10` |  |
| hermes-agent.probes.startup.timeoutSeconds | int | `3` |  |
| hermes-agent.resources.limits.cpu | string | `"3"` |  |
| hermes-agent.resources.limits.memory | string | `"12Gi"` |  |
| hermes-agent.resources.requests.cpu | string | `"2"` |  |
| hermes-agent.resources.requests.memory | string | `"4Gi"` |  |
| hermes-agent.service.enabled | bool | `true` |  |
| hermes-agent.service.ports[0].name | string | `"webapp"` |  |
| hermes-agent.service.ports[0].port | int | `9120` |  |
| hermes-agent.service.ports[0].targetPort | int | `9120` |  |
| hermes-agent.serviceAccount.automountServiceAccountToken | bool | `true` |  |
| hermes-agent.serviceAccount.create | bool | `true` |  |
| hermes-agent.terminationGracePeriodSeconds | int | `60` |  |
| hermes-agent.tests.resources.limits.cpu | string | `"1"` |  |
| hermes-agent.tests.resources.limits.memory | string | `"2Gi"` |  |
| hermes-agent.tests.resources.requests.cpu | string | `"100m"` |  |
| hermes-agent.tests.resources.requests.memory | string | `"512Mi"` |  |
| hermes-agent.webhook.enabled | bool | `true` |  |
| hermes-agent.webhook.port | int | `8644` |  |
| hermes.enabled | bool | `true` |  |
| litellm.autoscaling.enabled | bool | `true` |  |
| litellm.autoscaling.maxReplicas | int | `4` |  |
| litellm.autoscaling.minReplicas | int | `2` |  |
| litellm.autoscaling.targetCPUUtilizationPercentage | int | `70` |  |
| litellm.db.database | string | `"litellm"` |  |
| litellm.db.deployStandalone | bool | `false` |  |
| litellm.db.endpoint | string | `"pg-main-primary.data.svc.cluster.local"` |  |
| litellm.db.secret.name | string | `"openagent-litellm-secrets"` |  |
| litellm.db.secret.passwordKey | string | `"OPENAGENT_PG_PASSWORD"` |  |
| litellm.db.secret.usernameKey | string | `"OPENAGENT_PG_USER"` |  |
| litellm.db.url | string | `"postgresql://$(DATABASE_USERNAME):$(DATABASE_PASSWORD)@$(DATABASE_HOST)/$(DATABASE_NAME)?pgbouncer=true"` |  |
| litellm.db.useExisting | bool | `true` |  |
| litellm.enabled | bool | `true` |  |
| litellm.envVars.OLLAMA_KEY | string | `"ollama"` |  |
| litellm.envVars.REDIS_HOST | string | `"valkey-cache.valkey.svc.cluster.local"` |  |
| litellm.envVars.REDIS_PORT | string | `"6379"` |  |
| litellm.environmentSecrets[0] | string | `"openagent-secrets"` |  |
| litellm.fullnameOverride | string | `"openagent-litellm"` |  |
| litellm.image.pullPolicy | string | `"IfNotPresent"` |  |
| litellm.image.repository | string | `"ghcr.io/berriai/litellm"` |  |
| litellm.image.tag | string | `"1.113.0@sha256:fa0193a7d76e0c23df25d7dc1012724a18e833267242572001a7b470f4e1c982"` |  |
| litellm.masterkeySecretKey | string | `"masterkey"` |  |
| litellm.masterkeySecretName | string | `"openagent-litellm-masterkey"` |  |
| litellm.migrationJob.enabled | bool | `false` |  |
| litellm.migrationJob.resources.limits.cpu | string | `"500m"` |  |
| litellm.migrationJob.resources.limits.memory | string | `"4Gi"` |  |
| litellm.migrationJob.resources.requests.cpu | string | `"50m"` |  |
| litellm.migrationJob.resources.requests.memory | string | `"64Mi"` |  |
| litellm.pdb.enabled | bool | `true` |  |
| litellm.pdb.maxUnavailable | int | `1` |  |
| litellm.proxy_config.general_settings.master_key | string | `"os.environ/LITELLM_MASTER_KEY"` |  |
| litellm.proxy_config.general_settings.pass_through_endpoints[0].forward_headers | bool | `true` |  |
| litellm.proxy_config.general_settings.pass_through_endpoints[0].include_subpath | bool | `true` |  |
| litellm.proxy_config.general_settings.pass_through_endpoints[0].path | string | `"/claude-pipe"` |  |
| litellm.proxy_config.general_settings.pass_through_endpoints[0].target | string | `"http://claude-proxy.openagent.svc.cluster.local:4523"` |  |
| litellm.proxy_config.general_settings.pass_through_endpoints[0].timeout | int | `300` |  |
| litellm.proxy_config.guardrails | list | `[]` |  |
| litellm.proxy_config.litellm_settings.cache | bool | `true` |  |
| litellm.proxy_config.litellm_settings.cache_params.host | string | `"os.environ/REDIS_HOST"` |  |
| litellm.proxy_config.litellm_settings.cache_params.port | string | `"os.environ/REDIS_PORT"` |  |
| litellm.proxy_config.litellm_settings.cache_params.type | string | `"redis"` |  |
| litellm.proxy_config.litellm_settings.drop_params | bool | `true` |  |
| litellm.proxy_config.model_list[0].litellm_params.api_base | string | `"http://host.docker.internal:11434/v1"` |  |
| litellm.proxy_config.model_list[0].litellm_params.api_key | string | `"os.environ/OLLAMA_KEY"` |  |
| litellm.proxy_config.model_list[0].litellm_params.extra_body.reasoning_effort | string | `"none"` |  |
| litellm.proxy_config.model_list[0].litellm_params.max_parallel_requests | int | `1` |  |
| litellm.proxy_config.model_list[0].litellm_params.model | string | `"openai/qwen3.6:35b-131k"` |  |
| litellm.proxy_config.model_list[0].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[0].litellm_params.timeout | int | `600` |  |
| litellm.proxy_config.model_list[0].model_info.max_input_tokens | int | `131072` |  |
| litellm.proxy_config.model_list[0].model_info.max_output_tokens | int | `32768` |  |
| litellm.proxy_config.model_list[0].model_name | string | `"strands.cheap"` |  |
| litellm.proxy_config.model_list[10].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[10].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[10].litellm_params.model | string | `"openai/claude-fable-5-2"` |  |
| litellm.proxy_config.model_list[10].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[10].litellm_params.rpm | int | `30` |  |
| litellm.proxy_config.model_list[10].model_info.cache_read_input_token_cost | float | `2e-7` |  |
| litellm.proxy_config.model_list[10].model_info.input_cost_per_token | float | `0.000008` |  |
| litellm.proxy_config.model_list[10].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[10].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[10].model_info.output_cost_per_token | float | `0.00004` |  |
| litellm.proxy_config.model_list[10].model_name | string | `"claude-fable-5-2"` |  |
| litellm.proxy_config.model_list[11].litellm_params.api_base | string | `"http://host.docker.internal:11434/v1"` |  |
| litellm.proxy_config.model_list[11].litellm_params.api_key | string | `"os.environ/OLLAMA_KEY"` |  |
| litellm.proxy_config.model_list[11].litellm_params.extra_body.reasoning_effort | string | `"none"` |  |
| litellm.proxy_config.model_list[11].litellm_params.max_parallel_requests | int | `1` |  |
| litellm.proxy_config.model_list[11].litellm_params.model | string | `"openai/qwen3.6:35b-131k"` |  |
| litellm.proxy_config.model_list[11].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[11].litellm_params.timeout | int | `600` |  |
| litellm.proxy_config.model_list[11].model_info.max_input_tokens | int | `131072` |  |
| litellm.proxy_config.model_list[11].model_info.max_output_tokens | int | `32768` |  |
| litellm.proxy_config.model_list[11].model_name | string | `"qwen3.6-35b-local"` |  |
| litellm.proxy_config.model_list[1].litellm_params.api_base | string | `"os.environ/OPENCODE_API_BASE"` |  |
| litellm.proxy_config.model_list[1].litellm_params.api_key | string | `"os.environ/OPENCODE_API_KEY"` |  |
| litellm.proxy_config.model_list[1].litellm_params.extra_headers.User-Agent | string | `"hermes-litellm/1.0"` |  |
| litellm.proxy_config.model_list[1].litellm_params.extra_headers.x-opencode-session | string | `"5f1b1e0a-6e3a-4b1d-9c2f-7a2b6e9d0a16"` |  |
| litellm.proxy_config.model_list[1].litellm_params.model | string | `"openai/glm-5.3-flash"` |  |
| litellm.proxy_config.model_list[1].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[1].model_info.input_cost_per_token | float | `1.5e-7` |  |
| litellm.proxy_config.model_list[1].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[1].model_info.max_output_tokens | int | `131072` |  |
| litellm.proxy_config.model_list[1].model_info.output_cost_per_token | float | `5e-7` |  |
| litellm.proxy_config.model_list[1].model_name | string | `"strands.cheap-backup"` |  |
| litellm.proxy_config.model_list[2].litellm_params.api_base | string | `"os.environ/OPENCODE_API_BASE"` |  |
| litellm.proxy_config.model_list[2].litellm_params.api_key | string | `"os.environ/OPENCODE_API_KEY"` |  |
| litellm.proxy_config.model_list[2].litellm_params.extra_headers.User-Agent | string | `"hermes-litellm/1.0"` |  |
| litellm.proxy_config.model_list[2].litellm_params.extra_headers.x-opencode-session | string | `"5f1b1e0a-6e3a-4b1d-9c2f-7a2b6e9d0a16"` |  |
| litellm.proxy_config.model_list[2].litellm_params.model | string | `"openai/gpt-6-luna"` |  |
| litellm.proxy_config.model_list[2].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[2].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[2].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[2].model_name | string | `"strands.summary"` |  |
| litellm.proxy_config.model_list[3].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[3].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[3].litellm_params.model | string | `"openai/claude-haiku-5-5"` |  |
| litellm.proxy_config.model_list[3].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[3].litellm_params.rpm | int | `60` |  |
| litellm.proxy_config.model_list[3].model_info.input_cost_per_token | float | `1e-7` |  |
| litellm.proxy_config.model_list[3].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[3].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[3].model_info.output_cost_per_token | float | `5e-7` |  |
| litellm.proxy_config.model_list[3].model_name | string | `"strands.summary-backup"` |  |
| litellm.proxy_config.model_list[4].litellm_params.api_key | string | `"os.environ/DEEPSEEK_API_KEY"` |  |
| litellm.proxy_config.model_list[4].litellm_params.model | string | `"deepseek/deepseek-flash"` |  |
| litellm.proxy_config.model_list[4].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[4].litellm_params.use_chat_completions_api | bool | `true` |  |
| litellm.proxy_config.model_list[4].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[4].model_info.max_output_tokens | int | `384000` |  |
| litellm.proxy_config.model_list[4].model_name | string | `"deepseek-v4-flash-direct"` |  |
| litellm.proxy_config.model_list[5].litellm_params.api_base | string | `"os.environ/OPENCODE_API_BASE"` |  |
| litellm.proxy_config.model_list[5].litellm_params.api_key | string | `"os.environ/OPENCODE_API_KEY"` |  |
| litellm.proxy_config.model_list[5].litellm_params.extra_headers.User-Agent | string | `"hermes-litellm/1.0"` |  |
| litellm.proxy_config.model_list[5].litellm_params.extra_headers.x-opencode-session | string | `"5f1b1e0a-6e3a-4b1d-9c2f-7a2b6e9d0a16"` |  |
| litellm.proxy_config.model_list[5].litellm_params.model | string | `"openai/deepseek-v4.1-flash"` |  |
| litellm.proxy_config.model_list[5].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[5].model_info.cache_read_input_token_cost | float | `3e-9` |  |
| litellm.proxy_config.model_list[5].model_info.input_cost_per_token | float | `1.5e-7` |  |
| litellm.proxy_config.model_list[5].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[5].model_info.max_output_tokens | int | `384000` |  |
| litellm.proxy_config.model_list[5].model_info.output_cost_per_token | float | `6e-7` |  |
| litellm.proxy_config.model_list[5].model_name | string | `"deepseek-v4-flash-go"` |  |
| litellm.proxy_config.model_list[6].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[6].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[6].litellm_params.model | string | `"openai/claude-opus-5"` |  |
| litellm.proxy_config.model_list[6].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[6].litellm_params.rpm | int | `30` |  |
| litellm.proxy_config.model_list[6].model_info.cache_read_input_token_cost | float | `5e-7` |  |
| litellm.proxy_config.model_list[6].model_info.input_cost_per_token | float | `0.000005` |  |
| litellm.proxy_config.model_list[6].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[6].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[6].model_info.output_cost_per_token | float | `0.000025` |  |
| litellm.proxy_config.model_list[6].model_name | string | `"claude-opus-5"` |  |
| litellm.proxy_config.model_list[7].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[7].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[7].litellm_params.model | string | `"openai/claude-sonnet-5"` |  |
| litellm.proxy_config.model_list[7].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[7].litellm_params.rpm | int | `120` |  |
| litellm.proxy_config.model_list[7].model_info.cache_read_input_token_cost | float | `3e-7` |  |
| litellm.proxy_config.model_list[7].model_info.input_cost_per_token | float | `0.000003` |  |
| litellm.proxy_config.model_list[7].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[7].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[7].model_info.output_cost_per_token | float | `0.000015` |  |
| litellm.proxy_config.model_list[7].model_name | string | `"claude-sonnet-5"` |  |
| litellm.proxy_config.model_list[8].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[8].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[8].litellm_params.model | string | `"openai/claude-haiku-4-5"` |  |
| litellm.proxy_config.model_list[8].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[8].litellm_params.rpm | int | `60` |  |
| litellm.proxy_config.model_list[8].model_info.cache_read_input_token_cost | float | `1e-7` |  |
| litellm.proxy_config.model_list[8].model_info.input_cost_per_token | float | `0.000001` |  |
| litellm.proxy_config.model_list[8].model_info.max_input_tokens | int | `200000` |  |
| litellm.proxy_config.model_list[8].model_info.max_output_tokens | int | `64000` |  |
| litellm.proxy_config.model_list[8].model_info.output_cost_per_token | float | `0.000005` |  |
| litellm.proxy_config.model_list[8].model_name | string | `"claude-haiku-4-5"` |  |
| litellm.proxy_config.model_list[9].litellm_params.api_base | string | `"http://claude-proxy.openagent.svc.cluster.local:4523/v1"` |  |
| litellm.proxy_config.model_list[9].litellm_params.api_key | string | `"os.environ/CLAUDE_PROXY_API_KEY"` |  |
| litellm.proxy_config.model_list[9].litellm_params.model | string | `"openai/claude-haiku-5-5"` |  |
| litellm.proxy_config.model_list[9].litellm_params.order | int | `1` |  |
| litellm.proxy_config.model_list[9].litellm_params.rpm | int | `60` |  |
| litellm.proxy_config.model_list[9].model_info.cache_read_input_token_cost | float | `1e-8` |  |
| litellm.proxy_config.model_list[9].model_info.input_cost_per_token | float | `1e-7` |  |
| litellm.proxy_config.model_list[9].model_info.max_input_tokens | int | `1000000` |  |
| litellm.proxy_config.model_list[9].model_info.max_output_tokens | int | `128000` |  |
| litellm.proxy_config.model_list[9].model_info.output_cost_per_token | float | `5e-7` |  |
| litellm.proxy_config.model_list[9].model_name | string | `"claude-haiku-5-5"` |  |
| litellm.proxy_config.router_settings.disable_cooldowns | bool | `true` |  |
| litellm.proxy_config.router_settings.fallbacks[0]."strands.summary"[0] | string | `"strands.summary-backup"` |  |
| litellm.proxy_config.router_settings.fallbacks[1]."strands.cheap"[0] | string | `"strands.cheap-backup"` |  |
| litellm.proxy_config.router_settings.num_retries | int | `0` |  |
| litellm.proxy_config.router_settings.redis_host | string | `"os.environ/REDIS_HOST"` |  |
| litellm.proxy_config.router_settings.redis_port | string | `"os.environ/REDIS_PORT"` |  |
| litellm.proxy_config.router_settings.request_timeout | int | `180` |  |
| litellm.proxy_config.router_settings.routing_strategy | string | `"least-busy"` |  |
| litellm.resources.limits.cpu | string | `"2000m"` |  |
| litellm.resources.limits.memory | string | `"2Gi"` |  |
| litellm.resources.requests.cpu | string | `"100m"` |  |
| litellm.resources.requests.memory | string | `"1Gi"` |  |
| litellm.service.port | int | `4000` |  |
| litellmVirtualService.destination.host | string | `"openagent-litellm.openagent.svc.cluster.local"` |  |
| litellmVirtualService.destination.port | int | `4000` |  |
| litellmVirtualService.host | string | `"litellm.maklab.net"` |  |
| mcpVerification.cronjob.activeDeadlineSeconds | int | `900` |  |
| mcpVerification.cronjob.backoffLimit | int | `0` |  |
| mcpVerification.cronjob.enabled | bool | `true` |  |
| mcpVerification.cronjob.failedHistoryLimit | int | `1` |  |
| mcpVerification.cronjob.historyLimit | int | `3` |  |
| mcpVerification.cronjob.resources.limits.cpu | string | `"2"` |  |
| mcpVerification.cronjob.resources.limits.memory | string | `"1280Mi"` |  |
| mcpVerification.cronjob.resources.requests.cpu | string | `"500m"` |  |
| mcpVerification.cronjob.resources.requests.memory | string | `"128Mi"` |  |
| mcpVerification.cronjob.schedule | string | `"*/15 * * * *"` |  |
| mcpVerification.cronjob.ttlSecondsAfterFinished | int | `3600` |  |
| mcpVerification.preflight.activeDeadlineSeconds | int | `900` |  |
| mcpVerification.preflight.backoffLimit | int | `0` |  |
| mcpVerification.preflight.enabled | bool | `true` |  |
| mcpVerification.preflight.toolchainWaitSeconds | int | `300` |  |
| namespace | string | `"openagent"` |  |
| runtimeMode | string | `"cluster"` |  |
| stateMaintenance.indexRebuild.activeDeadlineSeconds | int | `7200` |  |
| stateMaintenance.indexRebuild.claimName | string | `"openagent-hermes-agent"` |  |
| stateMaintenance.indexRebuild.enabled | bool | `false` |  |
| stateMaintenance.indexRebuild.resources.limits.memory | string | `"6Gi"` |  |
| stateMaintenance.indexRebuild.resources.requests.cpu | string | `"250m"` |  |
| stateMaintenance.indexRebuild.resources.requests.memory | string | `"512Mi"` |  |
| stateMaintenance.indexRebuild.schedule | string | `"30 4 * * *"` |  |
| storageClass | string | `"local-path"` |  |
| storageGc.cron.activeDeadlineSeconds | int | `1800` |  |
| storageGc.cron.claimName | string | `"openagent-hermes-agent"` |  |
| storageGc.cron.critPercent | int | `85` |  |
| storageGc.cron.enabled | bool | `true` |  |
| storageGc.cron.resources.limits.memory | string | `"1Gi"` |  |
| storageGc.cron.resources.requests.cpu | string | `"100m"` |  |
| storageGc.cron.resources.requests.memory | string | `"256Mi"` |  |
| storageGc.cron.schedule | string | `"*/15 * * * *"` |  |
| storageGc.cron.warnPercent | int | `72` |  |
| storageGc.usedPercentMark | int | `80` |  |
| tools.image.pullPolicy | string | `"IfNotPresent"` |  |
| tools.image.repository | string | `"ghcr.io/jomakori/gitopsctl"` |  |
| tools.image.tag | string | `"cb3b212b08dc6b181179c07ffab70dc88500cdf1"` |  |
| vpa.enabled | bool | `true` |  |
| vpa.targets[0].containers[0].controlledValues | string | `"RequestsOnly"` |  |
| vpa.targets[0].containers[0].maxCpu | string | `"3"` |  |
| vpa.targets[0].containers[0].maxMemory | string | `"8Gi"` |  |
| vpa.targets[0].containers[0].minCpu | string | `"50m"` |  |
| vpa.targets[0].containers[0].minMemory | string | `"512Mi"` |  |
| vpa.targets[0].containers[0].name | string | `"hermes-agent"` |  |
| vpa.targets[0].name | string | `"openagent-hermes-agent"` |  |
| vpa.updateMode | string | `"Auto"` |  |
