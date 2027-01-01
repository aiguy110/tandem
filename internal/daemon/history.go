package daemon

import (
	"context"
	"fmt"

	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
)

// startHistory starts the import of past sessions if an agent has it enabled.
func (d *server) startHistory(ctx context.Context) error {
	var err error
	var historyLifecycle *historyimport.Lifecycle
	for _, definition := range d.cfg.Agents {
		if definition.History == nil || !definition.History.Enabled {
			continue
		}
		historyRunner, runnerErr := historyimport.New(historyimport.Options{
			Store: d.db, Bun: d.cfg.Bun.Command, RuntimeRoot: d.cfg.RuntimeRoot,
		})
		if runnerErr != nil {
			return fmt.Errorf("configure history importer: %w", runnerErr)
		}
		historyLifecycle, err = historyimport.NewLifecycle(historyimport.LifecycleOptions{
			Store: d.db, Importer: historyRunner, Agents: d.cfg.Agents,
			EnsureRuntime: func(scanCtx context.Context) error {
				return runtimeinstall.EnsureHistory(scanCtx, d.cfg, d.stdout)
			},
		})
		if err != nil {
			return err
		}
		historyLifecycle.Start(ctx)
		d.onStop(func() { historyLifecycle.Close() })
		break
	}
	d.clientOptions.History = historyLifecycle
	return nil
}
