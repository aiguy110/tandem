package daemon

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentskills"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/homebase"
)

// prepareHome reads the bearer token and prepares the home base and agent skills.
func (d *server) prepareHome(ctx context.Context) error {
	var err error
	d.token, err = config.EnsureToken(d.cfg.TokenPath)
	if err != nil {
		return fmt.Errorf("ensure bearer token: %w", err)
	}
	// Scaffold/refresh the per-installation home base. Non-fatal: the daemon
	// must serve even if this hits a snag.
	if err := homebase.Ensure(ctx, d.cfg, d.stdout); err != nil {
		fmt.Fprintf(d.stdout, "tandem: home base setup warning: %v\n", err)
	}
	// Bundled agent skills: rewritten per release, linked into
	// ~/.agents/skills only when that path is free. Non-fatal.
	if err := agentskills.Install(d.cfg.Home, d.cfg.AgentSkillsDir); err != nil {
		slog.Warn("agent skill install incomplete", "error", err)
	}
	return nil
}
