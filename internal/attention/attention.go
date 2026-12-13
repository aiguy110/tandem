// Package attention lets an agent session raise a "human needed" card in the
// notifications rail: the agent is blocked on something only the user can do
// or decide (an expired SSO login, a decision, a physical action). A session
// has up to MaxCardsPerSession cards, one per key; raising a key that is
// already up replaces that card. Cards are saved in the store so a daemon
// restart shows them again. A card clears when the user dismisses it; all of a
// session's cards clear when the user next prompts that session or closes it.
package attention

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// Path is the daemon route the tandem-control MCP posts requests to.
	Path = "/internal/attention"
	// Prefix starts every attention notification id: attention:<sessionId>
	// for the unkeyed card, attention:<sessionId>:<key> for a keyed one.
	Prefix = "attention:"

	// TitleLimit and MessageLimit bound card text, matching orchestration's
	// notification cards.
	TitleLimit   = 80
	MessageLimit = 200
	// MaxCardsPerSession bounds how many cards one session can have up.
	MaxCardsPerSession = 5

	actionFocusSession = "ui:focus-session:"
	actionDismiss      = "dismiss"
)

// keyPattern is the shape of an optional card key: a short lowercase slug.
var keyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

type Options struct {
	// Token is the daemon bearer token internal routes require.
	Token  string
	Center *notifications.Center
	// Store keeps open cards across daemon restarts.
	Store *store.Store
	// SessionExists reports whether a live local session has this id.
	SessionExists func(id string) bool
}

type card struct {
	store.AttentionCard
	id string
}

type Service struct {
	opts Options
	// mu serializes every change so the store, the maps and the
	// notification center agree.
	mu sync.Mutex
	// cards holds the open cards by notification id. Session ids are free
	// text, so dismiss looks its card up here instead of parsing the id.
	cards map[string]card
	// sessions holds the notification ids of each session's open cards, so
	// clearing on every user prompt neither touches the store nor
	// broadcasts when there is nothing to clear.
	sessions map[string]map[string]struct{}
}

// New loads the saved cards. They are tracked (and cleared by the user's
// prompts) at once; Restore shows them once sessions are back.
func New(opts Options) (*Service, error) {
	saved, err := opts.Store.AttentionCards()
	if err != nil {
		return nil, fmt.Errorf("load attention cards: %w", err)
	}
	s := &Service{opts: opts, cards: make(map[string]card, len(saved)), sessions: make(map[string]map[string]struct{})}
	for _, c := range saved {
		s.track(card{AttentionCard: c, id: notificationID(c.SessionID, c.Key)})
	}
	return s, nil
}

// Request is the body the tandem-control MCP posts to Path.
type Request struct {
	SessionID string `json:"sessionId"`
	// Key names the card among the session's cards; "" is the unkeyed card.
	Key     string `json:"key,omitempty"`
	Title   string `json:"title"`
	Message string `json:"message,omitempty"`
}

// IsNotification reports whether id names an attention card.
func IsNotification(id string) bool { return strings.HasPrefix(id, Prefix) }

func notificationID(sessionID, key string) string {
	if key == "" {
		return Prefix + sessionID
	}
	return Prefix + sessionID + ":" + key
}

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
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errInvalid):
			status = http.StatusBadRequest
		case errors.Is(err, errUnknownSession):
			status = http.StatusNotFound
		case errors.Is(err, errTooManyCards):
			status = http.StatusConflict
		}
		w.WriteHeader(status)
		_ = respond.Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = respond.Encode(map[string]string{"notificationId": id})
}

var (
	errInvalid        = errors.New("invalid attention request")
	errUnknownSession = errors.New("no such session")
	errTooManyCards   = fmt.Errorf("this session already has %d attention cards up; raise one of their keys again to replace that card, or wait for the user to clear them", MaxCardsPerSession)
)

