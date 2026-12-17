package registry

import (
	"context"
	"testing"
	"time"
)

func (f *fakeFactory) launchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// waitSpawnOptionsIdle waits for every in-flight spawn-options probe.
func waitSpawnOptionsIdle(t *testing.T, r *Registry) {
	t.Helper()
	for {
		r.spawnOptions.mu.Lock()
		var done chan struct{}
		for _, e := range r.spawnOptions.entries {
			if e.flight != nil {
				done = e.flight.done
				break
			}
		}
		r.spawnOptions.mu.Unlock()
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("spawn options probe did not finish")
		}
	}
}

func TestSpawnOptionsServesCacheAndRevalidatesStaleEntries(t *testing.T) {
	f := &fakeFactory{}
	r, _, _ := setup(t, f)
	ctx := context.Background()
	cwd := t.TempDir()

	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err != nil {
		t.Fatal(err)
	}
	if got := f.launchCount(); got != 1 {
		t.Fatalf("fresh cache hit started a probe: starts=%d want 1", got)
	}

	// A different cwd is a different launch.
	if _, err := r.SpawnOptions(ctx, "fake", "", nil, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := f.launchCount(); got != 2 {
		t.Fatalf("other cwd reused the cache: starts=%d want 2", got)
	}

	r.spawnOptions.mu.Lock()
	for _, e := range r.spawnOptions.entries {
		e.fetchedAt = e.fetchedAt.Add(-2 * spawnOptionsRevalidateAfter)
	}
	r.spawnOptions.mu.Unlock()
	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err != nil {
		t.Fatal(err)
	}
	waitSpawnOptionsIdle(t, r)
	if got := f.launchCount(); got != 3 {
		t.Fatalf("stale hit did not revalidate exactly once: starts=%d want 3", got)
	}
	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err != nil {
		t.Fatal(err)
	}
	if got := f.launchCount(); got != 3 {
		t.Fatalf("revalidated entry was not served from cache: starts=%d want 3", got)
	}
}

func TestSpawnOptionsDoesNotCacheFailures(t *testing.T) {
	f := &fakeFactory{fail: map[string]bool{"spawn-options-fake": true}}
	r, _, _ := setup(t, f)
	ctx := context.Background()
	cwd := t.TempDir()

	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err == nil {
		t.Fatal("failing probe reported success")
	}
	waitSpawnOptionsIdle(t, r)
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
	if _, err := r.SpawnOptions(ctx, "fake", "", nil, cwd); err != nil {
		t.Fatalf("failure was cached: %v", err)
	}
	if got := f.launchCount(); got != 1 {
		t.Fatalf("starts=%d want 1", got)
	}
}
