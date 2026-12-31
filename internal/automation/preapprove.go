package automation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

// A preapproval's card outlives the call that asked for it: the request is
// stored until the user decides, raised again after a restart, and its outcome
// goes to the session as a prompt when no call is waiting for it any more.

const DefaultAnswerWait = 5 * time.Minute

var (
	errGrantDenied = errors.New("the user denied the script's source, tools or event subscription")
	errStopping    = errors.New("Tandem is restarting. The approval card comes back afterwards and this session gets the user's decision as a prompt, so do not ask again")
)

type permissionRequester interface {
	RequestPermission(context.Context, agentadapter.Approval) (string, error)
}

// preapprovals tracks the requests with a card up.
type preapprovals struct {
	mu      sync.Mutex
	pending map[preapprovalKey]*pendingPreapproval
	ctx     context.Context // ends when the daemon stops; nil before Start
	wg      sync.WaitGroup
}

type preapprovalKey struct {
	sessionID, repository, script string
	register                      bool
}

type pendingPreapproval struct {
	id      string
	waiting int           // calls waiting for the outcome
	done    chan struct{} // closed once result and err are set
	result  InvocationResult
	err     error
}

// preapproval is a validated request and what the user still has to approve.
type preapproval struct {
	req       PreapproveRequest
	repo      repository
	sess      permissionRequester
	script    Script
	source    *sourceProposal // script, if its version needs approval
	missing   []ToolPermission
	subscribe []orchestration.Match
}

// settled reports whether nothing is left for the user to approve.
func (p preapproval) settled() bool {
	return p.source == nil && len(p.missing) == 0 && len(p.subscribe) == 0
}

func (p preapproval) key() preapprovalKey {
	return preapprovalKey{p.req.SessionID, p.repo.ID, p.script.Path, p.req.RegisterSchedule}
}

func (s *Service) preparePreapproval(ctx context.Context, req PreapproveRequest) (preapproval, error) {
	p := preapproval{req: req}
	var err error
	if p.repo, p.sess, err = s.repositoryAndSession(ctx, req.SessionID, req.WorkspaceCWD); err != nil {
		return p, err
	}
	versions, err := s.scriptVersions(p.repo, req.Path)
	if err != nil {
		return p, err
	}
	if p.source, err = versions.proposal(); err != nil {
		return p, err
	}
	p.script = versions.file
	if req.RegisterSchedule {
		if p.subscribe, err = s.unapprovedEvents(p.repo, p.script); err != nil {
			return p, err
		}
	}
	p.missing, err = s.missingGrants(p.repo, p.script)
	return p, err
}

// Preapprove asks the user to approve a script's source (if it declares
// that), tools and events and, if asked to, registers its schedule. When the user takes longer than AnswerWait
// it returns "pending"; the card stays up and the session is told the outcome.
func (s *Service) Preapprove(ctx context.Context, req PreapproveRequest) (InvocationResult, error) {
	p, err := s.preparePreapproval(ctx, req)
	if err != nil {
		return InvocationResult{}, err
	}
	if p.settled() {
		return s.registerApproved(p, "")
	}
	pending, joined, err := s.joinPreapproval(p)
	if err != nil {
		return InvocationResult{}, err
	}
	wait := DefaultAnswerWait
	if s.AnswerWait != nil {
		wait = s.AnswerWait(req.SessionID)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-pending.done:
	case <-timer.C:
	case <-ctx.Done():
	}
	if !s.leavePreapproval(pending) {
		slog.Info("script approval still open; its caller stopped waiting", "approval_id", pending.id, "session_id", req.SessionID, "script", p.script.Path, "caller_gone", ctx.Err() != nil)
		return InvocationResult{Status: "pending", ApprovalID: pending.id,
			Message: "The user has not decided yet. The card stays open, and this session gets the decision as a prompt. Do not ask again; carry on with other work or end your turn."}, ctx.Err()
	}
	if joined && pending.err == nil {
		// The script may have changed since the card this call joined.
		return s.Preapprove(ctx, req)
	}
	return pending.result, pending.err
}

