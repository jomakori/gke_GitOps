{{- /* ── Helpers ─────────────────────────────────────────────────────── */}}
{{- /*
  kebab converts CamelCase to kebab-case.
  Ex: demoApi → demo-api, notesUi → notes-ui, myAPI → my-api
*/}}
{{- define "kebab" -}}
{{- regexReplaceAll "(.)([A-Z])" . "${1}-${2}" | lower -}}
{{- end -}}


{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* app.manifests — generates ALL Kubernetes manifests for one app  */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- define "app.manifests" -}}
{{- /* ── Scoped vars ─────────────────────────────────────────────── */}}
{{- $appName   := .appName }}
{{- $kebabName := include "kebab" $appName }}
{{- $app       := .appConfig }}
{{- $root      := .root }}

{{- /* Global defaults */}}
{{- $domain       := $root.Values.clusterDomain | default "maklab.net" }}
{{- $registry     := $root.Values.registry }}
{{- $storageClass := $root.Values.storageClass | default "csi-hostpath-sc" }}
{{- $ingressCfg   := $root.Values.ingress      | default dict }}

{{- /* App-level defaults (enable_staging, enable_domain, enable_istio, scaling, service) */}}
{{- $enableStaging := ne (printf "%v" $app.enable_staging) "false" }}
{{- $enableProduction := ne (printf "%v" $app.enable_production) "false" }}
{{- $createNamespace := ne (printf "%v" ($app.createNamespace | default false)) "false" }}
{{- $enableDomain  := ne (printf "%v" $app.enable_domain) "false" }}
{{- $enableIstio   := ne (printf "%v" ($app.enable_istio | default true)) "false" }}
{{- $enableScaling := $app.enable_scaling }}
{{- $hpa          := dict }}
{{- if kindIs "map" $enableScaling }}
{{-   $hpa = $enableScaling.HPA | default dict }}
{{- end }}
{{- $svc          := $app.service }}
{{- $svcReplicas  := $svc.replicas | default 1 }}
{{- $imageRepo    := ($app.image | default dict).repository | default (printf "%s/%s" $registry $kebabName) }}

{{- /* Cluster access for a console host (OKT-159; matrix set by DEV-36). The
       identity is the pod's own ServiceAccount. Per environment: production
       binds it to the built-in cluster-admin ClusterRole (`clusterAdmin`),
       staging and any other non-preview environment keep the read-only role —
       `clusterAdmin` implies that floor — and a preview gets no credential at
       all. `namespaceOverride` is the preview coordinate
       (apps/argocd-appset/templates/preview.yml), and a preview cannot omit it
       without clobbering the prod namespace, so it is the gate that cannot be
       forgotten. A preview runs unreviewed PR code and must never hold cluster
       credentials. */}}
{{- $clusterRead     := ne (printf "%v" ($app.clusterRead | default false)) "false" }}
{{- $clusterAdmin    := ne (printf "%v" ($app.clusterAdmin | default false)) "false" }}
{{- $isPreview       := ne (printf "%v" ($app.namespaceOverride | default "")) "" }}
{{- $clusterReadRole := or $clusterRead $clusterAdmin }}

{{- range $envName, $env := $app.environments }}
{{- if or (and $enableProduction (eq $envName "production")) (and $enableStaging (eq $envName "staging")) }}

{{- /* ── Env-level defaults ───────────────────────────────────── */}}
{{- $namespace   := $app.namespaceOverride | default (printf "%s-%s" $kebabName $envName) }}
{{- $defSub      := ternary $kebabName (printf "staging.%s" $kebabName) (eq $envName "production") }}
{{- $subdomain   := $env.subdomain | default $defSub }}
{{- $tag         := $env.tag | default "latest" }}
{{- /* Sidecar exposure (per environment): which service.extraContainers entry
       gets its env overridden, which extra port the Service publishes, and
       which namespaces the NetworkPolicy admits to that port. Declared by an
       environment that publishes a listener; empty (no port, no policy) when
       the environment does not, which keeps that environment's render
       unchanged. */}}
{{- $sidecar     := $env.sidecar | default dict }}
{{- $fullDomain  := printf "%s.%s" $subdomain $domain }}
{{- /* ECR is the shared registry default. An app naming its own registry gets no
       ECR Secret; when that registry is private it opts into image.pullSecret and
       the chart renders an ExternalSecret-built dockerconfigjson from Doppler. */}}
{{- $customRepo := not (empty (($app.image | default dict).repository)) }}
{{- $pullSecretEnabled := ne (printf "%v" (($app.image | default dict).pullSecret | default false)) "false" }}
{{- $imagePullSecret := ternary "" (printf "%s-registry" $namespace) $customRepo }}
{{- if and $customRepo $pullSecretEnabled }}
{{-   if not $env.dopplerConfig }}{{ fail (printf "app %s sets image.pullSecret without dopplerConfig" $appName) }}{{ end }}
{{-   $imagePullSecret = printf "%s-ghcr" $namespace }}
{{- end }}

