package runtimeinstall

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
)

// stubBackgroundBuild replaces the background build with one that counts its
// calls and blocks until release is closed.
func stubBackgroundBuild(t *testing.T) (calls *atomic.Int32, release chan struct{}, done chan struct{}) {
	t.Helper()
	calls, release, done = &atomic.Int32{}, make(chan struct{}), make(chan struct{}, 8)
	prev := buildInBackground
	buildInBackground = func(config.Config, string, io.Writer) error {
		calls.Add(1)
		<-release
		done <- struct{}{}
		return nil
	}
	t.Cleanup(func() { buildInBackground = prev })
	return calls, release, done
}

// lockCodexFork records an installed codex fork build at commit in the lockfile.
func lockCodexFork(t *testing.T, cfg config.Config, fork config.ACPFork) string {
	t.Helper()
	root := filepath.Join(cfg.RuntimeRoot, "agents", "codex", fork.DistributionVersion())
	writeDist(t, root, "codex")
	if err := writeLock(cfg.RuntimeRoot, Lockfile{Version: 1, Agents: map[string]LockedAgent{
		"codex": {Package: "codex-acp", Version: fork.DistributionVersion(), Path: root, Fork: &LockedFork{Repo: fork.Repo, Ref: fork.Ref, Commit: fork.Commit, UpstreamVersion: fork.UpstreamVersion}},
	}}); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestResolveManagedUsesTheInstalledCurrentBuild(t *testing.T) {
	calls, release, _ := stubBackgroundBuild(t)
	defer close(release)
	cfg := forkedHome(t, "codex", codexForkConfig)
	fork, _, err := ForkFor(cfg, "codex")
	if err != nil {
		t.Fatal(err)
	}
	root := lockCodexFork(t, cfg, fork)

	d, err := ResolveManaged(context.Background(), cfg, "codex", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if d.Version != fork.DistributionVersion() || d.Path != root || d.Source != "fork" {
		t.Fatalf("distribution=%+v", d)
	}
	if calls.Load() != 0 {
		t.Fatal("an installed current build started a background build")
	}
}

func TestResolveManagedStartsOnTheInstalledBuildWhileARepinnedForkBuilds(t *testing.T) {
	calls, release, done := stubBackgroundBuild(t)
	cfg := forkedHome(t, "codex", codexForkConfig)
	old, _, err := ForkFor(cfg, "codex")
	if err != nil {
		t.Fatal(err)
	}
	oldRoot := lockCodexFork(t, cfg, old)
	// The fork is re-pinned; nothing has built the new commit yet.
	repinned := strings.Replace(codexForkConfig, old.Commit, "67b5fed39334aa0000000000000000000000abcd", 1)
	if err := os.WriteFile(config.ConfigFilePath(cfg.Home), []byte(repinned), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		started := time.Now()
		d, err := ResolveManaged(context.Background(), cfg, "codex", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if d.Version != old.DistributionVersion() || d.Path != oldRoot {
			t.Fatalf("distribution=%+v, want the installed %s", d, old.DistributionVersion())
		}
		if time.Since(started) > time.Second {
			t.Fatal("resolving waited on the background build")
		}
	}
	// Starts arriving while the build runs share it.
	for deadline := time.Now().Add(5 * time.Second); calls.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no background build started")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("background builds=%d, want 1", got)
	}

	// Once it finishes, a start that still finds the build missing (here the
	// stub installed nothing) starts another.
	close(release)
	<-done
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		backgroundBuilds.Lock()
		running := backgroundBuilds.running["codex"]
		backgroundBuilds.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("finished background build still marked running")
		}
	}
	if _, err := ResolveManaged(context.Background(), cfg, "codex", io.Discard); err != nil {
		t.Fatal(err)
	}
	<-done
	if got := calls.Load(); got != 2 {
		t.Fatalf("background builds=%d, want 2", got)
	}
}

func TestResolveManagedWaitsWhenNothingIsInstalled(t *testing.T) {
	calls, release, _ := stubBackgroundBuild(t)
	defer close(release)
	cfg := forkedHome(t, "codex", codexForkConfig)
	// A bun that does not exist fails the blocking build at once, which is how
	// this observes that the start waited on it rather than falling back.
	cfg.Bun.Command = filepath.Join(t.TempDir(), "missing-bun")

	if _, err := ResolveManaged(context.Background(), cfg, "codex", io.Discard); err == nil || !strings.Contains(err.Error(), "bun is required") {
		t.Fatalf("err=%v, want the blocking build's failure", err)
	}
	if calls.Load() != 0 {
		t.Fatal("a start with nothing installed started a background build")
	}
}
