package orchestration

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

// Intent actions and statuses.
const (
	IntentInject = "inject"
	IntentWake   = "wake"
)

const (
	maxArmedTimers = 50
	maxLiveIntents = 50
	// sameSessionDelay is the longest delay after which a per-thread
	// paddler's timer wakes the session that set it by default. Later than
	// that the model provider's prompt cache has expired, so resuming the
	// old context costs more than starting a fresh session.
	sameSessionDelay   = time.Hour
	minTimerDelay      = time.Minute
	maxTimerDelay      = 365 * 24 * time.Hour
	maxTimerNote       = 500
	defaultCooldown    = 24 * time.Hour
	defaultMaxFires    = 3
	maxMaxFires        = 100
	defaultIntentLife  = 90 * 24 * time.Hour
	maxIntentLife      = 365 * 24 * time.Hour
	maxIntentCooldown  = 30 * 24 * time.Hour
	maxDescriptionLen  = 300
	toolRequestMaxBody = 1 << 20
)

// toolOps are the tandem-paddlers tool operations served here.
var toolOps = map[string]bool{
	paddlermcp.ToolTriggersPropose: true, paddlermcp.ToolTriggersList: true,
	paddlermcp.ToolTimerSet: true, paddlermcp.ToolTimerList: true, paddlermcp.ToolTimerCancel: true,
	paddlermcp.ToolIntentCreate: true, paddlermcp.ToolIntentList: true, paddlermcp.ToolIntentCancel: true,
	paddlermcp.ToolDashboardSet: true,
}

// HandlesPath reports whether ServeHTTP owns a daemon route.
func HandlesPath(path string) bool {
	op, ok := strings.CutPrefix(path, paddlermcp.Path)
	return ok && (toolOps[op] || collectionOps[op])
}

type toolRequest struct {
	SessionID string `json:"sessionId"`
	// triggers_propose
	Name        string          `json:"name"`
	Match       json.RawMessage `json:"match"`
	Action      json.RawMessage `json:"action"`
	DebounceSec *int            `json:"debounceSec"`
	MaxPerHour  *int            `json:"maxPerHour"`
	Reason      string          `json:"reason"`
	// Replaces names the caller's trigger the proposal updates in place.
	Replaces string `json:"replaces"`
	// timer_set
	At      string `json:"at"`
	In      string `json:"in"`
	Note    string `json:"note"`
	Session string `json:"session"`
	// intent_create
	Description string `json:"description"`
	Cooldown    string `json:"cooldown"`
	MaxFires    *int   `json:"maxFires"`
	ExpiresIn   string `json:"expiresIn"`
	// *_cancel, and the document id of collection_*
	ID string `json:"id"`
	// collection_*
	Collection string          `json:"collection"`
	Data       json.RawMessage `json:"data"`
	Merge      json.RawMessage `json:"merge"`
	IfRevision *int64          `json:"ifRevision"`
	Where      json.RawMessage `json:"where"`
	OrderBy    string          `json:"orderBy"`
	Limit      *int            `json:"limit"`
	Cursor     string          `json:"cursor"`
	// Paddler names another paddler whose collections a read targets.
	Paddler string `json:"paddler"`
	// collection_configure
	Private *bool `json:"private"`
	// dashboard_set: empty unpins, absent is invalid.
	ArtifactID *string `json:"artifactId"`
}

// ServeHTTP serves the agent tools the tandem-paddlers MCP bridge POSTs to
// /internal/paddlers/<op> with the caller's sessionId.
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
	op := strings.TrimPrefix(r.URL.Path, paddlermcp.Path)
	w.Header().Set("Content-Type", "application/json")
	respond := json.NewEncoder(w)
	var req toolRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, toolRequestMaxBody)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = respond.Encode(map[string]string{"error": "invalid tool arguments: " + err.Error()})
		return
	}
	var result any
	var err error
	if op == paddlermcp.ToolDashboardSet {
		result, err = s.setDashboard(r.Context(), req)
	} else {
		result, err = s.tool(op, req)
	}
	if err != nil {
		slog.Warn("orchestration tool rejected", "action", op, "session_id", req.SessionID, "error", err)
		w.WriteHeader(http.StatusBadRequest)
		_ = respond.Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = respond.Encode(result)
}

