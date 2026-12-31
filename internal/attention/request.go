package attention

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/aiguy110/tandem/internal/notifications"
)

// RequestKind is the kind of a card the request_attention tool raises.
const RequestKind = requestKind

// RequestDetails is the Details of a RequestKind item.
type RequestDetails struct {
	Actions []notifications.Action `json:"actions"`
	Body    string                 `json:"body,omitempty"`
	// TurnSeq is the event at which the turn that raised the request ended;
	// zero while that turn still runs.
	TurnSeq int64 `json:"turnSeq,omitempty"`
	// Stale is set once a later turn has ended with the request still open.
	Stale bool `json:"stale,omitempty"`
}

var errNoRequest = errors.New("no such open attention request")

// RequestContent returns a request's details without the marks Tandem adds as
// turns end. Two versions with equal content show the user the same thing.
func RequestContent(details json.RawMessage) json.RawMessage {
	var d RequestDetails
	if len(details) == 0 || json.Unmarshal(details, &d) != nil || (d.TurnSeq == 0 && !d.Stale) {
		return details
	}
	d.TurnSeq, d.Stale = 0, false
	content, err := json.Marshal(d)
	if err != nil {
		return details
	}
	return content
}

// sameRequest reports whether a and b are the same raise of a request,
// whatever turns have ended in between.
func sameRequest(a, b Item) bool {
	if a.RaisedAt != b.RaisedAt {
		return false
	}
	a.Details, b.Details = RequestContent(a.Details), RequestContent(b.Details)
	return sameSourceData(a, b)
}

// Replied resolves the exact request shown by an external channel as
// answered, after the channel sent the user's reply to it.
func (s *Service) Replied(shown Item) error {
	s.mu.Lock()
	current, ok := s.opts.Feed.Get(shown.ID)
	sessionID, open := s.cards[shown.ID]
	if !ok || !open || !sameRequest(current, shown) {
		s.mu.Unlock()
		return nil
	}
	if err := s.resolveLocked(shown.ID, sessionID, "answered"); err != nil {
		s.mu.Unlock()
		return err
	}
	cleared, _ := s.opts.Feed.Get(shown.ID)
	s.mu.Unlock()
	slog.Info("attention cleared", "session_id", sessionID, "id", shown.ID, "reason", "channel_reply")
	s.cleared(cleared)
	return nil
}

// Withdraw closes the session's own card with key and returns its id.
func (s *Service) Withdraw(sessionID, key string) (string, error) {
	id := notificationID(sessionID, key)
	s.mu.Lock()
	if s.cards[id] != sessionID || sessionID == "" {
		open := s.openKeysLocked(sessionID)
		s.mu.Unlock()
		slog.Warn("attention withdrawal rejected: no such request", "session_id", sessionID, "key", key)
		name := "without a key"
		if key != "" {
			name = fmt.Sprintf("with key %q", key)
		}
		return "", fmt.Errorf("%w %s; %s", errNoRequest, name, open)
	}
	if err := s.resolveLocked(id, sessionID, "withdrawn"); err != nil {
		s.mu.Unlock()
		slog.Warn("attention withdrawal failed", "session_id", sessionID, "id", id, "error", err)
		return "", err
	}
	cleared, _ := s.opts.Feed.Get(id)
	s.mu.Unlock()
	slog.Info("attention withdrawn", "session_id", sessionID, "id", id)
	s.cleared(cleared)
	return id, nil
}

// openKeysLocked tells an agent which of its requests are open.
func (s *Service) openKeysLocked(sessionID string) string {
	items := s.openLocked(sessionID)
	if len(items) == 0 {
		return "this session has no open requests"
	}
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = keyLabel(item)
	}
	return "open requests: " + strings.Join(names, ", ")
}

func keyLabel(item Item) string {
	if key := strings.TrimPrefix(item.ID, Prefix+item.Subject+":"); key != item.ID {
		return fmt.Sprintf("key %q", key)
	}
	return "no key"
}

