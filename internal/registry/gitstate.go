package registry

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/workspace"
)

// gitStateConcurrency bounds how many sessions' git queries run at once while
// building a session listing. Each query is a few short git subprocesses.
const gitStateConcurrency = 8

// gitStateFresh is how long a computed state is reused without re-running git.
// Agent-list broadcasts arrive in bursts (status changes, approvals, renames);
// this collapses a burst into one git pass per session.
const gitStateFresh = 2 * time.Second

type gitStateRequest struct {
	id  string
	cwd string
	ws  workspace.Workspace
}

type gitStateEntry struct {
	cwd   string
	state workspace.GitState
	at    time.Time
}

// gitStateCache remembers each session's last computed git state so a listing
// whose deadline expires before every session is queried reports the last
// known state instead of flickering to "unknown".
type gitStateCache struct {
	mu      sync.Mutex
	entries map[string]gitStateEntry
}

func (c *gitStateCache) get(id, cwd string) (gitStateEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok || e.cwd != cwd {
		return gitStateEntry{}, false
	}
	return e, true
}

func (c *gitStateCache) put(id, cwd string, state workspace.GitState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]gitStateEntry{}
	}
	c.entries[id] = gitStateEntry{cwd: cwd, state: state, at: time.Now()}
}

func (c *gitStateCache) prune(live map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.entries {
		if !live[id] {
			delete(c.entries, id)
		}
	}
}

// gitStates resolves the git state of every requested session in parallel.
// A query cut short by ctx falls back to the session's last known state; a
// genuine git failure reports "unknown".
func (r *Registry) gitStates(ctx context.Context, reqs []gitStateRequest) map[string]workspace.GitState {
	started := time.Now()
	out := make(map[string]workspace.GitState, len(reqs))
	var mu sync.Mutex
	var queried, cached, stale, failed int
	sem := make(chan struct{}, gitStateConcurrency)
	var wg sync.WaitGroup
	live := make(map[string]bool, len(reqs))
	for _, req := range reqs {
		live[req.id] = true
		prev, havePrev := r.gitCache.get(req.id, req.cwd)
		if havePrev && time.Since(prev.at) < gitStateFresh {
			// Workers started for earlier requests may be writing out.
			mu.Lock()
			out[req.id] = prev.state
			mu.Unlock()
			cached++
			continue
		}
		wg.Add(1)
		go func(req gitStateRequest, prev gitStateEntry, havePrev bool) {
			defer wg.Done()
			state, err := workspace.GitState{}, ctx.Err()
			if err == nil {
				select {
				case sem <- struct{}{}:
					state, err = r.workspace.GitState(ctx, req.cwd, req.ws)
					<-sem
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			interrupted := err != nil && (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
			switch {
			case err == nil:
				r.gitCache.put(req.id, req.cwd, state)
			case interrupted && havePrev:
				state = prev.state
			case interrupted:
				state = workspace.GitState{Status: "unknown"}
			default:
				slog.Debug("session git state unavailable", "session_id", req.id, "cwd", req.cwd, "error", err)
				state = workspace.GitState{Status: "unknown"}
				r.gitCache.put(req.id, req.cwd, state)
			}
			mu.Lock()
			out[req.id] = state
			queried++
			if interrupted {
				if havePrev {
					stale++
				} else {
					failed++
				}
			}
			mu.Unlock()
		}(req, prev, havePrev)
	}
	wg.Wait()
	r.gitCache.prune(live)
	if stale > 0 || failed > 0 {
		slog.Warn("session git state listing hit its deadline", "sessions", len(reqs), "cached", cached, "queried", queried, "stale_fallback", stale, "unknown", failed, "elapsed_ms", time.Since(started).Milliseconds())
	}
	return out
}
