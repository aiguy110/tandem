// Package attention tracks things that need the user's attention. The
// request_attention service lets a session raise up to MaxCardsPerSession
// blocking requests, one per key, in the persistent attention feed.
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
	"time"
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
	// BodyLimit bounds the full markdown message kept in the item's details,
	// which the session's attention panel renders; the card shows only the
	// MessageLimit summary.
	BodyLimit = 4000
	// MaxCardsPerSession bounds how many cards one session can have up.
	MaxCardsPerSession = 5

	requestKind        = "request_attention"
	actionFocusSession = "ui:focus-session:"
	actionDismiss      = "dismiss"
)

// keyPattern is the shape of an optional card key: a short lowercase slug.
var keyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

type Options struct {
	// Token is the daemon bearer token internal routes require.
	Token string
	Feed  *Feed
	// Center optionally projects cards to legacy notification clients.
	Center *notifications.Center
	// Store is the migration source for pre-feed cards.
	Store *store.Store
	// SessionExists reports whether a live local session has this id.
	SessionExists func(id string) bool
	// AnswerWait is how long a request with questions blocks for the
	// session's agent before returning UnansweredText; nil means
	// DefaultAnswerWait.
	AnswerWait func(sessionID string) time.Duration
	// Deliver sends text to the session as a user message: the answers to
	// questions submitted after their call stopped waiting.
	Deliver func(ctx context.Context, sessionID, text string) error
	// OnCleared hears about a request the user or the agent cleared while its
	// session lives on. It runs without the service's lock held.
	OnCleared func(request Item)
}

type Service struct {
	opts Options
	// mu serializes changes to the feed, indexes and legacy projection.
	mu sync.Mutex
	// cards maps open IDs to sessions without parsing the notification IDs.
	cards map[string]string
	// sessions indexes each session's open IDs, avoiding feed access on a
	// user prompt that has nothing to clear.
	sessions map[string]map[string]struct{}
	// forms holds the questions of open cards that ask any.
	forms map[string]*cardForm
	// replying counts the replies to a card that are on their way to its
	// session, so that turn's reminder does not list it.
	replying map[string]int
}

// New imports pre-feed cards and indexes saved requests. Restore reconciles
// those requests against the sessions that came back.
func New(opts Options) (*Service, error) {
	saved, err := opts.Store.AttentionCards()
	if err != nil {
		return nil, fmt.Errorf("load legacy attention cards: %w", err)
	}
	for _, c := range saved {
		id := notificationID(c.SessionID, c.Key)
		// A prior startup may have saved this item without deleting the
		// legacy row. Do not overwrite it or reopen a resolved lifetime.
		if _, exists := opts.Feed.Get(id); !exists {
			item := requestItem(id, c.SessionID, c.Title, c.Message, c.Message, nil, c.RaisedAt, cardActions(c.SessionID))
			if err := opts.Feed.Raise(item); err != nil {
				return nil, fmt.Errorf("import legacy attention card %q: %w", id, err)
			}
		}
		if err := opts.Store.DeleteAttentionCard(c.SessionID, c.Key); err != nil {
			return nil, fmt.Errorf("delete imported legacy attention card %q: %w", id, err)
		}
	}
	s := &Service{
		opts: opts, cards: make(map[string]string), sessions: make(map[string]map[string]struct{}),
		forms: make(map[string]*cardForm), replying: make(map[string]int),
	}
	for _, item := range opts.Feed.List("open", 0, nil) {
		if item.Kind == requestKind {
			s.track(item.ID, item.Subject)
			// No call survives a restart, so a saved form's answers become a
			// user message.
			if questions := questionsOf(item); len(questions) > 0 {
				s.forms[item.ID] = &cardForm{title: item.Title, questions: questions}
			}
		}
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
	// Questions, when present, make the card a form and the request block
	// until the user submits it or the answer wait passes.
	Questions []Question `json:"questions,omitempty"`
	// Withdraw closes the card with Key instead of raising one.
	Withdraw bool `json:"withdraw,omitempty"`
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
	var id string
	var waiter chan Outcome
	var err error
	if req.Withdraw {
		id, err = s.Withdraw(req.SessionID, req.Key)
	} else {
		id, waiter, err = s.raise(req, true)
	}
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errInvalid):
			status = http.StatusBadRequest
		case errors.Is(err, errUnknownSession), errors.Is(err, errNoRequest):
			status = http.StatusNotFound
		case errors.Is(err, errTooManyCards):
			status = http.StatusConflict
		}
		w.WriteHeader(status)
		_ = respond.Encode(map[string]string{"error": err.Error()})
		return
	}
	if waiter == nil {
		_ = respond.Encode(map[string]string{"notificationId": id})
		return
	}
	wait := DefaultAnswerWait
	if s.opts.AnswerWait != nil {
		wait = s.opts.AnswerWait(req.SessionID)
	}
	slog.Info("attention questions awaiting answer", "session_id", req.SessionID, "id", id, "questions", len(req.Questions), "wait", wait)
	out := s.await(r.Context(), id, waiter, wait)
	slog.Info("attention questions wait ended", "session_id", req.SessionID, "id", id, "status", out.Status)
	_ = respond.Encode(out)
}

