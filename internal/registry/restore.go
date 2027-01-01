package registry

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

type restoringAgent struct {
	rec  store.Session
	spec agentadapter.Spec
	done chan struct{}
}

// restoreConcurrency bounds how many agents a restore relaunches at once. Each
// restore starts an ACP bridge process and replays its session; a restore is
// mostly waiting on that child, but an unbounded fan-out on a large fleet
// would still thrash the host.
const restoreConcurrency = 8

// restoreWaitLimit bounds how long a lookup waits on one agent's restore, so a
// wedged ACP child cannot stall a client connection indefinitely.
const restoreWaitLimit = 2 * time.Minute

// RestoreAll relaunches every live agent and waits for all of them.
func (r *Registry) RestoreAll(ctx context.Context) error {
	done, err := r.StartRestore(ctx, nil)
	if err != nil {
		return err
	}
	<-done
	return nil
}

// StartRestore relaunches every live agent in the background, several at a
// time, and returns a channel closed once every restore has finished. Agents
// are registered as restoring before it returns: until each one finishes,
// Summaries lists it from its durable row and lookups by its ID wait for it,
// so the daemon can serve clients while agents come back. onRestored, if set,
// runs after each agent's restore attempt.
func (r *Registry) StartRestore(ctx context.Context, onRestored func(id string)) (<-chan struct{}, error) {
	rows, err := r.store.LiveSessions()
	if err != nil {
		return nil, err
	}
	all := make(chan struct{})
	pending := make([]restoringAgent, 0, len(rows))
	for _, rec := range rows {
		var spec agentadapter.Spec
		// A malformed spec fails in restoreOne; the placeholder just lists
		// the row with an empty spec until then.
		_ = json.Unmarshal(rec.Spec, &spec)
		entry := restoringAgent{rec: rec, spec: spec, done: make(chan struct{})}
		pending = append(pending, entry)
	}
	r.roster.beginRestore(pending, all)
	slog.Info("restoring live agents", "count", len(rows), "concurrency", restoreConcurrency)
	go func() {
		defer close(all)
		started := time.Now()
		var (
			wg          sync.WaitGroup
			failed      atomic.Int32
			workspaceMu sync.Mutex
		)
		slots := make(chan struct{}, restoreConcurrency)
		for _, entry := range pending {
			wg.Add(1)
			slots <- struct{}{}
			go func(entry restoringAgent) {
				defer wg.Done()
				defer func() { <-slots }()
				if err := r.restoreOne(ctx, entry.rec, &workspaceMu); err != nil {
					failed.Add(1)
				}
				r.roster.endRestore(entry)
				if onRestored != nil {
					onRestored(entry.rec.ID)
				}
			}(entry)
		}
		wg.Wait()
		slog.Info("restored live agents", "count", len(rows), "failed", failed.Load(), "duration_ms", time.Since(started).Milliseconds())
	}()
	return all, nil
}

