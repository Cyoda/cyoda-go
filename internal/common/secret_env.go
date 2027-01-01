package common

import (
	"fmt"
	"os"
	"strings"
)

// ResolveSecretEnv returns the contents of the file at the path given by
// <name>_FILE when that env var is set, and otherwise the value of the
// named env var. <name>_FILE wins whenever it is set, whatever <name>
// holds. The _FILE path is the canonical Docker/Kubernetes pattern for
// passing credentials without exposing them in `env` output.
//
// Trailing whitespace (spaces, tabs, \n, \r) is stripped from file
// contents — safe for both DSN strings and multi-line PEM keys. A file
// whose contents trim to empty yields an empty value, with no fallback
// to <name>; the caller's normal downstream validation reports the
// real problem.
//
// Errors: returned only when <name>_FILE points at a path that cannot
// be read. Silent fallthrough to empty would let a typo'd path look
// like a missing credential, which is hard to debug.
//
// plugins/postgres has a copy, resolveSecretWith, because it is a module of its
// own; keep the behavior in sync.
func ResolveSecretEnv(name string) (string, error) {
	fileVar := name + "_FILE"
	if path := os.Getenv(fileVar); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("reading %s=%q: %w", fileVar, path, err)
		}
		return strings.TrimRight(string(data), " \t\n\r"), nil
	}
	return os.Getenv(name), nil
}
