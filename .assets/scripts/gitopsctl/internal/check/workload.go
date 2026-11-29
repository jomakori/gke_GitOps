package check

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Every other gate validates YAML shape: does it parse, does it match a schema,
// do the selectors reference labels that exist. None of them care whether a
// container can be scheduled with resources, be probed, or survive a node drain.
// A chart shipping a container with no requests/limits, no probes and no PDB
// renders byte-perfect and passes all of them.
var (
	longRunningKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true}
	podKinds         = map[string]bool{
		"Deployment": true, "StatefulSet": true, "DaemonSet": true,
		"Job": true, "CronJob": true, "Pod": true, "ReplicaSet": true, "ReplicationController": true,
	}
)

// exemptAnnotation excuses a workload next to the thing it excuses, so the
// reason travels with the object instead of living in the gate.
const exemptAnnotation = "gitops.maklab/policy-exempt"

// WorkloadStats summarises one gate run.
type WorkloadStats struct {
	Workloads  int
	Containers int
	Resources  int
	Probes     int
	PDB        int
	Exempt     int
}

func (s WorkloadStats) String() string {
	return fmt.Sprintf("%d workloads / %d containers checked — %d resource gaps, %d probe gaps, %d missing PDBs, %d exempt",
		s.Workloads, s.Containers, s.Resources, s.Probes, s.PDB, s.Exempt)
}

// LoadRenderedDocs decodes a multi-document YAML stream, keeping only Kubernetes
// objects (a doc with a kind).
func LoadRenderedDocs(r io.Reader) ([]map[string]any, error) {
	docs := []map[string]any{}
	dec := yaml.NewDecoder(r)
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return docs, err
		}
		m, ok := doc.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := m["kind"].(string); kind == "" {
			continue
		}
		docs = append(docs, m)
	}
	return docs, nil
}

func digMap(node any, keys ...string) map[string]any {
	current, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range keys {
		next, ok := current[key].(map[string]any)
		if !ok {
			return nil
		}
		current = next
	}
	return current
}

// podSpec returns the pod spec a workload's containers live in.
func podSpec(doc map[string]any) map[string]any {
	kind, _ := doc["kind"].(string)
	var template map[string]any
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "Job", "ReplicaSet", "ReplicationController":
		template = digMap(doc, "spec", "template")
	case "Pod":
		return digMap(doc, "spec")
	case "CronJob":
		template = digMap(doc, "spec", "jobTemplate", "spec", "template")
	default:
		return nil
	}
	return digMap(template, "spec")
}

// podLabels returns the pod template labels a PDB selector has to match.
func podLabels(doc map[string]any) map[string]any {
	kind, _ := doc["kind"].(string)
	var template map[string]any
	if kind == "CronJob" {
		template = digMap(doc, "spec", "jobTemplate", "spec", "template")
	} else if kind == "Pod" {
		template = doc
	} else {
		template = digMap(doc, "spec", "template")
	}
	return digMap(template, "metadata", "labels")
}

func containersOf(spec map[string]any) map[string][]map[string]any {
	out := map[string][]map[string]any{}
	for _, field := range []string{"containers", "initContainers"} {
		raw, _ := spec[field].([]any)
		for _, item := range raw {
			if c, ok := item.(map[string]any); ok {
				out[field] = append(out[field], c)
			}
		}
	}
	return out
}

func containerName(container map[string]any) string {
	if name, ok := container["name"].(string); ok && name != "" {
		return name
	}
	return "<unnamed>"
}

// present reports a non-empty scalar, matching the gate's truthiness rules
// (a string "0" is a value; a missing key is not).
func present(node map[string]any, keys ...string) bool {
	var current any = node
	for _, key := range keys {
		m, ok := current.(map[string]any)
		if !ok {
			return false
		}
		current = m[key]
	}
	switch v := current.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func checkResources(where, field string, container map[string]any) []string {
	label := fmt.Sprintf("%s %s '%s'", where, strings.TrimSuffix(field, "s"), containerName(container))
	res, _ := container["resources"].(map[string]any)
	gaps := []string{}
	if !present(res, "requests", "cpu") {
		gaps = append(gaps, label+" has no resources.requests.cpu")
	}
	if !present(res, "requests", "memory") {
		gaps = append(gaps, label+" has no resources.requests.memory (BestEffort — first OOM victim on a contended node)")
	}
	if !present(res, "limits", "memory") {
		gaps = append(gaps, label+" has no resources.limits.memory")
	}
	return gaps
}

func checkProbes(where string, container map[string]any) []string {
	label := fmt.Sprintf("%s container '%s'", where, containerName(container))
	gaps := []string{}
	if !present(container, "readinessProbe") {
		gaps = append(gaps, label+" has no readinessProbe")
	}
	if !present(container, "livenessProbe") {
		gaps = append(gaps, label+" has no livenessProbe")
	}
	return gaps
}

// selectorSubset reports whether every PDB selector label appears on the pod
// template with the same value.
func selectorSubset(workloadLabels, pdbSelector map[string]any) bool {
	if len(pdbSelector) == 0 {
		return false
	}
	for key, want := range pdbSelector {
		got, ok := workloadLabels[key]
		if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			return false
		}
	}
	return true
}

