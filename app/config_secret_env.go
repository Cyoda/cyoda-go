package app

import (
	"fmt"

	"github.com/cyoda/cyoda-go/internal/common"
)

// mustResolveSecretEnv calls common.ResolveSecretEnv and panics on error.
//
// Use at startup-time config loading (DefaultConfig) where the binary cannot
// meaningfully continue if a specified _FILE path is unreadable — the operator
// set the path, so a typo or permission error is a fatal misconfiguration.
// Panicking here is consistent with other startup-fatal errors (missing required
// flags, bad port numbers) and produces a clear message in the process log.
//
// Never call mustResolveSecretEnv on a code path that runs after startup.
func mustResolveSecretEnv(name string) string {
	v, err := common.ResolveSecretEnv(name)
	if err != nil {
		panic(fmt.Sprintf("config: %v", err))
	}
	return v
}