// joinPreapproval returns the open request like p, or stores p and raises its
// card. The caller counts as waiting until leavePreapproval.
func (s *Service) joinPreapproval(p preapproval) (pending *pendingPreapproval, joined bool, err error) {
	s.preapprovals.mu.Lock()
	defer s.preapprovals.mu.Unlock()
	if pending = s.preapprovals.pending[p.key()]; pending != nil {
		pending.waiting++
		return pending, true, nil
	}
	if s.lifetime().Err() != nil {
		return nil, false, errors.New("Tandem is stopping; ask again once it is back")
	}
	id := "automation-grant-" + randomID()
	if err := s.Store.AddAutomationPreapproval(storepkg.AutomationPreapproval{ApprovalID: id, SessionID: p.req.SessionID,
		WorkspaceCWD: p.req.WorkspaceCWD, ScriptPath: p.req.Path, RegisterSchedule: p.req.RegisterSchedule}); err != nil {
		return nil, false, fmt.Errorf("store the approval request: %w", err)
	}
	pending = s.raisePreapprovalLocked(p, id)
	pending.waiting = 1
	return pending, false, nil
}

// leavePreapproval stops waiting and reports whether the outcome is in.
func (s *Service) leavePreapproval(pending *pendingPreapproval) bool {
	s.preapprovals.mu.Lock()
	defer s.preapprovals.mu.Unlock()
	select {
	case <-pending.done:
		return true
	default:
		pending.waiting--
		return false
	}
}

func (s *Service) raisePreapprovalLocked(p preapproval, id string) *pendingPreapproval {
	pending := &pendingPreapproval{id: id, done: make(chan struct{})}
	if s.preapprovals.pending == nil {
		s.preapprovals.pending = map[preapprovalKey]*pendingPreapproval{}
	}
	s.preapprovals.pending[p.key()] = pending
	slog.Info("script approval requested", "approval_id", id, "session_id", p.req.SessionID, "script", p.script.Path, "source_change", p.source != nil, "tools", len(p.missing), "subscriptions", len(p.subscribe), "register", p.req.RegisterSchedule)
	ctx := s.lifetime()
	s.preapprovals.wg.Add(1)
	go func() {
		defer s.preapprovals.wg.Done()
		s.awaitPreapproval(ctx, p, pending)
	}()
	return pending
}

func (s *Service) awaitPreapproval(ctx context.Context, p preapproval, pending *pendingPreapproval) {
	err := s.askGrants(ctx, pending.id, p)
	result := InvocationResult{Status: "rejected", ApprovalID: pending.id}
	stopped := err != nil && !errors.Is(err, errGrantDenied) && ctx.Err() != nil
	switch {
	case stopped:
		err = errStopping
	case err == nil:
		result, err = s.registerApproved(p, pending.id)
	}
	if !stopped {
		s.dropPreapproval(pending.id)
	}
	pending.result, pending.err = result, err
	s.preapprovals.mu.Lock()
	delete(s.preapprovals.pending, p.key())
	unheard := pending.waiting == 0
	close(pending.done)
	s.preapprovals.mu.Unlock()
	slog.Info("script approval ended", "approval_id", pending.id, "session_id", p.req.SessionID, "script", p.script.Path, "status", result.Status, "kept_for_restart", stopped, "notify", unheard && !stopped, "error", err)
	if unheard && !stopped {
		s.notifyPreapproval(p.req.SessionID, p.script.Path, result, err)
	}
}

func (s *Service) registerApproved(p preapproval, approvalID string) (InvocationResult, error) {
	result := InvocationResult{Status: "approved", ApprovalID: approvalID}
	if p.req.RegisterSchedule {
		job, err := s.registerJob(p.repo, p.script)
		if err != nil {
			return result, err
		}
		result.JobID = job.ID
	}
	return result, nil
}