var (
	errInvalid        = errors.New("invalid attention request")
	errUnknownSession = errors.New("no such session")
	errTooManyCards   = fmt.Errorf("this session already has %d attention cards up; raise one of their keys again to replace that card, or withdraw one that is no longer needed", MaxCardsPerSession)
)

// Raise shows (or replaces) the session's card with req.Key and returns its
// notification id. Answers to its questions, if any, arrive as a user message.
func (s *Service) Raise(req Request) (string, error) {
	id, _, err := s.raise(req, false)
	return id, err
}

// raise is Raise; with wait and questions it also returns the channel the
// card's outcome is sent on while the caller blocks.
func (s *Service) raise(req Request, wait bool) (string, chan Outcome, error) {
	title := cardText(req.Title, TitleLimit)
	if title == "" {
		return "", nil, fmt.Errorf("%w: title is required", errInvalid)
	}
	if req.Key != "" && !keyPattern.MatchString(req.Key) {
		return "", nil, fmt.Errorf("%w: key must be 1-40 lowercase letters, digits, '-' or '_', starting with a letter or digit", errInvalid)
	}
	questions, err := normalizeQuestions(req.Questions)
	if err != nil {
		return "", nil, err
	}
	if req.SessionID == "" || s.opts.SessionExists == nil || !s.opts.SessionExists(req.SessionID) {
		slog.Warn("attention request rejected: unknown session", "session_id", req.SessionID)
		return "", nil, errUnknownSession
	}
	id := notificationID(req.SessionID, req.Key)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, replaced := s.cards[id]
	if !replaced && len(s.sessions[req.SessionID]) >= MaxCardsPerSession {
		slog.Warn("attention request rejected: too many cards", "session_id", req.SessionID, "key", req.Key, "limit", MaxCardsPerSession)
		return "", nil, errTooManyCards
	}
	actions := cardActions(req.SessionID)
	item := requestItem(id, req.SessionID, title, cardText(plainText(req.Message), MessageLimit), bodyText(req.Message), questions, 0, actions)
	if err := s.opts.Feed.Raise(item); err != nil {
		slog.Warn("attention request failed: save card", "session_id", req.SessionID, "key", req.Key, "error", err)
		return "", nil, fmt.Errorf("save attention card: %w", err)
	}
	s.track(id, req.SessionID)
	s.signalLocked(id, Outcome{Status: "replaced", Text: ReplacedText})
	delete(s.forms, id)
	var waiter chan Outcome
	if len(questions) > 0 {
		form := &cardForm{title: title, questions: questions}
		if wait {
			waiter = make(chan Outcome, 1)
			form.waiter = waiter
		}
		s.forms[id] = form
	}
	s.show(item, actions)
	slog.Info("attention raised", "session_id", req.SessionID, "key", req.Key, "title_len", utf8.RuneCountInString(title), "has_message", req.Message != "", "questions", len(questions), "replaced", replaced)
	return id, waiter, nil
}

// Restore expires requests whose sessions did not come back and projects the
// live cards to older clients. Call it once the daemon's sessions are restored.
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
		s.clearLocked(id, "expired", false)
	}
	if s.opts.Center == nil {
		return
	}
	items := s.opts.Feed.List("open", 0, nil)
	open := items[:0]
	for _, item := range items {
		if item.Kind == requestKind && !gone[item.Subject] {
			open = append(open, item)
		}
	}
	sort.Slice(open, func(i, j int) bool {
		if open[i].RaisedAt != open[j].RaisedAt {
			return open[i].RaisedAt < open[j].RaisedAt
		}
		return open[i].ID < open[j].ID
	})
	for _, item := range open {
		s.show(item, cardActions(item.Subject))
	}
	slog.Info("attention cards restored", "count", len(open), "missing_sessions", len(gone))
}

