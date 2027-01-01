package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/workspace"
)

func (r *Registry) Close(ctx context.Context, id string, force, deleteWorktree, deinitSubmodules bool) (bool, error) {
	if r.subagents.has(id) {
		return false, errSubagentClose
	}
	// Closing an agent mid-restore would let the restore relaunch it after the
	// close, so settle the restore first.
	r.awaitRestore(id)
	s, cwd := r.roster.lookup(id)
	if s == nil {
		// A durable row may survive a daemon restart even when its ACP child
		// could not be restored. Let force-close clean up that orphan instead
		// of leaving an undeletable agent in the UI.
		rec, err := r.store.Session(id)
		if err != nil {
			return false, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return false, nil
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return false, fmt.Errorf("decode orphaned agent workspace: %w", err)
		}
		if deleteWorktree && len(r.Cohabitants(rec.CWD, id)) == 0 {
			if err := r.workspace.Teardown(ctx, spec.Workspace, rec.CWD, force, deinitSubmodules); err != nil {
				return false, err
			}
		}
		r.closeSandbox(id)
		if r.browser != nil {
			_ = r.browser.Teardown(ctx, id)
		}
		r.teardownInstances(ctx, id)
		if err := r.store.CloseSession(id); err != nil {
			return false, err
		}
		r.closeSubagents(ctx, id)
		r.removeUploads(id)
		if m := r.hooks.messagingHooks(); m != nil {
			m.SessionClosed(id)
		}
		r.hooks.closed(id)
		return true, nil
	}
	// A worktree can host several agents (a hand-off continues in place), so it
	// only goes away with its last occupant. Everything else about the close
	// proceeds normally; the UI warns beforehand that the checkout will stay.
	// A sandbox's files go last, once nothing in it runs.
	sandboxed := s.Spec.Workspace.Kind == workspace.KindSandbox
	if deleteWorktree && !sandboxed && len(r.Cohabitants(cwd, id)) == 0 {
		if err := r.workspace.Teardown(ctx, s.Spec.Workspace, cwd, force, deinitSubmodules); err != nil {
			return false, err
		}
	}
	r.roster.remove(id)
	r.read.forget(id)
	r.rail.forget(id)
	r.repins.take(id)
	if r.browser != nil {
		_ = r.browser.Teardown(ctx, id)
	}
	r.teardownInstances(ctx, id)
	if err := disposeSession(ctx, s); err != nil {
		return false, err
	}
	if sandboxed {
		r.closeSandbox(id)
		if deleteWorktree {
			if err := r.workspace.Teardown(ctx, s.Spec.Workspace, cwd, force, deinitSubmodules); err != nil {
				slog.Error("sandbox files not deleted", "session_id", id, "cwd", cwd, "error", err)
			}
		}
	}
	if err := r.store.CloseSession(id); err != nil {
		return false, err
	}
	// Removed from sessions before its adapter stopped, so no late
	// announcement can host a new child; now close the children it had.
	r.closeSubagents(ctx, id)
	r.removeUploads(id)
	if m := r.hooks.messagingHooks(); m != nil {
		m.SessionClosed(id)
	}
	r.hooks.closed(id)
	return true, nil
}

func (r *Registry) closeSandbox(id string) {
	if r.sandboxes != nil {
		r.sandboxes.Close(id)
	}
}

func (r *Registry) DisposeAll(ctx context.Context) error {
	// An agent still restoring would otherwise start after this sweep and
	// outlive the daemon's shutdown.
	if restored := r.roster.allRestored(); restored != nil {
		select {
		case <-restored:
		case <-ctx.Done():
			slog.Warn("disposing agents before restore finished", "error", ctx.Err())
		}
	}
	var errs []error
	for _, s := range r.List() {
		if r.browser != nil {
			// Daemon shutdown: detach without ending the browser so an
			// externalized (Steel) session survives for re-attach on restart.
			r.browser.Detach(s.ID)
		}
		if err := disposeSession(ctx, s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func disposeSession(ctx context.Context, s *session.Session) error {
	err := s.Dispose(ctx)
	select {
	case <-s.Done():
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		}
	}
	return err
}

// WaitForIdle implements deferred restart: it waits for active turns without
// preventing new status/event persistence, then returns false on deadline.
func (r *Registry) WaitForIdle(ctx context.Context) bool {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if r.ActiveTurnCount() == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}
