package commontest

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// SortedKeys returns the keys of a set in sorted order, for stable comparison
// and readable failure messages.
func SortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RepoRoot walks up from the working directory to the directory holding
// go.mod. Skips the test if there is none.
func RepoRoot(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(root, "go.mod")); statErr == nil {
			return root
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Skip("cannot locate repo root; test skipped")
			return ""
		}
		root = parent
	}
}
