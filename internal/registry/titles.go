package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/autotitle"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// Titler names a session from a prompt (autotitle.Service in production).
type Titler interface {
	Title(ctx context.Context, project, prompt string) (string, error)
}

const titleTimeout = 10 * time.Minute

// titles is the auto-title state of live top-level sessions. Session names
// change only under its lock, so an auto title cannot land after a rename and
// two auto titles cannot pick the same name.
type titles struct {
	store        *store.Store
	roster       *roster
	mu           sync.Mutex
	titler       Titler
	refreshAfter int
	onChanged    func()
	sessions     map[string]*titleState
}

type titleState struct {
	// source mirrors store.Session.NameSource.
	source string
	// suggestion is a fresh model title offered in place of a model-chosen
	// name whose topic has drifted; kept in memory only.
	suggestion string
	// prompted is set once the session has a user message.
	prompted bool
	// prompts counts user messages seen while this daemon ran.
	prompts int
	pending bool
}

// SetTitler enables auto-titling: a session whose name is still generated is
// renamed from its first prompt, and when refreshAfter is positive a
// model-named session is re-titled every refreshAfter prompts and a differing
// title is offered as a suggestion. onChanged runs after a name or suggestion
// changes. Call before sessions are registered.
func (r *Registry) SetTitler(t Titler, refreshAfter int, onChanged func()) {
	r.titles.mu.Lock()
	defer r.titles.mu.Unlock()
	r.titles.titler, r.titles.refreshAfter, r.titles.onChanged = t, refreshAfter, onChanged
}

// trackTitle starts following rec's user messages for auto-titling.
func (r *Registry) trackTitle(rec store.Session, s *session.Session) {
	st := &titleState{source: rec.NameSource}
	// rec may predate a rename made while the session was live (adapter swaps
	// re-register with the record they started from).
	if cur, err := r.store.Session(rec.ID); err == nil {
		st.source = cur.NameSource
	}
	if st.source == store.NameGenerated {
		// A session restored with history keeps its name: its first prompt
		// predates this daemon.
		had := false
		for _, kind := range []string{"user_message", "agent_message"} {
			_, found, err := s.Log.LatestOfKind(kind)
			if err != nil {
				slog.Warn("auto title could not read session history", "session_id", rec.ID, "kind", kind, "error", err)
			}
			had = had || found || err != nil
		}
		st.prompted = had
	}
	r.titles.track(rec.ID, st)
	s.OnEvent(func(le eventlog.LoggedEvent) {
		if text, ok := promptOf(le.Event.Kind, le.Event.Payload); ok {
			if refresh, due := r.titles.prompted(s.ID, text); due {
				go r.runTitle(s, text, refresh)
			}
		}
	})
}

// promptOf reports whether an event of kind is a prompt to the agent and
// returns its text: a user message, or an agent message delivered to this
// session (its body).
func promptOf(kind string, payload []byte) (string, bool) {
	switch kind {
	case "user_message":
		var msg struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(payload, &msg)
		return msg.Text, true
	case "agent_message":
		var msg struct {
			Direction string `json:"direction"`
			Envelope  struct {
				Body string `json:"body"`
			} `json:"envelope"`
		}
		if json.Unmarshal(payload, &msg) != nil || msg.Direction != "in" {
			return "", false
		}
		return msg.Envelope.Body, true
	}
	return "", false
}

func (t *titles) track(id string, st *titleState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessions == nil {
		t.sessions = map[string]*titleState{}
	}
	t.sessions[id] = st
}

// prompted counts a prompt to session id and reports whether to title the
// session from it now: for the first time, or to refresh a model's name. The
// caller must then end the title with apply.
func (t *titles) prompted(id, text string) (refresh, due bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.sessions[id]
	if st == nil || t.titler == nil {
		return false, false
	}
	first := !st.prompted
	st.prompted = true
	st.prompts++
	if st.pending {
		return false, false
	}
	refresh = st.source == store.NameModel && t.refreshAfter > 0 && st.prompts%t.refreshAfter == 0 && st.suggestion == ""
	if !(first && st.source == store.NameGenerated) && !refresh {
		return false, false
	}
	if strings.TrimSpace(text) == "" {
		return false, false
	}
	st.pending = true
	return refresh, true
}

