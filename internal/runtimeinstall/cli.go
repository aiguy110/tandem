package runtimeinstall

import (
	"os"
	"path/filepath"

	"github.com/aiguy110/tandem/internal/config"
)

// CLIs returns, by command name, the launch of each managed agent package
// that is also the agent's own command line tool. Sandboxes offer these, as
// their images hold no harness.
func CLIs(cfg config.Config) map[string][]string {
	root := cfg.RuntimeRoot
	if lock, err := ReadLock(cfg.RuntimeRoot); err == nil {
		if locked, ok := lock.Agents["omp"]; ok && locked.Path != "" {
			root = locked.Path
		}
	}
	entry := filepath.Join(root, agentPins["omp"].dist)
	if _, err := os.Stat(entry); err != nil {
		return nil
	}
	return map[string][]string{"omp": {cfg.Bun.Command, entry}}
}
