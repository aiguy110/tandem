package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/workspace"
)

const (
	// spawnOptionsRevalidateAfter is how old a cached probe may get before a
	// request that is served from it also starts a background re-probe.
	spawnOptionsRevalidateAfter = time.Minute
	// spawnOptionsProbeTimeout bounds one probe, so a wedged harness cannot
	// hold the in-flight slot (and every waiter on it) forever.
	spawnOptionsProbeTimeout = 2 * time.Minute
	spawnOptionsCacheMax     = 64
)

// spawnOptionsCache holds the last successful spawn-options probe per resolved
// launch. A probe starts the harness and creates a throwaway session, which
// can take seconds (an agent may discover models from slow providers while
// creating it), so requests are answered from the cache and revalidated in the
// background: a changed model list shows up on the next request. Failures are
// never cached.
type spawnOptionsCache struct {
	mu      sync.Mutex
	entries map[string]*spawnOptionsEntry
}

type spawnOptionsEntry struct {
	options   SpawnOptions
	fetchedAt time.Time // zero until a probe has succeeded
	flight    *spawnOptionsFlight
}

type spawnOptionsFlight struct {
	done    chan struct{}
	options SpawnOptions
	err     error
}

// SpawnOptions reports the modes and config options (models, effort, ...) an
// ACP session of this agent offers, for the spawn palette and profile
// resolution. It never registers an agent or provisions a workspace.
func (r *Registry) SpawnOptions(ctx context.Context, agent, harness string, acpArgs []string, cwd string) (SpawnOptions, error) {
	return r.cachedSpawnOptions(ctx, agent, harness, acpArgs, cwd, spawnOptionsCached)
}

type spawnOptionsFreshness uint8

const (
	spawnOptionsCached spawnOptionsFreshness = iota
	spawnOptionsWaitStale
	spawnOptionsRefresh
)

func (r *Registry) cachedSpawnOptions(ctx context.Context, agent, harness string, acpArgs []string, cwd string, freshness spawnOptionsFreshness) (SpawnOptions, error) {
	spec, err := r.resolve(agentadapter.Spec{Adapter: "acp", Agent: agent, Harness: harness, ACPArgs: acpArgs, Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
	if err != nil {
		return SpawnOptions{}, err
	}
	if err := r.resolveManagedDistribution(ctx, &spec); err != nil {
		return SpawnOptions{}, fmt.Errorf("provision agent %s for spawn options: %w", spec.Agent, err)
	}
	return r.spawnOptions.get(ctx, spec, freshness, r.probeSpawnOptions)
}

type spawnOptionsProbe func(context.Context, agentadapter.Spec) (SpawnOptions, error)

// get returns the options of spec's launch, from the cache or a probe shared
// with every caller asking meanwhile.
func (c *spawnOptionsCache) get(ctx context.Context, spec agentadapter.Spec, freshness spawnOptionsFreshness, probe spawnOptionsProbe) (SpawnOptions, error) {
	cwd := spec.Workspace.CWD
	// The resolved spec names the exact launch (command, args, env, pinned
	// distribution) and cwd, so an agent update or config change misses.
	keyBytes, err := json.Marshal(spec)
	if err != nil {
		return SpawnOptions{}, fmt.Errorf("spawn options cache key: %w", err)
	}
	key := string(keyBytes)

	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*spawnOptionsEntry{}
	}
	e := c.entries[key]
	if e != nil && !e.fetchedAt.IsZero() {
		options, age := e.options, time.Since(e.fetchedAt)
		stale := age >= spawnOptionsRevalidateAfter
		if freshness == spawnOptionsCached || (freshness == spawnOptionsWaitStale && !stale) {
			revalidate := stale && e.flight == nil
			if revalidate {
				c.startProbeLocked(key, e, spec, probe)
			}
			c.mu.Unlock()
			slog.Info("spawn options served from cache", "agent", spec.Agent, "harness", spec.Harness, "cwd", cwd, "age_ms", age.Milliseconds(), "revalidating", revalidate)
			return options, nil
		}
		slog.Info("spawn options waiting for revalidation", "agent", spec.Agent, "harness", spec.Harness, "cwd", cwd, "age_ms", age.Milliseconds(), "refresh", freshness == spawnOptionsRefresh)
	}
	if e == nil {
		e = &spawnOptionsEntry{}
		c.entries[key] = e
	}
	f := e.flight
	if f == nil {
		f = c.startProbeLocked(key, e, spec, probe)
	}
	// After the probe starts, so the new entry is not the eviction candidate.
	c.evictLocked()
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.options, f.err
	case <-ctx.Done():
		return SpawnOptions{}, ctx.Err()
	}
}

