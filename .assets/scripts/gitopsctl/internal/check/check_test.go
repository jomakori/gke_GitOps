package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckChart(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".pre-commit-config.yaml"), "repos: []\n")
	chart := filepath.Join(root, "services/helm/demo")
	write(t, filepath.Join(chart, "Chart.yaml"), `apiVersion: v2
name: demo
dependencies:
  - name: stackgres-operator
    version: 1.0.0
    condition: stackgresOperator.enabled
`)
	write(t, filepath.Join(chart, "values.yaml"), `stackgresOperator:
  enabled: true
stackgres-operator:
  createAdminSecret: true
routedByTemplate: true
deadKey: 1
`)
	write(t, filepath.Join(chart, "templates/cm.yaml"), "data:\n  x: {{ .Values.routedByTemplate }}\n")

	problems := CheckChart(chart, root)
	if len(problems) != 2 {
		t.Fatalf("want 2 problems, got %d: %v", len(problems), problems)
	}
	if !strings.Contains(problems[0], "condition:") || !strings.Contains(problems[0], "'stackgresOperator'") {
		t.Errorf("first problem should name the condition root: %s", problems[0])
	}
	if !strings.Contains(problems[1], "'deadKey'") {
		t.Errorf("second problem should name the dead key: %s", problems[1])
	}
}

func TestCheckChartScansOverlayValues(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".pre-commit-config.yaml"), "repos: []\n")
	chart := filepath.Join(root, "services/helm/demo")
	write(t, filepath.Join(chart, "Chart.yaml"), `apiVersion: v2
name: demo
dependencies:
  - name: stackgres-operator
    version: 1.0.0
`)
	write(t, filepath.Join(chart, "values.yaml"), "stackgres-operator:\n  createAdminSecret: true\n")
	write(t, filepath.Join(chart, "values/litellm.yaml"), "stackgres-operator:\n  enabled: true\n")
	write(t, filepath.Join(chart, "values/dead.yaml"), "deadOverlayKey: 1\n")

	problems := CheckChart(chart, root)
	if len(problems) != 1 {
		t.Fatalf("want 1 problem, got %d: %v", len(problems), problems)
	}
	if !strings.Contains(problems[0], "values/dead.yaml") || !strings.Contains(problems[0], "'deadOverlayKey'") {
		t.Errorf("problem should name the overlay file and key: %s", problems[0])
	}
}

func TestFindChainViolations(t *testing.T) {
	body := `hermes-agent:
  config:
    plugins:
      entries:
        omo:
          settings:
            chains:
              default:
                - litellm/claude-sonnet-5
                - litellm/claude-haiku-4-5
                - litellm/deepseek-v4-flash-direct
              good:
                - litellm/glm-5
                - litellm/deepseek-v4-flash-direct
            categories:
              deep:
                - litellm/claude-opus-4-7
                - litellm/deepseek-v4-direct
`
	ladders, err := readLadders(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(ladders) != 3 {
		t.Fatalf("want 3 ladders, got %d: %+v", len(ladders), ladders)
	}
	violations := FindChainViolations(ladders)
	// claude-sonnet-5 -> claude-haiku-4-5 share the claude-proxy layer; the other
	// ladders hop across layers.
	if len(violations) != 1 || !strings.Contains(violations[0], "chains.default") {
		t.Fatalf("want exactly the chains.default violation, got %v", violations)
	}
}

func TestFindShortLadders(t *testing.T) {
	body := `hermes-agent:
  config:
    plugins:
      entries:
        omo:
          settings:
            chains:
              two_rungs:
                - litellm/claude-haiku-4-5
                - litellm/deepseek-v4-flash-direct
              one_proxy_three_aliases:
                - litellm/claude-opus-5
                - litellm/claude-sonnet-5
                - litellm/claude-haiku-4-5
              full_walk:
                - litellm/claude-sonnet-5
                - litellm/deepseek-v4-flash-go
                - litellm/deepseek-v4-flash-direct
            categories:
              quick:
                - litellm/qwen3.6-35b-local
                - litellm/claude-haiku-4-5
                - litellm/deepseek-v4-flash-go
                - litellm/deepseek-v4-flash-direct
`
	ladders, err := readLadders(body)
	if err != nil {
		t.Fatal(err)
	}
	short := FindShortLadders(ladders)
	if len(short) != 2 {
		t.Fatalf("want the two short ladders, got %v", short)
	}
	joined := strings.Join(short, "\n")
	if !strings.Contains(joined, "chains.two_rungs") || !strings.Contains(joined, "chains.one_proxy_three_aliases") {
		t.Fatalf("short report should name both offenders: %v", short)
	}
	if strings.Contains(joined, "full_walk") || strings.Contains(joined, "categories.quick") {
		t.Fatalf("compliant ladders must not be reported: %v", short)
	}
}

func TestLayersOfCountsEachProviderOnce(t *testing.T) {
	layers := LayersOf([]string{"litellm/claude-opus-5", "litellm/claude-sonnet-5", "litellm/deepseek-v4-flash-go"})
	if len(layers) != 2 || layers[0] != "claude-proxy" || layers[1] != "opencode-go" {
		t.Fatalf("want claude-proxy -> opencode-go, got %v", layers)
	}
}

func TestFindMisorderedLadders(t *testing.T) {
	body := `hermes-agent:
  config:
    plugins:
      entries:
        omo:
          settings:
            chains:
              direct_in_front:
                - litellm/deepseek-v4-flash-direct
                - litellm/deepseek-v4-flash-go
                - litellm/claude-haiku-4-5
              direct_mid_ladder:
                - litellm/claude-sonnet-5
                - litellm/deepseek-v4-flash-direct
                - litellm/deepseek-v4-flash-go
                - litellm/deepseek-v4-flash-direct
              local_only_head:
                - litellm/qwen3.6-35b-local
                - litellm/gemini-2.5-pro
                - litellm/deepseek-v4-flash-direct
              canonical:
                - litellm/deepseek-v4-flash-go
                - litellm/claude-haiku-4-5
                - litellm/deepseek-v4-flash-direct
`
	ladders, err := readLadders(body)
	if err != nil {
		t.Fatal(err)
	}
	misordered := FindMisorderedLadders(ladders)
	if len(misordered) != 3 {
		t.Fatalf("want the three misordered ladders, got %v", misordered)
	}
	joined := strings.Join(misordered, "\n")
	for _, want := range []string{"chains.direct_in_front: opens on", "chains.direct_mid_ladder: ends on", "chains.local_only_head: starts"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, misordered)
		}
	}
	if strings.Contains(joined, "canonical") {
		t.Fatalf("canonical ladder must pass: %v", misordered)
	}
}

