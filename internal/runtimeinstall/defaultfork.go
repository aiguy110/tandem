package runtimeinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"

	"github.com/aiguy110/tandem/internal/config"
)

// defaultForks are the in-house ACP forks a Tandem host tracks until its
// operator decides otherwise. Only the remote is built in: the commit, baseline
// and build recipe come from the tandem-fork.json manifest at the branch tip
// when the default is applied, so a Tandem release never pins a stale tree.
var defaultForks = map[string]config.ACPFork{
	"omp": {Repo: "https://github.com/aiguy110/oh-my-pi", Ref: "tandem"},
}

// buildDefaultFork provisions an agent's freshly recorded default fork.
// Overridable in tests, which cannot build a real fork tree.
var buildDefaultFork = func(ctx context.Context, cfg config.Config, agent string, log io.Writer) error {
	_, err := EnsureManaged(ctx, cfg, agent, log)
	return err
}

// defaultForkMu serializes applying defaults: concurrent callers would fetch
// into the same blessed cache and race on config.yml.
var defaultForkMu sync.Mutex

// EnsureDefaultForks applies each built-in default fork this host has not yet
// applied: it pins the tree published on the fork branch, builds it, and
// records that the default was applied, so it happens once per host. An agent
// that already tracks a fork keeps its record. A failure (offline, a branch
// without a manifest, a tree that does not build) leaves the agent on its
// published package and is retried on the next call. Like the adapter update
// check, it makes no requests when TANDEM_NO_UPDATE_CHECK is set.
func EnsureDefaultForks(ctx context.Context, cfg config.Config, log io.Writer) error {
	if os.Getenv("TANDEM_NO_UPDATE_CHECK") != "" {
		return nil
	}
	agents := make([]string, 0, len(defaultForks))
	for agent := range defaultForks {
		agents = append(agents, agent)
	}
	slices.Sort(agents)
	var errs []error
	for _, agent := range agents {
		if err := ensureDefaultFork(ctx, cfg, agent, defaultForks[agent], log); err != nil {
			errs = append(errs, fmt.Errorf("default %s fork: %w", agent, err))
		}
	}
	return errors.Join(errs...)
}

func ensureDefaultFork(ctx context.Context, cfg config.Config, agent string, def config.ACPFork, log io.Writer) error {
	defaultForkMu.Lock()
	defer defaultForkMu.Unlock()
	applied, err := config.ACPForkDefaultApplied(cfg.Home, agent)
	if err != nil || applied {
		return err
	}
	if _, tracked, err := ForkFor(cfg, agent); err != nil {
		return err
	} else if tracked {
		// The operator already chose a fork; that choice stands.
		return config.MarkACPForkDefaultApplied(cfg.Home, agent)
	}
	b, err := ReadBlessed(ctx, cfg, agent, def)
	if err != nil {
		return err
	}
	if b.Manifest == nil {
		return fmt.Errorf("fork branch %s of %s has no %s at %s", def.Ref, def.Repo, BlessedManifestFile, b.ShortCommit())
	}
	if b.Manifest.RetiredFor != "" {
		slog.Info("default ACP fork is retired; keeping the published package", "agent", agent, "repo", def.Repo,
			"tip", b.Commit, "retired_for", b.Manifest.RetiredFor)
		return config.MarkACPForkDefaultApplied(cfg.Home, agent)
	}
	fork := b.Apply(def)
	if want := agentPins[agent].packageName; fork.UpstreamPackage != want {
		return fmt.Errorf("fork branch %s of %s publishes %s, not %s", def.Ref, def.Repo, fork.UpstreamPackage, want)
	}
	if _, err := config.SaveACPFork(cfg.Home, agent, fork); err != nil {
		return err
	}
	slog.Info("applying default ACP fork", "agent", agent, "repo", fork.Repo, "ref", fork.Ref,
		"commit", fork.Commit, "upstream_version", fork.UpstreamVersion)
	if err := buildDefaultFork(ctx, cfg, agent, log); err != nil {
		// A default must never leave new sessions pinned to a tree that does not
		// build. Drop the record unless the operator re-pinned it meanwhile.
		if current, tracked, readErr := ForkFor(cfg, agent); readErr == nil && tracked && current.Repo == fork.Repo && current.Commit == fork.Commit {
			if _, _, delErr := config.DeleteACPFork(cfg.Home, agent); delErr != nil {
				return errors.Join(fmt.Errorf("build %s: %w", b.ShortCommit(), err), delErr)
			}
		}
		return fmt.Errorf("build %s: %w", b.ShortCommit(), err)
	}
	return config.MarkACPForkDefaultApplied(cfg.Home, agent)
}