// restoreOne relaunches one live agent, marking its row errored on failure.
// workspaceMu serializes worktree reattachment: recreating a missing worktree
// runs git against the shared repository, which does not tolerate concurrent
// worktree operations.
func (r *Registry) restoreOne(ctx context.Context, rec store.Session, workspaceMu *sync.Mutex) error {
	started := time.Now()
	var spec agentadapter.Spec
	err := json.Unmarshal(rec.Spec, &spec)
	if err == nil && spec.Subagent != nil {
		// A subagent has no harness or workspace of its own: it comes back
		// idle, attached to its parent, with its transcript in the store.
		if err = r.restoreSubagent(rec, spec); err != nil {
			slog.Warn("restore subagent session failed", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID, "error", err)
		}
		return err
	}
	var rebuilt *workspace.RebuiltBranch
	if err == nil {
		workspaceMu.Lock()
		var back workspace.Reattached
		back, err = r.workspace.Reattach(ctx, spec.Workspace, rec.CWD)
		workspaceMu.Unlock()
		rec.CWD, rebuilt = back.CWD, back.Rebuilt
	}
	if err == nil {
		resume := ""
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		// Some ACP agents do not persist a session/new result until the
		// first prompt. Loading that ID after a daemon restart fails and
		// leaves the durable Tandem agent visible but not live. An
		// unprompted agent has no conversation to recover, so start a new
		// ACP session in the same durable agent/workspace instead.
		if resume != "" {
			var prompted bool
			prompted, err = hasUserMessage(r.store, rec.ID)
			if err == nil && !prompted {
				resume = ""
			}
		}
		if err == nil {
			if spec.Adapter == "acp" {
				// Structured agents come back dormant and launch on first
				// use; their transcript replays from the event log. Plan the
				// repin before the session is registered, so whatever wakes
				// it first already sees the plan.
				r.planRestoreRepin(rec, spec)
				var s *session.Session
				if s, err = r.startDormant(ctx, rec, spec); err != nil {
					r.repins.take(rec.ID)
				} else {
					noteRebuiltBranch(s, rebuilt)
				}
			} else {
				var s *session.Session
				if s, err = r.start(ctx, rec, spec, resume); err == nil {
					noteRebuiltBranch(s, rebuilt)
				}
			}
		}
	}
	if err != nil {
		_ = r.store.SetStatus(rec.ID, "error")
	}
	slog.Info("restored agent", "session_id", rec.ID, "agent", spec.Agent, "dormant", spec.Adapter == "acp", "resume", rec.ExternalSessionID != nil, "duration_ms", time.Since(started).Milliseconds(), "error", err)
	return err
}

// noteRebuiltBranch tells the transcript that the session's worktree branch
// had been deleted and was recreated, and from what, since unmerged work may
// be missing from the checkout.
func noteRebuiltBranch(s *session.Session, rebuilt *workspace.RebuiltBranch) {
	if rebuilt == nil {
		return
	}
	s.Record(workspaceRebuiltEvent{*rebuilt})
}

// idleReapInterval is how often StartIdleReaper looks for idle agents.
const idleReapInterval = time.Minute

// StartIdleReaper hibernates structured agents that have been idle for at
// least after, checking periodically until ctx ends. A hibernated agent keeps
// its session and transcript; its harness process relaunches on next use.
// after <= 0 disables hibernation.
func (r *Registry) StartIdleReaper(ctx context.Context, after time.Duration) {
	if after <= 0 {
		slog.Info("agent idle hibernation disabled")
		return
	}
	slog.Info("agent idle hibernation enabled", "idle_after", after.String(), "interval", idleReapInterval.String())
	go func() {
		tick := time.NewTicker(idleReapInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				r.reapIdle(ctx, after)
			}
		}
	}()
}

// reapIdle hibernates every live structured agent idle for at least after.
func (r *Registry) reapIdle(ctx context.Context, after time.Duration) {
	live, dormant, hibernated := 0, 0, 0
	for _, s := range r.List() {
		if s.Spec.Adapter != "acp" || s.Spec.Subagent != nil {
			continue
		}
		if s.Dormant() {
			dormant++
			continue
		}
		live++
		// The process hosts any running subagents; stopping it kills them.
		if s.IdleFor() < after || r.hasRunningSubagents(s.ID) {
			continue
		}
		ok, err := s.Hibernate(ctx)
		if err != nil {
			slog.Warn("idle agent hibernation failed", "session_id", s.ID, "error", err)
		}
		if ok {
			hibernated++
		}
	}
	if hibernated > 0 {
		slog.Info("hibernated idle agents", "hibernated", hibernated, "still_live", live-hibernated, "dormant", dormant+hibernated)
	}
}

// awaitRestore blocks while the agent's startup restore is in flight.
func (r *Registry) awaitRestore(id string) {
	done := r.roster.restoreDone(id)
	if done == nil {
		return
	}
	timer := time.NewTimer(restoreWaitLimit)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.Warn("gave up waiting for agent restore", "session_id", id, "waited_ms", restoreWaitLimit.Milliseconds())
	}
}

func hasUserMessage(db *store.Store, sessionID string) (bool, error) {
	log, err := eventlog.New(sessionID, db, 1)
	if err != nil {
		return false, err
	}
	history, err := log.FullHistory()
	if err != nil {
		return false, err
	}
	for _, event := range history {
		if event.Event.Kind == "user_message" || event.Event.Kind == "agent_message" {
			return true, nil
		}
	}
	return false, nil
}
