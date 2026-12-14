## Execution Order (Terraform)

Terraform Cloud workspace: `tf_jmakori/k8s-maklab-cluster`

```
1-k8s.tf              → k3d_cluster (custom image with iscsi pre-installed, see below)
                         CoreDNS ConfigMap (dynamically forwards to k3d host DNS)
2-eso.tf              → Doppler machine token K8s Secret (in default ns, consumed by ClusterSecretStores)
3-managed_services.tf → helm_release.argocd (argo-helm, NodePort, insecure, HPA for server+repoServer)
4-gitops.tf           → kubectl_manifest "services" Application (points ArgoCD at gke_GitOps/services repo)
                         kubectl_manifest "apps" — COMMENTED OUT (scaffolding for future app workloads)
5-cloudflare-tunnel.tf → tunnel, ingress config, doppler_secrets, wildcard CNAME
6-cloudflare-access.tf → Per-service CF Access Applications (for_each over var.private_services), Google OAuth IdP, Doppler AUD sync (CF_ACCESS_AUDS + ACCESS_AUDIENCE_TAG)
```

Dependency chain: `6 ← 5 ← depends_on ← 4 ← depends_on ← 3 ← depends_on ← 2 ← depends_on ← 1`

> `6-cloudflare-access.tf` creates per-service CF Access Applications (not wildcard). Each private service gets its own app at `<name>.${clusterDomain}`. Services NOT in `var.private_services` have NO CF Access App → public passthrough. Two-apply flow: 1st apply creates apps + writes AUDs to Doppler → 2nd apply passes AUDs to ArgoCD → Istio validates JWTs.

## Custom k3s Image (iscsi)

### Problem

The official `rancher/k3s` image is `FROM scratch` with no package manager. The custom image was originally built to pre-install `open-iscsi` for Longhorn. Longhorn was removed (iSCSI failed on OrbStack, Longhorn v2 failed due to hugepage requirements, OpenEBS LVM failed due to k3s CSI registration bug). The iscsi binaries remain in the image as a no-op — no active dependency uses them. Storage is now `local-path` (rancher.io/local-path).

### Solution

**Multi-stage Dockerfile** at `docker/Dockerfile` — copies `open-iscsi` binaries + musl shared libraries from Alpine into the k3s image:

```dockerfile
FROM alpine:3.21 AS builder
RUN apk add --no-cache open-iscsi

FROM rancher/k3s:v1.35.1-k3s1
COPY --from=builder /usr/sbin/iscsiadm /usr/sbin/iscsiadm
COPY --from=builder /usr/sbin/iscsid /usr/sbin/iscsid
COPY --from=builder /lib/ld-musl-aarch64.so.1 /lib/ld-musl-aarch64.so.1
# + 10 shared library deps from ldd
```

**Registry**: `ghcr.io/jomakori/k3s-iscsi:v1.35.1-k3s1` (also tagged `:latest`)

**Terraform integration**: `var.k3s_image` in `variables.tf`, referenced in `k3d_config.image`. The old `null_resource.longhorn_deps` resource was removed.

**Build command**: `make k3s-image` — builds arm64 image and pushes to GHCR. Version auto-extracted from `variables.tf:kubernetes_version`.

**Upgrade flow**: when bumping `kubernetes_version` in `variables.tf`, run `make k3s-image` to rebuild and push for the new version. Then `make apply-cluster` to recreate the cluster.

### CoreDNS — Dynamic Upstream

k3d's default DNS forwarder (`8.8.8.8 8.8.4.4`) causes Go DNS resolver errors (`server misbehaving`) because UDP from the pod network can't reliably reach Google DNS through Docker bridge networking. The fix uses the k3d node's own DNS resolver (Docker bridge gateway, typically `192.168.97.1`):

```hcl
data "external" "k3d_dns" {
  program = ["sh", "-c", "echo \"{\\\"ip\\\":\\\"$(docker exec k3d-${var.cluster_config[\"name\"]}-server-0 cat /etc/resolv.conf | grep nameserver | head -1 | awk '{print $2}')\\\"}\""]
  depends_on = [k3d_cluster.maklab_cluster]
}
```

The CoreDNS forward directive uses `${data.external.k3d_dns.result.ip}` — dynamically resolved at apply time.

### Makefile (Modular Apply Targets)

**Doppler project**: `devops`, config `ci` for Terraform `TF_VAR_` secrets. Used by the Makefile: `doppler run -p devops -c ci -- terraform`.

Six batched targets in dependency order:

| Target | Resources | Files |
|--------|-----------|-------|
| `make apply-cluster` | k3d_cluster, CoreDNS | 1-k8s.tf |
| `make apply-eso` | doppler-machine-token secret | 2-eso.tf |
| `make apply-argocd` | helm_release.argocd | 3-managed_services.tf |
| `make apply-gitops` | services Application | 4-gitops.tf |
| `make apply-tunnel` | CF tunnel + DNS + token secrets | 5-cloudflare-tunnel.tf |
| `make apply-access` | CF Access app + Google OAuth + AUD | 6-cloudflare-access.tf |

`make apply` runs all six in order. Also `make plan` and `make clean`.

> **apps Application**: The `kubectl_manifest "apps"` resource in `4-gitops.tf` is commented out. The GitOps chart at `gke_GitOps/apps/argocd-appset/` and all app entries (`demoApi`, `notesUi`) exist but have `enable: false`. This is intentional — the app layer is ready to activate once workloads are ready. To enable: uncomment `4-gitops.tf:13-19`, set `enable: true` in `apps/argocd-appset/values.yaml`.

## Variables — DRY Pattern

All configs use `map(string)` vars with defaults in `variables.tf`:

| Variable | Purpose |
|----------|---------|
| `var.cluster_config` | cluster_name, cni, driver, k8s version, workers, etc. |
| `var.gitops_config` | repo, clusterDomain, storageClass, targetRevision, argoNamespace, etc. |
| `var.tunnel_config` | tunnel_name, doppler_project, doppler_config |
| `var.CF_TEAM` | Cloudflare Zero Trust team name, default `"jmaklab"` |
| `var.CF_TEAM_ACCESS` | list(string), email allowlist for CF Access policy |
| `var.ACCESS_TEAM_DOMAIN` | CF Access team domain, set via Doppler `TF_VAR_ACCESS_TEAM_DOMAIN` |
| `var.ACCESS_AUDIENCE_TAG` | CF Access Application AUD tag (sensitive), set via Doppler `TF_VAR_ACCESS_AUDIENCE_TAG` |

**Infrastructure secrets** (no defaults — set via `TF_VAR_` env vars from Doppler): `DOPPLER_TOKEN`, `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_ACCOUNT_ID`, `TAILSCALE_HOST`, `ACCESS_TEAM_DOMAIN`, `ACCESS_AUDIENCE_TAG`, `CF_TEAM_ACCESS`.

> **`TAILSCALE_HOST`** is typed `any` in `variables.tf` — no type constraint. Add `type: string` if validation is desired.

### Domain: `clusterDomain` is the Single Source of Truth

**Rule**: The canonical domain is `var.gitops_config["clusterDomain"]` (default: `"maklab.net"`). All ingress routing, TLS certificates, DNS records, and VirtualService hosts derive from this value.

**Flow**:
```
variables.tf (clusterDomain default)
  → 4-gitops.tf (passed as Helm parameter `clusterDomain`)
    → ArgoCD services App values.yaml (clusterDomain: "<filled by Terraform>")
      → Istio Gateway, Certificate, ClusterIssuer, ExternalDNS, VirtualServices
    → ArgoCD apps App values.yaml (clusterDomain: "<filled by Terraform>")
      → App VirtualServices
```

**NEVER hardcode `maklab.net`** in template logic — always reference `.Values.clusterDomain`. The only exceptions are:
- Chart descriptions (cosmetic, no functional impact)
- ExternalDNS `domainFilters` (literal domain filter, must match clusterDomain value)

> **Consistency note**: Some templates historically used `.Values.domain` instead of `.Values.clusterDomain`. Both must resolve to the same value. Prefer `clusterDomain` throughout since that's what Terraform passes. If both exist in a values.yaml, set both to the same value to avoid drift.

## Secrets Chain

```
Doppler
  → Terraform stores DOPPLER_TOKEN as K8s Secret "doppler-machine-token" in external-secrets ns
    → ClusterSecretStore (doppler-{config}, project + config per store) references that token
      → ExternalSecret (sync-wave: "-1", dataFrom.find.regexp: ".*", refreshInterval: 24h)
        → K8s Secret (keys match Doppler exactly)
          → Pod secretKeyRef
```

**Force refresh before the 24h interval** (e.g. rotated a token in Doppler): annotate the ExternalSecret
`kubectl annotate externalsecret openagent-secrets -n openagent reconcile.external-secrets.io/force-sync=true --overwrite`
→ ESO re-syncs within ~30s (data-hash annotation changes). Pods pick up new env only on restart —
env is snapshotted at container start.

**ClusterSecretStores** defined in `gke_GitOps/services/helm/external-secrets/values.yaml`:

| Store Name | Project | Config | Used By |
|-----------|---------|--------|---------|
| `doppler-svc-grafana` | devops | svc_grafana | kube-prometheus-stack |
| `doppler-svc-cloudflare` | devops | svc_cloudflare | istio (umbrella), external-dns, cloudflare-tunnel |
| `doppler-svc-postgres-operator` | devops | svc_postgres_operator | postgres-operator |

| `doppler-zurabase-dev` | zurabase | dev | future zurabase service |
| `doppler-zurabase-stg` | zurabase | stg | future zurabase service |
| `doppler-zurabase-prd` | zurabase | prd | future zurabase service |

Store names follow `doppler-{config}` where underscores become dashes (template: `doppler-@@HELM_TEMPLATE_EXAMPLE@@`).

**Adding a new Doppler config**: add entry in `external-secrets/values.yaml` → Terraform is no-op. The ClusterSecretStore template auto-generates from the values.

### Doppler Secrets Policy

**Doppler is the source of truth, shaped to match what the consuming app/service expects.**

- Set Doppler keys/values so the app/service can consume them directly without chart-level workarounds.
- Do **not** add custom template logic, hooks, or patches inside a Helm chart just to adapt an app/service to a Doppler value.
- For apps/services that generate their own credentials (e.g., StackGres superuser password), read the generated K8s Secret and store the value in Doppler so the consuming app (e.g., OneDev) gets the same credential via its ExternalSecret.
- **ExternalSecrets MUST use only `dataFrom.find.regexp: ".*"`** — no explicit `data` mappings. Doppler keys are named to match exactly what the consuming deployment expects (env var names, config keys). This keeps the ExternalSecret template zero-maintenance: adding a key in Doppler automatically flows to the deployment without chart changes.
- **If a Doppler key's purpose is ambiguous**, document it via a note in the Doppler dashboard (web UI → secret → note field). Note which deployment/container consumes it and what env var or config key it maps to. Example: `OPENAI_TARGET_API_URL` → "openagent-headroom: sets --openai-api-url. Routes LLM requests through LiteLLM proxy."
- **Exception**: StackGres-generated credentials (superuser passwords) must be copied from the generated K8s Secret into Doppler manually.
- **Legacy exception**: postgres-operator ExternalSecret uses explicit `data` mappings (`ADMIN_USER`→`k8sUsername`). Do not replicate in new charts.
- Set `creationPolicy: Owner` on all ExternalSecrets so ESO manages the secret lifecycle.


