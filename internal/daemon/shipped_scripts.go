package daemon

import (
	"context"
	"log/slog"
	"slices"

	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/homebase"
)

// installShippedScripts brings the scripts that come with Tandem up to date in
// the home base. Without them the daemon runs as well, so failures are logged.
func installShippedScripts(ctx context.Context, cfg config.Config, service *automation.Service) {
	if cfg.HomeBaseDir == "" {
		return
	}
	files, err := homebase.ShippedScripts()
	if err != nil {
		slog.Error("shipped scripts unreadable", "error", err)
		return
	}
	installed, err := homebase.InstallShipped(ctx, cfg.HomeBaseDir, buildinfo.Version, files)
	if err != nil {
		// The copies already in the home base keep running.
		slog.Error("shipped scripts not updated", "home_base", cfg.HomeBaseDir, "version", buildinfo.Version, "error", err)
	}
	for path := range files {
		if err := service.InstallShipped(ctx, automation.ShippedScript{
			Root: cfg.HomeBaseDir, Path: path, Version: buildinfo.Version,
			Updated: installed.Merged,
			// A conflict lasts until someone merges; tell the user once.
			Conflict:  installed.Published && slices.Contains(installed.Conflicts, path),
			IsShipped: installed.IsShipped,
		}); err != nil {
			slog.Error("shipped script not registered", "script", path, "error", err)
		}
	}
}
