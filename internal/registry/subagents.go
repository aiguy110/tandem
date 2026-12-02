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

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// Subagent sessions (docs/subagents.md): each ACP child session an agent
// announces through `subagent_update` becomes an ordinary Tandem session with
// its own id, store row, and event log. It has no process of its own; its
// events are routed in by the adapter of the session whose connection
// announced it. The durable parent link is Spec.Subagent; routing is keyed by
// the child's ACP session id at the registry level, so it outlives any one
// adapter instance (hibernation, restarts, hand-offs).

var (
	errSubagentPrompt    = errors.New("prompting a subagent session is not supported yet")
	errSubagentInterrupt = errors.New("interrupting a subagent session is not supported yet")
	errSubagentClose     = errors.New("a subagent session closes with its parent session")
)

// SubagentSummary is the subagent state carried on a child session's Summary.
type SubagentSummary struct {
	ExternalID  string `json:"externalId"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// State is the child's last announced RFD work state: "running",
	// "requires_action" (waiting on a permission or question), "idle", or
	// "unknown" (the agent can no longer observe it). StopReason explains the
	// last idle.
	State      string `json:"state"`
	StopReason string `json:"stopReason,omitempty"`
	// CanPrompt is false until subagent prompting ships (Release 2).
	CanPrompt bool `json:"canPrompt"`
}

// subagentChild is the runtime state of one live subagent session.
type subagentChild struct {
	parentID, externalID string
	title, description   string
	state, stopReason    string
	adapter              *subagentAdapter
}

// subagentIndex records every subagent row in the store, closed ones
// included, so a re-announced ACP child id reuses its Tandem session.
type subagentIndex struct {
	// ids maps an ACP child session id to its Tandem session id; parents maps
	// a subagent's Tandem session id to its immediate parent's.
	ids, parents map[string]string
}

func newSubagentIndex(rows []store.Session) subagentIndex {
	idx := subagentIndex{ids: map[string]string{}, parents: map[string]string{}}
	for _, rec := range rows {
		var spec struct {
			Subagent *agentadapter.SubagentSpec `json:"subagent"`
		}
		if json.Unmarshal(rec.Spec, &spec) != nil || spec.Subagent == nil {
			continue
		}
		if _, seen := idx.ids[spec.Subagent.ExternalID]; !seen {
			idx.ids[spec.Subagent.ExternalID] = rec.ID // rows are newest first
		}
		idx.parents[rec.ID] = spec.Subagent.ParentID
	}
	return idx
}

// isSubagent reports whether id is a subagent session (live or closed).
func (r *Registry) isSubagent(id string) bool {
	r.subMu.RLock()
	defer r.subMu.RUnlock()
	_, ok := r.subIndex.parents[id]
	return ok
}

// subagentRoot returns the top-level session id of id's subagent tree (id
// itself for an ordinary session).
func (r *Registry) subagentRoot(id string) string {
	r.subMu.RLock()
	defer r.subMu.RUnlock()
	for range len(r.subIndex.parents) + 1 {
		parent, ok := r.subIndex.parents[id]
		if !ok {
			return id
		}
		id = parent
	}
	return id
}

// subagentChildren lists the immediate subagent sessions of parentID.
func (r *Registry) subagentChildren(parentID string) []string {
	r.subMu.RLock()
	defer r.subMu.RUnlock()
	var out []string
	for id, parent := range r.subIndex.parents {
		if parent == parentID {
			out = append(out, id)
		}
	}
	return out
}

// SubagentIDs lists every subagent session below parentID, deepest last.
func (r *Registry) SubagentIDs(parentID string) []string {
	var out []string
	for _, id := range r.subagentChildren(parentID) {
		out = append(out, id)
		out = append(out, r.SubagentIDs(id)...)
	}
	return out
}

// hasRunningSubagents reports whether any subagent below id is running or
// waiting on the user, in which case the agent's process must stay up.
func (r *Registry) hasRunningSubagents(id string) bool {
	for _, child := range r.SubagentIDs(id) {
		r.subMu.RLock()
		c := r.subagents[child]
		active := c != nil && subagentActive(c.state)
		r.subMu.RUnlock()
		if active {
			return true
		}
	}
	return false
}

// subagentActive reports whether an announced work state means the child's
// foreground work is still in progress.
func subagentActive(state string) bool {
	return state == "running" || state == "requires_action"
}

// subagentStatus maps an announced work state to the child session's status.
func subagentStatus(state string) session.Status {
	switch state {
	case "running":
		return session.Working
	case "requires_action":
		return session.Blocked
	default:
		return session.Idle
	}
}

func (r *Registry) notifySubagentsChanged() {
	if r.onSubagentsChanged != nil {
		go r.onSubagentsChanged()
	}
}

// subagentSummary fills a child session's Summary fields from its durable
// link and, when live, its runtime state.
func (r *Registry) subagentSummary(id string, spec *agentadapter.SubagentSpec) *SubagentSummary {
	out := &SubagentSummary{ExternalID: spec.ExternalID, Title: spec.Title, Description: spec.Description, State: "idle", StopReason: spec.StopReason}
	r.subMu.RLock()
	if c := r.subagents[id]; c != nil {
		out.Title, out.Description, out.StopReason = c.title, c.description, c.stopReason
		if c.state != "" {
			out.State = c.state
		}
	}
	r.subMu.RUnlock()
	return out
}

// subagentRouter hosts the children announced on one adapter connection of
// the session rootID.
type subagentRouter struct {
	r      *Registry
	rootID string
	mu     sync.Mutex
	seen   map[string]struct{}
}

func (r *Registry) newSubagentRouter(rootID string) *subagentRouter {
	return &subagentRouter{r: r, rootID: rootID, seen: map[string]struct{}{}}
}

func (rt *subagentRouter) SubagentUpdate(u agentadapter.SubagentUpdate) bool {
	parentID := rt.rootID
	if u.ParentExternalID != "" {
		rt.r.subMu.RLock()
		parentID = rt.r.subIndex.ids[u.ParentExternalID]
		live := rt.r.subagents[parentID] != nil
		rt.r.subMu.RUnlock()
		if !live {
			slog.Warn("subagent announced under an unknown parent", "root_session_id", rt.rootID, "parent_external_id", u.ParentExternalID, "external_id", u.ExternalID)
			return false
		}
	}
	if err := rt.r.applySubagentUpdate(parentID, u); err != nil {
		slog.Error("subagent session update failed", "root_session_id", rt.rootID, "parent_session_id", parentID, "external_id", u.ExternalID, "error", err)
		return false
	}
	rt.mu.Lock()
	rt.seen[u.ExternalID] = struct{}{}
	rt.mu.Unlock()
	return true
}

func (rt *subagentRouter) SubagentEvent(externalID string, ev eventlog.Event) bool {
	rt.r.subMu.RLock()
	child := rt.r.subagents[rt.r.subIndex.ids[externalID]]
	rt.r.subMu.RUnlock()
	if child == nil {
		return false
	}
	return child.adapter.deliver(ev)
}

// SubagentsDetached settles children whose work state is not idle when the
// connection that announced them ends: their work died with the process.
func (rt *subagentRouter) SubagentsDetached() {
	rt.mu.Lock()
	seen := make([]string, 0, len(rt.seen))
	for externalID := range rt.seen {
		seen = append(seen, externalID)
	}
	rt.mu.Unlock()
	for _, externalID := range seen {
		rt.r.subMu.RLock()
		id := rt.r.subIndex.ids[externalID]
		child := rt.r.subagents[id]
		state := ""
		if child != nil {
			state = child.state
		}
		settled := state == "idle" || state == ""
		rt.r.subMu.RUnlock()
		if settled {
			continue
		}
		slog.Info("subagent session detached with work in progress", "session_id", id, "root_session_id", rt.rootID, "external_id", externalID, "state", state)
		_ = rt.r.applySubagentUpdate(child.parentID, agentadapter.SubagentUpdate{ExternalID: externalID, State: "idle", StopReason: "cancelled"})
	}
}

// applySubagentUpdate creates (first sight), reopens, or updates the
// subagent session for u.ExternalID under parentID.
func (r *Registry) applySubagentUpdate(parentID string, u agentadapter.SubagentUpdate) error {
	r.subCreateMu.Lock()
	defer r.subCreateMu.Unlock()
	r.subMu.RLock()
	id := r.subIndex.ids[u.ExternalID]
	child := r.subagents[id]
	r.subMu.RUnlock()
	created := false
	if child == nil {
		var err error
		if child, id, err = r.hostSubagent(parentID, id, u); err != nil {
			return err
		}
		created = true
	} else if child.parentID != parentID {
		slog.Warn("subagent re-announced under a different parent; keeping the original", "session_id", id, "external_id", u.ExternalID, "parent_session_id", child.parentID, "announced_parent_session_id", parentID)
	}
	r.subMu.Lock()
	persist, stateChanged := false, false
	if u.Title != nil && *u.Title != child.title {
		child.title, persist = *u.Title, true
	}
	if u.Description != nil && *u.Description != child.description {
		child.description, persist = *u.Description, true
	}
	if u.State != "" {
		stopReason := ""
		if u.State == "idle" {
			stopReason = u.StopReason
		}
		if u.State != child.state || stopReason != child.stopReason {
			stateChanged = true
			persist = persist || stopReason != child.stopReason
			child.state, child.stopReason = u.State, stopReason
		}
	}
	state, stopReason, adapter := child.state, child.stopReason, child.adapter
	r.subMu.Unlock()
	if stateChanged {
		status := subagentStatus(state)
		slog.Info("subagent session state changed", "session_id", id, "parent_session_id", child.parentID, "external_id", u.ExternalID, "state", state, "stop_reason", stopReason)
		payload, _ := json.Marshal(map[string]any{"kind": "status", "status": string(status)})
		adapter.deliver(eventlog.Event{Kind: "status", Payload: payload})
	}
	if persist {
		r.persistSubagentSpec(id)
	}
	if created || persist || stateChanged {
		r.notifySubagentsChanged()
	}
	return nil
}

// hostSubagent starts the Tandem session for an announced child: the
// existing row when the ACP id was seen before (reopened if it was closed),
// otherwise a new row in the parent's workspace. Caller holds subCreateMu.
func (r *Registry) hostSubagent(parentID, existingID string, u agentadapter.SubagentUpdate) (*subagentChild, string, error) {
	r.mu.RLock()
	parent := r.sessions[parentID]
	cwd := r.cwds[parentID]
	r.mu.RUnlock()
	if parent == nil {
		return nil, "", fmt.Errorf("parent session %s is not live", parentID)
	}
	if existingID != "" {
		rec, err := r.store.Session(existingID)
		if err != nil {
			return nil, "", err
		}
		if rec != nil {
			var spec agentadapter.Spec
			if err := json.Unmarshal(rec.Spec, &spec); err != nil || spec.Subagent == nil {
				return nil, "", fmt.Errorf("decode subagent session %s: %v", rec.ID, err)
			}
			if rec.ClosedAt != nil {
				if err := r.store.ReopenSession(rec.ID); err != nil {
					return nil, "", err
				}
				rec.ClosedAt, rec.Status = nil, "idle"
			}
			child, err := r.startSubagent(*rec, spec)
			if err != nil {
				return nil, "", err
			}
			slog.Info("subagent session reused", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID, "external_id", u.ExternalID)
			return child, rec.ID, nil
		}
	}
	name := r.nextName(subagentName(parentID, u.ExternalID))
	link := &agentadapter.SubagentSpec{ParentID: parentID, ExternalID: u.ExternalID}
	if u.Title != nil {
		link.Title = *u.Title
	}
	if u.Description != nil {
		link.Description = *u.Description
	}
	spec := agentadapter.Spec{Adapter: "acp", Agent: parent.Spec.Agent, Harness: parent.Spec.Harness, Workspace: parent.Spec.Workspace, Name: name, Subagent: link}
	if p := parent.Spec.Profile; p != nil {
		profile := *p
		spec.Profile = &profile
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		r.releaseKnown(name)
		return nil, "", err
	}
	external := u.ExternalID
	rec := store.Session{ID: name, Name: name, Spec: raw, CWD: cwd, ExternalSessionID: &external, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err := r.store.UpsertSession(rec); err != nil {
		r.releaseKnown(name)
		return nil, "", err
	}
	child, err := r.startSubagent(rec, spec)
	if err != nil {
		_ = r.store.DeleteSession(name)
		r.releaseKnown(name)
		return nil, "", err
	}
	slog.Info("subagent session created", "session_id", name, "parent_session_id", parentID, "external_id", u.ExternalID, "title", link.Title)
	return child, name, nil
}

// subagentName derives a readable session id from the parent's id and the
// agent id part of the child's ACP session id ("<root>/<agentId>").
func subagentName(parentID, externalID string) string {
	agent := externalID[strings.LastIndex(externalID, "/")+1:]
	var b strings.Builder
	for _, r := range agent {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	suffix := strings.Trim(b.String(), "-")
	if suffix == "" {
		suffix = "subagent"
	}
	return parentID + "-" + suffix
}

// startSubagent registers rec as a live, idle subagent session. Its event
// log replays from the store; live events arrive through its adapter.
// Caller holds subCreateMu.
func (r *Registry) startSubagent(rec store.Session, spec agentadapter.Spec) (*subagentChild, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	link := spec.Subagent
	adapter := newSubagentAdapter(r, link.ParentID, link.ExternalID)
	s, err := session.NewWithStatus(rec.ID, rec.Name, spec, adapter, log, session.Idle)
	if err != nil {
		return nil, err
	}
	child := &subagentChild{parentID: link.ParentID, externalID: link.ExternalID, title: link.Title, description: link.Description, state: "idle", stopReason: link.StopReason, adapter: adapter}
	// Indexed before registration so a summary computed in between already
	// nests the session under its parent.
	r.subMu.Lock()
	r.subagents[rec.ID] = child
	r.subIndex.ids[link.ExternalID] = rec.ID
	r.subIndex.parents[rec.ID] = link.ParentID
	r.subMu.Unlock()
	if err := r.register(context.Background(), rec, s); err != nil {
		r.subMu.Lock()
		delete(r.subagents, rec.ID)
		r.subMu.Unlock()
		return nil, err
	}
	return child, nil
}

// restoreSubagent brings back a subagent row after a daemon restart (or with
// its resumed parent) as an idle session without a process. A child whose
// parent is gone is closed instead.
func (r *Registry) restoreSubagent(rec store.Session, spec agentadapter.Spec) error {
	parent, err := r.store.Session(spec.Subagent.ParentID)
	if err != nil {
		return err
	}
	if parent == nil || parent.ClosedAt != nil {
		slog.Info("closing subagent session whose parent is closed", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID)
		return r.store.CloseSession(rec.ID)
	}
	r.subCreateMu.Lock()
	defer r.subCreateMu.Unlock()
	r.subMu.RLock()
	live := r.subagents[rec.ID] != nil
	r.subMu.RUnlock()
	if live {
		return nil
	}
	previous := session.Status(rec.Status)
	child, err := r.startSubagent(rec, spec)
	if err != nil {
		return err
	}
	// Running, blocked, or errored work died with the previous process.
	if previous == session.Working || previous == session.Blocked || previous == session.Error {
		payload, _ := json.Marshal(map[string]any{"kind": "status", "status": "idle"})
		child.adapter.deliver(eventlog.Event{Kind: "status", Payload: payload})
	}
	slog.Info("restored subagent session", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID, "external_id", spec.Subagent.ExternalID, "previous_status", rec.Status)
	return nil
}

// reopenSubagents restores the subagent tree of a resumed (previously
// closed) session, reopening the rows its close cascaded to.
func (r *Registry) reopenSubagents(parentID string) {
	if n := r.reopenSubagentTree(parentID); n > 0 {
		slog.Info("reopened subagent sessions with their parent", "parent_session_id", parentID, "count", n)
		r.notifySubagentsChanged()
	}
}

func (r *Registry) reopenSubagentTree(parentID string) int {
	reopened := 0
	for _, id := range r.subagentChildren(parentID) {
		rec, err := r.store.Session(id)
		if err != nil || rec == nil {
			slog.Warn("reopen subagent session failed", "session_id", id, "parent_session_id", parentID, "error", err)
			continue
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil || spec.Subagent == nil {
			slog.Warn("reopen subagent session: malformed spec", "session_id", id, "error", err)
			continue
		}
		if rec.ClosedAt != nil {
			if err := r.store.ReopenSession(id); err != nil {
				slog.Warn("reopen subagent session failed", "session_id", id, "error", err)
				continue
			}
			rec.ClosedAt, rec.Status = nil, "idle"
		}
		if err := r.restoreSubagent(*rec, spec); err != nil {
			slog.Warn("reopen subagent session failed", "session_id", id, "error", err)
			continue
		}
		reopened += 1 + r.reopenSubagentTree(id)
	}
	return reopened
}

// closeSubagents closes every subagent session below parentID, deepest
// first. They share the parent's workspace, so no worktree is touched.
func (r *Registry) closeSubagents(ctx context.Context, parentID string) {
	for _, id := range r.subagentChildren(parentID) {
		r.closeSubagents(ctx, id)
		r.awaitRestore(id)
		r.mu.Lock()
		s := r.sessions[id]
		delete(r.sessions, id)
		r.read.forget(id)
		delete(r.cwds, id)
		delete(r.ranks, id)
		r.mu.Unlock()
		r.subMu.Lock()
		delete(r.subagents, id)
		r.subMu.Unlock()
		if s != nil {
			if err := disposeSession(ctx, s); err != nil {
				slog.Warn("dispose subagent session failed", "session_id", id, "error", err)
			}
		}
		rec, err := r.store.Session(id)
		if err == nil && rec != nil && rec.ClosedAt == nil {
			err = r.store.CloseSession(id)
		}
		if err != nil {
			slog.Warn("close subagent session row failed", "session_id", id, "error", err)
		}
		if m := r.messagingHooks(); m != nil {
			m.SessionClosed(id)
		}
		slog.Info("closed subagent session with its parent", "session_id", id, "parent_session_id", parentID, "was_live", s != nil)
	}
}

// persistSubagentSpec writes a child's current title, description, and stop
// reason back into its durable spec.
func (r *Registry) persistSubagentSpec(id string) {
	rec, err := r.store.Session(id)
	if err != nil || rec == nil {
		slog.Warn("persist subagent spec: row unavailable", "session_id", id, "error", err)
		return
	}
	var spec agentadapter.Spec
	if err := json.Unmarshal(rec.Spec, &spec); err != nil || spec.Subagent == nil {
		slog.Warn("persist subagent spec: malformed spec", "session_id", id, "error", err)
		return
	}
	r.subMu.RLock()
	child := r.subagents[id]
	if child != nil {
		spec.Subagent.Title, spec.Subagent.Description, spec.Subagent.StopReason = child.title, child.description, child.stopReason
	}
	r.subMu.RUnlock()
	raw, err := json.Marshal(spec)
	if err == nil {
		err = r.store.SetSessionSpec(id, raw)
	}
	if err != nil {
		slog.Warn("persist subagent spec failed", "session_id", id, "error", err)
	}
}

// subagentAdapter is the adapter of a subagent session. Its events are fed
// by the root session's ACP adapter through the registry router; the child
// cannot be prompted or interrupted yet, and its permission requests are
// answered over the root's connection.
type subagentAdapter struct {
	r                    *Registry
	parentID, externalID string
	events               chan eventlog.Event
	done                 chan struct{}
	mu                   sync.RWMutex
	closed               bool
	closeOnce            sync.Once
}

func newSubagentAdapter(r *Registry, parentID, externalID string) *subagentAdapter {
	return &subagentAdapter{r: r, parentID: parentID, externalID: externalID, events: make(chan eventlog.Event, 256), done: make(chan struct{})}
}

// deliver queues ev for the child session, reporting false once it closed.
func (a *subagentAdapter) deliver(ev eventlog.Event) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return false
	}
	select {
	case a.events <- ev:
		return true
	case <-a.done:
		return false
	}
}

func (a *subagentAdapter) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Structured: true}
}
func (a *subagentAdapter) Events() <-chan eventlog.Event { return a.events }
func (a *subagentAdapter) Done() <-chan struct{}         { return a.done }
func (a *subagentAdapter) Prompt(context.Context, []agentadapter.PromptBlock) (string, error) {
	return "", errSubagentPrompt
}

// ValidatePrompt rejects prompts before a user message is recorded.
func (a *subagentAdapter) ValidatePrompt([]agentadapter.PromptBlock) error { return errSubagentPrompt }
func (a *subagentAdapter) SendInput([]byte) error                          { return errSubagentPrompt }
func (a *subagentAdapter) Resize(uint16, uint16) error                     { return nil }
func (a *subagentAdapter) Interrupt() error                                { return errSubagentInterrupt }
func (a *subagentAdapter) ExternalSessionID() string                       { return a.externalID }
func (a *subagentAdapter) PID() int                                        { return 0 }

// RespondPermission forwards to the parent session; the request is pending
// on the root session's ACP connection.
func (a *subagentAdapter) RespondPermission(reqID, optionID string) error {
	a.r.mu.RLock()
	parent := a.r.sessions[a.parentID]
	a.r.mu.RUnlock()
	if parent == nil {
		return fmt.Errorf("subagent parent session %s is not live", a.parentID)
	}
	return parent.RespondPermission(reqID, optionID)
}

func (a *subagentAdapter) Close(context.Context) error {
	a.closeOnce.Do(func() {
		close(a.done)
		a.mu.Lock()
		a.closed = true
		close(a.events)
		a.mu.Unlock()
	})
	return nil
}
