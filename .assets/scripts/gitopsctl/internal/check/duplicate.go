package check

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Duplicate mapping keys were invisible to every other gate: appending a values
// block by hand instead of editing the existing one left two `litellm:` keys in
// one file, YAML kept the last and silently discarded 333 lines of real config.
// The chart rendered, helm lint and kubeconform passed, and the only symptom was
// a live object diffing against its own previous revision.
var (
	dupKeyLine  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.\-]*):(?:\s|$)`)
	blockScalar = regexp.MustCompile(`:\s*[|>][-+]?\s*$`)
)

// defaultDupRoots are the trees the repo owns. charts/ holds pulled subcharts
// and templates/ holds Go templates, where a repeated key inside {{ range }} is
// legitimate — both are skipped by name.
var defaultDupRoots = []string{"services/helm", "apps"}

type dupFinding struct {
	line      int
	key       string
	firstLine int
}

type dupSeen struct {
	indent int
	key    string
	line   int
}

// FindDuplicateKeys returns every repeated mapping key in one block of a file.
func FindDuplicateKeys(path string) ([]dupFinding, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	var findings []dupFinding
	seen := []dupSeen{}
	blockIndent := -1
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSuffix(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimLeft(line, " "), "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if blockIndent >= 0 {
			if indent > blockIndent {
				continue
			}
			blockIndent = -1
		}
		stripped := strings.TrimSpace(line)
		// Document separator: keys recorded so far belong to another document.
		if stripped == "---" || stripped == "..." {
			seen = seen[:0]
			continue
		}
		// List item: starts a new mapping element, so keys at this indent or
		// deeper belong to the previous element.
		if strings.HasPrefix(stripped, "-") {
			kept := seen[:0]
			for _, s := range seen {
				if s.indent < indent {
					kept = append(kept, s)
				}
			}
			seen = kept
			stripped = strings.TrimLeft(strings.TrimPrefix(stripped, "-"), " ")
		}
		m := dupKeyLine.FindStringSubmatch(stripped)
		if m == nil {
			continue
		}
		if blockScalar.MatchString(line) {
			blockIndent = indent
		}
		// A new key at this indent invalidates everything recorded deeper.
		kept := seen[:0]
		for _, s := range seen {
			if s.indent <= indent {
				kept = append(kept, s)
			}
		}
		seen = kept

		key := m[1]
		found := -1
		for i, s := range seen {
			if s.indent == indent && s.key == key {
				found = i
				break
			}
		}
		if found >= 0 {
			findings = append(findings, dupFinding{line: lineNo, key: key, firstLine: seen[found].line})
			continue
		}
		seen = append(seen, dupSeen{indent: indent, key: key, line: lineNo})
	}
	return findings, sc.Err()
}

// duplicateFiles expands the roots, or returns the explicit paths that exist.
func duplicateFiles(roots, explicit []string) []string {
	if len(explicit) > 0 {
		out := []string{}
		for _, p := range explicit {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				out = append(out, p)
			}
		}
		return out
	}
	files := []string{}
	for _, root := range roots {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", "charts", "templates":
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

// ExecuteDuplicateKeys is the `check duplicate-keys` entry point.
func ExecuteDuplicateKeys(args []string) int {
	explicit := []string{}
	roots := []string{}
	for _, a := range args {
		if strings.HasPrefix(a, "--root=") {
			roots = append(roots, strings.TrimPrefix(a, "--root="))
			continue
		}
		if !strings.HasPrefix(a, "-") {
			explicit = append(explicit, a)
		}
	}
	if len(roots) == 0 {
		roots = defaultDupRoots
		// Defaults are repo-relative: pre-commit runs hooks from the root, but
		// `go run` from the module directory does not, and a gate that silently
		// scans zero files is worse than no gate.
		if root, err := RepoRoot(); err == nil {
			abs := make([]string, 0, len(roots))
			for _, r := range roots {
				abs = append(abs, filepath.Join(root, r))
			}
			roots = abs
		}
	}
	files := duplicateFiles(roots, explicit)
	bad := 0
	for _, path := range files {
		findings, err := FindDuplicateKeys(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "::error::cannot read %s: %v\n", path, err)
			bad++
			continue
		}
		for _, f := range findings {
			fmt.Fprintf(os.Stderr,
				"DUPLICATE KEY %s:%d: '%s' already defined at line %d - YAML keeps the last one, the earlier block is silently discarded\n",
				path, f.line, f.key, f.firstLine)
			bad++
		}
	}
	if bad > 0 {
		fmt.Fprintf(os.Stderr, "\n%d duplicate mapping key(s) across %d file(s).\n", bad, len(files))
		return 1
	}
	fmt.Printf("duplicate-key check: clean (%d YAML files)\n", len(files))
	return 0
}