// Raise shows (or replaces) the session's card with req.Key and returns its
// notification id.
func (s *Service) Raise(req Request) (string, error) {
	title := cardText(req.Title, TitleLimit)
	if title == "" {
		return "", fmt.Errorf("%w: title is required", errInvalid)
	}
	if req.Key != "" && !keyPattern.MatchString(req.Key) {
		return "", fmt.Errorf("%w: key must be 1-40 lowercase letters, digits, '-' or '_', starting with a letter or digit", errInvalid)
	}
	if req.SessionID == "" || s.opts.SessionExists == nil || !s.opts.SessionExists(req.SessionID) {
		slog.Warn("attention request rejected: unknown session", "session_id", req.SessionID)
		return "", errUnknownSession
	}
	id := notificationID(req.SessionID, req.Key)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, replaced := s.cards[id]
	if !replaced && len(s.sessions[req.SessionID]) >= MaxCardsPerSession {
		slog.Warn("attention request rejected: too many cards", "session_id", req.SessionID, "key", req.Key, "limit", MaxCardsPerSession)
		return "", errTooManyCards
	}
	saved, err := s.opts.Store.PutAttentionCard(store.AttentionCard{SessionID: req.SessionID, Key: req.Key, Title: title, Message: cardText(req.Message, MessageLimit)})
	if err != nil {
		slog.Warn("attention request failed: save card", "session_id", req.SessionID, "key", req.Key, "error", err)
		return "", fmt.Errorf("save attention card: %w", err)
	}
	c := card{AttentionCard: saved, id: id}
	s.track(c)
	s.show(c)
	slog.Info("attention raised", "session_id", req.SessionID, "key", req.Key, "title_len", utf8.RuneCountInString(title), "has_message", req.Message != "", "replaced", replaced)
	return id, nil
}

// Restore shows the saved cards of sessions that came back and deletes those
// of sessions that did not. Call it once the daemon's sessions are restored.
func (s *Service) Restore() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	// SessionExists may wait on a session's restore, so it runs unlocked.
	gone := make(map[string]bool)
	for _, id := range ids {
		if s.opts.SessionExists == nil || !s.opts.SessionExists(id) {
			gone[id] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range gone {
		s.clearLocked(id)
	}
	// Cards cleared or raised meanwhile are already reflected in s.cards.
	open := make([]card, 0, len(s.cards))
	for _, c := range s.cards {
		open = append(open, c)
	}
	sort.Slice(open, func(i, j int) bool {
		if open[i].RaisedAt != open[j].RaisedAt {
			return open[i].RaisedAt < open[j].RaisedAt
		}
		return open[i].id < open[j].id
	})
	for _, c := range open {
		s.show(c)
	}
	slog.Info("attention cards restored", "count", len(open), "dropped_sessions", len(gone))
}

// HandleAction runs a daemon-side card action. Only dismiss exists; the open
// action is handled by the browser.
func (s *Service) HandleAction(_ context.Context, id, action string) (string, error) {
	if action != actionDismiss {
		return "", errors.New("unknown attention notification action " + action)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cards[id]
	if !ok {
		return "", nil
	}
	if err := s.opts.Store.DeleteAttentionCard(c.SessionID, c.Key); err != nil {
		slog.Warn("attention card delete failed", "session_id", c.SessionID, "key", c.Key, "error", err)
	}
	s.untrack(c)
	s.opts.Center.Remove(id)
	slog.Info("attention dismissed", "session_id", c.SessionID, "key", c.Key)
	return "", nil
}

// UserPrompted clears the session's cards: the user is back in the session.
func (s *Service) UserPrompted(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.clearLocked(sessionID); n > 0 {
		slog.Info("attention cleared", "session_id", sessionID, "count", n, "reason", "user_prompt")
	}
}

// SessionClosed clears the cards of a closed session.
func (s *Service) SessionClosed(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.clearLocked(sessionID); n > 0 {
		slog.Info("attention cleared", "session_id", sessionID, "count", n, "reason", "session_closed")
	}
}

// clearLocked removes every card of a session and returns how many there
// were.
func (s *Service) clearLocked(sessionID string) int {
	ids, ok := s.sessions[sessionID]
	if !ok {
		return 0
	}
	if err := s.opts.Store.DeleteAttentionCards(sessionID); err != nil {
		slog.Warn("attention cards delete failed", "session_id", sessionID, "error", err)
	}
	delete(s.sessions, sessionID)
	for id := range ids {
		delete(s.cards, id)
		s.opts.Center.Remove(id)
	}
	return len(ids)
}

func (s *Service) track(c card) {
	s.cards[c.id] = c
	ids := s.sessions[c.SessionID]
	if ids == nil {
		ids = make(map[string]struct{})
		s.sessions[c.SessionID] = ids
	}
	ids[c.id] = struct{}{}
}

func (s *Service) untrack(c card) {
	delete(s.cards, c.id)
	if ids := s.sessions[c.SessionID]; ids != nil {
		delete(ids, c.id)
		if len(ids) == 0 {
			delete(s.sessions, c.SessionID)
		}
	}
}

func (s *Service) show(c card) {
	s.opts.Center.Upsert(notifications.Notification{
		ID: c.id, Severity: "attention", Title: c.Title, Message: c.Message,
		Actions: []notifications.Action{
			{ID: actionFocusSession + c.SessionID, Label: "Open session", Primary: true},
			{ID: actionDismiss, Label: "Dismiss"},
		},
	})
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
