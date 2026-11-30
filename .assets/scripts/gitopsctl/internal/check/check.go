package check

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Violation is one finding against a file. The File/Line/Rule/Message shape and
// the FAIL line format mirror internal/chart so CI output stays greppable across
// every gitopsctl command.
type Violation struct {
	File    string
	Line    int
	Rule    string
	Message string
}

func (v Violation) String() string {
	return fmt.Sprintf("FAIL %-46s :%-4d [%s] %s", v.File, v.Line, v.Rule, v.Message)
}

// RepoRoot walks up from the working directory until the repo marker. Gates used
// to resolve this as "parent of the script directory", which silently broke when
// the scripts moved a level deeper; the marker survives any move.
func RepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".pre-commit-config.yaml")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("repo root (.pre-commit-config.yaml) not found")
		}
		dir = parent
	}
}

// pyList renders a sorted string slice the way Python's f-string did, so the
// messages a reviewer greps for keep their shape.
func pyList(items []string) string {
	sort.Strings(items)
	out := []byte{'\''}
	for i, item := range items {
		if i > 0 {
			out = append(out, ',', ' ')
		}
		out = append(out, item...)
		out = append(out, '\'')
	}
	return string(append(out, ']'))
}
