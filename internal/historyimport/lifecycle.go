package historyimport

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	defaultStaleAfter   = 5 * time.Minute
	defaultScanInterval = 30 * time.Minute
	defaultMissingGrace = 7 * 24 * time.Hour
)

type importer interface {
	Import(context.Context, string, config.History) (Result, error)
	Reindex(context.Context, string, config.History) (Result, error)
}

type LifecycleOptions struct {
	Store         *store.Store
	Importer      importer
	Agents        map[string]config.Agent
	EnsureRuntime func(context.Context) error
	StaleAfter    time.Duration
	ScanInterval  time.Duration
	MissingGrace  time.Duration
	Now           func() time.Time
	// WatchQuiet, WatchMaxDelay, and WatchCooldown tune how history.watch
	// changes are debounced into scans (see changeDebounce).
	WatchQuiet    time.Duration
	WatchMaxDelay time.Duration
	WatchCooldown time.Duration
}

type AgentStatus struct {
	Agent   string                  `json:"agent"`
	Running bool                    `json:"running"`
	LastRun *store.HistoryImportRun `json:"lastRun,omitempty"`
}

// Lifecycle schedules history scans while keeping all catalog/search paths
// read-only and immediate. It owns one cancellable scan per agent; failures are
// isolated and never remove the last successfully indexed transcript.
type Lifecycle struct {
	store                       *store.Store
	importer                    importer
	agents                      map[string]config.Agent
	ensure                      func(context.Context) error
	staleAfter, interval, grace time.Duration
	now                         func() time.Time

	watchQuiet, watchMaxDelay, watchCooldown time.Duration

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	running map[string]bool
	// rerun records a change observed while that agent's scan was already
	// running; the scan may have passed the changed source, so it runs again.
	rerun    map[string]bool
	ensureMu sync.Mutex
	ensured  bool

	subMu   sync.Mutex
	subs    map[int]func(agent string)
	nextSub int
}

func NewLifecycle(options LifecycleOptions) (*Lifecycle, error) {
	if options.Store == nil || options.Importer == nil {
		return nil, errors.New("history lifecycle requires store and importer")
	}
	if options.StaleAfter <= 0 {
		options.StaleAfter = defaultStaleAfter
	}
	if options.ScanInterval <= 0 {
		options.ScanInterval = defaultScanInterval
	}
	if options.MissingGrace <= 0 {
		options.MissingGrace = defaultMissingGrace
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.WatchQuiet <= 0 {
		options.WatchQuiet = defaultWatchQuiet
	}
	if options.WatchMaxDelay <= 0 {
		options.WatchMaxDelay = defaultWatchMaxDelay
	}
	if options.WatchCooldown <= 0 {
		options.WatchCooldown = defaultWatchCooldown
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Lifecycle{
		store: options.Store, importer: options.Importer, agents: options.Agents,
		ensure: options.EnsureRuntime, staleAfter: options.StaleAfter,
		interval: options.ScanInterval, grace: options.MissingGrace, now: options.Now,
		watchQuiet: options.WatchQuiet, watchMaxDelay: options.WatchMaxDelay, watchCooldown: options.WatchCooldown,
		ctx: ctx, cancel: cancel, running: map[string]bool{}, rerun: map[string]bool{},
		subs: map[int]func(string){},
	}, nil
}

// Subscribe registers fn to run after a scan that changed an agent's indexed
// sessions (imported or purged at least one) has committed. fn runs on the
// scan goroutine and must not block. The returned func unsubscribes.
func (l *Lifecycle) Subscribe(fn func(agent string)) func() {
	if l == nil {
		// The daemon passes a nil lifecycle when no agent imports history.
		return func() {}
	}
	l.subMu.Lock()
	id := l.nextSub
	l.nextSub++
	l.subs[id] = fn
	l.subMu.Unlock()
	return func() {
		l.subMu.Lock()
		delete(l.subs, id)
		l.subMu.Unlock()
	}
}

func (l *Lifecycle) notifyUpdated(agent string) {
	l.subMu.Lock()
	subs := make([]func(string), 0, len(l.subs))
	for _, fn := range l.subs {
		subs = append(subs, fn)
	}
	l.subMu.Unlock()
	for _, fn := range subs {
		fn(agent)
	}
}

// Start schedules an immediate nonblocking stale scan and periodic refreshes,
// and watches each agent's history.watch roots for change-driven refreshes.
func (l *Lifecycle) Start(parent context.Context) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		select {
		case <-parent.Done():
			l.cancel()
			return
		default:
		}
		l.TriggerStale("")
		l.startWatcher()
		ticker := time.NewTicker(l.interval)
		defer ticker.Stop()
		for {
			select {
			case <-parent.Done():
				l.cancel()
				return
			case <-l.ctx.Done():
				return
			case <-ticker.C:
				l.TriggerStale("")
			}
		}
	}()
}

// Close cancels subprocess contexts and waits for scheduler/scan goroutines.
func (l *Lifecycle) Close() {
	l.cancel()
	l.wg.Wait()
}

