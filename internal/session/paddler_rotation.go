package session

import (
	"context"
	"errors"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// LastActivity is the timestamp of the most recent session activity.
func (s *Session) LastActivity() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastActivity
}

// IdleForRotation reports whether the session can run its memory flush now.
// Include the prompt runner to cover a prompt admitted but not yet executing.
func (s *Session) IdleForRotation() bool {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	return s.idleForRotationLocked()
}

// HoldIdleForPaddlerRename stops new prompts from racing the close of an
// idle session. A busy session is left untouched.
func (s *Session) HoldIdleForPaddlerRename() (release func(), ok bool) {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	if !s.idleForRotationLocked() {
		return nil, false
	}
	s.handoffSnapshotting = true
	return func() {
		s.promptMu.Lock()
		s.handoffSnapshotting = false
		s.promptMu.Unlock()
	}, true
}

func (s *Session) idleForRotationLocked() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.promptRunning && !s.handoffSnapshotting && s.active == 0 && len(s.approvals) == 0 && s.status != Working && s.status != Blocked
}

// ErrNotIdleForRotation means a prompt or approval intervened before the
// caller could start its flush turn.
var ErrNotIdleForRotation = errors.New("session is not idle")

// PromptWithEventWhenIdle admits a daemon-generated turn only when it can run
// immediately. The event records why it ran instead of showing a user prompt.
func (s *Session) PromptWithEventWhenIdle(ctx context.Context, blocks []agentadapter.PromptBlock, event eventlog.Event) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	receipt, err := s.enqueuePrompt(ctx, blocks, func(string) eventlog.Event { return event }, nil, true)
	if err != nil {
		return "", err
	}
	select {
	case <-receipt.prompt.done:
		return receipt.prompt.result.stopReason, receipt.prompt.result.err
	case <-s.Done():
		return "", errAdapterReplaced
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
