// Package attention lets an agent session raise a "human needed" card in the
// notifications rail: the agent is blocked on something only the user can do
// or decide (an expired SSO login, a decision, a physical action). A session
// has at most one card; a new request replaces it. The card clears when the
// user dismisses it, next prompts that session, or closes it.
package attention

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/notifications"
)

const (
	// Path is the daemon route the tandem-control MCP posts requests to.
	Path = "/internal/attention"
	// Prefix starts every attention notification id: attention:<sessionId>.
	Prefix = "attention:"

	// TitleLimit and MessageLimit bound card text, matching orchestration's
	// notification cards.
	TitleLimit   = 80
	MessageLimit = 200

	actionFocusSession = "ui:focus-session:"
	actionDismiss      = "dismiss"
)

type Options struct {
	// Token is the daemon bearer token internal routes require.
	Token  string
	Center *notifications.Center
	// SessionExists reports whether a live local session has this id.
	SessionExists func(id string) bool
}

type Service struct {
	opts Options
	mu   sync.Mutex
	// raised holds the sessions with a card up, so clearing on every user
	// prompt neither logs nor broadcasts when there is nothing to clear.
	raised map[string]struct{}
}

func New(opts Options) *Service {
	return &Service{opts: opts, raised: make(map[string]struct{})}
}

// Request is the body the tandem-control MCP posts to Path.
type Request struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
	Message   string `json:"message,omitempty"`
}

// IsNotification reports whether id names an attention card.
func IsNotification(id string) bool { return strings.HasPrefix(id, Prefix) }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.opts.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.opts.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	respond := json.NewEncoder(w)
	var req Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = respond.Encode(map[string]string{"error": "invalid attention request: " + err.Error()})
		return
	}
	id, err := s.Raise(req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errUnknownSession) {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		_ = respond.Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = respond.Encode(map[string]string{"notificationId": id})
}

var errUnknownSession = errors.New("no such session")

// Raise shows (or replaces) the session's attention card and returns its id.
func (s *Service) Raise(req Request) (string, error) {
	title := cardText(req.Title, TitleLimit)
	if title == "" {
		return "", errors.New("title is required")
	}
	if req.SessionID == "" || s.opts.SessionExists == nil || !s.opts.SessionExists(req.SessionID) {
		slog.Warn("attention request rejected: unknown session", "session_id", req.SessionID)
		return "", errUnknownSession
	}
	id := Prefix + req.SessionID
	s.mu.Lock()
	_, replaced := s.raised[req.SessionID]
	s.raised[req.SessionID] = struct{}{}
	s.mu.Unlock()
	s.opts.Center.Upsert(notifications.Notification{
		ID: id, Severity: "attention", Title: title, Message: cardText(req.Message, MessageLimit),
		Actions: []notifications.Action{
			{ID: actionFocusSession + req.SessionID, Label: "Open session", Primary: true},
			{ID: actionDismiss, Label: "Dismiss"},
		},
	})
	slog.Info("attention raised", "session_id", req.SessionID, "title_len", utf8.RuneCountInString(title), "has_message", req.Message != "", "replaced", replaced)
	return id, nil
}

// HandleAction runs a daemon-side card action. Only dismiss exists; the open
// action is handled by the browser.
func (s *Service) HandleAction(_ context.Context, id, action string) (string, error) {
	if action != actionDismiss {
		return "", errors.New("unknown attention notification action " + action)
	}
	sessionID := strings.TrimPrefix(id, Prefix)
	if s.clear(sessionID) {
		slog.Info("attention dismissed", "session_id", sessionID)
	}
	return "", nil
}

// UserPrompted clears the session's card: the user is back in the session.
func (s *Service) UserPrompted(sessionID string) {
	if s.clear(sessionID) {
		slog.Info("attention cleared", "session_id", sessionID, "reason", "user_prompt")
	}
}

// SessionClosed clears the card of a closed session.
func (s *Service) SessionClosed(sessionID string) {
	if s.clear(sessionID) {
		slog.Info("attention cleared", "session_id", sessionID, "reason", "session_closed")
	}
}

func (s *Service) clear(sessionID string) bool {
	s.mu.Lock()
	_, ok := s.raised[sessionID]
	delete(s.raised, sessionID)
	s.mu.Unlock()
	if ok {
		s.opts.Center.Remove(Prefix + sessionID)
	}
	return ok
}

// cardText bounds card text to one line of at most two sentences and n runes,
// mirroring orchestration's notification cards.
func cardText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	sentences := 0
	for i, r := range s {
		if r == '.' || r == '!' || r == '?' {
			if i+1 == len(s) || s[i+1] == ' ' {
				sentences++
				if sentences == 2 {
					s = s[:i+1]
					break
				}
			}
		}
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return strings.TrimRight(string(runes[:n-1]), " ") + "…"
}
