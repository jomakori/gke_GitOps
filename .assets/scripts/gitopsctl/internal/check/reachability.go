package check

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// A top-level values key only reaches a subchart when it matches that
// dependency's name or alias. Anything else is read by one of the chart's own
// templates or is dead config that renders, lints and validates clean.
//
// The incident: services/helm/postgres-operator carried ~65 lines under
// `stackgresOperator:` while the dependency is `stackgres-operator` with no
// alias. Only the `condition:` read that spelling, so createAdminSecret,
// extensions.cache and grafana.autoEmbed silently never applied — visible only by
// diffing the live SGConfig against upstream defaults.
var (
	valuesRef    = regexp.MustCompile(`\.Values\.([A-Za-z_][A-Za-z0-9_]*)`)
	topLevelKey  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.\-]*):`)
	depFieldLine = regexp.MustCompile(`^(name|alias|condition):\s*(.+?)\s*$`)
)

// allowedAlways are keys Helm/sprig or a subchart consume without a template
// mentioning them.
var allowedAlways = map[string]bool{"global": true, "nameOverride": true, "fullnameOverride": true}

// chartDirs returns the explicit dirs, or every chart in the repo.
func chartDirs(explicit []string) ([]string, error) {
	if len(explicit) > 0 {
		return explicit, nil
	}
	root, err := RepoRoot()
	if err != nil {
		return nil, err
	}
	found := []string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "charts" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "Chart.yaml" {
			found = append(found, filepath.Dir(path))
		}
		return nil
	})
	sort.Strings(found)
	return found, err
}

// templateRefs collects every `.Values.<key>` a chart's own templates read.
func templateRefs(chartDir string) map[string]bool {
	refs := map[string]bool{}
	dir := filepath.Join(chartDir, "templates")
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch filepath.Ext(path) {
		case ".yaml", ".yml", ".tpl":
		default:
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, m := range valuesRef.FindAllStringSubmatch(string(body), -1) {
			refs[m[1]] = true
		}
		return nil
	})
	return refs
}

// parseDependencies reads name/alias/condition from Chart.yaml's dependencies
// block. Only these three fields matter, and only inside that block.
func parseDependencies(chartText string) []map[string]string {
	deps := []map[string]string{}
	inDeps := false
	current := map[string]string{}
	flush := func() {
		if len(current) > 0 {
			deps = append(deps, current)
		}
		current = map[string]string{}
	}
	for _, raw := range strings.Split(chartText, "\n") {
		if !inDeps {
			if strings.TrimSpace(raw) == "dependencies:" {
				inDeps = true
			}
			continue
		}
		// A column-0 line ends the block; nested `- name:` entries are indented.
		if raw != "" && raw[0] != ' ' && raw[0] != '\t' {
			break
		}
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "- ") {
			flush()
			line = strings.TrimSpace(line[2:])
		}
		if m := depFieldLine.FindStringSubmatch(line); m != nil {
			current[m[1]] = strings.Trim(strings.TrimSpace(m[2]), "\"'")
		}
	}
	flush()
	return deps
}

// topLevelKeys returns column-0 mapping keys of a values file.
func topLevelKeys(valuesText string) []string {
	keys := []string{}
	for _, raw := range strings.Split(valuesText, "\n") {
		if raw == "" || raw[0] == '#' || raw[0] == ' ' || raw[0] == '\t' {
			continue
		}
		if m := topLevelKey.FindStringSubmatch(raw); m != nil {
			keys = append(keys, m[1])
		}
	}
	return keys
}

// valuesFiles returns the chart's values.yaml plus any per-context overlays
// under values/*.yaml, in deterministic order.
func valuesFiles(chartDir string) []string {
	files := []string{filepath.Join(chartDir, "values.yaml")}
	extra, err := filepath.Glob(filepath.Join(chartDir, "values", "*.yaml"))
	if err == nil {
		sort.Strings(extra)
		files = append(files, extra...)
	}
	return files
}

// CheckChart reports values keys that can never reach a dependency or template.
func CheckChart(chartDir, repoRoot string) []string {
	chartFile := filepath.Join(chartDir, "Chart.yaml")
	chartText, err := os.ReadFile(chartFile)
	if err != nil {
		return nil
	}
	deps := parseDependencies(string(chartText))
	if len(deps) == 0 {
		return nil // nothing to route
	}

	routable := map[string]bool{}
	condRoots := map[string]bool{}
	for _, dep := range deps {
		if alias := dep["alias"]; alias != "" {
			routable[alias] = true
		} else if name := dep["name"]; name != "" {
			routable[name] = true
		}
		if cond := dep["condition"]; cond != "" {
			condRoots[strings.SplitN(cond, ".", 2)[0]] = true
		}
	}
	refs := templateRefs(chartDir)

	rel, err := filepath.Rel(repoRoot, chartDir)
	if err != nil {
		rel = chartDir
	}
	routableNames := []string{}
	for name := range routable {
		routableNames = append(routableNames, name)
	}

	problems := []string{}
	for _, valuesFile := range valuesFiles(chartDir) {
		valuesText, err := os.ReadFile(valuesFile)
		if err != nil {
			continue
		}
		relValues, err := filepath.Rel(chartDir, valuesFile)
		if err != nil {
			relValues = valuesFile
		}
		for _, key := range topLevelKeys(string(valuesText)) {
			if routable[key] || refs[key] || allowedAlways[key] {
				continue
			}
			if condRoots[key] {
				problems = append(problems, fmt.Sprintf(
					"%s: %s top-level key '%s' is used as a `condition:` root "+
						"but is not a dependency name/alias (%s) - the subchart "+
						"never receives it. Nest these values under one of %s "+
						"and point `condition:` at the same key.",
					rel, relValues, key, pyList(append([]string{}, routableNames...)), pyList(append([]string{}, routableNames...))))
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"%s: %s top-level key '%s' reaches nothing - it is not a "+
					"dependency name/alias (%s) and no template references "+
					"`.Values.%s`. Values here are dead config.",
				rel, relValues, key, pyList(append([]string{}, routableNames...)), key))
		}
	}
	return problems
}

// ExecuteValuesReachability is the `check values-reachability` entry point.
func ExecuteValuesReachability(args []string) int {
	dirs, err := chartDirs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		return 2
	}
	root, err := RepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		return 2
	}
	problems := []string{}
	for _, dir := range dirs {
		problems = append(problems, CheckChart(dir, root)...)
	}
	if len(problems) > 0 {
		for _, line := range problems {
			fmt.Printf("::error::%s\n", line)
		}
		fmt.Printf("\n%d unreachable values key(s) found.\n", len(problems))
		return 1
	}
	fmt.Println("All declared chart values reach a dependency or a template.")
	return 0
}