func (s *Service) tool(op string, req toolRequest) (any, error) {
	if collectionOps[op] {
		return s.collectionTool(op, req)
	}
	if s.opts.Sessions.Get(req.SessionID) == nil {
		return nil, errors.New("no such live session")
	}
	owner := s.callerOwner(req.SessionID)
	switch op {
	case paddlermcp.ToolTriggersPropose:
		return s.proposeTrigger(req, owner)
	case paddlermcp.ToolTriggersList:
		triggers, err := s.triggerViews(owner)
		return map[string]any{"owner": owner, "triggers": triggers}, err
	}
	if owner == OwnerUser {
		return nil, errors.New(op + " is only available to sessions of a standing paddler")
	}
	switch op {
	case paddlermcp.ToolTimerSet:
		return s.setTimer(req, owner)
	case paddlermcp.ToolTimerList:
		timers, err := s.timerViews(owner)
		if err != nil {
			return nil, err
		}
		schedules, err := s.scheduleViews(owner)
		return map[string]any{"timers": timers, "schedules": schedules}, err
	case paddlermcp.ToolTimerCancel:
		if err := s.cancelTimer(req.ID, owner, req.SessionID); err != nil {
			return nil, err
		}
		return map[string]any{"id": req.ID, "status": "cancelled"}, nil
	case paddlermcp.ToolIntentCreate:
		return s.createIntent(req, owner)
	case paddlermcp.ToolIntentList:
		intents, err := s.intentViews(owner)
		return map[string]any{"intents": intents}, err
	case paddlermcp.ToolIntentCancel:
		if err := s.cancelIntent(req.ID, owner, req.SessionID); err != nil {
			return nil, err
		}
		return map[string]any{"id": req.ID, "status": "cancelled"}, nil
	}
	return nil, errors.New("unknown orchestration operation")
}

// callerOwner is the slug of the caller's registered paddler, else "user".
func (s *Service) callerOwner(sessionID string) string {
	ident := s.opts.Sessions.SessionPaddler(sessionID)
	if ident == nil || ident.Slug == "" {
		return OwnerUser
	}
	row, err := s.opts.Store.Paddler(ident.Slug)
	if err != nil || row == nil || row.Status == "archived" {
		return OwnerUser
	}
	return ident.Slug
}

// callerThread is the conversation thread a per-thread paddler session was
// started for ("" for any other session): what its intents, and the timers
// that wake the same session, continue when they fire.
func (s *Service) callerThread(sessionID string) string {
	t, err := s.opts.Store.PaddlerThreadOfSession(sessionID)
	if err != nil {
		slog.Warn("paddler session thread lookup failed; timer or intent starts a fresh thread", "session_id", sessionID, "error", err)
		return ""
	}
	if t == nil {
		return ""
	}
	return t.Thread
}

