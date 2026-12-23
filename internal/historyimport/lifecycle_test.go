package historyimport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

type lifecycleImporter struct {
	mu      sync.Mutex
	calls   int
	fresh   int
	started chan struct{}
	release chan struct{}
	result  Result
	err     error
}

func (f *lifecycleImporter) Import(ctx context.Context, _ string, _ config.History) (Result, error) {
	return f.run(ctx, false)
}
func (f *lifecycleImporter) Reindex(ctx context.Context, _ string, _ config.History) (Result, error) {
	return f.run(ctx, true)
}
func (f *lifecycleImporter) run(ctx context.Context, fresh bool) (Result, error) {
	f.mu.Lock()
	f.calls++
	if fresh {
		f.fresh++
	}
	started, release := f.started, f.release
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	return f.result, f.err
}

func newLifecycleTest(t *testing.T, importer importer, options func(*LifecycleOptions)) (*Lifecycle, *store.Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	values := LifecycleOptions{
		Store: db, Importer: importer,
		Agents: map[string]config.Agent{"test": {
			History: &config.History{Parser: "/fixture.ts", Enabled: true},
		}},
		StaleAfter: time.Hour, ScanInterval: time.Hour, MissingGrace: time.Hour,
	}
	if options != nil {
		options(&values)
	}
	lifecycle, err := NewLifecycle(values)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lifecycle.Close)
	return lifecycle, db
}

func TestLifecycleRefreshIsNonblockingSingleflightAndReindexable(t *testing.T) {
	fake := &lifecycleImporter{started: make(chan struct{}, 2), release: make(chan struct{})}
	lifecycle, _ := newLifecycleTest(t, fake, nil)
	start := time.Now()
	scheduled, err := lifecycle.Refresh("test", false)
	if err != nil || !scheduled || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("refresh scheduled=%v err=%v duration=%v", scheduled, err, time.Since(start))
	}
	<-fake.started
	if scheduled, err := lifecycle.Refresh("test", true); err != nil || scheduled {
		t.Fatalf("overlap scheduled=%v err=%v", scheduled, err)
	}
	close(fake.release)
	eventually(t, func() bool {
		status, _ := lifecycle.Status("test")
		return len(status) == 1 && !status[0].Running
	})
	fake.release = nil
	if scheduled, err := lifecycle.Refresh("test", true); err != nil || !scheduled {
		t.Fatalf("reindex scheduled=%v err=%v", scheduled, err)
	}
	eventually(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.fresh == 1
	})
}

func TestLifecycleStartupPeriodicAndShutdownCancellation(t *testing.T) {
	fake := &lifecycleImporter{started: make(chan struct{}, 4), release: make(chan struct{})}
	lifecycle, _ := newLifecycleTest(t, fake, func(o *LifecycleOptions) {
		o.ScanInterval = 10 * time.Millisecond
	})
	parent, cancel := context.WithCancel(context.Background())
	lifecycle.Start(parent)
	<-fake.started
	// Periodic ticks fold into the running scan.
	time.Sleep(30 * time.Millisecond)
	fake.mu.Lock()
	if fake.calls != 1 {
		t.Fatalf("overlapping startup/periodic calls=%d", fake.calls)
	}
	fake.mu.Unlock()
	cancel()
	done := make(chan struct{})
	go func() { lifecycle.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel active importer")
	}
}

func TestLifecycleFailureIsPerAgentAndRetainsIndex(t *testing.T) {
	fake := &lifecycleImporter{err: errors.New("vendor unavailable")}
	lifecycle, db := newLifecycleTest(t, fake, nil)
	if err := db.ReplaceHistorySession(
		store.HistorySession{Source: "history", Agent: "test", ExternalID: "old", SourceKey: "old", Resumable: true},
		[]store.HistoryEntry{{ExternalID: "entry", Ordinal: 1, Text: "durable lifecycle sentinel"}},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Refresh("test", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		status, _ := lifecycle.Status("test")
		return len(status) == 1 && !status[0].Running
	})
	hits, err := db.SearchHistory(context.Background(), "sentinel", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("failed scan removed last-good index: hits=%#v err=%v", hits, err)
	}
}

func TestLifecycleOnlySchedulesStaleAgents(t *testing.T) {
	fake := &lifecycleImporter{}
	now := time.Unix(10_000, 0)
	lifecycle, db := newLifecycleTest(t, fake, func(o *LifecycleOptions) {
		o.Now = func() time.Time { return now }
	})
	runID, err := db.StartHistoryImportRun("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishHistoryImportRun(runID, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	// Store timestamps use wall clock, so make the lifecycle's clock relative
	// to the persisted completion for deterministic freshness checks.
	run, _ := db.LatestHistoryImportRun("test")
	now = time.UnixMilli(*run.CompletedAt)
	lifecycle.TriggerStale("test")
	time.Sleep(10 * time.Millisecond)
	fake.mu.Lock()
	if fake.calls != 0 {
		t.Fatalf("fresh agent was scanned %d times", fake.calls)
	}
	fake.mu.Unlock()
	now = now.Add(2 * time.Hour)
	lifecycle.TriggerStale("test")
	eventually(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.calls == 1
	})
}