// TriggerStale is safe on every Resume list/search request. It only schedules
// an import when the last completed run is stale, and returns immediately.
func (l *Lifecycle) TriggerStale(agent string) {
	for _, id := range l.agentIDs(agent) {
		run, err := l.store.LatestHistoryImportRun(id)
		if err != nil || (run != nil && run.CompletedAt != nil &&
			l.now().Sub(time.UnixMilli(*run.CompletedAt)) < l.staleAfter) {
			continue
		}
		_, _ = l.Refresh(id, false)
	}
}

// Refresh schedules one agent scan. reindex ignores checkpoints. The boolean
// reports whether a new scan was scheduled; an overlapping request is folded
// into the already-running scan.
func (l *Lifecycle) Refresh(agent string, reindex bool) (bool, error) {
	return l.schedule(agent, reindex, false)
}

// refreshForChange schedules a scan after a watched store changed. Unlike an
// overlapping Refresh, a change during a running scan queues one more scan.
func (l *Lifecycle) refreshForChange(agent string) {
	if _, err := l.schedule(agent, false, true); err != nil {
		slog.Warn("history change refresh failed", "agent", agent, "error", err)
	}
}

func (l *Lifecycle) schedule(agent string, reindex, rerunIfBusy bool) (bool, error) {
	definition, ok := l.agents[agent]
	if !ok || definition.History == nil || !definition.History.Enabled {
		return false, errors.New("agent has no enabled history importer")
	}
	l.mu.Lock()
	if l.running[agent] {
		if rerunIfBusy {
			l.rerun[agent] = true
		}
		l.mu.Unlock()
		return false, nil
	}
	l.running[agent] = true
	l.mu.Unlock()
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer func() {
			l.mu.Lock()
			delete(l.running, agent)
			again := l.rerun[agent]
			delete(l.rerun, agent)
			l.mu.Unlock()
			if again && l.ctx.Err() == nil {
				slog.Debug("history changed during scan; scanning again", "agent", agent)
				_, _ = l.schedule(agent, false, false)
			}
		}()
		if err := l.ensureReady(l.ctx); err != nil {
			slog.Warn("history runtime unavailable", "agent", agent, "error", err)
			l.recordLifecycleFailure(agent, err)
			return
		}
		started := time.Now()
		var result Result
		var err error
		if reindex {
			result, err = l.importer.Reindex(l.ctx, agent, *definition.History)
		} else {
			result, err = l.importer.Import(l.ctx, agent, *definition.History)
		}
		var purged int64
		if err == nil && result.Complete {
			var finishErr error
			if purged, finishErr = l.store.FinishHistoryImporterScan(agent, result.ImporterID, result.ImporterVersion, result.SourceKeys, l.grace); finishErr != nil {
				slog.Warn("history scan reconciliation failed", "agent", agent, "error", finishErr)
				l.recordLifecycleFailure(agent, finishErr)
			}
		}
		attrs := []any{"agent", agent, "reindex", reindex, "sessions", result.Sessions, "entries", result.Entries,
			"calls_recorded", result.Calls.Recorded, "calls_known", result.Calls.Known, "calls_routed", result.Calls.Routed, "calls_expired", result.Calls.Expired,
			"purged", purged, "complete", result.Complete, "duration_ms", time.Since(started).Milliseconds()}
		switch {
		case err != nil && l.ctx.Err() == nil:
			slog.Warn("history scan failed", append(attrs, "error", err)...)
		case result.Sessions > 0 || purged > 0 || result.Calls.Recorded > 0:
			slog.Info("history scan updated index", attrs...)
		default:
			slog.Debug("history scan found no changes", attrs...)
		}
		// Sessions commit one at a time as the importer streams them, so even a
		// failed run may have changed what Resume should show.
		if result.Sessions > 0 || purged > 0 {
			l.notifyUpdated(agent)
		}
	}()
	return true, nil
}

func (l *Lifecycle) ensureReady(ctx context.Context) error {
	if l.ensure == nil {
		return nil
	}
	l.ensureMu.Lock()
	defer l.ensureMu.Unlock()
	if l.ensured {
		return nil
	}
	if err := l.ensure(ctx); err != nil {
		return err
	}
	l.ensured = true
	return nil
}

func (l *Lifecycle) recordLifecycleFailure(agent string, runErr error) {
	id, err := l.store.StartHistoryImportRun(agent)
	if err == nil {
		_ = l.store.FinishHistoryImportRun(id, 0, 0, runErr)
	}
}

func (l *Lifecycle) Status(agent string) ([]AgentStatus, error) {
	ids := l.agentIDs(agent)
	out := make([]AgentStatus, 0, len(ids))
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range ids {
		run, err := l.store.LatestHistoryImportRun(id)
		if err != nil {
			return nil, err
		}
		out = append(out, AgentStatus{Agent: id, Running: l.running[id], LastRun: run})
	}
	return out, nil
}

func (l *Lifecycle) agentIDs(agent string) []string {
	if agent != "" {
		return []string{agent}
	}
	ids := []string{}
	for id, definition := range l.agents {
		if definition.History != nil && definition.History.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