### Using the Doppler CLI

**ALL secrets and global vars must be stored in Doppler.** Never hardcode API keys, tokens, or credentials anywhere in the codebase — no Helm `--set` valuesvalues, no inline values in `values.yaml`, no env vars hardcoded in deployment templates. Every secret flows through: Doppler → ClusterSecretStore → ExternalSecret → K8s Secret → pod `envFrom` or `secretKeyRef`.

#### Project and Config Selection

| Context | Project | Config | Example |
|---------|---------|--------|---------|
| Infrastructure (Terraform) | `devops` | `ci` | `TF_VAR_DOPPLER_TOKEN`, `TF_VAR_CLOUDFLARE_API_TOKEN` |
| Grafana | `devops` | `svc_grafana` | `GRAFANA_ADMIN`, `GRAFANA_PW` |
| Cloudflare services | `devops` | `svc_cloudflare` | `CF_API_TOKEN`, `TUNNEL_TOKEN` |
| Postgres operator | `devops` | `svc_postgres_operator` | `ADMIN_USER`, `ADMIN_PASSWORD` |
| OpenAgent stack | `devops` | `svc_openagent` | Provider API keys, `DISCORD_BOT_TOKEN`, `AGENT_API_URL`, `AGENT_API_KEY`, `GITHUB_TOKEN` |
| Zurabase (future) | `zurabase` | `dev`, `stg`, `prd` | Future zurabase service |

**Rule**: Infrastructure/terraform vars → project `devops`, config `ci`. Per-service secrets → project `devops`, config `svc_<name>` (e.g., `svc_openagent`). The `svc_` prefix maps to a `doppler-svc-<name>` ClusterSecretStore.

#### Global Auth Token

The `doppler ci` config (`devops` / `ci`) hosts the **global Doppler service token** — this is the token that Terraform stores as the `doppler-machine-token` K8s Secret in the `external-secrets` namespace. All ClusterSecretStores reference this single token. To set it:

```bash
doppler configs tokens create --project devops --config ci --plain service
```

This token is stored as a `DOPPLER_TOKEN` TF_VAR via Doppler. Never commit it.

#### Setting a Secret

```bash
# Add a new secret to the openagent config
doppler secrets set AGENT_API_KEY="sk-xxx" --project devops --config svc_openagent

# Change an existing value
doppler secrets set DISCORD_BOT_TOKEN="new-token" --project devops --config svc_openagent

# Set from a file (for multiline secrets, certs, etc.)
doppler secrets set PRIVATE_KEY="$(cat key.pem)" --project devops --config svc_openagent

# Verify what's set
doppler secrets get AGENT_API_KEY --project devops --config svc_openagent --plain

# List all secrets in a config
doppler secrets list --project devops --config svc_openagent
```

**Naming convention**: Doppler key names must match the env var or config key the consuming deployment expects. For example, the Discord bot reads `AGENT_API_URL` from its environment — so the Doppler key must be `AGENT_API_URL`. No rewriting, no mapping, no translation in ExternalSecrets.

**Secrets propagate automatically**: ExternalSecrets use `dataFrom.find.regexp: ".*"` with `refreshInterval: 24h`. Adding a new key in Doppler flows to the deployment within 24 hours with zero chart changes. For immediate propagation, either trigger an ExternalSecret reconciliation or wait for the next refresh cycle.

#### Using the Doppler API

When CLI is not available (e.g., CI pipelines), use the Doppler API directly:

```bash
# Set a secret via API
curl -X POST "https://api.doppler.com/v3/configs/config/secrets" \
  -H "Authorization: Bearer ${DOPPLER_SERVICE_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"project":"devops","config":"svc_openagent","secrets":{"AGENT_API_KEY":"sk-xxx"}}'

# Read a secret via API
curl "https://api.doppler.com/v3/configs/config/secrets/download?project=devops&config=svc_openagent&format=json" \
  -H "Authorization: Bearer ${DOPPLER_SERVICE_TOKEN}"
```

The `DOPPLER_SERVICE_TOKEN` is the same token stored in the `doppler-machine-token` K8s Secret (generated via `doppler configs tokens create` above).

#### Adding a New Doppler Config

1. Add a `ClusterSecretStore` entry in `services/helm/external-secrets/values.yaml`:
   ```yaml
   clusterSecretStores:
     svc_my_service:          # key matches dopplerConfig in argocd-appset
       project: devops         # Doppler project
       config: svc_my_service  # Doppler config (with svc_ prefix)
   ```
   The template auto-generates a `ClusterSecretStore` named `doppler-svc-my-service`.
2. Create the config in Doppler: `doppler configs create svc_my_service --project devops`
3. Add secrets: `doppler secrets set KEY=VALUE --project devops --config svc_my_service`
4. Reference `dopplerConfig: "svc_my_service"` in the service's `argocd-appset/values.yaml` entry.
5. No Terraform changes needed — the ClusterSecretStore template auto-generates from the values.

### Data Persistence Policy

**Application data must survive chart deletion and be resilient/prod-ready.**

- Stateful app data (repositories, artifacts, uploads, config) must live on a PVC, not inside the container filesystem.
- Database data must run on the cluster's DB operator (StackGres) with its own PVC(s).
- Do **not** rely on `emptyDir`, container-local storage, or embedded databases for anything that must persist.
- PVCs created by StatefulSet `volumeClaimTemplates` persist by default when the StatefulSet is deleted.
- For operator-managed databases, rely on the operator's retention behavior; document any manual cleanup steps.
- Storage class and size are parameterized via `.Values.storageClass` and per-service values; never hardcode storage class.

Example: For stateful services, use a 50Gi PVC for server data (`persistence.size`) and a StackGres SGCluster with a 5Gi PVC for Postgres. Both PVCs remain after the service Application is deleted.

## Sync Wave Order (ArgoCD)

Source: `gke_GitOps/services/argocd-appset/values.yaml`

### Wave Philosophy

| Wave | Purpose | Examples |
|------|---------|----------|
| 0 | **Init services** | cert-manager, VPA, metrics-server |
| 1 | **Secret services** | external-secrets (ClusterSecretStores) |
| 2 | **Core networking services** | istio umbrella (CRDs + control plane + gateway) |
| 3 | **Edge networking services** | cloudflare-tunnel (needs istio for backend routing) |
| 4 | **Operator services** | external-dns, postgres-operator |
 | 5 | **General services** | kube-prometheus-stack |
| 6+ | **Apps** | demoApi, notesUi |

**Rules**:
- Services that are dependencies for others → earlier waves
- Edge networking services (cloudflare-tunnel) → wave 3 (needs istio ready for backend routing)
- Operator services → wave 4 (no endpoint deps, just secrets/istio)
- General services → wave 5
- Apps always at wave 6+ (depend on all services being ready)

### Current Services

| Wave | Services | Notable sync options |
|------|----------|---------------------|
| 0 | metrics-server, cert-manager, vpa | |
| 1 | external-secrets (ClusterSecretStores) | retryLimit:5, Replace=true |
| 2 | istio umbrella (CRDs + control plane + ingress gateway + config) | ServerSideApply |
| 3 | cloudflare-tunnel | Ingress via Cloudflare edge |
| 4 | external-dns, postgres-operator | skipCrds (postgres-operator) |
 | 5 | kube-prometheus-stack | ServerSideApply |

### Current Apps

| Wave | Apps | Notes |
|------|------|-------|
| 6+ | demoApi, notesUi | Depend on all services being ready |

**Special handler — `istio`**: The `applications.yaml` template auto-discovers services with `gateways.enable_public` or `gateways.enable_private` and injects VirtualService + auth parameters as Helm `--set` into the istio umbrella chart. The two flags are **mutually exclusive** — the template `fail`s if both are set on the same service. Derives everything from minimal keys:

```yaml
gateways:
  enable_public: true        # public access via Istio VS, no edge auth
  enable_private: true       # CF Access Zero Trust — JWT required at edge + Istio validates
  subdomain: my-app          # optional — defaults to chart name
  destination:
    serviceName: my-svc      # optional — defaults to chart name
    servicePort: 8080        # optional — defaults to 80
```

Auto-derivation (all use centralized `clusterDomain`):
- **host**: `{subdomain}.{clusterDomain}` → e.g. `grafana.maklab.net`
- **dest host**: `{serviceName}.{destNamespace}.svc.cluster.local` → e.g. `kube-prometheus-stack-grafana.kube-prometheus-stack.svc.cluster.local`
- **VS key**: `{subdomain}` → e.g. `grafana`
- **Private extension**: when `enable_private: true`, additionally injects `virtualServices.<name>.enablePrivate: true` → istio chart generates an `AuthorizationPolicy` DENY rule requiring valid CF Access JWT for that host

**`enable_private` full pipeline**:
```
Service opts in via values.yaml:
  gateways.enable_private: true

→ applications.yaml detects flag, injects VS params + enablePrivate flag
→ istio chart receives params:
    - cloudflare.access.teamDomain (from Terraform gitops_config via Doppler TF_VAR)
    - cloudflare.access.audienceTag (CF Access Application AUD, also via TF_VAR)
    - virtualServices.<name>.enablePrivate: true
→ request-authentication.yaml renders at gateway: validates JWT via CF JWKS
→ authorization-policy-private.yaml renders per-private-VS: DENY requests without valid JWT
```

**Terraform flow** for CF Access configuration:
```
Doppler TF_VAR_ACCESS_TEAM_DOMAIN + TF_VAR_ACCESS_AUDIENCE_TAG
  → variables.tf: var.ACCESS_TEAM_DOMAIN + var.ACCESS_AUDIENCE_TAG
    → 4-gitops.tf locals: accessTeamDomain + accessAudienceTag
      → services.yml template → ArgoCD --set accessTeamDomain / accessAudienceTag
        → argocd-appset values.yaml: $.Values.accessTeamDomain / $.Values.accessAudienceTag
          → applications.yaml injects cloudflare.access.* into istio Helm params
            → istio chart renders RequestAuthentication with real AUD
```

Most services need only `enable_public: true` — the subdomain and service name match the chart name. Add `enable_private: true` for Zero Trust gating.

**Per-service tuning** — each service can set:
- `finalizers` (most use `resources-finalizer.argocd.argoproj.io`)
- `retryLimit` + `retryMaxDuration` (e.g., external-secrets: 5/3m, postgres-operator: 2/3m)
- `ignoreDifferences` (kube-prometheus-stack: node-exporter resources)
- `parameters` for Helm overrides (storageClass, clusterName)
- `enabled` (false to disable)

## Helm Chart Patterns (gke_GitOps)

Charts in `services/helm/`, categorized by how they're structured:

### Thin Wrapper — Chart.yaml with upstream `dependencies` only, no local templates

`cert-manager`, `metrics-server`, `vpa`

### Custom — Full local templates, no upstream dep

`cloudflare-tunnel` (3 templates)

### Hybrid — Upstream dep + local templates