{{- /* ── Istio routing config (app-level overrides) ────────────── */}}
{{- $istioSpec     := $app.istio | default dict }}
{{- $gatewayRef    := $istioSpec.gateway | default "istio-system/maklab-gateway" }}
{{- $retryAttempts := $istioSpec.retryAttempts | default 3 }}
{{- $retryTimeout  := $istioSpec.retryTimeout | default "5s" }}
{{- $requestTimeout := $istioSpec.requestTimeout | default "30s" }}

{{- if $createNamespace }}
---
apiVersion: v1
kind: Namespace
metadata:
  name: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
    istio.io/dataplane-mode: ambient
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* ServiceAccount + Registry Secret                              */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ $namespace }}-sa
  namespace: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456:role/ecr-readonly-access-allrepos
{{- if $imagePullSecret }}
secrets:
  - name: {{ $imagePullSecret }}
{{- end }}

{{- if not $customRepo }}
---
apiVersion: v1
kind: Secret
metadata:
  name: {{ $namespace }}-registry
  namespace: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456:role/ecr-readonly-access-allrepos
type: kubernetes.io/dockercfg
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* ExternalSecret — pulls from Doppler via ClusterSecretStore    */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- if $env.dopplerConfig }}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ $namespace }}-vars
  namespace: {{ $namespace }}
  annotations:
      argocd.argoproj.io/sync-wave: "-1"
spec:
  secretStoreRef:
    kind: ClusterSecretStore
    name: doppler-{{ $env.dopplerConfig | replace "_" "-" }}
  refreshInterval: 24h
  target:
    name: {{ $namespace }}-vars
  dataFrom:
    - find:
        name:
          regexp: {{ $env.dopplerKeysRegexp | default ".*" | quote }}
{{- end }}

{{- if and $customRepo $pullSecretEnabled }}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ $namespace }}-ghcr
  namespace: {{ $namespace }}
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
spec:
  secretStoreRef:
    kind: ClusterSecretStore
    name: doppler-{{ $env.dopplerConfig | replace "_" "-" }}
  refreshInterval: 24h
  target:
    name: {{ $namespace }}-ghcr
    creationPolicy: Owner
    template:
      type: kubernetes.io/dockerconfigjson
      data:
        .dockerconfigjson: "{{`{{ .dockerconfig | toString }}`}}"
  data:
    - secretKey: dockerconfig
      remoteRef:
        key: GHCR_DOCKERCONFIG
{{- end }}