// startProbeLocked probes in the background, detached from any
// caller's context: a waiter that gives up must not cancel the probe others
// share. Callers hold c.mu.
func (c *spawnOptionsCache) startProbeLocked(key string, e *spawnOptionsEntry, spec agentadapter.Spec, probe spawnOptionsProbe) *spawnOptionsFlight {
	f := &spawnOptionsFlight{done: make(chan struct{})}
	e.flight = f
	cached := !e.fetchedAt.IsZero()
	go func() {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), spawnOptionsProbeTimeout)
		options, err := probe(ctx, spec)
		cancel()
		elapsed := time.Since(start)
		c.mu.Lock()
		e.flight = nil
		if err == nil {
			e.options, e.fetchedAt = options, time.Now()
		} else if e.fetchedAt.IsZero() && c.entries[key] == e {
			delete(c.entries, key)
		}
		f.options, f.err = options, err
		c.mu.Unlock()
		close(f.done)
		if err != nil {
			slog.Warn("spawn options probe failed", "agent", spec.Agent, "harness", spec.Harness, "cwd", spec.Workspace.CWD, "revalidation", cached, "elapsed_ms", elapsed.Milliseconds(), "error", err)
			return
		}
		slog.Info("spawn options probe completed", "agent", spec.Agent, "harness", spec.Harness, "cwd", spec.Workspace.CWD, "revalidation", cached, "elapsed_ms", elapsed.Milliseconds(), "config_options", len(options.ConfigOptions))
	}()
	return f
}

// evictLocked drops the least recently probed idle entries over the cap.
func (c *spawnOptionsCache) evictLocked() {
	for len(c.entries) > spawnOptionsCacheMax {
		oldestKey := ""
		var oldest time.Time
		for k, e := range c.entries {
			if e.flight != nil {
				continue
			}
			if oldestKey == "" || e.fetchedAt.Before(oldest) {
				oldestKey, oldest = k, e.fetchedAt
			}
		}
		if oldestKey == "" {
			return
		}
		delete(c.entries, oldestKey)
	}
}

type SpawnOptions struct {
	Modes         json.RawMessage   `json:"modes" ts:"SessionModeState | null"`
	ConfigOptions []json.RawMessage `json:"configOptions" ts:"SessionConfigOption[]"`
}

// probeSpawnOptions starts an ACP session without registering an agent or
// provisioning a workspace, reads its modes and config options, and always
// tears the probe process down. SpawnOptions caches its results.
func (r *Registry) probeSpawnOptions(ctx context.Context, spec agentadapter.Spec) (SpawnOptions, error) {
	a, err := r.factory.Start(ctx, agentadapter.StartRequest{SessionID: "spawn-options-" + spec.Agent, CWD: spec.Workspace.CWD, Spec: spec})
	if err != nil {
		return SpawnOptions{}, err
	}
	defer a.Close(context.Background())
	provider, ok := a.(interface {
		SessionState() acpadapter.SessionState
	})
	if !ok {
		return SpawnOptions{}, errors.New("adapter does not expose spawn options")
	}
	state := provider.SessionState()
	modes := state.Modes
	if len(modes) == 0 {
		modes = json.RawMessage("null")
	}
	options := state.ConfigOptions
	if options == nil {
		options = []json.RawMessage{}
	}
	return SpawnOptions{Modes: modes, ConfigOptions: options}, nil
}