func (s *Service) proposeTrigger(req toolRequest, owner string) (any, error) {
	spec := TriggerSpec{Name: req.Name, DebounceSec: req.DebounceSec, MaxPerHour: req.MaxPerHour}
	if len(req.Match) == 0 || json.Unmarshal(req.Match, &spec.Match) != nil {
		return nil, errors.New("match must be an object {kind, fields?, scope?, keywords?}")
	}
	if len(req.Action) == 0 || json.Unmarshal(req.Action, &spec.Action) != nil {
		return nil, errors.New("action must be an object {type, ...}")
	}
	spec, err := spec.normalize(owner, false)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.Reason)
	if utf8.RuneCountInString(reason) > maxReasonLen {
		return nil, fmt.Errorf("reason is at most %d characters", maxReasonLen)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	id := newID("trg")
	row := store.OrchTrigger{ID: id, Owner: owner, Name: spec.Name, Spec: string(data), DebounceSec: *spec.DebounceSec,
		MaxPerHour: *spec.MaxPerHour, Status: TriggerProposed, Reason: reason, ProposerSession: req.SessionID, CreatedAt: s.now().UnixMilli(),
		Replaces: strings.TrimSpace(req.Replaces)}
	if row.Replaces == "" {
		if err := s.opts.Store.AddOrchestrationTrigger(row); err != nil {
			return nil, err
		}
	} else {
		target, err := s.opts.Store.OrchestrationTrigger(row.Replaces)
		switch {
		case err != nil:
			return nil, err
		case target == nil || target.Owner != owner:
			return nil, fmt.Errorf("replaces: you own no trigger %s; see triggers_list", row.Replaces)
		case target.Declared:
			return nil, errors.New("replaces: that trigger is declared in your paddler.md; propose a paddler.md revision instead")
		case target.Status == TriggerProposed:
			return nil, errors.New("replaces: that trigger is still a proposal; replace an approved trigger")
		}
		superseded, err := s.opts.Store.ProposeOrchestrationTriggerReplacement(row)
		if err != nil {
			return nil, err
		}
		for _, old := range superseded {
			slog.Info("trigger replacement proposal superseded", "trigger_id", old, "by", id, "replaces", row.Replaces, "owner", owner)
			if s.opts.OnTriggerDeleted != nil {
				s.opts.OnTriggerDeleted(old)
			}
		}
	}
	if s.opts.OnTriggerProposed != nil {
		s.opts.OnTriggerProposed(row)
	}
	slog.Info("trigger proposed", "trigger_id", id, "owner", owner, "session_id", req.SessionID, "event_kind", spec.Match.Kind, "action", spec.Action.Type, "replaces", row.Replaces)
	s.changed()
	out := map[string]any{"triggerId": id, "status": TriggerProposed}
	if row.Replaces != "" {
		out["replaces"] = row.Replaces
	}
	return out, nil
}

func (s *Service) setTimer(req toolRequest, owner string) (any, error) {
	now := s.now()
	var fireAt time.Time
	switch {
	case req.At != "" && req.In != "":
		return nil, errors.New("give either at or in, not both")
	case req.At != "":
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(req.At))
		if err != nil {
			return nil, errors.New("at must be an RFC 3339 time, e.g. 2026-12-11T09:00:00-05:00")
		}
		fireAt = at
	case req.In != "":
		d, err := parseDuration(req.In)
		if err != nil {
			return nil, err
		}
		fireAt = now.Add(d)
	default:
		return nil, errors.New("timer_set needs at or in")
	}
	delay := fireAt.Sub(now)
	if delay < minTimerDelay || delay > maxTimerDelay {
		return nil, errors.New("a timer fires between 1 minute and 1 year from now")
	}
	switch req.Session {
	case "", timerSame, timerFresh:
	default:
		return nil, errors.New(`session must be "same" or "fresh"`)
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || utf8.RuneCountInString(note) > maxTimerNote {
		return nil, fmt.Errorf("a timer needs a note of at most %d characters", maxTimerNote)
	}
	t := store.OrchTimer{ID: newID("tmr"), Slug: owner, Note: note, FireAt: fireAt.UnixMilli(), CreatedAt: now.UnixMilli(), Status: "armed"}
	wakes, err := s.routeTimer(&t, req.SessionID, req.Session, delay)
	if err != nil {
		return nil, err
	}
	if err := s.opts.Store.AddOrchestrationTimer(t, maxArmedTimers); err != nil {
		if errors.Is(err, store.ErrOrchestrationLimit) {
			return nil, fmt.Errorf("a paddler has at most %d armed timers; cancel one first", maxArmedTimers)
		}
		return nil, err
	}
	slog.Info("timer set", "timer_id", t.ID, "paddler", owner, "session_id", req.SessionID, "thread", t.Thread, "requested_session", req.Session, "wakes", wakes, "fire_at", fireAt.UTC().Format(time.RFC3339))
	s.changed()
	s.wake()
	view := timerView(t)
	view.Session = wakes
	return view, nil
}

// The sessions a per-thread paddler's timer can wake.
const (
	timerSame  = "same"
	timerFresh = "fresh"
)