{{- /* ── Cluster access for a console host (OKT-159 / DEV-36) ────── */}}
{{- $clusterAdminOn := and $clusterAdmin (not $isPreview) (eq $envName "production") }}
{{- $clusterReadOn  := and $clusterReadRole (not $isPreview) (not $clusterAdminOn) }}
{{- if $clusterAdminOn }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ $namespace }}-admin
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
roleRef:
  kind: ClusterRole
  name: cluster-admin
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: {{ $namespace }}-sa
    namespace: {{ $namespace }}
{{- else if $clusterReadOn }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ $namespace }}-read
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
rules:
  # `get` serves the console's single-object reads; `list`/`watch` the reflectors.
  - apiGroups: [""]
    resources: [pods, services, nodes, configmaps, persistentvolumeclaims]
    verbs: [get, list, watch]
  - apiGroups: [""]
    resources: [secrets]
    verbs: [get, list, watch]
  - apiGroups: [""]
    resources: [pods/log]
    verbs: [get]
  - apiGroups: [apps]
    resources: [deployments, statefulsets, daemonsets, replicasets]
    verbs: [get, list, watch]
  - apiGroups: [batch]
    resources: [jobs, cronjobs]
    verbs: [get, list, watch]
  - apiGroups: [networking.k8s.io]
    resources: [ingresses]
    verbs: [get, list, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ $namespace }}-read
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
roleRef:
  kind: ClusterRole
  name: {{ $namespace }}-read
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: {{ $namespace }}-sa
    namespace: {{ $namespace }}
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* Database Resources (conditional on enable_db)                  */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- $dbSpec := $app.enable_db }}
{{- if $dbSpec }}
{{- $dbType := $dbSpec.type | default "postgres" }}
{{- $dbDeployment := $dbSpec.deployment | default "db" }}
{{- $dbVersion := $dbSpec.version | default "17" }}
{{- $dbStorage := $dbSpec.storage | default "10Gi" }}
{{- $dbStorageClass := $dbSpec.storageClass | default $storageClass }}
{{- $isCluster := eq $dbDeployment "cluster" }}
{{- $dbScaling := dict }}
{{- if kindIs "map" $enableScaling }}
{{-   $dbScaling = $enableScaling.db | default dict }}
{{- end }}
{{- $dbName := printf "%s-%s-db" $kebabName $envName }}

{{- if eq $dbType "postgres" }}
---
apiVersion: stackgres.io/v1
kind: SGCluster
metadata:
  name: {{ $dbName }}
  namespace: {{ $namespace }}
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
spec:
  {{- if $isCluster }}
  instances: {{ $dbScaling.minInstances | default 2 }}
  autoscaling:
    mode: horizontal
    minInstances: {{ $dbScaling.minInstances | default 2 }}
    maxInstances: {{ $dbScaling.maxInstances | default 6 }}
    horizontal:
      replicasConnectionsUsageTarget: "0.5"
  {{- else }}
  instances: 1
  {{- end }}
  postgres:
    version: {{ $dbVersion | quote }}
  pods:
    disableConnectionPooling: false
    disableMetricsExporter: false
    persistentVolume:
      storageClass: {{ $dbStorageClass | quote }}
      size: {{ $dbStorage | quote }}
  configurations:
    sgPoolingConfig: |
      connections:
        max: 200
        default: 5
{{- end }}
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* Deployment                                                     */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ $kebabName }}-{{ $envName }}
  namespace: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