// openLocked returns the session's open requests, newest first.
func (s *Service) openLocked(sessionID string) []Item {
	items := make([]Item, 0, len(s.sessions[sessionID]))
	for id := range s.sessions[sessionID] {
		if item, ok := s.opts.Feed.Get(id); ok && item.ResolvedAt == 0 {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].RaisedAt != items[j].RaisedAt {
			return items[i].RaisedAt > items[j].RaisedAt
		}
		return items[i].ID < items[j].ID
	})
	return items
}

// TurnEnded records on the session's open requests that a turn ended at seq:
// the turn that raised them, or a later one, which makes them stale.
func (s *Service) TurnEnded(sessionID string, seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.openLocked(sessionID) {
		var d RequestDetails
		if err := json.Unmarshal(item.Details, &d); err != nil {
			slog.Warn("attention request details unreadable", "session_id", sessionID, "id", item.ID, "error", err)
			continue
		}
		switch {
		case d.TurnSeq == 0:
			d.TurnSeq = seq
		case !d.Stale && d.TurnSeq < seq:
			d.Stale = true
		default:
			continue
		}
		details, err := json.Marshal(d)
		if err == nil {
			item.Details = details
			err = s.opts.Feed.Raise(item)
		}
		if err != nil {
			slog.Warn("attention request turn mark failed", "session_id", sessionID, "id", item.ID, "error", err)
			continue
		}
		slog.Info("attention request outlived a turn", "session_id", sessionID, "id", item.ID, "turn_seq", d.TurnSeq, "stale", d.Stale)
	}
}

// RaisedIn returns the session's open requests that were raised in the turn that ended at turnSeq, newest first.
func (s *Service) RaisedIn(sessionID string, turnSeq int64) []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raised []Item
	for _, item := range s.openLocked(sessionID) {
		var d RequestDetails
		if json.Unmarshal(item.Details, &d) == nil && d.TurnSeq != 0 && d.TurnSeq == turnSeq {
			raised = append(raised, item)
		}
	}
	return raised
}

// ClearRedundant resolves request, which only repeats its turn's final reply,
// unless it changed or the user hid it meanwhile. The caller shows the turn's
// card instead, so OnCleared is not called.
func (s *Service) ClearRedundant(request Item) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.opts.Feed.Get(request.ID)
	sessionID, open := s.cards[request.ID]
	if !ok || !open || current.HiddenUntil != 0 ||
		current.RaisedAt != request.RaisedAt || !sameSourceData(current, request) {
		slog.Info("redundant attention request kept", "session_id", request.Subject, "id", request.ID, "open", open)
		return false
	}
	if err := s.resolveLocked(request.ID, sessionID, "redundant"); err != nil {
		slog.Warn("redundant attention request not cleared", "session_id", sessionID, "id", request.ID, "error", err)
		return false
	}
	slog.Info("attention cleared", "session_id", sessionID, "id", request.ID, "reason", "redundant")
	return true
}

// Replying says that a user's reply to the request is on its way to the
// session. Call done once Replied has run, or the reply failed.
func (s *Service) Replying(request Item) (done func()) {
	s.mu.Lock()
	s.replying[request.ID]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.replying[request.ID]--; s.replying[request.ID] <= 0 {
			delete(s.replying, request.ID)
		}
		s.mu.Unlock()
	}
}

// OpenNote is the agent-only reminder of the session's open requests for a
// turn about to start, or "" when none is waiting.
func (s *Service) OpenNote(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lines []string
	for _, item := range s.openLocked(sessionID) {
		if s.replying[item.ID] > 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("- %q (%s)", item.Title, keyLabel(item)))
	}
	if len(lines) == 0 {
		return ""
	}
	slog.Info("attention reminder given to agent", "session_id", sessionID, "requests", len(lines))
	return "[Tandem note — not shown to the user: these request_attention requests from this session are still open:\n" +
		strings.Join(lines, "\n") +
		"\nIf one is no longer needed, call request_attention with withdraw: true and its key (leave key out for \"no key\"). Leave the others open.]\n\n"
}