func TestAnalyseWorkloads(t *testing.T) {
	manifest := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
spec:
  replicas: 2
  template:
    metadata:
      labels:
        app: api
    spec:
      containers:
        - name: app
          image: x
---
apiVersion: v1
kind: Service
metadata:
  name: api
`
	docs, err := LoadRenderedDocs(strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	findings, notes, stats := AnalyseWorkloads(docs, "render.yaml")
	if len(notes) != 0 {
		t.Errorf("unexpected notes: %v", notes)
	}
	// 3 resource gaps + 2 probe gaps + 1 missing PDB.
	if len(findings) != 6 {
		t.Fatalf("want 6 findings, got %d: %v", len(findings), findings)
	}
	if stats.Workloads != 1 || stats.Containers != 1 || stats.PDB != 1 {
		t.Errorf("stats = %+v", stats)
	}

	// A PDB whose selector covers the pod labels silences the PDB finding.
	withPDB := manifest + `---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: api
  namespace: shop
spec:
  selector:
    matchLabels:
      app: api
`
	docs, err = LoadRenderedDocs(strings.NewReader(withPDB))
	if err != nil {
		t.Fatal(err)
	}
	findings, _, stats = AnalyseWorkloads(docs, "render.yaml")
	if len(findings) != 5 || stats.PDB != 0 {
		t.Fatalf("with a matching PDB want 5 findings and 0 PDB gaps, got %d (%+v)", len(findings), stats)
	}

	// The exemption annotation is visible, not silent.
	exempt := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: flusher
  namespace: shop
  annotations:
    gitops.maklab/policy-exempt: one-shot sidecar
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: flush
`
	docs, err = LoadRenderedDocs(strings.NewReader(exempt))
	if err != nil {
		t.Fatal(err)
	}
	findings, notes, stats = AnalyseWorkloads(docs, "render.yaml")
	if len(findings) != 0 || len(notes) != 1 || stats.Exempt != 1 {
		t.Fatalf("exempt workload: findings=%v notes=%v stats=%+v", findings, notes, stats)
	}
}

func TestAnalyseConfig(t *testing.T) {
	bad := map[string]any{
		"model_list": []any{
			map[string]any{"model_name": "claude", "litellm_params": map[string]any{"api_base": "http://x:4524", "api_key": "dummy"}},
			map[string]any{"model_name": "claude", "litellm_params": []any{"oops"}},
		},
		"fallbacks": []any{
			map[string]any{"claude": []any{"ghost"}},
		},
	}
	var out strings.Builder
	r := &Reporter{Out: &out}
	AnalyseConfig(bad, r)
	// duplicate name, list params, 4524, dummy key, unknown fallback target,
	// missing router_settings.
	if r.Failures != 5 || r.Warnings != 1 {
		t.Fatalf("want 5 failures / 1 warning, got %d / %d\n%s", r.Failures, r.Warnings, out.String())
	}

	good := map[string]any{
		"model_list": []any{
			map[string]any{"model_name": "a", "litellm_params": map[string]any{"api_base": "http://claude-proxy:4000", "api_key": "sk-x", "rpm": 30}},
			map[string]any{"model_name": "b", "litellm_params": map[string]any{}},
		},
		"fallbacks":       []any{map[string]any{"a": []any{"b"}}},
		"router_settings": map[string]any{"cooldown_time": 30, "num_retries": 2, "allowed_fails": 3, "request_timeout": 600},
	}
	out.Reset()
	r = &Reporter{Out: &out}
	AnalyseConfig(good, r)
	if r.Failures != 0 || r.Warnings != 0 {
		t.Fatalf("clean config should pass, got %d failures / %d warnings\n%s", r.Failures, r.Warnings, out.String())
	}
}

func TestFindLiteLLMConfigMap(t *testing.T) {
	rendered := `apiVersion: v1
kind: ConfigMap
metadata:
  name: release-litellm-config
data:
  config.yaml: |
    model_list:
      - model_name: a
        litellm_params:
          model: openai/a
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: unrelated
data:
  other: x
`
	docs, err := LoadRenderedDocs(strings.NewReader(rendered))
	if err != nil {
		t.Fatal(err)
	}
	configMap, data := FindLiteLLMConfigMap(docs)
	if configMap == nil {
		t.Fatal("no ConfigMap found")
	}
	if !strings.Contains(data["config.yaml"].(string), "model_list") {
		t.Errorf("unexpected config body: %v", data["config.yaml"])
	}
}