spec:
  replicas: {{ $svcReplicas }}
  revisionHistoryLimit: 3
  selector:
    matchLabels:
      app: {{ $appName }}
      env: {{ $envName }}
  template:
    metadata:
      labels:
        app: {{ $appName }}
        env: {{ $envName }}
    spec:
      nodeSelector:
        intent: apps
      serviceAccountName: {{ $namespace }}-sa
{{- if $clusterReadOn }}
      # The pod's own projected ServiceAccount token is the console's identity.
      automountServiceAccountToken: true
{{- end }}
{{- if $imagePullSecret }}
      imagePullSecrets:
        - name: {{ $imagePullSecret }}
{{- end }}
      {{- with $svc.podSecurityContext }}
      securityContext:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      containers:
        - name: {{ $appName }}
          image: {{ $imageRepo }}:{{ $tag }}
          imagePullPolicy: Always
          {{- with $svc.containerSecurityContext }}
          securityContext:
            {{- toYaml . | nindent 12 }}
          {{- end }}
          {{- with $svc.args }}
          args: {{ toYaml . | nindent 12 }}
          {{- end }}
          ports:
          - containerPort: {{ $svc.port }}
          resources:
            requests:
              memory: {{ $svc.resourceRequests.memory }}
              cpu: {{ $svc.resourceRequests.cpu }}
          {{- with $svc.resourceLimits }}
            limits:
              {{- toYaml . | nindent 14 }}
          {{- end }}
          {{- /* A console that reads the journal needs no Doppler values; setting
                 service.envFrom=false keeps engine secrets out of a web-facing process.
                 A console that renders the engine's policy is the exception: it needs
                 the engine's bearer token to call caps_status, so name that single key
                 here. Nothing else from the app's ExternalSecret reaches this process. */}}
          {{- if not (and (hasKey $svc "envFrom") (eq (toString $svc.envFrom) "false")) }}
          envFrom:
          - secretRef:
              name: {{ $namespace }}-vars
          {{- end }}
          {{- /* Plain env for this container: the app-wide list, with any
                 per-environment value applied by name. An environment that
                 names something here and not in the shared list gets it too,
                 which is how a control stays off everywhere it is not wanted:
                 absent means off. */}}
          {{- $svcEnv := $svc.secretEnv | default list }}
          {{- $plainEnv := $env.env | default dict }}
          {{- /* Which data source the app renders: a preview and any non-production
                 environment serve the app's seeded fixtures, because neither holds a
                 credential for a real cluster; production reads the cluster it runs in.
                 `service.dataMode` names the variable that selects between them, and a
                 value set there by hand wins over the default. */}}
          {{- $dataMode := ternary "fixtures" "live" (or $isPreview (ne $envName "production")) }}
          {{- $dataModeVar := $svc.dataMode | default "" }}
          {{- if or $svcEnv (gt (len $plainEnv) 0) $dataModeVar }}
          env:
          {{- range $svcEnv }}
          - name: {{ . }}
            valueFrom:
              secretKeyRef:
                name: {{ $namespace }}-vars
                key: {{ . }}
                optional: true
          {{- end }}
          {{- if and $dataModeVar (not (hasKey $plainEnv $dataModeVar)) }}
          - name: {{ $dataModeVar }}
            value: {{ $dataMode | quote }}
          {{- end }}
          {{- range $k, $v := $plainEnv }}
          - name: {{ $k }}
            value: {{ $v | quote }}
          {{- end }}
          {{- end }}
          {{- if or (and $svc.storage $svc.storage.size) $svc.extraVolumeMounts }}
          volumeMounts:
          {{- if and $svc.storage $svc.storage.size }}
          - name: data
            mountPath: /data
            {{- if $svc.storage.readOnly }}
            readOnly: true
            {{- end }}
          {{- end }}
          {{- with $svc.extraVolumeMounts }}
          {{- toYaml . | nindent 10 }}
          {{- end }}
          {{- end }}
          {{- range $svc.extraContainers }}
        - name: {{ .name }}
          {{- /* imageTag: same runs a second binary from the service's own
                 image, so a companion container tracks the image tag already
                 pinned for the environment instead of repeating it here. */}}
          {{- if and .imageTag (eq (toString .imageTag) "same") }}
          image: {{ $imageRepo }}:{{ $tag }}
          {{- else }}
          image: {{ .image }}
          {{- end }}
          {{- with .command }}
          command: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- with .args }}
          args: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- if .envFromVars }}
          envFrom:
          - secretRef:
              name: {{ $namespace }}-vars
          {{- end }}
          {{- /* Resolve this container's env: the shared list, with any
                 per-environment override applied by name (an environment that
                 publishes the listener swaps a loopback bind for a pod one),
                 then the named secret keys appended as optional refs. Keys and
                 order of the shared list are preserved, so an environment with
                 no overrides renders the list exactly as written. */}}
          {{- $overrides := dict }}
          {{- $secretEnv := list }}
          {{- if and $sidecar.container (eq (toString $sidecar.container) (toString .name)) }}
          {{- $overrides = $sidecar.env | default dict }}
          {{- $secretEnv = $sidecar.secretEnv | default list }}
          {{- end }}
          {{- $cenv := list }}
          {{- $cenvNames := list }}
          {{- range .env }}
          {{- $item := deepCopy . }}
          {{- if hasKey $overrides $item.name }}
          {{- $item = set $item "value" (index $overrides $item.name) }}
          {{- end }}
          {{- $cenv = append $cenv $item }}
          {{- $cenvNames = append $cenvNames $item.name }}
          {{- end }}
          {{- range $name := keys $overrides | sortAlpha }}
          {{- if not (has $name $cenvNames) }}
          {{- $cenv = append $cenv (dict "name" $name "value" (index $overrides $name)) }}
          {{- end }}
          {{- end }}
          {{- range $secretEnv }}
          {{- $cenv = append $cenv (dict "name" . "valueFrom" (dict "secretKeyRef" (dict "name" (printf "%s-vars" $namespace) "key" . "optional" true))) }}
          {{- end }}
          {{- with $cenv }}
          env: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- with .ports }}
          ports: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- with .securityContext }}
          securityContext: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- with .resources }}
          resources: {{ toYaml . | nindent 12 }}
          {{- end }}
          {{- if or (and $svc.storage $svc.storage.size) .volumeMounts }}
          volumeMounts:
          {{- if and $svc.storage $svc.storage.size }}
          - name: data
            mountPath: /data
          {{- end }}
          {{- with .volumeMounts }}
          {{- toYaml . | nindent 12 }}
          {{- end }}
          {{- end }}
          {{- end }}
      {{- if or (and $svc.storage $svc.storage.size) $svc.extraVolumes }}
      volumes:
      {{- if and $svc.storage $svc.storage.size }}
      - name: data
        persistentVolumeClaim:
          claimName: {{ $namespace }}-pvc
      {{- end }}
      {{- with $svc.extraVolumes }}
      {{- toYaml . | nindent 6 }}
      {{- end }}
      {{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* Service                                                        */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ $kebabName }}-{{ $envName }}
  namespace: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
