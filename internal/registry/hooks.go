package registry

import (
	"context"
	"slices"
	"sync"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// MessagingHooks is what the registry needs from agent messaging
// (internal/messaging). It is installed after construction because the
// messaging service itself reads the registry.
type MessagingHooks interface {
	// SummaryState returns a session's open outbound asks and its count of
	// unanswered inbound asks.
	SummaryState(sessionID string) ([]messaging.WaitingOn, int)
	// Unlisted reports whether the agent is hidden from the messaging
	// directory.
	Unlisted(sessionID string) bool
	// LinkedFrom returns the senders linked to the session.
	LinkedFrom(sessionID string) []messaging.LinkPeer
	// Watch is called for every session as it starts (including restores).
	Watch(*session.Session)
	// SessionClosed is called after a session is closed by a user, not when
	// the daemon merely shuts down.
	SessionClosed(sessionID string)
}

// SemanticSearcher finds history entries similar in meaning to a query, best
// first.
type SemanticSearcher interface {
	Search(ctx context.Context, query string, limit int) ([]store.HistorySearchHit, error)
}

// hooks is what other services installed on the registry. None of it runs
// under the lock.
type hooks struct {
	mu        sync.RWMutex
	messaging MessagingHooks
	semantic  SemanticSearcher
	onStart   []func(*session.Session)
	onClose   []func(sessionID string)
}

// started reports a session to messaging and the start hooks.
func (h *hooks) started(s *session.Session) {
	h.mu.RLock()
	messaging, hooks := h.messaging, slices.Clone(h.onStart)
	h.mu.RUnlock()
	if messaging != nil {
		messaging.Watch(s)
	}
	for _, hook := range hooks {
		hook(s)
	}
}

// closed runs the close hooks for a session a user closed.
func (h *hooks) closed(sessionID string) {
	h.mu.RLock()
	hooks := slices.Clone(h.onClose)
	h.mu.RUnlock()
	for _, hook := range hooks {
		hook(sessionID)
	}
}

func (h *hooks) messagingHooks() MessagingHooks {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.messaging
}

func (h *hooks) semanticSearcher() SemanticSearcher {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.semantic
}

// SetSemantic installs the semantic history search fused into SearchSessions.
func (r *Registry) SetSemantic(s SemanticSearcher) {
	r.hooks.mu.Lock()
	r.hooks.semantic = s
	r.hooks.mu.Unlock()
}

// SetMessaging installs the agent-messaging hooks. Call it before restoring
// agents so every session is watched.
func (r *Registry) SetMessaging(m MessagingHooks) {
	r.hooks.mu.Lock()
	r.hooks.messaging = m
	r.hooks.mu.Unlock()
}

// OnSessionClosed registers cb to run after a session is closed by a user (not
// when the daemon merely shuts down). It runs synchronously on the closing
// goroutine and must not block.
func (r *Registry) OnSessionClosed(cb func(sessionID string)) {
	r.hooks.mu.Lock()
	r.hooks.onClose = append(r.hooks.onClose, cb)
	r.hooks.mu.Unlock()
}

// OnSessionStarted registers cb to run for every session as it starts,
// including restores and subagent sessions. Register before restoring agents
// so every session is observed. It runs synchronously and must not block.
func (r *Registry) OnSessionStarted(cb func(*session.Session)) {
	r.hooks.mu.Lock()
	r.hooks.onStart = append(r.hooks.onStart, cb)
	r.hooks.mu.Unlock()
}
