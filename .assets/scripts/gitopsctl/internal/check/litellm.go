package check

import (
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// LiteLLM fails in ways the chart renderer cannot see: a duplicated model_name
// crashes the router on boot, litellm_params written as a list crashes with
// "list has no items()", and an api_base on the dead 4524 port renders fine and
// only fails at request time. The migration Job is a separate landmine: upstream
// prisma_migration.py leaks memory and OOMKills the pod after migrations finish
// (256Mi through 4Gi all exit 137), so it must stay disabled.
const (
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorReset  = "\033[0m"
)

// Reporter accumulates gate output and keeps the script's ✓/⚠/✗ vocabulary.
type Reporter struct {
	Out      io.Writer
	Color    bool
	Failures int
	Warnings int
}

func (r *Reporter) paint(color, text string) string {
	if !r.Color {
		return text
	}
	return color + text + colorReset
}

func (r *Reporter) Fail(msg string) {
	fmt.Fprintf(r.Out, "  %s: %s\n", r.paint(colorRed, "✗ FAIL"), msg)
	r.Failures++
}

func (r *Reporter) Warn(msg string) {
	fmt.Fprintf(r.Out, "  %s: %s\n", r.paint(colorYellow, "⚠ WARN"), msg)
	r.Warnings++
}

func (r *Reporter) OK(msg string) {
	fmt.Fprintf(r.Out, "  %s %s\n", r.paint(colorGreen, "✓"), msg)
}

// Section prints a heading; the script grouped its output the same way.
func (r *Reporter) Section(title string) {
	fmt.Fprintf(r.Out, "\n%s\n", r.paint(colorGreen, "── "+title))
}

// AnalyseConfig runs validations 1-6 plus the claude-proxy rpm hint against a
// parsed LiteLLM config.yaml.
func AnalyseConfig(config map[string]any, r *Reporter) {
	modelList := asList(config["model_list"])
	names := make([]string, 0, len(modelList))
	counts := map[string]int{}
	order := []string{}
	for _, item := range modelList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := fmt.Sprint(m["model_name"])
		names = append(names, name)
		if counts[name] == 0 {
			order = append(order, name)
		}
		counts[name]++
	}

	// 1 — a duplicated model_name crashes the router's model registry.
	dupes := 0
	for _, name := range order {
		if counts[name] > 1 {
			r.Fail(fmt.Sprintf("Duplicate model_name '%s' appears %d times — causes LiteLLM list/dict crash", name, counts[name]))
			dupes++
		}
	}
	if dupes == 0 {
		r.OK(fmt.Sprintf("No duplicate model_names in %d entries", len(modelList)))
	}

	// 2 — litellm_params must be a mapping.
	listParams := false
	for _, item := range modelList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := fmt.Sprint(m["model_name"])
		switch params := m["litellm_params"].(type) {
		case map[string]any:
		case []any:
			listParams = true
			r.Fail(fmt.Sprintf("model '%s': litellm_params is a LIST (should be dict) — causes 'list has no items()' crash", name))
		default:
			r.Fail(fmt.Sprintf("model '%s': litellm_params is %T (should be dict)", name, params))
		}
	}
	if !listParams {
		r.OK("All litellm_params are dicts")
	}

	for _, item := range modelList {
		m, _ := item.(map[string]any)
		params, _ := m["litellm_params"].(map[string]any)
		name := fmt.Sprint(m["model_name"])
		// 3 — port 4524 is dead: nothing listens there any more.
		if strings.Contains(fmt.Sprint(params["api_base"]), "4524") {
			r.Fail(fmt.Sprintf("model '%s': api_base references port 4524 (dead port, nothing listens)", name))
		}
		// 4 — 'dummy' keys do not authenticate against claude-proxy.
		if fmt.Sprint(params["api_key"]) == "dummy" {
			r.Fail(fmt.Sprintf("model '%s': api_key is 'dummy' (auth mismatch with claude-proxy)", name))
		}
	}

	// 5 — a fallback that names an unknown model fails only under load.
	known := map[string]bool{}
	for _, name := range names {
		known[name] = true
	}
	fallbacks := asList(config["fallbacks"])
	for _, entry := range fallbacks {
		fb, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		for src, rawTargets := range fb {
			if !known[src] {
				r.Fail(fmt.Sprintf("Fallback source '%s' not found in model_list", src))
			}
			for _, target := range asList(rawTargets) {
				tgt := fmt.Sprint(target)
				if !known[tgt] {
					r.Fail(fmt.Sprintf("Fallback target '%s' (from '%s') not found in model_list", tgt, src))
				}
			}
		}
	}
	if len(fallbacks) > 0 {
		r.OK(fmt.Sprintf("All fallback references valid (%d chains)", len(fallbacks)))
	}

	// 6 — without cooldown/retry settings one rate-limited model thrashes.
	if router, ok := config["router_settings"].(map[string]any); ok && len(router) > 0 {
		r.OK(fmt.Sprintf("router_settings: cooldown=%v, retries=%v, allowed_fails=%v, timeout=%v",
			valueOr(router, "cooldown_time", "NOT SET"), valueOr(router, "num_retries", "NOT SET"),
			valueOr(router, "allowed_fails", "NOT SET"), valueOr(router, "request_timeout", "NOT SET")))
	} else {
		r.Warn("No router_settings — no cooldown/retry config (rate-limit thrashing risk)")
	}

	// Bonus: Claude Pro is rate limited, so the proxy models need an rpm.
	for _, item := range modelList {
		m, _ := item.(map[string]any)
		params, _ := m["litellm_params"].(map[string]any)
		name := fmt.Sprint(m["model_name"])
		if !strings.Contains(fmt.Sprint(params["api_base"]), "claude-proxy") {
			continue
		}
		if rpm, ok := params["rpm"]; ok && fmt.Sprint(rpm) != "" && fmt.Sprint(rpm) != "0" {
			r.OK(fmt.Sprintf("model '%s': rpm=%v (rate-limited)", name, rpm))
		} else {
			r.Warn(fmt.Sprintf("model '%s': no rpm set (no rate limiting on Claude Pro)", name))
		}
	}
}