spec:
  selector:
    app: {{ $appName }}
    env: {{ $envName }}
  ports:
  - name: http
    protocol: TCP
    port: 80
    targetPort: {{ $svc.port }}
{{- if $sidecar.port }}
  {{- /* Additional Service port for the sidecar listener this environment
         publishes. Named so the caller can address it independently of the
         console port above. */}}
  - name: {{ $sidecar.portName | default "sidecar" }}
    protocol: TCP
    port: {{ $sidecar.port }}
    targetPort: {{ $sidecar.port }}
{{- end }}
  type: {{ ternary "ClusterIP" "NodePort" $enableIstio }}
{{- if $sidecar.port }}
{{- include "app.networkPolicy" (dict "appName" $appName "envName" $envName "namespace" $namespace "sidecarPort" ($sidecar.port | int) "servicePort" ($svc.port | int) "fromNamespaces" ($sidecar.fromNamespaces | default list)) }}
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* VirtualService — Istio routing (replaces ALB Ingress)           */}}
{{- /* Conditional on enable_domain AND enable_istio                   */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- if and $enableDomain $enableIstio }}
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: {{ $namespace }}-vs
  namespace: {{ $namespace }}
  labels:
    app: {{ $appName }}
    env: {{ $envName }}
spec:
  hosts:
    - {{ $fullDomain | quote }}
  gateways:
    - {{ $gatewayRef }}
  http:
    - timeout: {{ $requestTimeout }}
      retries:
        attempts: {{ $retryAttempts }}
        perTryTimeout: {{ $retryTimeout }}
        retryOn: gateway-error,connect-failure,retriable-4xx
      route:
        - destination:
            host: {{ $kebabName }}-{{ $envName }}.{{ $namespace }}.svc.cluster.local
            port:
              number: 80
{{- end }}

{{- /* enable_private is no longer rendered here. The per-host Cloudflare Access
       DENY for openkite (and any future `enable_private: true` app in this chart)
       is emitted by the istio umbrella chart's `privateHosts` list, which ArgoCD
       actually applies (its Application's destination is `istio-system`). Emitting
       from this chart placed the policy in `istio-system` while the Application's
       destination is the app namespace, so ArgoCD reported OutOfSync on exactly
       this resource and never created it (OKT-147). The Cloudflare Access JWT is
       validated by the istio RequestAuthentication, which is unchanged. */}}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* HPA (conditional on enable_scaling)                            */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- if $enableScaling }}
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: {{ $namespace }}-hpa
  namespace: {{ $namespace }}
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: {{ $kebabName }}-{{ $envName }}
  minReplicas: {{ $hpa.minReplicas | default $svcReplicas }}
  maxReplicas: {{ $hpa.maxReplicas }}
  metrics:
  - type: Resource
    resource:
      name: cpu
      target:
        type: Utilization
        averageUtilization: 75
  - type: Resource
    resource:
      name: memory
      target:
        type: Utilization
        averageUtilization: 75
{{- end }}

{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- /* PVC (conditional on storage.size existing)                     */}}
{{- /* ═════════════════════════════════════════════════════════════ */}}
{{- if and $svc.storage $svc.storage.size }}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: {{ $namespace }}-pvc
  namespace: {{ $namespace }}
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: {{ $svc.storage.size }}
  storageClassName: {{ $storageClass }}
{{- end }}

{{- end }} {{- /* if env enabled */}}
{{- end }} {{- /* range environments */}}
{{- end }} {{- /* define app.manifests */}}