| Chart | Upstream | Local templates | Purpose |
|-------|----------|-----------------|---------|
| `external-dns` | external-dns | `cloudflare-external-secret.yaml` | ExternalSecret for CF_API_TOKEN |
| `external-secrets` | external-secrets | `cluster-secret-store.yaml` | ClusterSecretStore generation |
| `istio` | base + istiod + ingress-gateway | 7 local templates (Gateway, ClusterIssuer, Certificate, VirtualServices) | Umbrella — ingress gateway merged as dep |
| `kube-prometheus-stack` | kube-prometheus-stack | `grafana-external-secret.yaml` | ExternalSecret for Grafana admin creds |
| `postgres-operator` | stackgres-operator | `postgres-external-secret.yaml` | ExternalSecret for StackGres admin creds |

### Umbrella — NEW DEFAULT PATTERN (prefer for multi-component services)

**This is now the preferred pattern for any service with 2+ logical components.** The openagent rebuild established this convention. Replace monolithic inlined charts with umbrella structure.

**Structure**:
```
chart-name/
├── Chart.yaml              ← remote OCI deps + local file:// subcharts
├── values.yaml             ← all config under dep name keys
├── charts/
│   ├── subchart-1/          ← local custom subchart (tracked in git)
│   └── subchart-2/          ← local custom subchart (tracked in git)
├── templates/              ← CRDs + shared resources ONLY (no workload templates)
│   ├── omo/                ← OMO agent fleet (agents, categories, fallbacks)
│   ├── db/                 ← operator CRDs
│   ├── hooks/              ← hermes hook scripts
│   ├── skills/             ← skill ConfigMaps
│   ├── shared/             ← ExternalSecrets, GHCR, VPA
│   └── gateway/            ← Istio VirtualService + AuthPolicy
└── src/                    ← application source code (if any)
```

**Key rules**:
- **Remote OCI for upstream charts** — pull from `oci://` registries, not vendored local copies
- **Local file:// subcharts for own components** — one subchart per logical component
- **CRDs + shared resources only at umbrella level** — no Deployment/Service/PVC templates in umbrella `templates/`
- **Values under dependency name key**: subchart values passed via `headroom.*`, `claude-proxy.*`, etc. (Helm auto-nesting)
- **Conditions in Chart.yaml**: `condition: headroom.enabled` for enable/disable deps
- **No vendored charts** — remote charts pulled via `helm dependency update`, `.tgz` build artifacts are gitignored
- **.gitignore exception required**: The root `.gitignore` has `**charts/**` which blocks ALL charts directories. Custom subcharts MUST have an exception: `!path/to/charts/subchart-name/**`

**Example** (openagent umbrella, post-migration):
```yaml
# Chart.yaml — remote OCI + local subcharts
dependencies:
  - name: litellm-helm
    version: 1.92.0
    repository: oci://ghcr.io/berriai           # remote OCI
    condition: litellm.enabled
  - name: hermes-agent
    version: 0.9.1
    repository: oci://ghcr.io/jyje/hermes-agent-helm  # remote OCI
    condition: hermes.enabled
  - name: headroom
    version: 0.1.0
    repository: file://charts/headroom          # local subchart
    condition: headroom.enabled
  - name: claude-proxy
    version: 0.1.0
    repository: file://charts/claude-proxy      # local subchart
    condition: claude-proxy.enabled
```

```yaml
# values.yaml — subchart values under dependency name key
headroom:
  enabled: true
  litellmUrl: "http://openagent-litellm.openagent.svc.cluster.local:4000/v1"
claude-proxy:
  enabled: true
```

```gitignore
# Root .gitignore — exceptions for local subcharts
**charts/
!services/helm/openagent/charts/headroom/**
!services/helm/openagent/charts/claude-proxy/**
**Chart.lock
```

**Gotcha — `**charts/**` blocks custom subcharts**: The root `.gitignore` pattern `**charts/**` ignores ALL directories named `charts`. When your umbrella chart has a custom subchart (your own code, not an upstream dep) at `charts/my-subchart/`, git will not track it. You MUST add an exception: `!path/to/charts/my-subchart/**`. Without this, `git status` silently ignores your subchart templates — they will not be committed and will not exist on other machines.

**Gotcha — `.tgz` files are redundant**: Helm `file://` dependencies read the chart directory directly. The `.tgz` archives (`chart-name-X.Y.Z.tgz`) are generated by `helm dependency update` and `helm package` — they are build artifacts, not source. The `**charts/**` gitignore already excludes them. Do not commit them. Delete them after local testing.

### Apps Chart (1) — `apps/helm/`

A single parameterized chart with a 373-line `_helpers.tpl` (`app.manifests` define, lines 14-373) that generates ALL manifests for any app:
- ServiceAccount
- ExternalSecret (Doppler via ClusterSecretStore)
- **Database resources** (`enable_db` — generates SGCluster)
- Deployment (`nodeSelector: intent: apps`)
- Service (ClusterIP for Istio, NodePort otherwise)
- VirtualService (conditional on `enable_domain` + `enable_istio`)
- HPA (conditional on `enable_scaling`)
- PVC (conditional on `storage.size`)

Invoked via `--set appName=<key>` from the appset. Supports multi-environment (staging + production) per app.

### Service Registration

Add a new service in `gke_GitOps/services/argocd-appset/values.yaml` — mandatory fields:
```yaml
serviceName:
  enable: true
  name: my-service
  syncWave: "5"
  helmPath: services/helm/my-service
  destNamespace: my-namespace
  # Optional:
  dopplerConfig: "svc_my_service"   # if it needs secrets
  gateways:
    enable_public: true              # auto-generates VirtualService via istio umbrella
    # subdomain: my-svc              # only if different from chart name
    # destination:
    #   serviceName: my-svc          # only if different from chart name
    #   servicePort: 8080            # default: 80
  finalizers:
    - resources-finalizer.argocd.argoproj.io
  selfHeal: true
  syncOptions:
    - CreateNamespace=true
```

## Database Provisioning (`enable_db`)

**Source**: `apps/helm/templates/_helpers.tpl` (lines 110-207)

DB resources are generated **per-app per-environment** via the `enable_db` config block in each app's `values.yaml` entry. No hardcoded clusters or external templates — the operator CRs are embedded in the `_helpers.tpl` define alongside the other app manifests.

### `enable_db` config block

```yaml
enable_db:
  type: postgres                    # not enabled
  deployment: cluster               # or "db" (single instance)
  version: "17"
  storage: 10Gi
  storageClass: ""
```

### Postgres (StackGres SGCluster)

- `deployment: db` → fixed 1 instance, no autoscaling
- `deployment: cluster` → uses `enable_scaling.db` for min/max instances with StackGres horizontal autoscaling (connection-pool-based)

```yaml
enable_scaling:
  db:
    minInstances: 2
    maxInstances: 5
```

StackGres supports **built-in connection-based horizontal autoscaling** via `replicasConnectionsUsageTarget: "0.5"` (scale up when pool >50% utilized).

### Operator Charts

| Chart | Location | Upstream | Pattern | Wave | Namespace |
|-------|----------|---------|---------|------|-----------|
| `postgres-operator` | `services/helm/postgres-operator/` | `stackgres-operator` (StackGres) | hybrid (+ ExternalSecret) | 3 | `postgres-operator` |

## Istio + Networking

- **Single umbrella chart**: `services/helm/istio/` bundles 3 upstream deps — `base` (CRDs), `istiod` (control plane), `ingress-gateway` — plus 7 local templates (Gateway, ClusterIssuer, Certificate, VirtualServices). No separate `istio-ingressgateway` chart.
- **Ambient mode**: no sidecars. Label namespaces with `istio.io/dataplane-mode: ambient`
- **Gateway**: `maklab-gateway` in `istio-system`, wildcard `*.${clusterDomain}`, TLS via cert-manager `wildcard-maklab-net-tls`
- **CF Access Zero Trust**: Services opt in via `gateways.enable_private: true` in ArgoCD values. Terraform `var.private_services` (default: `["grafana", "argocd"]`) controls which hostnames get CF Access OAuth at the edge. Per-service `cloudflare_zero_trust_access_application` resources created via `for_each`. Each app auto-generates a unique AUD; all AUDs are stored as comma-separated string in Doppler (`CF_ACCESS_AUDS` → `ACCESS_AUDIENCE_TAG`). Istio's `request-authentication.yaml` validates against ALL AUDs using `splitList ","` range. Three istio templates enforce it:
  - `request-authentication.yaml` — validates CF Access JWT at ingress gateway via JWKS, supports multiple AUDs (comma-separated). **CRITICAL**: must use `fromHeaders` to extract JWT from `Cf-Access-Jwt-Assertion` header (CF Access does NOT use `Authorization: Bearer`).
  - `authorization-policy-private.yaml` — DENY requests without valid JWT per private host

**Public vs Private control**: Services NOT in `var.private_services` have NO CF Access Application → public passthrough at CF edge. Services with `gateways.enable_public: true` in ArgoCD get Istio VirtualService only (no CF Access, no Istio JWT validation). Services with `gateways.enable_private: true` get BOTH CF Access OAuth at edge AND Istio JWT validation.

**Two-apply flow**: First `terraform apply` creates CF Access apps and writes AUDs (`CF_ACCESS_AUDS`, `ACCESS_AUDIENCE_TAG`) to Doppler. Second `terraform apply` reads updated `ACCESS_AUDIENCE_TAG` and passes multi-AUD string to ArgoCD → Istio. Adding/removing services from `var.private_services` follows the same flow.
- **Ambient mode note**: The AuthorizationPolicy uses HTTP attributes (`hosts`, `notRequestPrincipals`). These are enforced by Envoy on the ingress gateway. `ZtunnelAccepted` warning is informational — ztunnel ignores HTTP attributes, but the gateway's Envoy handles them correctly.
- **VirtualServices**: two layers:
  - **istio umbrella** (spec-driven): auto-generated per-service from `gateways.enable_public` in the appset values. Host and destination derived from `subdomain`/`serviceName` keys + centralized `clusterDomain` + `destNamespace`.
  - **App chart** (conditional): per-app per-environment VS when `enable_domain` + `enable_istio` are true
- **PeerAuthentication**: STRICT mTLS mesh-wide
- **ClusterIssuer**: Let's Encrypt via Cloudflare DNS-01 challenge
- **NodePorts**: 80→30670, 443→30160 (for direct tests, NOT for production routing)
- **ExternalDNS**: `upsert-only` policy, watches `istio-gateway` + `istio-virtualservice` + `service` sources, Cloudflare provider, filters on `clusterDomain`

## Cloudflare Tunnel

### Provider v5 (current — migration from v4 already complete)

Resource syntax is v5-native:
```hcl
resource "cloudflare_zero_trust_tunnel_cloudflared" "maklab" { ... }  # v4: cloudflare_argo_tunnel
resource "cloudflare_zero_trust_tunnel_cloudflared_config" "maklab" {
  config = { ingress = [{ ... }] }  # v4: ingress_rule blocks
}
resource "cloudflare_dns_record" "wildcard_maklab" {
  content = "..."  # v4: value
  ttl     = 1      # required in v5
}
```

### SNI (MOST COMMON ISSUE)