func valueOr(m map[string]any, key, fallback string) any {
	if v, ok := m[key]; ok && v != nil {
		return v
	}
	return fallback
}

func asList(node any) []any {
	if list, ok := node.([]any); ok {
		return list
	}
	return nil
}

// FindLiteLLMConfigMap picks the ConfigMap whose data carries the router config.
func FindLiteLLMConfigMap(docs []map[string]any) (map[string]any, map[string]any) {
	for _, doc := range docs {
		if doc["kind"] != "ConfigMap" {
			continue
		}
		name := stringField(digMap(doc, "metadata"), "name", "")
		data, _ := doc["data"].(map[string]any)
		body, _ := data["config.yaml"].(string)
		if strings.Contains(name, "-litellm-") && strings.Contains(body, "model_list") {
			return doc, data
		}
	}
	return nil, nil
}

// ExecuteLitellmConfig is the `check litellm-config` entry point: it reads the
// rendered stream, extracts the router ConfigMap, and checks both the values-level
// migration-Job rule and the rendered config.
func ExecuteLitellmConfig(args []string) int {
	rendered := ""
	valuesPath := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--rendered" || a == "-rendered":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "check litellm-config: --rendered needs a path or -")
				return 2
			}
			rendered = args[i+1]
			i++
		case strings.HasPrefix(a, "--rendered="):
			rendered = strings.TrimPrefix(a, "--rendered=")
		case a == "--values" || a == "-values":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "check litellm-config: --values needs a path")
				return 2
			}
			valuesPath = args[i+1]
			i++
		case strings.HasPrefix(a, "--values="):
			valuesPath = strings.TrimPrefix(a, "--values=")
		}
	}
	if rendered == "" {
		fmt.Fprintln(os.Stderr, "check litellm-config: --rendered FILE|- is required (pipe `helm template` into it)")
		return 2
	}

	var stream io.Reader = os.Stdin
	if rendered != "-" {
		fh, err := os.Open(rendered)
		if err != nil {
			fmt.Fprintf(os.Stderr, "::error::cannot read %s: %v\n", rendered, err)
			return 2
		}
		defer fh.Close()
		stream = fh
	}
	docs, err := LoadRenderedDocs(stream)
	if err != nil {
		fmt.Fprintf(os.Stderr, "::error::cannot parse rendered output: %v\n", err)
		return 2
	}

	r := &Reporter{Out: os.Stdout, Color: stdoutIsTTY()}

	// Validation 7 — values-level, so it runs whether or not a ConfigMap renders.
	if valuesPath == "" {
		if root, err := RepoRoot(); err == nil {
			valuesPath = root + "/services/helm/openagent/values/litellm.yaml"
		}
	}
	r.Section("Validation 7: prisma-migration Job disabled (upstream leak)")
	if body, err := os.ReadFile(valuesPath); err == nil {
		var values map[string]any
		if err := yaml.Unmarshal(body, &values); err == nil {
			enabled := digMap(values, "litellm", "migrationJob")["enabled"]
			if fmt.Sprint(enabled) == "false" {
				r.OK("litellm.migrationJob.enabled = false (correct)")
			} else {
				r.Fail(fmt.Sprintf("litellm.migrationJob.enabled = '%v' (must be false — see #148)", enabled))
			}
		}
	} else {
		r.Warn(fmt.Sprintf("cannot read %s — migration-Job rule not evaluated", valuesPath))
	}

	configMap, data := FindLiteLLMConfigMap(docs)
	if configMap == nil {
		fmt.Fprintf(os.Stderr, "::error::No LiteLLM ConfigMap found in rendered output\n")
		return 1
	}
	configText, _ := data["config.yaml"].(string)
	if configText == "" {
		fmt.Fprintf(os.Stderr, "::error::ConfigMap has no config.yaml key\n")
		return 1
	}
	r.Section("Extracting LiteLLM ConfigMap")
	fmt.Printf("ConfigMap: %s\n", stringField(digMap(configMap, "metadata"), "name", ""))
	fmt.Printf("Config size: %d bytes\n", len(configText))

	var config map[string]any
	if err := yaml.Unmarshal([]byte(configText), &config); err != nil {
		fmt.Fprintf(os.Stderr, "::error::cannot parse config.yaml from ConfigMap: %v\n", err)
		return 1
	}
	r.Section("Running validations")
	AnalyseConfig(config, r)

	fmt.Fprintln(os.Stdout)
	if r.Failures > 0 {
		fmt.Fprintln(os.Stdout, r.paint(colorRed, fmt.Sprintf("%d FAILURE(S)", r.Failures)))
	} else {
		fmt.Fprintln(os.Stdout, r.paint(colorGreen, "All validations passed"))
	}
	if r.Warnings > 0 {
		fmt.Fprintln(os.Stdout, r.paint(colorYellow, fmt.Sprintf("%d WARNING(S)", r.Warnings)))
	}
	if r.Failures > 0 {
		fmt.Fprintln(os.Stdout, r.paint(colorRed, "✗ LiteLLM ConfigMap validation failed — fix before deploying"))
		return 1
	}
	fmt.Fprintln(os.Stdout, r.paint(colorGreen, "✓ LiteLLM ConfigMap validation passed"))
	return 0
}

// stdoutIsTTY keeps ANSI out of CI logs, which render the escapes raw.
func stdoutIsTTY() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