func (s *Service) dropPreapproval(id string) {
	if err := s.Store.DeleteAutomationPreapproval(id); err != nil {
		slog.Error("decided script approval could not be removed; it will be asked again after a restart", "approval_id", id, "error", err)
	}
}

func (s *Service) notifyPreapproval(sessionID, script string, result InvocationResult, err error) {
	if s.Notify == nil {
		return
	}
	text := "Automated notice from Tandem, not from your user: your scripts_preapprove request for " + script
	switch {
	case errors.Is(err, errGrantDenied):
		text += " was denied by the user."
	case errors.Is(err, errSourceMoved):
		text += " was allowed but took no effect: " + err.Error()
	case err != nil && result.Status == "approved":
		text += " was approved, but the script could not be registered: " + err.Error()
	case err != nil:
		text += " ended without a decision: " + err.Error()
	case result.JobID != "":
		text += " was approved by the user, and the script is registered (job " + result.JobID + "). Continue the work that was waiting for it."
	default:
		text += " was approved by the user. Continue the work that was waiting for it."
	}
	if err := s.Notify(sessionID, text); err != nil {
		slog.Warn("script approval outcome not delivered", "session_id", sessionID, "script", script, "error", err)
	}
}

// StartPreapprovals raises the cards that were open when the daemon last
// stopped. Cards stay up until ctx ends.
func (s *Service) StartPreapprovals(ctx context.Context) error {
	s.preapprovals.mu.Lock()
	s.preapprovals.ctx = ctx
	s.preapprovals.mu.Unlock()
	rows, err := s.Store.AutomationPreapprovals()
	if err != nil {
		return err
	}
	for _, row := range rows {
		s.preapprovals.wg.Add(1)
		go func() {
			defer s.preapprovals.wg.Done()
			s.resumePreapproval(ctx, row)
		}()
	}
	return nil
}

// WaitPreapprovals waits for the requests to end after StartPreapprovals's
// context has.
func (s *Service) WaitPreapprovals() {
	// Any request that has not seen the context end is counted after this.
	s.preapprovals.mu.Lock()
	s.preapprovals.mu.Unlock() //nolint:staticcheck // a barrier, not a section
	s.preapprovals.wg.Wait()
}

func (s *Service) resumePreapproval(ctx context.Context, row storepkg.AutomationPreapproval) {
	log := slog.With("approval_id", row.ApprovalID, "session_id", row.SessionID, "script", row.ScriptPath)
	// This waits for a session that is still being restored.
	p, err := s.preparePreapproval(ctx, PreapproveRequest{SessionID: row.SessionID, WorkspaceCWD: row.WorkspaceCWD, Path: row.ScriptPath, RegisterSchedule: row.RegisterSchedule})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Warn("script approval not raised again after restart", "error", err)
		s.dropPreapproval(row.ApprovalID)
		s.notifyPreapproval(row.SessionID, row.ScriptPath, InvocationResult{Status: "rejected"}, err)
		return
	}
	if p.settled() {
		// Approved elsewhere meanwhile, or just before the daemon stopped.
		result, err := s.registerApproved(p, row.ApprovalID)
		log.Info("script approval already granted at restart", "job_id", result.JobID, "error", err)
		s.dropPreapproval(row.ApprovalID)
		s.notifyPreapproval(row.SessionID, row.ScriptPath, result, err)
		return
	}
	s.preapprovals.mu.Lock()
	defer s.preapprovals.mu.Unlock()
	if s.preapprovals.pending[p.key()] != nil {
		log.Info("script approval was already asked for again after restart")
		s.dropPreapproval(row.ApprovalID)
		return
	}
	log.Info("script approval raised again after restart", "created_at", row.CreatedAt)
	s.raisePreapprovalLocked(p, row.ApprovalID)
}

func (s *Service) lifetime() context.Context {
	if s.preapprovals.ctx != nil {
		return s.preapprovals.ctx
	}
	return context.Background()
}