When cloudflared connects to istio-ingressgateway via HTTPS, it MUST send the incoming Host as SNI:

```hcl
origin_request = {
  no_tls_verify     = true
  match_sni_to_host = true   # NOT match_sn_ito_host (missing 'i' = silent failure)
}

### Config Flow

Terraform → Cloudflare API → cloudflared pod auto-picks up config changes (polling). Config resource CANNOT be destroyed from Terraform — manual cleanup only.

### Tunnel Token Storage

Terraform creates the tunnel, generates the token via `data.cloudflare_zero_trust_tunnel_cloudflared_token`, and stores it back to Doppler:
```
cloudflare tunnel created → token generated
  → doppler_secret "TUNNEL_TOKEN" stored in Doppler (project: devops, config: svc_cloudflare)
    → cloudflare-tunnel Helm chart reads via ExternalSecret (doppler-svc-cloudflare)
```

## Doppler Configs

| Config | Used By |
|--------|---------|
| `svc_grafana` | kube-prometheus-stack |
| `svc_cloudflare` | istio (umbrella), external-dns, cloudflare-tunnel |
| `svc_postgres_operator` | postgres-operator (StackGres) — `ADMIN_USER`, `ADMIN_PASSWORD` |


Additional zurabase stores exist at the ClusterSecretStore level (dev, stg, prd) for future use.

## VPA (Vertical Pod Autoscaler)

Installed at wave 0 via `services/helm/vpa/` (thin wrapper using Fairwinds chart).

**Purpose**: Automatically adjusts CPU and memory requests for pods based on actual usage. Ideal for single-pod deployments where HPA (horizontal scaling) doesn't apply.

**Usage**: Charts can create VPA resources after VPA CRDs are installed. Example:
```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: my-service
spec:
  targetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: my-service
  updatePolicy:
    updateMode: Auto
  resourcePolicy:
    containerPolicies:
      - containerName: my-service
        minAllowed:
          cpu: 100m
          memory: 256Mi
        maxAllowed:
          cpu: 4000m
          memory: 4Gi
```

**Dependency**: Services using VPA must be in wave > 0 (after VPA CRDs are installed).

## OpenAgent Loop Engineering System

The **openagent** services implement a *loop-engineered* AI execution model: tasks are decomposed, delegated, reviewed, and iterated — not answered in a single pass. Built on the **Hermes Agent** framework. **Consolidated into a single umbrella chart at `services/helm/openagent/`** (see Umbrella pattern above).

### What Loop Engineering Means

**Single-pass AI**: User asks → model answers → done. No verification, no iteration, no delegation.

**Loop-engineered AI**: User asks → **orchestrator** parses intent → **planner** breaks into steps → **reviewer** catches gaps → **worker** executes → **verifier** checks output → loop repeats until quality gate passes. Each role is a native Hermes subagent with a specialized model and prompt, dispatched via the `hermes-omo-plugin`. Managed by the hermes-agent pod (single agent).

### System Architecture (1 umbrella chart, 1 namespace)

All components deployed from a single umbrella chart at `services/helm/openagent/` (v2.0.0):

| Component | Deployed Via | Purpose |
|-----------|-------------|---------|
| `openagent-litellm` | remote OCI dep (`oci://ghcr.io/berriai/litellm-helm`, v1.92.0) | Multi-provider LLM gateway — 12 models, model access only (no fallbacks) |
| `openagent-hermes` | remote OCI dep (`oci://ghcr.io/jyje/hermes-agent-helm`, v0.9.1) | Hermes Agent — single agent, Discord bot, MCP servers (stdio) |
| `claude-proxy` | local subchart (`charts/claude-proxy`) | Claude Pro subscription proxy — OAuth-based, ClusterIP :4523 |
| `valkey` (its own Application) | `services/helm/valkey` (official Valkey chart) | Shared standalone Valkey cache — the gateway's `REDIS_HOST` is `valkey-cache.valkey.svc.cluster.local:6379` (response cache + cross-replica rate-limit/budget state) |
| Skills + hooks | umbrella locals (`templates/`) | Hermes config, skill ConfigMaps, hooks |
| StackGres + istio + secrets | umbrella locals (`templates/`) | SGCluster, VirtualService, AuthorizationPolicy, ExternalSecret, VPA |

**Chart structure** (`services/helm/openagent/`):
```
openagent/                       ← umbrella (380-line values.yaml)
├── Chart.yaml                   ← 2 remote OCI + 2 local subchart deps
├── charts/
│   ├── headroom/                ← local subchart (LLM proxy)
│   └── claude-proxy/            ← local subchart (Claude Pro proxy)
├── templates/                   ← CRDs + shared resources only
│   ├── omo/                      ← OMO agent fleet ConfigMap
│   ├── db/                      ← StackGres CRDs (SGCluster, config, pooling)
│   ├── hooks/                   ← hermes hook scripts (discord-session-link)
│   ├── skills/                  ← skill ConfigMaps (k8s-gitops-context)
│   ├── shared/                  ← ExternalSecrets, GHCR pull secret, VPA
│   └── gateway/                 ← Istio VirtualService + AuthPolicy
└── src/                         ← Bot Go source code (deprecated, bot removed)
```

**Namespaces**: All application resources deploy to `openagent` namespace. The hermes-agent pod is the single agent and runs the MCP servers as stdio processes within the container.

**Secrets**: `svc_openagent` Doppler config. Must include all provider API keys (DeepSeek direct + Anthropic — see LiteLLM model table below), `DISCORD_BOT_TOKEN`, `DISCORD_BOT_CLIENT_ID`, and `GITHUB_TOKEN` (for GHCR image pulls).

### Native OMO Agent Orchestration

> **Source of truth**: `hermes-agent.config.plugins.entries.omo.settings`
> in `values.yaml`. Agent fleet is implemented as the
> `hermes-omo-plugin` which launches named subagents natively through
> Hermes' first-class `ctx.subagent_lifecycle` rail.
>
> **No OpenCode server, no `opencode` tool, no `omo.jsonc`** — the entire
> delegation layer runs inside the Hermes plugin. Plugin provisioning
> moves to the chart initContainer; the boot binary no longer knows
> about plugins.
>
> **FALLBACK = 2 layers, both OMO-managed**: per-agent chains (spawn-time)
> + the `runtime_fallback` state machine (auto-switch on the
> `retry_on_errors` set — 401 while a Copilot OAuth token is unseeded,
> 429/5xx under throttling — 3 attempts, 30s cooldown, restore primary).
> LiteLLM router_settings is PLAIN ACCESS (`disable_cooldowns: true`,
> `num_retries: 0`): cooldowns there would fight OMO's own fallback. Hermes
> rides the top-level `fallback_providers`; delegated children carry three
> hops (`delegation.fallback_providers: [claude-haiku-4-5,
> deepseek-v4-flash-go, deepseek-v4-flash-direct]`). The Go lane sits before
> the direct key: every worker chain terminates at direct, so a drained
> direct balance would otherwise dead-end the whole walk. Model ids are
> LiteLLM aliases.
>
> **ORDERING**: cheapest live headroom first — local Qwen3.6 leads the read-only volume lanes (explore/librarian/quick), Claude leads reasoning and vision, DeepSeek-direct carries the rest and all delegation fan-out.
>
> **COPILOT LANE REMOVED (2026-10-10, Plane OMR-13)**: every `copilot-*` alias returned **HTTP 402 `quota_exceeded`**, so the aliases, their chain/fallback refs and the OAuth token volume + `GITHUB_COPILOT_TOKEN_DIR` env are deleted — restore from git history and probe a 200 first.
>
> **LIVE-HOP INVARIANT**: no chain, default or fallback may lead with (or
> contain) a provider that cannot return 200. A dead hop is not a fallback —
> it only burns a round-trip and, when every hop is dead at once, produces
> `rebuilt_restart_limit_exceeded` with zero artifacts.
>
> **TERMINAL INVARIANT**: every chain ENDS on `deepseek-v4-flash-direct` — the credit-independent floor, so a sleeping Mac degrades to cloud instead of failing.
>
> **DISTINCT-LAYER INVARIANT**: consecutive hops must sit in DIFFERENT provider
> layers — claude-proxy (one Max subscription), opencode-go (one weekly plan
> cap), deepseek-direct, kilo. Same key/quota/proxy is not a fallback: a Claude
> outage kills `sonnet -> haiku` together, and the Go cap 429s `go -> mimo`
> together. Enforced by `gitopsctl check omo-chain-layers` (pre-commit + CI).
>
> **THREE-LAYER FLOOR**: every ladder must walk at least three distinct
> provider layers, counted after collapsing aliases that share a proxy. Two
> rungs is one retry: a Claude 500 plus a 402 on the direct key ends the turn
> while a healthy Go lane sits unreached. The plugin applies the same floor
> when it loads settings and refuses a short chain instead of honouring it.
>
> **SHAPE**: a subscription lane (`claude-proxy` or `opencode-go`) holds the
> first or second rung and `-direct` closes the ladder — never the head, never
> a rung. A local lane may lead when one of these sits right behind it.
> Opening on the drained key pays a guaranteed 402 before reaching the lane
> that could have answered.

| OMO Agent | Role | Primary | Fallback chain |
|-------|------|-------|----------|
| sisyphus | Sisyphus · Ultraworker (orchestrator) | deepseek-v4-flash-go | claude-haiku-4-5 → deepseek-v4-flash-direct |
| hephaestus | Hephaestus · Deep Agent | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| prometheus | Prometheus · Plan Builder | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| atlas | Atlas · Plan Executor | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| metis | Metis · Plan Consultant | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| momus | Momus · Plan Critic | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| oracle | Oracle · Architecture/Reasoning | claude-fable-5-2 | deepseek-v4-flash-go → claude-opus-5 → deepseek-v4-flash-direct |
| librarian | Librarian · Research | claude-haiku-4-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| explore | Explore · Repository Exploration | qwen3.6-35b-local | claude-haiku-4-5 → deepseek-v4-flash-go → deepseek-v4-flash-direct |
| multimodal-looker | Multimodal-Looker · Multimodal Analysis | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| sisyphus-junior | Sisyphus-Junior · Specialized Execution Worker | deepseek-v4-flash-go | claude-haiku-4-5 → deepseek-v4-flash-direct |
| (no scribe — writing routes via `writing` category) | writer | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |

Categories (used when no named agent fits):

| Category | Primary | Fallback chain |
|---|---|---|
| quick | claude-haiku-4-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| deep | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| ultrabrain | claude-opus-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| visual-engineering | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |
| writing | claude-sonnet-5 | deepseek-v4-flash-go → deepseek-v4-flash-direct |

**Pricing** ($/M in/out): `qwen3.6-35b-local` is **$0.00** (0.5s/hop warm, ~23 GB after idle, 131k window); the Claude proxy (flat Max fee) leads reasoning/vision — `claude-fable-5-2` $8.00/$40.00 (premium tier, 2026-11-09), `claude-opus-5` $5.00/$25.00, `claude-sonnet-5` $3.00/$15.00, `claude-haiku-4-5` $1.00/$5.00, `claude-haiku-5-5` $0.10/$0.50; the Go lane (`deepseek-v4-flash-go` on `deepseek-v4.1-flash` $0.15/$0.60, `mimo-v2.6-flash` $0.14/$0.28, 1M windows) leads the orchestrator chains under a **weekly plan cap** that 429s every Go model at once — hence a non-Go hop always follows; `deepseek-v4-flash-direct` is the floor every chain ends on (no `model_info` → SpendLogs logs $0.00). DeepSeek Pro plus `kimi-k3`/`minimax-m3`/`gemini-3.6-flash`/`qwen3-6-plus` were dropped 2026-09 for cost.

