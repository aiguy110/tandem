package daemon

import (
	"log/slog"
	"sync"
	"time"
)

// reattachBrowsers re-connects to externalized (Steel) browser sessions that
// outlived a daemon restart, so their agents' Browser tabs light up with the
// live page instead of showing "no browser yet". A session the Steel server has
// since reclaimed fails to re-provision and is forgotten (its row removed); a
// row whose agent no longer exists is dropped too.
// bootTimer logs how long each daemon startup phase took so slow boots can be
// attributed from the journal without a profiler.
type bootTimer struct {
	mu          sync.Mutex
	start, last time.Time
}

func newBootTimer() *bootTimer {
	now := time.Now()
	return &bootTimer{start: now, last: now}
}

func (b *bootTimer) phase(name string, attrs ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	args := append([]any{"phase", name, "duration_ms", now.Sub(b.last).Milliseconds(), "elapsed_ms", now.Sub(b.start).Milliseconds()}, attrs...)
	slog.Info("daemon startup phase", args...)
	b.last = now
}

func (b *bootTimer) done() {
	slog.Info("daemon serving", "total_ms", time.Since(b.start).Milliseconds())
}