func (t *titles) currentTitler() Titler {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.titler
}

// runTitle asks the titler for a slug and applies it as the session's name
// (first prompt) or as a suggestion (refresh).
func (r *Registry) runTitle(s *session.Session, prompt string, refresh bool) {
	titler := r.titles.currentTitler()
	project := autotitle.Project(s.Spec.Workspace.Repo, r.CWD(s.ID))
	ctx, cancel := context.WithTimeout(modelcall.WithCaller(context.Background(), modelcall.CallerSession, s.ID), titleTimeout)
	defer cancel()
	started := time.Now()
	slug, err := titler.Title(ctx, project, prompt)
	r.titles.apply(s, slug, err, refresh, started)
}

// apply ends a title begun by prompted with the titler's answer.
func (t *titles) apply(s *session.Session, slug string, err error, refresh bool, started time.Time) {
	t.mu.Lock()
	changed := false
	defer func() {
		onChanged := t.onChanged
		t.mu.Unlock()
		if changed && onChanged != nil {
			onChanged()
		}
	}()
	st := t.sessions[s.ID]
	if st == nil {
		return
	}
	st.pending = false
	if err != nil {
		slog.Warn("auto title failed", "session_id", s.ID, "refresh", refresh, "elapsed", time.Since(started), "error", err)
		return
	}
	current := s.DisplayName()
	switch {
	case refresh:
		if st.source != store.NameModel || slug == current || autotitle.Related(current, slug) {
			slog.Info("auto title refresh kept name", "session_id", s.ID, "name", current, "candidate", slug, "elapsed", time.Since(started))
			return
		}
		st.suggestion = t.roster.uniqueName(s.ID, slug)
		changed = true
		slog.Info("auto title suggested rename", "session_id", s.ID, "name", current, "suggestion", st.suggestion, "elapsed", time.Since(started))
	case st.source == store.NameGenerated:
		name := t.roster.uniqueName(s.ID, slug)
		ok, err := t.store.SetAutoSessionName(s.ID, name)
		if err != nil {
			slog.Warn("auto title could not persist name", "session_id", s.ID, "error", err)
			return
		}
		if !ok {
			slog.Info("auto title skipped: session was renamed", "session_id", s.ID)
			return
		}
		s.SetDisplayName(name)
		st.source = store.NameModel
		changed = true
		slog.Info("auto titled session", "session_id", s.ID, "from", current, "name", name, "elapsed", time.Since(started))
	}
}

// GenerateName titles a session on request from its newest prompt with text
// and renames it to the result. Text-less prompts (quote replies, images) are
// skipped. The name counts as model-chosen, so later refreshes may still
// suggest replacing it.
func (r *Registry) GenerateName(ctx context.Context, sessionID string) (string, error) {
	s := r.Get(sessionID)
	if s == nil {
		return "", errors.New("no such agent")
	}
	titler, st, err := r.titles.begin(sessionID)
	if err != nil {
		return "", err
	}
	release := func() { r.titles.release(st) }

	prompts, err := r.store.EventsOfKinds(sessionID, "user_message", "agent_message")
	if err != nil {
		release()
		return "", fmt.Errorf("read prompts: %w", err)
	}
	var prompt string
	var promptSeq int64
	for i := len(prompts) - 1; i >= 0 && prompt == ""; i-- {
		if text, ok := promptOf(prompts[i].Kind, []byte(prompts[i].Payload)); ok && strings.TrimSpace(text) != "" {
			prompt, promptSeq = text, prompts[i].Seq
		}
	}
	if prompt == "" {
		release()
		return "", errors.New("this session has no prompt to name it from yet")
	}
	project := autotitle.Project(s.Spec.Workspace.Repo, r.CWD(sessionID))
	ctx, cancel := context.WithTimeout(modelcall.WithCaller(ctx, modelcall.CallerSession, sessionID), titleTimeout)
	defer cancel()
	started := time.Now()
	slog.Info("generating session name", "session_id", sessionID, "prompt_seq", promptSeq, "prompts", len(prompts))
	slug, err := titler.Title(ctx, project, prompt)
	if err != nil {
		release()
		slog.Warn("generate session name failed", "session_id", sessionID, "elapsed", time.Since(started), "error", err)
		return "", err
	}
	from, name, err := r.titles.applyRequested(s, st, slug)
	if err != nil {
		return "", err
	}
	slog.Info("generated session name", "session_id", sessionID, "from", from, "name", name, "elapsed", time.Since(started))
	r.titles.changed()
	return name, nil
}

