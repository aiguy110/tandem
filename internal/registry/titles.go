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

// titles is the auto-title state of live top-level sessions. Lock order:
// titles.mu before Registry.mu.
type titles struct {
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
	r.titles.mu.Lock()
	if r.titles.sessions == nil {
		r.titles.sessions = map[string]*titleState{}
	}
	r.titles.sessions[rec.ID] = st
	r.titles.mu.Unlock()
	s.OnEvent(func(le eventlog.LoggedEvent) {
		if text, ok := promptOf(le.Event.Kind, le.Event.Payload); ok {
			r.onPrompt(s, text)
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

func (r *Registry) onPrompt(s *session.Session, text string) {
	r.titles.mu.Lock()
	defer r.titles.mu.Unlock()
	st := r.titles.sessions[s.ID]
	if st == nil || r.titles.titler == nil {
		return
	}
	first := !st.prompted
	st.prompted = true
	st.prompts++
	if st.pending {
		return
	}
	refresh := st.source == store.NameModel && r.titles.refreshAfter > 0 && st.prompts%r.titles.refreshAfter == 0 && st.suggestion == ""
	if !(first && st.source == store.NameGenerated) && !refresh {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	st.pending = true
	go r.runTitle(s, text, refresh)
}

// runTitle asks the titler for a slug and applies it as the session's name
// (first prompt) or as a suggestion (refresh).
func (r *Registry) runTitle(s *session.Session, prompt string, refresh bool) {
	r.titles.mu.Lock()
	titler := r.titles.titler
	r.titles.mu.Unlock()
	project := autotitle.Project(s.Spec.Workspace.Repo, r.cwd(s.ID))
	ctx, cancel := context.WithTimeout(modelcall.WithCaller(context.Background(), modelcall.CallerSession, s.ID), titleTimeout)
	defer cancel()
	started := time.Now()
	slug, err := titler.Title(ctx, project, prompt)

	r.titles.mu.Lock()
	changed := false
	defer func() {
		onChanged := r.titles.onChanged
		r.titles.mu.Unlock()
		if changed && onChanged != nil {
			onChanged()
		}
	}()
	st := r.titles.sessions[s.ID]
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
		st.suggestion = r.uniqueName(s.ID, slug)
		changed = true
		slog.Info("auto title suggested rename", "session_id", s.ID, "name", current, "suggestion", st.suggestion, "elapsed", time.Since(started))
	case st.source == store.NameGenerated:
		name := r.uniqueName(s.ID, slug)
		ok, err := r.store.SetAutoSessionName(s.ID, name)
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

// uniqueName suffixes slug until it names no other agent.
func (r *Registry) uniqueName(id, slug string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	taken := func(name string) bool {
		if name == id {
			return false
		}
		if r.known[name] {
			return true
		}
		for other, s := range r.sessions {
			if other != id && s.DisplayName() == name {
				return true
			}
		}
		return false
	}
	candidate := slug
	for i := 2; taken(candidate); i++ {
		candidate = fmt.Sprintf("%s-%d", slug, i)
	}
	return candidate
}

func (r *Registry) cwd(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cwds[id]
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
	r.titles.mu.Lock()
	titler, st := r.titles.titler, r.titles.sessions[sessionID]
	switch {
	case titler == nil:
		r.titles.mu.Unlock()
		return "", errors.New("automatic session titles are disabled (autoTitle in config.yml)")
	case st == nil:
		r.titles.mu.Unlock()
		return "", errors.New("this session cannot be named automatically")
	case st.pending:
		r.titles.mu.Unlock()
		return "", errors.New("a name is already being generated for this session")
	}
	st.pending = true
	r.titles.mu.Unlock()
	release := func() {
		r.titles.mu.Lock()
		st.pending = false
		r.titles.mu.Unlock()
	}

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
	project := autotitle.Project(s.Spec.Workspace.Repo, r.cwd(sessionID))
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
	name := r.uniqueName(sessionID, slug)

	r.titles.mu.Lock()
	st.pending = false
	if err := r.store.SetSessionName(sessionID, name, store.NameModel); err != nil {
		r.titles.mu.Unlock()
		return "", err
	}
	from := s.DisplayName()
	s.SetDisplayName(name)
	st.source, st.suggestion = store.NameModel, ""
	onChanged := r.titles.onChanged
	r.titles.mu.Unlock()
	slog.Info("generated session name", "session_id", sessionID, "from", from, "name", name, "elapsed", time.Since(started))
	if onChanged != nil {
		onChanged()
	}
	return name, nil
}

// nameInfo returns a live session's name provenance and pending suggestion.
func (r *Registry) nameInfo(id string) (source, suggestion string) {
	r.titles.mu.Lock()
	defer r.titles.mu.Unlock()
	if st := r.titles.sessions[id]; st != nil {
		return st.source, st.suggestion
	}
	return "", ""
}

// ResolveNameSuggestion accepts (renames to) or dismisses a session's pending
// name suggestion. Either way the resulting name is the user's: it is never
// auto-titled again.
func (r *Registry) ResolveNameSuggestion(sessionID string, accept bool) error {
	r.titles.mu.Lock()
	st := r.titles.sessions[sessionID]
	if st == nil || st.suggestion == "" {
		r.titles.mu.Unlock()
		return errors.New("no name suggestion for this agent")
	}
	suggestion := st.suggestion
	r.titles.mu.Unlock()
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
