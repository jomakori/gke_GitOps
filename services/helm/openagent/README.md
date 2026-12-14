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

Values are split by context under `values/` and loaded by ArgoCD `valueFiles` in order: `values.yaml` (entry scope, tools/GC/VPA/WebUI), `values/litellm.yaml` (gateway), `values/hermes-config.yaml` (Hermes config minus MCP), `values/hermes-mcp-servers.yaml` (MCP server manifest), `values/hermes-agent.yaml` (Hermes workload). Standalone `helm template`/`helm lint`/`helm unittest` need the overlay `-f` files; the repo scripts do this.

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
├── values.yaml                  ← entry values (scalars, tools, GC, VPA, WebUI)
├── values/
│   ├── litellm.yaml             ← LiteLLM gateway values
│   ├── hermes-config.yaml       ← hermes-agent.config (minus mcp_servers)
│   ├── hermes-mcp-servers.yaml  ← hermes-agent.config.mcp_servers
│   └── hermes-agent.yaml        ← hermes-agent workload values (minus config)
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
| hermes.enabled | bool | `true` |  |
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
| tickerlight.mcp.staging.host | string | `"tickerlight-staging.tickerlight-staging.svc.cluster.local"` |  |
| tickerlight.mcp.staging.port | int | `8090` |  |
| tools.image.pullPolicy | string | `"IfNotPresent"` |  |
| tools.image.repository | string | `"ghcr.io/jomakori/gitopsctl"` |  |
| tools.image.tag | string | `"9506369800ca71f3c24a119460d03985063628f6"` |  |
| vpa.enabled | bool | `true` |  |
| vpa.targets[0].containers[0].controlledValues | string | `"RequestsOnly"` |  |
| vpa.targets[0].containers[0].maxCpu | string | `"3"` |  |
| vpa.targets[0].containers[0].maxMemory | string | `"8Gi"` |  |
| vpa.targets[0].containers[0].minCpu | string | `"50m"` |  |
| vpa.targets[0].containers[0].minMemory | string | `"512Mi"` |  |
| vpa.targets[0].containers[0].name | string | `"hermes-agent"` |  |
| vpa.targets[0].name | string | `"openagent-hermes-agent"` |  |
| vpa.updateMode | string | `"Auto"` |  |