func (f *lifecycleImporter) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestChangeDebounceWaitsForQuietWithinMaxDelayAndCooldown(t *testing.T) {
	base := time.Unix(1_000, 0)
	quiet, maxDelay, cooldown := 3*time.Second, 30*time.Second, 15*time.Second
	var d changeDebounce
	d.observe(base)
	if got := d.due(quiet, maxDelay, cooldown); !got.Equal(base.Add(quiet)) {
		t.Fatalf("first change due %v, want quiet period", got.Sub(base))
	}
	// A burst keeps pushing the deadline out until the max delay caps it.
	for i := 1; i <= 20; i++ {
		d.observe(base.Add(time.Duration(i) * 2 * time.Second))
	}
	if got := d.due(quiet, maxDelay, cooldown); !got.Equal(base.Add(maxDelay)) {
		t.Fatalf("continuous writes due %v, want max delay", got.Sub(base))
	}
	// After a scan, the next change waits out the cooldown.
	d = changeDebounce{lastRun: base}
	d.observe(base.Add(time.Second))
	if got := d.due(quiet, maxDelay, cooldown); !got.Equal(base.Add(cooldown)) {
		t.Fatalf("post-scan change due %v, want cooldown", got.Sub(base))
	}
}

func TestLifecycleNotifiesOnlyWhenScanChangedSessions(t *testing.T) {
	fake := &lifecycleImporter{result: Result{Complete: true, ImporterID: "fixture", ImporterVersion: 1}}
	lifecycle, _ := newLifecycleTest(t, fake, nil)
	var mu sync.Mutex
	notified := []string{}
	lifecycle.Subscribe(func(agent string) {
		mu.Lock()
		notified = append(notified, agent)
		mu.Unlock()
	})
	idle := func() bool {
		status, _ := lifecycle.Status("test")
		return len(status) == 1 && !status[0].Running
	}
	if _, err := lifecycle.Refresh("test", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return fake.callCount() == 1 && idle() })
	fake.mu.Lock()
	fake.result.Sessions = 1
	fake.mu.Unlock()
	if _, err := lifecycle.Refresh("test", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return fake.callCount() == 2 && idle() })
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(notified) != "[test]" {
		t.Fatalf("notifications=%v, want one for the changing scan", notified)
	}
}

func TestLifecycleChangeDuringScanRunsAgain(t *testing.T) {
	fake := &lifecycleImporter{started: make(chan struct{}, 2), release: make(chan struct{})}
	lifecycle, _ := newLifecycleTest(t, fake, nil)
	lifecycle.refreshForChange("test")
	<-fake.started
	// The running scan may already have passed the changed source.
	lifecycle.refreshForChange("test")
	lifecycle.refreshForChange("test")
	close(fake.release)
	eventually(t, func() bool {
		status, _ := lifecycle.Status("test")
		return fake.callCount() == 2 && len(status) == 1 && !status[0].Running
	})
	time.Sleep(10 * time.Millisecond)
	if calls := fake.callCount(); calls != 2 {
		t.Fatalf("changes during one scan ran %d scans, want exactly one more", calls)
	}
}

func TestLifecycleWatchRefreshesAfterStoreChanges(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := &lifecycleImporter{result: Result{Sessions: 1, Complete: true, ImporterID: "fixture", ImporterVersion: 1}}
	lifecycle, _ := newLifecycleTest(t, fake, func(o *LifecycleOptions) {
		o.Agents = map[string]config.Agent{"test": {
			History: &config.History{Parser: "/fixture.ts", Enabled: true, Watch: []string{root}},
		}}
		o.WatchQuiet, o.WatchMaxDelay, o.WatchCooldown = 20*time.Millisecond, 200*time.Millisecond, time.Millisecond
	})
	updated := make(chan string, 16)
	lifecycle.Subscribe(func(agent string) { updated <- agent })
	lifecycle.Start(context.Background())
	// The startup stale scan runs first and is not change-driven.
	eventually(t, func() bool { return fake.callCount() == 1 })
	<-updated

	// The watcher registers asynchronously, so keep touching the store until
	// it reacts, then let trailing debounced scans drain.
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; fake.callCount() < 2; i++ {
		if time.Now().After(deadline) {
			t.Fatal("store change did not trigger a refresh")
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("s%d.jsonl", i)), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case agent := <-updated:
		if agent != "test" {
			t.Fatalf("updated agent=%q", agent)
		}
	case <-time.After(time.Second):
		t.Fatal("change-driven scan did not notify subscribers")
	}
	settle := func() int {
		last, stableSince := fake.callCount(), time.Now()
		for time.Since(stableSince) < 150*time.Millisecond {
			time.Sleep(5 * time.Millisecond)
			if n := fake.callCount(); n != last {
				last, stableSince = n, time.Now()
			}
		}
		return last
	}
	// A directory created after startup is watched as it appears, so a
	// session written inside it is noticed too.
	before := settle()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return fake.callCount() > before })
	before = settle()
	if err := os.WriteFile(filepath.Join(project, "nested.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return fake.callCount() > before })
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met")
}