### Intent Classification & Routing Gates (Inline, by Sisyphus)

Sisyphus classifies intent itself — no separate classification step. Same persona reads between lines and decides loop depth.

**Complexity Tiers**:

| Tier | Criteria | Loop Depth | Max Personas |
|---|---|---|---|
| **Trivial** | Single file, <10 lines, typo, rename, obvious syntax error | Direct answer or sisyphus-junior only | 1 |
| **Quick** | Explicit file/line, clear command, single domain | Direct to specialist (hephaestus) | 1–2 |
| **Scoped** | Known domain, unclear location | Explore → Execute | 2–4 |
| **Exploratory** | "how does X work?", multi-module discovery | librarian + explore → synthesize | 2–3 |
| **Complex** | Multi-file, cross-cutting, architecture, security | Full loop: metis → prometheus → momus → hephaestus → oracle → atlas | 5–8 |
| **Ambiguous** | Multiple interpretations with 2x+ effort difference | Ask user ONE precise question, re-classify | 0 |

**Domain Routing**:

| Domain | Primary Persona | Fallback |
|---|---|---|
| **Visual** (UI, CSS, styling) | hephaestus | sisyphus-junior |
| **Logic** (algorithms, architecture) | hephaestus | oracle |
| **Writing** (docs, prose) | hephaestus | sisyphus-junior |
| **Research** (docs, OSS) | librarian | explore |
| **Git** (commits, branches) | sisyphus-junior | hephaestus |
| **General** | sisyphus-junior | hephaestus |

**Key Triggers** (check before classifying): External library → include librarian. 2+ modules → include explore. Ambiguous/complex → include metis before planner. Work plan saved → include momus for review. Security/performance → include oracle. "Look into" + "create PR" → full implementation cycle.

**ask_gate**: Before routing to implementation, check: irreversible action? External side effects? Critical info missing? → confirm or ask. **re_entry_rule**: Don't re-classify on confirmation turns, explicit decisions, or when answer is already in context.

**Verification Tiers** (enforced by Sisyphus):
- **V1**: Trivial fixes — `lsp_diagnostics` clean on changed file
- **V2**: Quick/scoped — `lsp_diagnostics` + related tests pass + run entry point once
- **V3**: Complex or delegated — `lsp_diagnostics` (zero errors) + all tests pass + build passes + manual QA

### LLM Routing

```
Discord User
  → Hermes Agent Discord Bot (built-in)
    → Hermes Gateway (port 8642)
      → hermes-agent pod (single agent; engineering via the `omo` tool)
      → LiteLLM (port 4000)
        → Provider APIs
```

All LLM traffic flows through LiteLLM (`openagent-litellm:4000`). Headroom was planned but never deployed.

**LiteLLM models** (8 configured):
| Model Name | Backend | API Key |
|------------|---------|---------|
| qwen3.6-35b-local | openai-compat → Ollama `qwen3.6:35b-131k` on the Mac host (MLX) | OLLAMA_KEY |
| deepseek-v4-flash-direct | deepseek (native) | DEEPSEEK_API_KEY |
| deepseek-v4-flash-go | openai (OpenCode Go) | OPENCODE_API_KEY |
| claude-fable-5-2 | openai (claude-proxy) | CLAUDE_PROXY_API_KEY |
| claude-opus-5 | openai (claude-proxy) | CLAUDE_PROXY_API_KEY |
| claude-sonnet-5 | openai (claude-proxy) | CLAUDE_PROXY_API_KEY |
| claude-haiku-4-5 | openai (claude-proxy) | CLAUDE_PROXY_API_KEY |
| claude-haiku-5-5 | openai (claude-proxy) | CLAUDE_PROXY_API_KEY |

**Local lane (Qwen3.6-35B-A3B)**: Ollama/MLX on the Mac host at `host.docker.internal:11434` — 131k window, ~23 GB resident, $0/token.