// routeTimer picks the session t wakes and returns the choice, "" when the
// paddler's session policy decides instead of the timer. want is timer_set's
// session argument.
func (s *Service) routeTimer(t *store.OrchTimer, sessionID, want string, delay time.Duration) (string, error) {
	row, err := s.opts.Store.Paddler(t.Slug)
	if err != nil {
		return "", err
	}
	if row == nil || row.Lanes <= 1 {
		if want != timerFresh {
			t.Thread = s.callerThread(sessionID)
		}
		return "", nil
	}
	if want == "" {
		want = timerSame
		if delay > sameSessionDelay {
			want = timerFresh
		}
	}
	if want == timerFresh {
		t.SetBy = sessionID
		return want, nil
	}
	if t.Thread = s.callerThread(sessionID); t.Thread == "" {
		// The primary holds no thread until it sends a message; give it one
		// so that the timer comes back to it.
		t.Thread = "timer:" + t.ID
		if _, err := s.opts.Store.AddPaddlerThread(t.Slug, t.Thread, sessionID); err != nil {
			return "", err
		}
	}
	return want, nil
}

func (s *Service) createIntent(req toolRequest, owner string) (any, error) {
	description := strings.TrimSpace(req.Description)
	if description == "" || utf8.RuneCountInString(description) > maxDescriptionLen {
		return nil, fmt.Errorf("an intent needs a description of at most %d characters", maxDescriptionLen)
	}
	var match Match
	if len(req.Match) == 0 || json.Unmarshal(req.Match, &match) != nil {
		return nil, errors.New("match must be an object {kind, fields?, scope?, keywords?}")
	}
	if match.Host != "" {
		return nil, errLocalMatch
	}
	match, err := match.normalize(owner)
	if err != nil {
		return nil, err
	}
	action := IntentInject
	if len(req.Action) > 0 && string(req.Action) != "null" {
		if json.Unmarshal(req.Action, &action) != nil || (action != IntentInject && action != IntentWake) {
			return nil, errors.New("action must be \"inject\" or \"wake\"")
		}
	}
	cooldown, err := optionalDuration(req.Cooldown, defaultCooldown, 0, maxIntentCooldown, "cooldown")
	if err != nil {
		return nil, err
	}
	life, err := optionalDuration(req.ExpiresIn, defaultIntentLife, time.Minute, maxIntentLife, "expiresIn")
	if err != nil {
		return nil, err
	}
	maxFires := defaultMaxFires
	if req.MaxFires != nil {
		maxFires = *req.MaxFires
	}
	if maxFires < 1 || maxFires > maxMaxFires {
		return nil, fmt.Errorf("maxFires must be between 1 and %d", maxMaxFires)
	}
	data, err := json.Marshal(match)
	if err != nil {
		return nil, err
	}
	now := s.now()
	in := store.OrchIntent{ID: newID("int"), Slug: owner, Description: description, Match: string(data), Action: action, Status: "armed",
		MaxFires: maxFires, CooldownSec: int(cooldown / time.Second), ExpiresAt: now.Add(life).UnixMilli(), CreatedAt: now.UnixMilli(), Thread: s.callerThread(req.SessionID)}
	if err := s.opts.Store.AddOrchestrationIntent(in, maxLiveIntents); err != nil {
		if errors.Is(err, store.ErrOrchestrationLimit) {
			return nil, fmt.Errorf("a paddler has at most %d live intents; cancel one first", maxLiveIntents)
		}
		return nil, err
	}
	slog.Info("intent created", "intent_id", in.ID, "paddler", owner, "session_id", req.SessionID, "thread", in.Thread, "event_kind", match.Kind, "action", action, "max_fires", maxFires)
	s.changed()
	s.wake()
	return intentView(in), nil
}

func optionalDuration(text string, fallback, lo, hi time.Duration, name string) (time.Duration, error) {
	if strings.TrimSpace(text) == "" {
		return fallback, nil
	}
	d, err := parseDuration(text)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if d < lo || d > hi {
		return 0, fmt.Errorf("%s must be between %s and %s", name, lo, hi)
	}
	return d, nil
}