// AnalyseWorkloads applies the three rules to one rendered file's documents.
func AnalyseWorkloads(docs []map[string]any, origin string) (findings, notes []string, stats WorkloadStats) {
	pdbs := []map[string]any{}
	hpas := []map[string]any{}
	for _, doc := range docs {
		switch doc["kind"] {
		case "PodDisruptionBudget":
			pdbs = append(pdbs, doc)
		case "HorizontalPodAutoscaler":
			hpas = append(hpas, doc)
		}
	}
	// An HPA raises replicas at runtime, so a chart declaring replicas: 1 can
	// still be running many — the PDB question is just as real for those.
	hpaTargets := func(kind, name, ns string) bool {
		for _, hpa := range hpas {
			ref := digMap(hpa, "spec", "scaleTargetRef")
			if ref == nil {
				continue
			}
			if fmt.Sprint(ref["kind"]) == kind && fmt.Sprint(ref["name"]) == name &&
				namespaceOf(hpa) == ns {
				return true
			}
		}
		return false
	}

	for _, doc := range docs {
		kind, _ := doc["kind"].(string)
		if !podKinds[kind] {
			continue
		}
		spec := podSpec(doc)
		if spec == nil {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		where := fmt.Sprintf("%s %s %s/%s", origin, kind, namespaceOf(doc), stringField(meta, "name", "?"))
		stats.Workloads++

		if annotations, ok := meta["annotations"].(map[string]any); ok {
			if reason, ok := annotations[exemptAnnotation]; ok {
				stats.Exempt++
				notes = append(notes, fmt.Sprintf("exempt: %s — %v", where, reason))
				continue
			}
		}

		for field, list := range containersOf(spec) {
			stats.Containers += len(list)
			for _, container := range list {
				r := checkResources(where, field, container)
				stats.Resources += len(r)
				findings = append(findings, r...)
				if longRunningKinds[kind] && field == "containers" {
					p := checkProbes(where, container)
					stats.Probes += len(p)
					findings = append(findings, p...)
				}
			}
		}

		if !longRunningKinds[kind] {
			continue
		}
		name := stringField(meta, "name", "?")
		ns := namespaceOf(doc)
		specMeta, _ := doc["spec"].(map[string]any)
		replicas, _ := specMeta["replicas"].(int)
		scaled := replicas > 1
		autoscaled := hpaTargets(kind, name, ns)
		if !scaled && !autoscaled {
			continue
		}
		labels := podLabels(doc)
		matched := false
		for _, pdb := range pdbs {
			if namespaceOf(pdb) != ns {
				continue
			}
			selector := digMap(pdb, "spec", "selector")
			matchLabels := digMap(selector, "matchLabels")
			if matchLabels == nil {
				matchLabels = map[string]any{}
			}
			if selectorSubset(labels, matchLabels) {
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		why := fmt.Sprintf("replicas=%d", replicas)
		if !scaled {
			why = fmt.Sprintf("scaled by an HPA (replicas=%d in git)", replicas)
		}
		stats.PDB++
		findings = append(findings, fmt.Sprintf(
			"%s runs more than one pod (%s) but no PodDisruptionBudget in namespace '%s' selects its pod labels",
			where, why, ns))
	}
	return findings, notes, stats
}

func namespaceOf(doc map[string]any) string {
	meta, _ := doc["metadata"].(map[string]any)
	return stringField(meta, "namespace", "default")
}

func stringField(meta map[string]any, key, fallback string) string {
	if meta == nil {
		return fallback
	}
	if value, ok := meta[key].(string); ok && value != "" {
		return value
	}
	return fallback
}

// workloadFiles expands paths into rendered manifest files.
func workloadFiles(paths []string) ([]string, error) {
	files := []string{}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		_ = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files, nil
}

// ExecuteWorkloadPolicy is the `check workload-policy` entry point. Advisory by
// default so it can land on a repo that is not clean yet; --strict is the CI
// flip once the counts are zero.
func ExecuteWorkloadPolicy(args []string) int {
	strict := false
	paths := []string{}
	for _, a := range args {
		if a == "--strict" || a == "-strict" {
			strict = true
			continue
		}
		if !strings.HasPrefix(a, "-") {
			paths = append(paths, a)
		}
	}
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "::error::check workload-policy needs at least one rendered file or directory")
		return 2
	}
	files, _ := workloadFiles(paths)
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "::error::no rendered manifests found to check")
		return 2
	}

	all := []string{}
	totals := WorkloadStats{}
	for _, path := range files {
		fh, err := os.Open(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "::error::cannot read %s: %v\n", path, err)
			continue
		}
		docs, err := LoadRenderedDocs(fh)
		fh.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "::error::could not parse %s: %v\n", path, err)
			continue
		}
		findings, notes, stats := AnalyseWorkloads(docs, filepath.Base(path))
		all = append(all, findings...)
		totals.Workloads += stats.Workloads
		totals.Containers += stats.Containers
		totals.Resources += stats.Resources
		totals.Probes += stats.Probes
		totals.PDB += stats.PDB
		totals.Exempt += stats.Exempt
		for _, note := range notes {
			fmt.Printf("::notice::%s\n", note)
		}
	}

	level := "warning"
	if strict {
		level = "error"
	}
	for _, f := range all {
		fmt.Printf("::%s::%s\n", level, f)
	}
	fmt.Printf("workload policy: %s\n", totals)

	if len(all) > 0 && strict {
		fmt.Printf("::error::workload policy gate failed (%d findings; run without --strict for the advisory view)\n", len(all))
		return 1
	}
	if len(all) > 0 {
		fmt.Println("::warning::workload policy gate is ADVISORY here — the gaps above do not fail the build")
	}
	return 0
}