- **`extra_body.reasoning_effort: none`, nested** — thinking on makes Ollama 500 on ~1 in 3 tool turns (ollama#16383); top-level is stripped by `drop_params`, and `think: false` is ignored on `/v1`.
- **Alias targets the derived `qwen3.6:35b-131k` tag.** The model advertises 262144 natively, but the MLX runner on this host aborts past ~150k tokens of prefill (`[METAL] Command buffer execution failed: Impacting Interactivity`). 131072 is the window that pairs with two KV slots — a 120k-token prefill completes under it. Derive it from whatever local tag exists (the pulled base tag is no longer on the host; layers are shared, so a new tag costs no extra disk):
  ```sh
  printf 'FROM qwen3.6:35b-32k\nPARAMETER num_ctx 131072\n' > Modelfile.qwen131k
  ollama create qwen3.6:35b-131k -f Modelfile.qwen131k   # layers shared
  ```
  `ollama ps` must show CONTEXT `131072`, and `model_info.max_input_tokens` / the provider `context_length` in this chart must match it — a declared window larger than the runner's makes Hermes build prompts Ollama silently truncates.
- **`OLLAMA_NUM_PARALLEL=2` on the daemon is load-bearing** (`~/Library/LaunchAgents/com.ollama.serve.plist`). KV is allocated per slot, so two slots x 131072 fill the model's native 262144 and keep parallel explore/librarian subagents in flight with batched prefills instead of queued. Raising the window to 153600 forces `NUM_PARALLEL=1` (150k at two slots panics) and serialises the lane, for capacity real traffic does not use (p95 75k, max 87k prompt tokens over 155 calls).
- Measured: ~600 tok/s prefill at 30k tokens, ~310 tok/s at 120k (swap pressure), ~0.5s per cached hop; keep `OLLAMA_KEEP_ALIVE` generous.

**Fallback/retry behavior**: LiteLLM router_settings is PLAIN ACCESS (`disable_cooldowns: true`, `num_retries: 0`) — gateway cooldowns would fight OMO's runtime fallback. OMO owns both layers: per-agent chains (spawn-time) + the `runtime_fallback` state machine (auto-switch on `retry_on_errors`, 3 attempts, 30s cooldown, restore-primary). Hermes rides `fallback_providers` (deepseek-v4-flash-go → deepseek-v4-flash-direct); **delegated children and vision ride the layered order too** (`claude-haiku-4-5 → deepseek-v4-flash-go → deepseek-v4-flash-direct` for delegation, `deepseek-v4-flash-go → deepseek-v4-flash-direct` at top level) — per-agent chains own worker escalation. **`agent.api_max_retries: 1`**: one attempt per model then the next layer (a 429 fails over eagerly; 5xx/transport hit retries-exhausted immediately) — the host default of 3 replayed a refusal against the model that had just refused it, the 2026-09-24 error cycle that burned 3 extra calls per worker.

### Hermes Webapp (native UI)

The public UI (`https://openagent.maklab.net`) is Hermes's **own Webapp**, served by
the single agent process: `hermes-agent.config.webapp` (`enabled: true`,
`host: 0.0.0.0`, `port: 9120`, `public_url`). The third-party `hermes-webui`
subchart — its Deployment, PVC, gateway/onboarding shims and the
`openagent-hermes-workspace:3000` Service — is **deleted**. There is no second web
tier: sessions, memory and tools are the agent's own store, shared with Discord and
the CLI.

Wiring:
- **Ingress**: the istio `openagent` VirtualService. The ApplicationSet destination is
  `openagent-hermes-agent:9120`, `gateways.enable_private: true`, so Cloudflare Access
  still fronts (and JWT-validates) every request.
- **Service**: `hermes-agent.service.enabled: true` with a single port — `webapp`
  9120. The chart's default 9119 dashboard port is not published, and
  `HERMES_DASHBOARD=0` stays: the built-in *dashboard* is a second Hermes process
  (every process loads the whole MCP fleet — 1596MiB / 107 processes with it on vs
  604MiB / 61 off), while the Webapp runs in-process.
- **Sign-in**: a non-loopback bind is refused unless a Hermes sign-in provider is
  configured. It is OIDC (`dashboard.oauth.self_hosted`) against the in-cluster
  Dex at `https://dex.maklab.net`, which relays Google: Dex holds the client as a
  `public: true` PKCE client, so Hermes stores no credential at all — no basic-auth
  env, no Doppler key, no secret to rotate. Cloudflare Access remains the outer gate.

**Verify** (post-sync): `kubectl get --raw
"/api/v1/namespaces/openagent/services/openagent-hermes-agent:9120/proxy/"` returns
the Webapp login page (not a 404 from an unpublished port), and an external
`curl -sI https://openagent.maklab.net` returns a Cloudflare Access redirect before
anything reaches the agent.

### Skills

The hermes-agent pod uses built-in skills:
- **`ponytail`** — YAGNI ladder (write only what's needed)
- **`caveman`** — ultra-compressed communication (~65% fewer output tokens)
- **`pre-commit`** — secret scanning and linting hooks

Skills are configured via `hermes-agent.config.agent.environment_hint` in `values.yaml`.

**Location**: `services/helm/openagent/values.yaml` → `hermes-agent.config.agent.environment_hint`

### Adding/Removing Skills

**To add a skill**:
1. Edit `values.yaml` → `hermes-agent.config.agent.environment_hint`
2. Add skill rules to the `environment_hint` section
3. Format: `- **\`skill-name\`** — description of behavior`
4. ArgoCD sync → hermes-agent pod picks up changes on next session

**To remove a skill**:
1. Remove the skill entry from `hermes-agent.config.agent.environment_hint`
2. ArgoCD sync → skill no longer loaded

### Updating Skills (Both Local + Hermes)

When adding or modifying skills, update BOTH locations for consistency:

| Location | File | Purpose |
|----------|------|---------|
| Hermes agent | `services/helm/openagent/values.yaml` → `hermes-agent.config.agent.environment_hint` | Runtime skills for the hermes-agent pod |
| OpenCode | `~/.config/opencode/skills/<skill>/SKILL.md` | Local agent skills |

**Process**:
1. Create or modify skill in `~/.config/opencode/skills/<skill>/SKILL.md`
2. Add matching skill rules to `values.yaml` → `hermes-agent.config.agent.environment_hint`
3. Update this file (k8s-gitops-context skill) to document the new skill
4. Commit and push → ArgoCD syncs hermes, local opencode uses skill directly

### Adding/Removing CLIs

CLIs are installed in the hermes-agent pod's startup command.

**Location**: `services/helm/openagent/values.yaml` → `hermes-agent.command`

**Current CLIs** (all native ARM64):
| CLI | Install Method |
|-----|----------------|
| bitwarden | npm global (`@bitwarden/cli`) |
| golang | direct download to `/usr/local/go` |
| obscura | direct download to `/usr/local/bin` |
| doppler | direct download to `/opt/data/bin` (PVC, survives restarts) |
| agent-reach | `uv tool install` |
| yt-dlp | `uv tool install` |
| gallery-dl | `uv tool install` |
| deno | install script to `$HOME/.deno` |

**To add a CLI**:
1. Edit `hermes-agent.command` in `values.yaml`
2. Add download/install command (prefer direct download over apt for portability)
3. Install to `/opt/data/bin` (PVC) or `$HOME/.local/bin` for PATH resolution
4. ArgoCD sync → new pod gets CLI

**To remove a CLI**:
1. Remove the download/install command from `hermes-agent.command`
2. ArgoCD sync → next pod rollout drops CLI

**Architecture note**: Use ARM64 binaries for native performance. The cluster runs on Apple Silicon (aarch64).

### Adding a Worker

**REMOVED**: The swarm controller and swarm workers were removed with the `hermes-workspace` subchart. There is no separate worker workload — the hermes-agent pod is the single agent. Heavy engineering executes via the `omo` tool (hermes-omo-plugin), which launches named OMO subagents natively through Hermes' subagent lifecycle. Agents/models/fallback chains are defined in `hermes-agent.config.plugins.entries.omo.settings` in `values.yaml` (read by the plugin through Hermes' `ctx.get_config`). To change agents/models/fallbacks, edit that block — there is no worker Deployment to modify.

### OpenAgent Gotchas

- **Umbrella chart uses `**charts/**` gitignore exception**: Root `.gitignore` has `**charts/**` which blocks ALL charts directories. Local subcharts need exceptions: `!services/helm/openagent/charts/headroom/**`, `!services/helm/openagent/charts/claude-proxy/**`. Without these, `git status` silently ignores subchart templates — they won't exist on other machines after clone.
- **`.tgz` files are redundant build artifacts**: `helm dependency update` generates `.tgz` archives in `charts/`. For remote OCI deps, these are downloaded archives. For local `file://` deps, Helm reads the chart directory directly. The `**charts/**` gitignore already excludes them. Delete them after local testing.
- **Hermes Agent is the single agent**: All components deploy to `openagent` namespace. The hermes-agent pod (remote OCI) is the only agent workload — the former `hermes-workspace` subchart and swarm controller were removed.
- **Discord bot removed**: The standalone Discord bot was removed. Hermes Agent now handles Discord natively via its built-in `discord-platform` plugin.
- **LiteLLM IS database-backed (spend logs, keys, budgets)**: the pod receives `DATABASE_URL` / `DATABASE_HOST` / `DATABASE_NAME` from `litellm.db.*` in `values.yaml` and persists to the `litellm` database (73 tables, 151 Prisma migrations, ~10 MB of real data as of 2026-09). Model *routing* still comes from the mounted `litellm_config.yaml` ConfigMap, so a model-list change needs a pod restart — but do not read a `database_url: null` in that file as "no database": persistence is driven by the `DATABASE_URL` env var, which is set. Corrected 2026-09-23; the previous text here claimed file-based routing with no DB and was wrong (this doc is why the earlier audit believed LiteLLM was stateless).
- **OpenAgent headroom no longer points to OpenRouter**: `OPENAI_TARGET_API_URL` routes through `http://openagent-litellm.openagent.svc.cluster.local:4000/v1`. All LLM traffic flows through LiteLLM now. OpenRouter is completely bypassed.
- **Discord bot uses OpenAI-compatible API, not A2A**: The bot directly calls `POST /v1/chat/completions` on the Sisyphus web endpoint. No A2A protocol, no agent reference CRD.
- **Components consolidated into 1 umbrella**: All components are in `services/helm/openagent/`. Root README and services/README updated to reflect this.
- **Hermes-agent Service and dashboard removed together**: The OCI subchart's Service template maps only port 9119, which served the built-in dashboard. With the dashboard off (`HERMES_DASHBOARD=0`), that Service is disabled too (`hermes-agent.service.enabled: false`) — it would publish a port with nothing behind it. The API server (8642) is exposed by the separate `openagent-hermes-api` Service in `templates/apps.yaml`; without it the webui cannot reach the API via DNS and shows the setup screen.
- **The built-in dashboard's auth setup is gone**: `HERMES_DASHBOARD_HOST/PORT`, `HERMES_DASHBOARD_BASIC_AUTH_USERNAME/PASSWORD/SECRET` (which used to come from Doppler `svc_openagent` via ESO), `DASHBOARD_BASE_URL`, and the `openagent-dashboard-auth` ConfigMap with its venv mounts are all removed. The ConfigMap's patch was a vendored workaround for `_auto_sso_response` 500ing on a single password-only provider, and the pinned agent image (v2026.9.11) now carries that guard upstream (`middleware.py`: `if len(providers) != 1 or getattr(providers[0], "supports_password", False): return None`), so it was retired per its own instruction. Historic gotchas that no longer apply: the dashboard refusing to bind `0.0.0.0` without auth, and the webui's `:9119` token fetch returning `unauthenticated/no_cookie`.
- **Workspace DNS gotcha removed**: The `ghcr.io/outsourc-e/hermes-workspace` container (and its DNS resolution failure) was removed with the `hermes-workspace` subchart. The hermes-agent pod resolves K8s service DNS normally.

### Claude Proxy (Subscription-Based)

Custom proxy that routes Claude Pro subscription through an OpenAI-compatible API, deployed as a k8s-native service in the `openagent` namespace.

**Architecture**:
```
CLAUDE_CODE_OAUTH_TOKEN (Doppler svc_openagent → openagent-secrets)   ← PRIMARY
  or ~/.claude/.credentials.json on PVC claude-credentials            ← FALLBACK
    → OCP (open-claude-proxy) spawns `claude -p` per request → OpenAI-compatible :4523
```

**Components**:
| Resource | Details |
|----------|---------|
| Image | `ghcr.io/jomakori/ocp:v3.36.0-dev51-haiku55-fable52` (built by `.github/workflows/image-builds.yaml` from `.assets/images/ocp/Dockerfile`) |
| Base | `node:22-bookworm-slim` + `@anthropic-ai/claude-code` (pinned) + jomakori/ocp main (DEV-51 health patch, Haiku 5.5 + Fable 5.2 registry) |
| Deployment | 1 replica, sync-wave 2, openagent ns, port 4523 |
| Service | ClusterIP `claude-proxy:4523` — no public ingress |
| Secret | `openagent-secrets/CLAUDE_CODE_OAUTH_TOKEN` (primary, from Doppler), `claude-credentials` (file fallback) |
| Access | `kubectl port-forward svc/claude-proxy -n openagent 4523:4523` |
| Endpoints | `/v1/chat/completions`, `/v1/models`, `/health`, `/dashboard` — **no `/v1/messages`, no `/v1/responses`** |
| Rate limit | ~45 Sonnet requests/5h (Pro subscription) |

**Why OCP and not claude-pipe**: claude-pipe (the previous implementation) drives `claude -p` but IGNORES client-supplied `tools` — a request declaring tools came back as prose (Claude writing `<function_calls>` XML into the text) with `tool_calls: null`, so no tool-calling agent could work over it (Codex artifact registration returned `artifactCount: 0`). claude-pipe's last upstream release is 0.1.4 (2026-04-16) with no tool support. OCP bridges client `tools` into the `claude -p` spawn as an internal MCP server and returns a chosen call as OpenAI `tool_calls` with `finish_reason: "tool_calls"` for the CALLER to execute (upstream ADR 0022). Regression counter: `/health` → `stats.toolRequestsDropped` (must stay 0) and `stats.toolCallsEmitted`.

**Credential model — token first, file as fallback**: `CLAUDE_CODE_OAUTH_TOKEN` (a long-lived token from `claude setup-token`, stored in Doppler `svc_openagent` and surfaced through the `openagent-secrets` ExternalSecret) is the PRIMARY credential and is what OCP uses for the `-p` spawn. Without it, OCP falls back to `~/.claude/.credentials.json` on the PVC — the only path that needs `claude auth login` + the manual `claude-credentials` secret (`kubectl create secret generic claude-credentials --from-file=.credentials.json=$HOME/.claude/.credentials.json -n openagent`). The env var is `optional: true` in the Deployment so the pod starts on either path.

**Credential persistence (PVC, no refresh init container)**: the PVC fallback lives at `~/.claude` = `/home/ocp/.claude` (`HOME=/home/ocp` in the image; the old image ran as root with `/root/.claude`). Claude Code OAuth ROTATES refresh tokens (single-use) on every refresh, and the CLI writes the rotated pair back itself. Therefore the init container only SEEDS the PVC from the secret when the file is absent (`if [ ! -f ... ]`), and there is NO refresh logic anywhere — refreshing in an init container fights the CLI and the k8s secret goes stale after the first rotation. This is exactly why the token path is preferred: a token does not rotate, so it cannot go stale.

**No boot-time source patching**: the OCP image is configured by environment variables alone. The previous implementation `sed`-patched MODEL_ALIASES in claude-pipe's source and overlaid a hand-written `responses.ts` at startup; both are gone, along with the `responses-config` ConfigMap. Model aliases now come from OCP's own `models.json` (`haiku` → `claude-haiku-5-5`; `claude-haiku-4-5` still resolves via `legacyAliases`).

**Env vars required**:
- `CLAUDE_BIND=0.0.0.0` — OCP binds `127.0.0.1` by default. Must override for inter-pod connectivity.
- `CLAUDE_PROXY_PORT=4523` — keep the Service port stable; LiteLLM's `api_base` depends on it.
- `OCP_TOOL_CALLING=1` — the MCP-bridge tool calling. `0` restores the drop-tools behaviour (breaks every tool-calling agent).
- `CLAUDE_NO_CONTEXT=true` — do not inject CLAUDE.md / auto-memory; callers supply their own system prompt.
- `OCP_ALLOWED_HOSTS` — host gate (ADR 0020): a request whose Host is a public DNS name is refused unless declared. Defaults to the in-cluster Service names.
- `CLAUDE_BIN=/usr/local/bin/claude` — path to the CLI in the image.

**LiteLLM integration** (values.yaml, via claude-proxy ClusterIP `claude-proxy:4523`):
```yaml
- model_name: claude-sonnet-5
  litellm_params:
    model: openai/claude-sonnet-4-6
    api_key: sk-auth2api-claude-proxy-key
    api_base: http://claude-proxy.openagent.svc.cluster.local:4523/v1
- model_name: claude-opus-5
  litellm_params:
    model: openai/claude-opus-5
    api_key: sk-auth2api-claude-proxy-key
    api_base: http://claude-proxy.openagent.svc.cluster.local:4523/v1
```

**Gotcha — credential file is a dotfile, secret key must match**: `claude` CLI expects `.credentials.json` (hidden file). `kubectl create secret --from-file=.credentials.json=$HOME/.claude/.credentials.json` creates the key as `.credentials.json` (dot-prefixed). Mount the volume WITHOUT `items` mapping — the key name already matches the expected path. Using `items: [{key: credentials.json, path: .credentials.json}]` BREAKS because the secret key is `.credentials.json`, not `credentials.json`. Symptoms: `MountVolume.SetUp failed: references non-existent secret key`.

**Gotcha — proxy binds loopback only**: OCP defaults to `CLAUDE_BIND=127.0.0.1`. Internal DNS resolves but connections are refused. Fix: set `CLAUDE_BIND=0.0.0.0` in deployment env vars (and `CLAUDE_PROXY_PORT=4523` so the Service port stays stable).

### Helm Dependency Alias Gotcha

**Critical**: When an umbrella chart passes values to a subchart dependency, the dependency MUST have `alias` set in Chart.yaml for values to route correctly.

**Problem**: Without alias, values passed under `keyName.*` in umbrella `values.yaml` don't reach the subchart — the subchart looks for them under the dependency name, not the umbrella key. Subchart silently uses its own defaults. Helm template renders but resources get wrong config.

**Example** (litellm-helm in openagent umbrella, post-migration to OCI):
```yaml
# Chart.yaml — remote OCI (correct)
dependencies:
  - name: litellm-helm
    version: 1.92.0
    repository: oci://ghcr.io/berriai
    condition: litellm.enabled
```

**Symptoms to watch for**: `helm template` renders, `helm lint` passes, but deployed resources have wrong config (e.g., LiteLLM uses default 2-model list instead of 14). Port-forward works but API calls return 400 or wrong model responses. Root cause: subchart receiving defaults.

### Claude Proxy Gotchas

- **New Claude model aliases require TWO updates**: When adding a Claude model reachable by OMO, update: (1) `values.yaml` → `litellm.proxy_config.model_list` (slash-free `claude-*` alias + its `claude/*` twin) for LiteLLM routing, (2) the `omo:` values block → agent `chains` for who should use it. LiteLLM restart required after a model-config change — routing comes from the mounted ConfigMap; the database holds spend/keys/budgets, not the model list.
- **Credentials use OAuth, not API keys**: `CLAUDE_CODE_OAUTH_TOKEN` (Doppler `svc_openagent`) is the primary credential and does not rotate; the `claude-credentials` secret + PVC is the file fallback for `claude auth login` tokens. See "Credential model" above.
- **OAuth refresh tokens are single-use (rotation)**: Every successful refresh invalidates the previous refresh token. A static k8s secret goes stale after the FIRST CLI refresh; re-seeding it on restart then fails with `invalid_grant` and all inference 500s ("claude -p exited with code 1"). Never refresh from an init container — let the CLI refresh and persist to the PVC, or use the non-rotating token path.
- **Failed auth zeroes the credentials file**: `claude -p` on failed auth rewrites `~/.claude/.credentials.json` with empty tokens (`accessToken len=0`, `refreshToken len=0`, `expiresAt=0`). Do NOT smoke-test inference with `claude -p` while auth is suspect (check `expiresAt` first); the PVC seed init container only re-seeds when the file is absent, so after a zeroing event you must delete the PVC or remove the file to recover. This is the failure that killed the gateway for days — an expired refresh token (`refreshTokenExpiresAt` past) is unrecoverable without a fresh login, and the only visible symptom upstream was `claude -p exited with code 1:` with empty stderr.
- **Tool calling is bridged, not native**: OCP exposes client `tools` to the CLI as an internal MCP server and returns the model's choice as `tool_calls` for the caller to execute. It is prompt-contract based, so watch `stats.toolRequestsDropped` on `/health` — a non-zero value means tools were dropped and agents are getting text again.
- **Image tag and image content move together**: `.assets/images/ocp/Dockerfile` pins the OCP source ref and the Claude Code CLI version, and `charts/claude-proxy/values.yaml` pins the built tag with `pullPolicy: IfNotPresent`. Changing either pin REQUIRES a tag bump, or nodes keep serving the cached image. The image is a fork build (jomakori/ocp main: DEV-51 health patch + `claude-haiku-5-5` and `claude-fable-5-2` in `models.json`) because no upstream release carries either model yet; retire it when upstream does.
- **Claude leads the reasoning lanes**: oracle/ultrabrain on claude-opus-5; prometheus/metis/momus/multimodal-looker/visual-engineering on claude-sonnet-5. DeepSeek-direct leads the execution lanes, so Claude is reached either as a chain primary or on a direct-route failure. Pro tier ~45 Sonnet/5h.

- **ESO-managed secrets are overwritten on sync — never put non-Doppler keys in them**: The `openagent-litellm-secrets` ExternalSecret uses `dataFrom.find.regexp: ".*"` with `creationPolicy: Owner`. Any manually added keys (e.g., `username`, `password`, `masterkey`) are overwritten on next ESO reconcile (every 24h or on trigger). Use DEDICATED secrets for non-Doppler values. Example: `openagent-litellm-masterkey` for the LiteLLM master key, `claude-credentials` for OAuth tokens. In values.yaml, reference these via `masterkeySecretName: "openagent-litellm-masterkey"` and `db.secret.name` + `usernameKey`/`passwordKey` to match Doppler key names.

- **Alias renames break Service selectors**: When adding `alias` to a Helm dependency, the subchart's `_helpers.tpl` uses `.Chart.Name` for `app.kubernetes.io/name` labels. Old Service selectors won't match new pods → Service has no Endpoints → DNS resolves but connections refused. Fix: update Service selector to match new pod labels, or recreate Service from updated chart. Symptoms: pods Running, health probes pass, but `curl service-name:port` returns `exit code 7` (connection refused).

- **LiteLLM health probes exhaust Claude subscription rate limits**: LiteLLM's health check probes ALL models in the `model_list` every few seconds. With ~13 unhealthy endpoints (other providers rate-limited/out of credit) plus 2 claude models, each probe cycle makes ~15 API calls. At Pro tier (~45 Sonnet/5h), this exhausts the quota in ~2-3 hours even with zero real traffic. Mitigation: use `router_settings.allowed_fails: 5` and `cooldown_time: 60` in `proxy_config` to reduce probe frequency. Longer-term: patch health check to skip claude models or disable probes for non-critical providers.

- **`CLAUDE_PROXY_API_KEY` must be in LiteLLM pod env, not just proxy**: The `api_key: os.environ/CLAUDE_PROXY_API_KEY` in LiteLLM's model config requires this env var in the LiteLLM pod — NOT just in the proxy pod. Without it, LiteLLM fails with `AuthenticationError: The api_key client option must be set`. Add to deployment via `kubectl set env` or include in Doppler `svc_openagent`.

- **DB endpoint double-nesting from StackGres**: StackGres creates services like `{cluster-name}.{namespace}.svc.cluster.local`. If values.yaml has the cluster name concatenated twice in the host (the retired `openagent-pg` cluster was hit by exactly this), the DB connection fails with `P1001: Can't reach database server`. Correct format: `{clusterName}.{namespace}.svc.cluster.local`. The values `db.endpoint` must match the SGCluster `metadata.name`, not a derived name. Since 2026-09-23 LiteLLM points at the centralized cluster: `pg-main-primary.data.svc.cluster.local` (ExternalName → the read-write service `pg-main`, which fronts StackGres' pgbouncer), with `db.url` carrying `?pgbouncer=true` because the pooler runs in `transaction` mode and Prisma must not use server-side prepared statements.

- **OAuth tokens expire in hours — prefer `claude setup-token` for a non-rotating credential**: standard `claude auth login` tokens are short-lived, and the file they live in rotates on every refresh. With OCP, run `claude setup-token` once on a machine where the CLI can persist creds, then put the value in Doppler `svc_openagent` as `CLAUDE_CODE_OAUTH_TOKEN` — the `openagent-secrets` ExternalSecret surfaces it and the Deployment consumes it as env (`optional: true`, so a missing token falls back to the PVC file). No PVC deletion or re-seed is needed on that path. The file path (login → `claude-credentials` secret → seed init container) still exists as the fallback and is documented above.

## Tailscale Cluster Access

The operator (`services/helm/tailscale/`) runs with `apiServerProxyConfig.mode: "true"` — an in-process API server proxy that exposes `kube-apiserver` on the tailnet at `https://tailscale-operator.tail2354a3.ts.net`. In auth mode the proxy identifies the caller by their Tailscale identity and impersonates it into the cluster, so the client kubeconfig holds no credentials and never expires.

**Client kubeconfig** — key `TAILSCALE_KUBECONFIG` (raw multiline YAML, matching the `MCP_KUBECONFIG` precedent in `svc_openagent`), stored **twice** so CI's cluster access and human access can be reviewed and rotated separately:

- `devops` / `ci` — read by `.github/workflows/helm_lint-test.yaml`. The runner joins the tailnet with `TAILSCALE_AUTH_KEY` (also in `ci`), so it is a tagged device.
- `devops` / `svc_tailscale` — the copy for local/interactive use.

Both store the same bare kubeconfig: no comments, and nothing caller-specific. Which caller a copy serves comes from *where it is read*, not from its contents, so the values must stay identical to each other and to the output of `tailscale configure kubeconfig`. Explanatory notes belong here, not inside a stored secret.

```yaml
apiVersion: v1
clusters:
- cluster:
    server: https://tailscale-operator.tail2354a3.ts.net
  name: tailscale-operator.tail2354a3.ts.net
contexts:
- context:
    cluster: tailscale-operator.tail2354a3.ts.net
    user: tailscale-auth
  name: tailscale-operator.tail2354a3.ts.net
current-context: tailscale-operator.tail2354a3.ts.net
kind: Config
users:
- name: tailscale-auth
  user:
    token: unused
```

Same shape `tailscale configure kubeconfig tailscale-operator.tail2354a3.ts.net` writes into `~/.kube/config`; either path works, the Doppler copy is the one to use where a static file is needed.

- **No CA data** — the proxy's serving cert is Let's Encrypt-issued, so the public root store validates it. Don't pin a CA.
- **No real credential, and identity cannot be supplied FROM the file.** Auth mode replaces kubeconfig auth entirely with the Tailscale identity of the *connecting device*, and that decision is the proxy's. `act-as:` / `as:` in a kubeconfig is **inert** here — the proxy overwrites client impersonation. Verified on the wire: with `as: nobody-bogus@example.invalid` set, kubectl does send `Impersonate-User: nobody-bogus@example.invalid`, and `kubectl auth whoami` still returns the connection's identity (`joe3rdwash@gmail.com`), not the requested one. So do not try to pin a user in the kubeconfig to make local access "use my identity" — connect from your own device and you already are that identity. The only identity levers are tailnet-side: the device's own Tailscale identity, and tailnet ACL grants that add Kubernetes groups. `apiServerProxyConfig.allowImpersonation: "true"` is **not** a way to pass a client-chosen identity either, and it is a **no-op** while `mode: "true"`: it only gates the `or` that creates the impersonation ServiceAccount/ClusterRole, which `mode: "true"` already creates (verified by rendering the chart both ways — byte-identical, 23 documents, zero diff). Unset. The only requirement is that the caller is on the tailnet.
- **`token: unused` is load-bearing, not cosmetic.** A user block with no credential (`user: {}`) makes kubectl fall back to an interactive basic-auth prompt and die with `Please enter Username:` / `error: EOF` **without sending a single request** — because the server is HTTPS and client-go has nothing to offer. It reads as broken auth but never touches the network. Keep the placeholder.
- **RBAC is identity-scoped, and two bindings in this chart are the whole story.** `templates/ci-rbac.yaml` binds `cluster-admin` to user/group `tag:k8s` (GitHub Actions runners authenticating with `TAILSCALE_AUTH_KEY`); `templates/user-rbac.yaml` binds the same role to every login listed in `tailnetAdminUsers`, since an untagged user device is impersonated as its Tailscale login name. Impersonation is per *user identity, not per device*, so every process egressing as a listed login — the agent pod included — holds cluster-admin, which makes that list the revocation lever. An identity in neither binding still authenticates but has no workload access, so `kubectl get ns` returns `403 Forbidden`: expected, not a broken kubeconfig. `kubectl auth whoami` shows which identity the proxy handed over; it reports identity only, because `SelfSubjectReview` is granted to every authenticated user via `system:basic-user`. To assert permissions use `kubectl auth can-i list namespaces`, which exits non-zero when denied.
- **Same shape, different powers.** Neither kubeconfig carries an identity, so what it can do depends entirely on which device or tag is calling. Never reason about its access without naming the caller.
- **Single point of failure.** `mode: "true"` runs the proxy in-process in the operator pod — one replica, shared lifecycle. If the operator cannot schedule, tailnet API access is gone. The documented HA path is a dedicated `ProxyGroup` with `spec.type: kube-apiserver` plus `apiServerProxyConfig.allowImpersonation`.
- `svc_tailscale` also carries `TAILSCALE_OAUTH_CLIENT_ID` / `TAILSCALE_OAUTH_CLIENT_SECRET`, read by the chart's `operator-oauth` ExternalSecret via explicit `data` mappings — so `TAILSCALE_KUBECONFIG` is deliberately NOT synced into a K8s Secret.

## Critical Gotchas
- **GHCR pull credential is DEAD — never attach `ghcr-pull-secret` to a public image**: `ghcr.io/jomakori/*` packages carry whatever visibility they were created with; `ocp` is public (anonymous token request → 200) while `claude-proxy` is private. The credential inside `ghcr-pull-secret` is rejected by GHCR (`403` on the package token endpoint, including for this owner's own private package — the PAT itself is dead). containerd does **not** fall back to anonymous when handed a bad credential, so a pod that references it fails with `failed to authorize: ... 403 Forbidden` even for a public image (hit live: the OCP pod sat in `ImagePullBackOff` while the registry served the same image anonymously). Keep `imagePullSecrets` off pods pulling public images; if a pull secret is genuinely needed, rotate the PAT and verify it with a `ghcr.io/token?scope=repository:<owner>/<pkg>:pull` request BEFORE trusting it.
- **Never put version-bearing labels in `spec.selector`**: `spec.selector` is IMMUTABLE, and `helm.sh/chart: <name>-<version>` (also `app.kubernetes.io/version`, and `managed-by` when templated) changes with every chart version bump. Such a chart renders clean, passes kubeconform and the selector-drift check (keys still match the pod template), then every ArgoCD sync fails with `spec.selector: Invalid value: ...: field is immutable` and the workload can only be fixed by deleting and recreating it. Render selector labels from a stable subset helper (`*.selectorLabels`: name + instance + component) and keep the full label set on `spec.template.metadata.labels` only. Hit live THREE times — `claude-proxy` 0.1.0 → 0.2.0 (#202), then `hermes-webui` (#205), which had been running 14 days one bump away from the same failure. All three charts are clean now, and `.assets/scripts/check_selectors.sh` **fails CI** (not a warning) on any version-bearing selector key, in workloads AND Services — fixing an already-broken chart is itself a delete-and-recreate, so it has to be caught before merge. A Service selector with the key is not immutable but churns endpoints for no benefit. Note the one-time cost of the fix: the Deployment must be deleted so automated sync recreates it (brief outage; the Service keeps matching because the new selector is a strict subset of the old pod labels).

- **`filter_chain_not_found`** = SNI mismatch. Fix: `match_sni_to_host = true` on tunnel origin_request. The parameter name has an `i` — `match_sni_to_host` (Server Name Indication). Typo `match_sn_ito_host` (missing `i`) silently fails — Terraform removes the unknown key but never adds the correct one.
- **ExternalSecret pattern — zero explicit `data` mappings**: All ExternalSecrets use `dataFrom.find.regexp: ".*"` + `creationPolicy: Owner`. Doppler keys match exactly what the consuming deployment expects. No explicit `data` mappings in new charts. Legacy exception: postgres-operator maps `ADMIN_USER`→`k8sUsername`.
- **Postgres-operator ExternalSecret ownership**: Set `authentication.createAdminSecret: false` but do NOT set `authentication.secretRef`. Adding `secretRef.name` causes SGConfig to set `ownerReferences` on the target secret, conflicting with ESO's `creationPolicy: Owner`. Without `secretRef`, SGConfig leaves the ExternalSecret-owned secret alone.
- **Storage class is `local-path` only**: `storageClass: "local-path"` in `services/argocd-appset/values.yaml` as the global default. Longhorn was removed — it failed on OrbStack (no iSCSI kernel support, v2 requires hugepages). OpenEBS LVM was tested and failed (k3s CSI node registration bug). The sole provider is `local-path` (rancher.io/local-path). All charts reference this via `.Values.storageClass` — never hardcode `longhorn`.
- **ExternalDNS uses `upsert-only` policy** — never deletes DNS records. Manual cleanup for stale entries.
- **Cloudflare token** needs `Cloudflare Tunnel:Edit` account-level permission for tunnel creation.
- **ArgoCD sync stuck**: `kubectl -n argocd patch application services --type merge -p '{"metadata":{"annotations":{"argocd.argoproj.io/refresh":"hard"}}}'`
- **`openagent-hermes-agent-test` is an ArgoCD PostSync hook, not leftover garbage — do not "clean it up"**: it carries `argocd.argoproj.io/hook: PostSync` + `helm.sh/hook: test` with `hook-delete-policy: BeforeHookCreation`, so it is recreated on every sync (deleting it just brings it back on the next one) and it sits in `Running` between runs because the hook's pod has completed while the Job waits for ArgoCD to reap it. Its `argocd.argoproj.io/hook-finalizer` is also why a plain `kubectl delete job openagent-hermes-agent-test` HANGS until the command times out: the finalizer is ArgoCD's to clear. If it genuinely needs removing, delete the owning Application's sync hook or let ArgoCD's delete policy do it — not `kubectl delete`.
- **Helm/kubernetes providers** use `~/.kube/config` — Terraform must run from machine with k3d context (OrbStack).
- **`TAILSCALE_HOST`** is typed `any` in variables.tf — be aware, defaults to no type validation.
- **Volume expansion NOT supported on `local-path`**: The rancher.io/local-path provisioner does NOT support volume expansion. To resize a PVC, create a new larger PVC and manually copy data. This is a known limitation of the default k3s local-path provisioner. Longhorn (which supported expansion) was removed after failing on OrbStack.
- **postgres-operator `skipCrds: true`**: CRDs are installed via `INSTALL_CRDS=true` env var, not Helm — prevents ArgoCD normalization errors on CRDs. Set in appset `syncOptions` and Helm chart values.
- **`enable_public` and `enable_private` are mutually exclusive**: The `applications.yaml` template has a `fail` guard — both flags on the same service stops rendering with a clear error message.
- **AuthorizationPolicy ZtunnelAccepted warning**: When creating a policy with HTTP attributes (`hosts`, `notRequestPrincipals`), Istio warns `"ztunnel does not support HTTP attributes"`. This is informational — the ingress gateway uses Envoy which handles L7 correctly. The ztunnel warning only affects mesh-internal traffic management.
- **CF Access Send JWT in `Cf-Access-Jwt-Assertion` header**: Istio's RequestAuthentication defaults to extracting JWT from `Authorization: Bearer`. But Cloudflare Access sends the JWT in the `Cf-Access-Jwt-Assertion` HTTP header. You MUST add `fromHeaders: [{name: Cf-Access-Jwt-Assertion}]` to the `jwtRules`. Without this, Istio never sees the JWT → no `requestPrincipal` set → `notRequestPrincipals: ["*"]` DENY matches → **RBAC: access denied** even after successful Google OAuth login.
- **CF Access AUD is not secret**: The AUD tag is embedded in every JWT and visible to users. Safe to commit to `values.yaml` or pass via Terraform Helm params. However, it is stored as `sensitive = true` in Terraform and in Doppler as `CF_ACCESS_AUD` for consistency.
- **VPA requires CRDs**: VPA must be installed at wave 0 before services can create VPA resources at later waves.
- **GHCR credential ExternalSecret blocks initial ArgoCD sync**: The `services/argocd-appset/templates/ghcr-repo-credential.yaml` renders an ExternalSecret directly in the root `services` Application. When this resource is rendered before the `external-secrets` Application (wave 1) installs the ExternalSecret CRD, the Kubernetes API returns `no matches for kind "ExternalSecret"` and ArgoCD fails the entire sync — **no child Applications are created**. Fix: gate the template on an enable flag (e.g., `ghcrCredential.enable`). Set `false` for initial cluster bootstrap, then re-enable after external-secrets is Healthy. Without this gate, the cluster cannot bootstrap from scratch.
- **Helm dependency `alias` silently breaks Service selectors**: Adding `alias` to a Chart.yaml dependency changes the subchart's `.Chart.Name`, which in turn changes `app.kubernetes.io/name` labels on pods. Existing Services (created by pre-alias chart) have selectors matching OLD labels → Endpoints go to `<none>` → DNS resolves but connections are refused with `exit code 7`. Fix: either delete and recreate the Service from the updated chart, or patch the Service selector to match new pod labels. Always check `kubectl get endpoints` after alias changes. Also affects Ingress/VirtualService backends that reference the service.
- **Longhorn was removed — do not re-enable**: Longhorn v1 failed because OrbStack lacks kernel iSCSI support (`iscsi_tcp` module not loaded). Longhorn v2 (1.12.0) failed because it unconditionally mounts a `HugePages` EmptyDir for v2 instance-manager pods, and OrbStack kernel lacks `CONFIG_HUGETLBFS`. OpenEBS LVM was tested as an alternative but failed because k3s v1.35.1 kubelet never registers CSI drivers from node-driver-registrar (`driver name not found in registered CSI drivers`). The only working storage is `local-path`.
- **CoreDNS Google DNS causes Go resolver "server misbehaving"**: k3d's pod network can't reliably forward UDP to `8.8.8.8` through Docker bridge networking. Go's pure-Go DNS resolver (used by external-secrets operator) reports `server misbehaving` on truncated/timeout responses. Fix: forward to the k3d node's own DNS resolver (`192.168.97.1` — Docker bridge gateway) via dynamic `data.external.k3d_dns` in Terraform. Without this, all 10 ClusterSecretStores fail with `InvalidProviderConfig` → no ExternalSecrets sync → cascading failures.
- **ArgoCD sync wave ordering won't prevent CRD-not-found failures in the services ApplicationSet**: The root `services` Application contains BOTH Application resources (deployed as sub-apps at their respective waves) AND raw resources like the GHCR credential ExternalSecret. Raw resources are applied during the root app's sync, regardless of child app sync waves. If a raw resource references a CRD installed by a child app at a later wave, the root sync fails before any child apps are created.
