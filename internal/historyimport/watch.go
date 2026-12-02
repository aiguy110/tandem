package historyimport

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	defaultWatchQuiet    = 3 * time.Second
	defaultWatchMaxDelay = 30 * time.Second
	defaultWatchCooldown = 15 * time.Second
	watchRetryInterval   = time.Minute
	// Transcript stores nest sessions a few levels deep at most (Codex uses
	// sessions/YYYY/MM/DD; subagent transcripts sit at omp's
	// <cwd>/<session>/ and Claude's projects/<project>/<session>/subagents/);
	// deeper trees are artifacts, not new sessions.
	maxWatchDepth = 4
	// One inotify watch per directory: the cap keeps a sprawling store from
	// exhausting the user's watch budget. Directories are added breadth-first,
	// so the shallow levels where new sessions appear are watched first.
	maxWatchDirs = 2048
)

// changeDebounce coalesces one agent's filesystem events into a single scan:
// it fires once the store has been quiet for `quiet`, no later than `maxDelay`
// after the first unscanned change (so a continuously written transcript
// still refreshes), and never sooner than `cooldown` after the previous
// change-driven scan began.
type changeDebounce struct {
	first, last, lastRun time.Time
	pending              bool
}

func (d *changeDebounce) observe(now time.Time) {
	if !d.pending {
		d.pending, d.first = true, now
	}
	d.last = now
}

func (d *changeDebounce) due(quiet, maxDelay, cooldown time.Duration) time.Time {
	at := d.last.Add(quiet)
	if latest := d.first.Add(maxDelay); latest.Before(at) {
		at = latest
	}
	if !d.lastRun.IsZero() {
		if earliest := d.lastRun.Add(cooldown); at.Before(earliest) {
			at = earliest
		}
	}
	return at
}

type watchedDir struct {
	agents []string
	depth  int
}

// historyWatcher turns changes under each agent's history.watch roots into
// debounced index refreshes. It runs on one goroutine; all state is owned by it.
type historyWatcher struct {
	l        *Lifecycle
	fs       *fsnotify.Watcher
	roots    map[string][]string // root -> agents reading it
	dirs     map[string]*watchedDir
	debounce map[string]*changeDebounce
	capped   bool
}

func (l *Lifecycle) startWatcher() {
	roots := map[string][]string{}
	for _, agent := range l.agentIDs("") {
		for _, root := range l.agents[agent].History.Watch {
			if !slices.Contains(roots[root], agent) {
				roots[root] = append(roots[root], agent)
			}
		}
	}
	if len(roots) == 0 {
		return
	}
	fs, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("history watcher unavailable; relying on periodic scans", "error", err)
		return
	}
	w := &historyWatcher{l: l, fs: fs, roots: roots, dirs: map[string]*watchedDir{}, debounce: map[string]*changeDebounce{}}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		w.run(l.ctx)
	}()
}

func (w *historyWatcher) run(ctx context.Context) {
	defer func() {
		if err := w.fs.Close(); err != nil {
			slog.Debug("history watcher close failed", "error", err)
		}
		slog.Info("history watcher stopped")
	}()
	w.addMissingRoots(false)
	slog.Info("history watcher started", "roots", len(w.roots), "dirs", len(w.dirs))
	retry := time.NewTicker(watchRetryInterval)
	defer retry.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var timerC <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-retry.C:
			w.addMissingRoots(true)
		case event, ok := <-w.fs.Events:
			if !ok {
				return
			}
			w.handle(event, time.Now())
		case err, ok := <-w.fs.Errors:
			if !ok {
				return
			}
			slog.Warn("history watcher error", "error", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				// Dropped events may include a new session: rescan every agent.
				now := time.Now()
				for agent := range w.allAgents() {
					w.observe(agent, now)
				}
			}
		case now := <-timerC:
			w.fire(now)
		}
		timerC = w.arm(timer, time.Now())
	}
}

