package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiguy110/tandem/internal/agentupdates"
	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/updater"
)

// openUpdater sets up updates of Tandem itself.
func (d *server) openUpdater(ctx context.Context) error {
	d.updateService = updater.NewService(updater.ServiceOptions{
		Updater: updater.Options{CurrentVersion: buildinfo.Version, Log: d.stdout},
		Home:    d.cfg.Home, HomeBase: d.cfg.HomeBaseDir, Center: d.notificationCenter, Agents: d.agents, SetupAgent: d.cfg.SetupAgent, Log: d.stdout,
		Restart: func() { d.deferred.Request() },
		Diverged: func(e *updater.DivergedError) {
			d.orchService.PublishSourceUpdateDiverged(e.Checkout, e.Release, e.Detail)
		},
		AreaInUse: func(area updater.Area) (bool, error) { return areaInUse(d.cfg.Home, d.db, d.automationService, area) },
		ScriptInUse: func(path string) (bool, error) {
			return d.automationService.ShippedInUse(ctx, d.cfg.HomeBaseDir, path)
		},
		SessionOpen: func(id string) bool {
			rec, err := d.db.Session(id)
			return err == nil && rec != nil && rec.ClosedAt == nil
		},
	})
	return nil
}

// openAgentUpdates sets up updates of the agents' ACP adapters.
func (d *server) openAgentUpdates(ctx context.Context) error {
	// A fork rebase is offered as an agent spawn rather than performed by the
	// daemon: deciding between rebasing the fork and retiring it because the
	// change was upstreamed needs judgement about the upstream diff.
	// The profile is read fresh on each use so choosing one in the ACP manager
	// takes effect without a daemon restart.
	rebaseProfile := func() string { return config.CurrentACPForkRebaseProfile(d.cfg.Home, d.cfg.ACPForkRebaseProfile) }
	spawnRebase := func(ctx context.Context, u runtimeinstall.UpdateInfo) (string, error) {
		if u.Fork == nil {
			return "", fmt.Errorf("agent %s does not track an ACP fork", u.Agent)
		}
		profile := rebaseProfile()
		if profile == "" {
			return "", fmt.Errorf("no ACP fork rebase agent profile is configured; choose one in Manage ACP adapters")
		}
		clone, err := runtimeinstall.EnsureForkClone(ctx, d.cfg, u.Agent, *u.Fork, d.stdout)
		if err != nil {
			return "", err
		}
		slog.Info("spawning ACP fork rebase agent", "agent", u.Agent, "profile", profile, "clone", clone)
		session, err := d.agents.SpawnProfile(lineage.With(ctx, lineage.Source{Kind: lineage.User}), profile, clone, agentupdates.RebasePrompt(u, clone, d.exe))
		if err != nil {
			return "", err
		}
		return session.ID, nil
	}
	d.agentUpdateService = agentupdates.NewService(agentupdates.Options{Config: d.cfg, Center: d.notificationCenter, Log: d.stdout, SpawnRebase: spawnRebase, RebaseProfile: rebaseProfile,
		ApplyDefaultForks: runtimeinstall.EnsureDefaultForks,
		RebaseStatePath:   filepath.Join(d.cfg.Home, "acp-fork-rebases.json"),
		SessionOpen: func(id string) bool {
			rec, err := d.db.Session(id)
			return err == nil && rec != nil && rec.ClosedAt == nil
		}})
	d.onNotificationAction(idPrefix(agentupdates.Prefix), d.agentUpdateService.HandleAction)
	d.clientOptions.AgentDistributions, d.clientOptions.InstallAgentDistribution = d.agentUpdateService.Catalog, d.agentUpdateService.InstallVersion
	d.clientOptions.ACPForkRebaseProfile = rebaseProfile
	d.clientOptions.SetACPForkRebaseProfile = d.setForkRebaseProfile
	return nil
}

// setForkRebaseProfile validates and saves the profile of the agent that
// rebases a forked ACP adapter.
func (d *server) setForkRebaseProfile(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if os.Getenv(config.ACPForkRebaseProfileEnv) != "" {
		return "", fmt.Errorf("the rebase profile is set by %s; change it there", config.ACPForkRebaseProfileEnv)
	}
	stored := ""
	if ref != "" {
		profile, err := d.agents.ResolveProfile(ref)
		if err != nil {
			return "", err
		}
		// Store the ID: it survives a profile rename, and SpawnProfile
		// resolves IDs before names.
		stored = profile.ID
	}
	if err := config.SaveACPForkRebaseProfile(d.cfg.Home, stored); err != nil {
		return "", err
	}
	slog.Info("ACP fork rebase profile changed", "profile", stored)
	d.agentUpdateService.RebaseProfileChanged()
	return stored, nil
}

// startUpdates starts checking for updates.
func (d *server) startUpdates(ctx context.Context) error {
	d.updateService.Start(ctx)
	d.agentUpdateService.Start(ctx)
	return nil
}

// offerUpgradeReview installs the shipped scripts and offers a review if the upgrade calls
// for one.
func (d *server) offerUpgradeReview(ctx context.Context) error {
	conflicts := installShippedScripts(ctx, d.cfg, d.automationService)
	if found, err := upgradeFindings(d.cfg.Home, conflicts); err != nil {
		slog.Error("upgrade not checked for a review", "error", err)
	} else {
		d.updateService.OfferReview(found, d.freshInstall)
	}
	return nil
}