// begin starts titling session id on request. End it with release or
// applyRequested.
func (t *titles) begin(id string) (Titler, *titleState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.sessions[id]
	switch {
	case t.titler == nil:
		return nil, nil, errors.New("automatic session titles are disabled (autoTitle in config.yml)")
	case st == nil:
		return nil, nil, errors.New("this session cannot be named automatically")
	case st.pending:
		return nil, nil, errors.New("a name is already being generated for this session")
	}
	st.pending = true
	return t.titler, st, nil
}

func (t *titles) release(st *titleState) {
	t.mu.Lock()
	st.pending = false
	t.mu.Unlock()
}

// applyRequested ends a title begun by begin, naming s after slug.
func (t *titles) applyRequested(s *session.Session, st *titleState, slug string) (from, name string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st.pending = false
	name = t.roster.uniqueName(s.ID, slug)
	if err := t.store.SetSessionName(s.ID, name, store.NameModel); err != nil {
		return "", "", err
	}
	from = s.DisplayName()
	s.SetDisplayName(name)
	st.source, st.suggestion = store.NameModel, ""
	return from, name, nil
}

// changed tells the listener that a name or suggestion changed.
func (t *titles) changed() {
	t.mu.Lock()
	onChanged := t.onChanged
	t.mu.Unlock()
	if onChanged != nil {
		onChanged()
	}
}

// info returns a live session's name provenance and pending suggestion.
func (t *titles) info(id string) (source, suggestion string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.sessions[id]; st != nil {
		return st.source, st.suggestion
	}
	return "", ""
}

// ResolveNameSuggestion accepts (renames to) or dismisses a session's pending
// name suggestion. Either way the resulting name is the user's: it is never
// auto-titled again.
func (r *Registry) ResolveNameSuggestion(sessionID string, accept bool) error {
	_, suggestion := r.titles.info(sessionID)
	if suggestion == "" {
		return errors.New("no name suggestion for this agent")
	}
	if accept {
		return r.Rename(sessionID, suggestion)
	}
	s := r.Get(sessionID)
	if s == nil {
		return errors.New("no such agent")
	}
	return r.Rename(sessionID, s.DisplayName())
}

// handoffName names a hand-off destination after its source: the source's
// name with the destination agent's name in place of the source agent's. A
// source still under a generated name yields "", leaving the destination to
// be generated and auto-titled from the hand-off prompt.
func handoffName(h handoffSnapshot, agent string) (name, source string) {
	if h.SourceNameSource == store.NameGenerated || h.SourceName == "" {
		return "", store.NameGenerated
	}
	base := strings.TrimSuffix(h.SourceName, "-"+h.SourceAgent)
	if h.SourceNameSource == store.NameModel {
		source = store.NameModel
	} else {
		source = store.NameFixed
	}
	return base + "-" + agent, source
}

func (r *Registry) Rename(sessionID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	if len([]rune(name)) > 80 {
		return errors.New("agent name cannot exceed 80 characters")
	}
	s := r.Get(sessionID)
	if s == nil {
		return errors.New("no such agent")
	}
	return r.titles.rename(s, name)
}

// rename gives s the name a user chose.
func (t *titles) rename(s *session.Session, name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.store.SetSessionName(s.ID, name, store.NameUser); err != nil {
		return err
	}
	s.SetDisplayName(name)
	if st := t.sessions[s.ID]; st != nil {
		st.source, st.suggestion = store.NameUser, ""
	}
	slog.Info("agent renamed", "session_id", s.ID)
	return nil
}