// arm points the single timer at the earliest pending deadline.
func (w *historyWatcher) arm(timer *time.Timer, now time.Time) <-chan time.Time {
	var next time.Time
	for _, d := range w.debounce {
		if !d.pending {
			continue
		}
		if at := d.due(w.l.watchQuiet, w.l.watchMaxDelay, w.l.watchCooldown); next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	if next.IsZero() {
		return nil
	}
	timer.Reset(max(0, next.Sub(now)))
	return timer.C
}

func (w *historyWatcher) fire(now time.Time) {
	agents := make([]string, 0, len(w.debounce))
	for agent, d := range w.debounce {
		if d.pending && !now.Before(d.due(w.l.watchQuiet, w.l.watchMaxDelay, w.l.watchCooldown)) {
			d.pending, d.lastRun = false, now
			agents = append(agents, agent)
		}
	}
	sort.Strings(agents)
	for _, agent := range agents {
		slog.Debug("history change settled; refreshing index", "agent", agent)
		w.l.refreshForChange(agent)
	}
}

func (w *historyWatcher) observe(agent string, now time.Time) {
	d := w.debounce[agent]
	if d == nil {
		d = &changeDebounce{}
		w.debounce[agent] = d
	}
	d.observe(now)
}

func (w *historyWatcher) allAgents() map[string]struct{} {
	out := map[string]struct{}{}
	for _, agents := range w.roots {
		for _, agent := range agents {
			out[agent] = struct{}{}
		}
	}
	return out
}

func (w *historyWatcher) handle(event fsnotify.Event, now time.Time) {
	if event.Op == fsnotify.Chmod {
		return
	}
	path := filepath.Clean(event.Name)
	owner := w.dirs[filepath.Dir(path)]
	if self := w.dirs[path]; self != nil && event.Has(fsnotify.Remove|fsnotify.Rename) {
		// The kernel drops a deleted directory's watch; a renamed one keeps a
		// watch under its stale name, so release it explicitly. A removed root
		// is re-added by the retry tick once it reappears.
		_ = w.fs.Remove(path)
		w.forget(path)
		if owner == nil {
			owner = self
		}
	}
	if owner == nil {
		return
	}
	if event.Has(fsnotify.Create) && owner.depth < maxWatchDepth {
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			w.addTree(path, owner.agents, owner.depth+1)
		}
	}
	for _, agent := range owner.agents {
		w.observe(agent, now)
	}
}

func (w *historyWatcher) forget(dir string) {
	prefix := dir + string(filepath.Separator)
	for path := range w.dirs {
		if path == dir || strings.HasPrefix(path, prefix) {
			delete(w.dirs, path)
		}
	}
}

// addMissingRoots watches roots that are not yet watched. After startup (whose
// stale scan already covers the store) a root that appears counts as a change.
func (w *historyWatcher) addMissingRoots(changed bool) {
	roots := make([]string, 0, len(w.roots))
	for root := range w.roots {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	for _, root := range roots {
		if w.dirs[root] != nil {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			slog.Debug("history watch root unavailable; will retry", "root", root, "agents", w.roots[root], "error", err)
			continue
		}
		added := w.addTree(root, w.roots[root], 0)
		slog.Info("watching history root", "root", root, "agents", w.roots[root], "dirs", added)
		if !changed {
			continue
		}
		now := time.Now()
		for _, agent := range w.roots[root] {
			w.observe(agent, now)
		}
	}
}

// addTree watches dir and its subdirectories breadth-first, bounded by depth
// and the global directory cap. It returns how many directories were added.
func (w *historyWatcher) addTree(dir string, agents []string, depth int) int {
	type item struct {
		path  string
		depth int
	}
	added := 0
	queue := []item{{dir, depth}}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if existing := w.dirs[next.path]; existing != nil {
			for _, agent := range agents {
				if !slices.Contains(existing.agents, agent) {
					existing.agents = append(existing.agents, agent)
				}
			}
			continue
		}
		if len(w.dirs) >= maxWatchDirs {
			if !w.capped {
				w.capped = true
				slog.Warn("history watcher directory cap reached; deeper changes wait for periodic scans", "cap", maxWatchDirs, "dir", next.path)
			}
			return added
		}
		if err := w.fs.Add(next.path); err != nil {
			slog.Debug("history watch add failed", "dir", next.path, "error", err)
			continue
		}
		w.dirs[next.path] = &watchedDir{agents: slices.Clone(agents), depth: next.depth}
		added++
		if next.depth >= maxWatchDepth {
			continue
		}
		entries, err := os.ReadDir(next.path)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				queue = append(queue, item{filepath.Join(next.path, entry.Name()), next.depth + 1})
			}
		}
	}
	return added
}
