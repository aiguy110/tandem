package runtimeinstall

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
)

// ResolveManaged returns the distribution a harness start should pin without
// waiting on a fork build. A fork-tracked agent whose pinned tree is not built
// yet (the operator or a blessed sync re-pinned it) starts on the build the
// lockfile already names, while the pinned tree builds in the background so a
// later start picks it up. Cloning and building a fork takes minutes; a spawn
// waiting on that looks hung to whoever asked for it.
//
// Only a start with nothing usable installed waits, as does every published
// (non-fork) agent: its lockfile only ever names an installed version, so the
// one thing EnsureManaged can install for it is a first version.
//
// Callers that must know the current build exists (a blessed sync, applying a
// default fork, an explicit harness restart) use EnsureManaged instead.
func ResolveManaged(ctx context.Context, cfg config.Config, agent string, log io.Writer) (*agentadapter.Distribution, error) {
	p, ok := agentPins[agent]
	if !ok {
		return nil, nil
	}
	fork, forked, err := ForkFor(cfg, agent)
	if err != nil {
		return nil, err
	}
	if !forked {
		return EnsureManaged(ctx, cfg, agent, log)
	}
	// Lock-free, as in CurrentDistribution: the lockfile is replaced by
	// atomic rename, and installMu can be held for a whole npm install.
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	locked := l.Agents[agent]
	if forkLockCurrent(locked, fork, p.dist) {
		return forkDistribution(locked), nil
	}
	current := fork.DistributionVersion()
	if locked.Version == "" || !distExists(locked.Path, p.dist) {
		slog.Info("no installed ACP distribution to fall back on; waiting for the current fork build",
			"agent", agent, "current_version", current)
		return EnsureManaged(ctx, cfg, agent, log)
	}
	started := startBackgroundBuild(cfg, agent, current, log)
	slog.Info("current ACP fork build is not installed; starting on the installed build",
		"agent", agent, "current_version", current, "using_version", locked.Version,
		"using_path", locked.Path, "background_build_started", started)
	return lockedDistribution(locked), nil
}

// lockedDistribution converts any lock entry into a spawnable distribution.
func lockedDistribution(locked LockedAgent) *agentadapter.Distribution {
	if locked.Fork != nil {
		return forkDistribution(locked)
	}
	return &agentadapter.Distribution{Source: "npm", Package: locked.Package, Version: locked.Version, Integrity: locked.Integrity, Path: locked.Path}
}

// buildInBackground provisions agent's current build for ResolveManaged.
// Overridable in tests, which cannot build a real fork tree.
var buildInBackground = func(cfg config.Config, agent string, log io.Writer) error {
	// Not the request's context: the spawn that triggered this returns long
	// before the build does. buildFork bounds the work with forkBuildTimeout.
	_, err := EnsureManaged(context.Background(), cfg, agent, log)
	return err
}

// backgroundBuilds is the set of agents with a background build running, so
// spawns arriving while one builds do not queue more behind forkBuildMu.
var backgroundBuilds = struct {
	sync.Mutex
	running map[string]bool
}{running: map[string]bool{}}

// startBackgroundBuild starts building agent's current build unless one is
// already running, and reports whether it started one. A build that fails is
// retried by the next start that still finds the build missing.
func startBackgroundBuild(cfg config.Config, agent, version string, log io.Writer) bool {
	backgroundBuilds.Lock()
	if backgroundBuilds.running[agent] {
		backgroundBuilds.Unlock()
		return false
	}
	backgroundBuilds.running[agent] = true
	backgroundBuilds.Unlock()
	slog.Info("background ACP build started", "agent", agent, "version", version)
	go func() {
		started := time.Now()
		err := buildInBackground(cfg, agent, log)
		backgroundBuilds.Lock()
		delete(backgroundBuilds.running, agent)
		backgroundBuilds.Unlock()
		if err != nil {
			slog.Error("background ACP build failed; new sessions keep the installed build",
				"agent", agent, "version", version, "elapsed", time.Since(started), "error", err)
			return
		}
		slog.Info("background ACP build completed; new sessions use it", "agent", agent, "version", version,
			"elapsed", time.Since(started))
	}()
	return true
}