// HandleAction runs a daemon-side card action. Only dismiss exists; the open
// action is handled by the browser.
func (s *Service) HandleAction(_ context.Context, id, action string) (string, error) {
	if action != actionDismiss {
		return "", errors.New("unknown attention notification action " + action)
	}
	s.mu.Lock()
	sessionID, ok := s.cards[id]
	if !ok {
		s.mu.Unlock()
		return "", nil
	}
	if err := s.resolveLocked(id, sessionID, "dismissed"); err != nil {
		s.mu.Unlock()
		return "", err
	}
	cleared, _ := s.opts.Feed.Get(id)
	s.mu.Unlock()
	slog.Info("attention dismissed", "session_id", sessionID, "id", id)
	s.cleared(cleared)
	return "", nil
}

// cleared reports requests that were resolved. Call it without mu held.
func (s *Service) cleared(requests ...Item) {
	if s.opts.OnCleared == nil {
		return
	}
	for _, request := range requests {
		s.opts.OnCleared(request)
	}
}

// UserPrompted clears the session's cards: the user is back in the session.
// Cards with questions stay until the user submits or dismisses them.
func (s *Service) UserPrompted(sessionID string) {
	s.mu.Lock()
	cleared := s.clearLocked(sessionID, "answered", true)
	s.mu.Unlock()
	if len(cleared) > 0 {
		slog.Info("attention cleared", "session_id", sessionID, "count", len(cleared), "reason", "user_prompt")
		s.cleared(cleared...)
	}
}

// SessionClosed expires the cards of a closed session.
func (s *Service) SessionClosed(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cleared := s.clearLocked(sessionID, "expired", false); len(cleared) > 0 {
		slog.Info("attention cleared", "session_id", sessionID, "count", len(cleared), "reason", "session_closed")
	}
}

// clearLocked resolves a session's open cards, except those with questions
// when keepForms, and returns the ones it resolved.
func (s *Service) clearLocked(sessionID, resolution string, keepForms bool) []Item {
	var cleared []Item
	for id := range s.sessions[sessionID] {
		if keepForms && s.forms[id] != nil {
			continue
		}
		if err := s.resolveLocked(id, sessionID, resolution); err != nil {
			slog.Warn("attention card resolution failed", "session_id", sessionID, "id", id, "error", err)
			continue
		}
		if item, ok := s.opts.Feed.Get(id); ok {
			cleared = append(cleared, item)
		}
	}
	return cleared
}

func (s *Service) resolveLocked(id, sessionID, resolution string) error {
	if err := s.opts.Feed.Resolve(id, resolution); err != nil {
		return fmt.Errorf("resolve attention card %q: %w", id, err)
	}
	switch resolution {
	case "dismissed":
		s.signalLocked(id, Outcome{Status: "dismissed", Text: DismissedText})
	default:
		s.signalLocked(id, Outcome{Status: "expired", Text: ExpiredText})
	}
	delete(s.forms, id)
	delete(s.cards, id)
	ids := s.sessions[sessionID]
	delete(ids, id)
	if len(ids) == 0 {
		delete(s.sessions, sessionID)
	}
	if s.opts.Center != nil {
		s.opts.Center.Remove(id)
	}
	return nil
}

func (s *Service) track(id, sessionID string) {
	s.cards[id] = sessionID
	ids := s.sessions[sessionID]
	if ids == nil {
		ids = make(map[string]struct{})
		s.sessions[sessionID] = ids
	}
	ids[id] = struct{}{}
}

func requestItem(id, sessionID, title, message, body string, questions []Question, raisedAt int64, actions []notifications.Action) Item {
	details, _ := json.Marshal(RequestDetails{Actions: actions, Body: body, Questions: questions})
	return Item{
		ID: id, Kind: requestKind, Subject: sessionID, SourceRef: id,
		Title: title, Message: message, Severity: "attention", Blocking: true,
		RaisedAt: raisedAt, Details: details,
	}
}

func cardActions(sessionID string) []notifications.Action {
	return []notifications.Action{
		{ID: actionFocusSession + sessionID, Label: "Open session", Primary: true},
		{ID: actionDismiss, Label: "Dismiss"},
	}
}

func (s *Service) show(item Item, actions []notifications.Action) {
	if s.opts.Center != nil {
		s.opts.Center.Upsert(notifications.Notification{
			ID: item.ID, Severity: item.Severity, Title: item.Title, Message: item.Message, Actions: actions,
		})
	}
}

// bodyText keeps the message's markdown layout, bounded to BodyLimit runes.
func bodyText(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= BodyLimit {
		return s
	}
	runes := []rune(s)
	return strings.TrimRight(string(runes[:BodyLimit-1]), " \n") + "…"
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
