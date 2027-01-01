package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

// Subagent sessions (docs/subagents.md): each ACP child session an agent
// announces through `subagent_update` becomes an ordinary Tandem session with
// its own id, store row, and event log. It has no process of its own; its
// events are routed in by the adapter of the session whose connection
// announced it. The durable parent link is Spec.Subagent; routing is keyed by
// the child's ACP session id at the registry level, so it outlives any one
// adapter instance (hibernation, restarts, hand-offs).

var (
	errSubagentPrompt       = errors.New("this subagent session cannot take messages")
	errSubagentInterrupt    = errors.New("this subagent session cannot be interrupted")
	errSubagentSendToParent = errors.New("this subagent session cannot send its result to its parent")
	errSubagentClose        = errors.New("a subagent session closes with its parent session")
	// errSubagentNotLive explains why a child restored from the store, or
	// one whose agent connection ended (hibernation, restart, hand-off),
	// cannot be driven: only the agent process that announced it can.
	errSubagentNotLive = errors.New("its agent process no longer runs it")
)

// SubagentSummary is the subagent state carried on a child session's Summary.
//
//ts:name SubagentInfo
type SubagentSummary struct {
	ExternalID  string `json:"externalId"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// State is the child's last announced RFD work state: "running",
	// "requires_action" (waiting on a permission or question), "idle", or
	// "unknown" (the agent can no longer observe it). StopReason explains the
	// last idle.
	State      string `json:"state" ts:"'running' | 'requires_action' | 'idle' | 'unknown'"`
	StopReason string `json:"stopReason,omitempty"`
	// CanPrompt, CanCancel, and CanSendToParent are what the live agent
	// process that announced the child allows now; all false for a child no
	// live connection has announced (after a restart or hibernation).
	CanPrompt       bool `json:"canPrompt"`
	CanCancel       bool `json:"canCancel" ts:"optional"`
	CanSendToParent bool `json:"canSendToParent" ts:"optional"`
}

type subagentCapabilities struct {
	agentadapter.SubagentCapabilities
	sendToParent bool
}

// SubagentIDs lists every subagent session below parentID, deepest last.
func (r *Registry) SubagentIDs(parentID string) []string {
	var out []string
	for _, id := range r.subagents.children(parentID) {
		out = append(out, id)
		out = append(out, r.SubagentIDs(id)...)
	}
	return out
}

// hasRunningSubagents reports whether any subagent below id is running,
// waiting on the user, or has a turn of the user's in flight, in which case
// the agent's process must stay up.
func (r *Registry) hasRunningSubagents(id string) bool {
	for _, child := range r.SubagentIDs(id) {
		a := r.subagents.adapter(child)
		state, _ := r.subagents.state(child)
		if a != nil && (subagentActive(state.state) || a.inflight.Load() > 0) {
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
	child, live := r.subagents.state(id)
	if !live {
		return out
	}
	out.Title, out.Description, out.StopReason = child.title, child.description, child.stopReason
	if child.state != "" {
		out.State = child.state
	}
	if child.conn != nil && child.conn.rootAwake() {
		out.CanPrompt, out.CanCancel, out.CanSendToParent = child.caps.Prompt, child.caps.Cancel, child.caps.sendToParent
	}
	return out
}

// subagentRouter hosts the children announced on one adapter connection of
// the session rootID, and drives them through that connection's controller.
type subagentRouter struct {
	r      *Registry
	rootID string
	mu     sync.Mutex
	seen   map[string]struct{}
	ctl    agentadapter.SubagentController
}

func (r *Registry) newSubagentRouter(rootID string) *subagentRouter {
	return &subagentRouter{r: r, rootID: rootID, seen: map[string]struct{}{}}
}

func (rt *subagentRouter) BindSubagentController(ctl agentadapter.SubagentController) {
	rt.mu.Lock()
	rt.ctl = ctl
	rt.mu.Unlock()
}

// controller is the connection's controller, nil once it detached.
func (rt *subagentRouter) controller() agentadapter.SubagentController {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.ctl
}

func (rt *subagentRouter) SubagentUpdate(u agentadapter.SubagentUpdate) bool {
	parentID := rt.rootID
	if u.ParentExternalID != "" {
		var parent *subagentAdapter
		if parentID, parent = rt.r.subagents.find(u.ParentExternalID); parent == nil {
			slog.Warn("subagent announced under an unknown parent", "root_session_id", rt.rootID, "parent_external_id", u.ParentExternalID, "external_id", u.ExternalID)
			return false
		}
	}
	if err := rt.r.applySubagentUpdate(parentID, u, rt); err != nil {
		slog.Error("subagent session update failed", "root_session_id", rt.rootID, "parent_session_id", parentID, "external_id", u.ExternalID, "error", err)
		return false
	}
	rt.mu.Lock()
	rt.seen[u.ExternalID] = struct{}{}
	rt.mu.Unlock()
	return true
}

func (rt *subagentRouter) SubagentEvent(externalID string, ev eventlog.Event) bool {
	_, child := rt.r.subagents.find(externalID)
	return child != nil && child.deliver(ev)
}

// SubagentsDetached settles the children the ended connection announced:
// none can be driven any more, and work not idle died with the process.
func (rt *subagentRouter) SubagentsDetached() {
	rt.mu.Lock()
	rt.ctl = nil
	seen := make([]string, 0, len(rt.seen))
	for externalID := range rt.seen {
		seen = append(seen, externalID)
	}
	rt.mu.Unlock()
	// Serialize detach with announcements so a closing connection cannot
	// settle work already taken over by a replacement connection.
	r := rt.r
	defer r.subagents.exclusive()()
	changed := false
	for _, externalID := range seen {
		child, before, settled := r.subagents.detach(externalID, rt)
		if child == nil {
			continue
		}
		if settled || before.caps != (subagentCapabilities{}) {
			changed = true
			slog.Info("subagent session detached", "session_id", child.id, "root_session_id", rt.rootID, "external_id", externalID, "state", before.state)
		}
		if settled {
			child.report(agentadapter.StatusEvent{Status: session.Idle})
			r.persistSubagentSpec(child.id)
		}
	}
	if changed {
		r.notifySubagentsChanged()
	}
}

// applySubagentUpdate creates (first sight), reopens, or updates the
// subagent session for u.ExternalID under parentID. conn is the router of
// the connection that announced the update, nil for one Tandem made itself.
func (r *Registry) applySubagentUpdate(parentID string, u agentadapter.SubagentUpdate, conn *subagentRouter) error {
	defer r.subagents.exclusive()()
	id, child := r.subagents.find(u.ExternalID)
	created := false
	if child == nil {
		var err error
		if child, err = r.hostSubagent(parentID, id, u); err != nil {
			return err
		}
		id, created = child.id, true
	} else if child.parentID != parentID {
		slog.Warn("subagent re-announced under a different parent; keeping the original", "session_id", id, "external_id", u.ExternalID, "parent_session_id", child.parentID, "announced_parent_session_id", parentID)
	}
	change := r.subagents.apply(id, u, conn)
	if change.state {
		slog.Info("subagent session state changed", "session_id", id, "parent_session_id", child.parentID, "external_id", u.ExternalID, "state", change.now.state, "stop_reason", change.now.stopReason)
		child.report(agentadapter.StatusEvent{Status: subagentStatus(change.now.state)})
	}
	if change.caps {
		caps := change.now.caps
		slog.Info("subagent session capabilities changed", "session_id", id, "external_id", u.ExternalID, "can_prompt", caps.Prompt, "can_cancel", caps.Cancel, "can_send_to_parent", caps.sendToParent)
	}
	if change.persist {
		r.persistSubagentSpec(id)
	}
	if created || change.persist || change.state || change.caps {
		r.notifySubagentsChanged()
	}
	return nil
}

// hostSubagent starts the Tandem session for an announced child: the
// existing row when the ACP id was seen before (reopened if it was closed),
// otherwise a new row in the parent's workspace. Caller holds subagents.exclusive.
func (r *Registry) hostSubagent(parentID, existingID string, u agentadapter.SubagentUpdate) (*subagentAdapter, error) {
	parent, cwd := r.roster.lookup(parentID)
	if parent == nil {
		return nil, fmt.Errorf("parent session %s is not live", parentID)
	}
	if existingID != "" {
		rec, err := r.store.Session(existingID)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			var spec agentadapter.Spec
			if err := json.Unmarshal(rec.Spec, &spec); err != nil || spec.Subagent == nil {
				return nil, fmt.Errorf("decode subagent session %s: %v", rec.ID, err)
			}
			if rec.ClosedAt != nil {
				if err := r.store.ReopenSession(rec.ID); err != nil {
					return nil, err
				}
				rec.ClosedAt, rec.Status = nil, "idle"
			}
			child, err := r.startSubagent(*rec, spec)
			if err != nil {
				return nil, err
			}
			slog.Info("subagent session reused", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID, "external_id", u.ExternalID)
			return child, nil
		}
	}
	name := r.roster.claimName(subagentName(parentID, u.ExternalID))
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
		r.roster.releaseName(name)
		return nil, err
	}
	external := u.ExternalID
	rec := store.Session{ID: name, Name: name, NameSource: store.NameFixed, Spec: raw, CWD: cwd, ExternalSessionID: &external, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err := r.store.UpsertSession(rec); err != nil {
		r.roster.releaseName(name)
		return nil, err
	}
	child, err := r.startSubagent(rec, spec)
	if err != nil {
		_ = r.store.DeleteSession(name)
		r.roster.releaseName(name)
		return nil, err
	}
	slog.Info("subagent session created", "session_id", name, "parent_session_id", parentID, "external_id", u.ExternalID, "title", link.Title)
	return child, nil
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
// Caller holds subagents.exclusive.
func (r *Registry) startSubagent(rec store.Session, spec agentadapter.Spec) (*subagentAdapter, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	link := spec.Subagent
	adapter := newSubagentAdapter(r, rec.ID, link.ParentID, link.ExternalID)
	s, err := session.NewWithStatus(rec.ID, rec.Name, spec, adapter, log, session.Idle)
	if err != nil {
		return nil, err
	}
	// Indexed before registration so a summary computed in between already
	// nests the session under its parent.
	r.subagents.add(adapter, subagentState{title: link.Title, description: link.Description, state: "idle", stopReason: link.StopReason})
	if err := r.register(context.Background(), rec, s); err != nil {
		r.subagents.drop(rec.ID)
		return nil, err
	}
	return adapter, nil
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
	defer r.subagents.exclusive()()
	if r.subagents.adapter(rec.ID) != nil {
		return nil
	}
	previous := session.Status(rec.Status)
	child, err := r.startSubagent(rec, spec)
	if err != nil {
		return err
	}
	// Running, blocked, or errored work died with the previous process.
	if previous == session.Working || previous == session.Blocked || previous == session.Error {
		child.report(agentadapter.StatusEvent{Status: session.Idle})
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
	for _, id := range r.subagents.children(parentID) {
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
	for _, id := range r.subagents.children(parentID) {
		r.closeSubagents(ctx, id)
		r.awaitRestore(id)
		s := r.roster.remove(id)
		r.read.forget(id)
		r.rail.forget(id)
		r.subagents.drop(id)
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
		if m := r.hooks.messagingHooks(); m != nil {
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
	if child, live := r.subagents.state(id); live {
		spec.Subagent.Title, spec.Subagent.Description, spec.Subagent.StopReason = child.title, child.description, child.stopReason
	}
	raw, err := json.Marshal(spec)
	if err == nil {
		err = r.store.SetSessionSpec(id, raw)
	}
	if err != nil {
		slog.Warn("persist subagent spec failed", "session_id", id, "error", err)
	}
}

// subagentAdapter is the adapter of a subagent session. Its events are fed
// by the root session's ACP adapter through the registry router. It drives
// the child (prompt, steer, interrupt) through the controller of the live
// connection that announced it, as far as that connection allows, and its
// permission requests are answered over the root's connection.
type subagentAdapter struct {
	r                        *Registry
	id, parentID, externalID string
	events                   chan eventlog.Event
	done                     chan struct{}
	mu                       sync.RWMutex
	closed                   bool
	closeOnce                sync.Once
	// inflight counts the client turns sent to the child that have not
	// ended; the root's process is kept up meanwhile.
	inflight atomic.Int32
}

func newSubagentAdapter(r *Registry, id, parentID, externalID string) *subagentAdapter {
	return &subagentAdapter{r: r, id: id, parentID: parentID, externalID: externalID, events: make(chan eventlog.Event, 256), done: make(chan struct{})}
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

// report delivers an event of the daemon's own.
func (a *subagentAdapter) report(payload wire.Event) {
	ev, err := eventlog.Encode(payload)
	if err != nil {
		slog.Error("subagent event not recorded", "session_id", a.id, "error", err)
		return
	}
	a.deliver(ev)
}

// live returns the connection that announced the child, its controller,
// and what the agent allows right now.
func (a *subagentAdapter) live() (*subagentRouter, agentadapter.SubagentController, subagentCapabilities) {
	conn, caps := a.r.subagents.connection(a)
	if conn != nil && conn.rootAwake() {
		if ctl := conn.controller(); ctl != nil {
			return conn, ctl, caps
		}
	}
	return nil, nil, subagentCapabilities{}
}

func (a *subagentAdapter) promptable() (*subagentRouter, agentadapter.SubagentController, error) {
	conn, ctl, caps := a.live()
	switch {
	case ctl == nil:
		return nil, nil, fmt.Errorf("%w: %w", errSubagentPrompt, errSubagentNotLive)
	case !caps.Prompt:
		return nil, nil, fmt.Errorf("%w: its agent does not accept messages for it right now", errSubagentPrompt)
	}
	return conn, ctl, nil
}

func (rt *subagentRouter) rootSession() *session.Session { return rt.r.roster.get(rt.rootID) }

func (rt *subagentRouter) rootAwake() bool {
	root := rt.rootSession()
	return root != nil && !root.Dormant()
}

// retainRoot keeps the announcing process awake without counting the child's
// work as a parent turn. Admission and hibernation share the root Session's lock.
func (a *subagentAdapter) retainRoot(conn *subagentRouter) (func(), bool) {
	root := conn.rootSession()
	if root == nil {
		return nil, false
	}
	return root.RetainLiveAdapter()
}

// Capabilities reports steering (a message to a running child) and images
// while the agent accepts messages for the child; the agent's own image
// support is checked by ValidatePrompt.
func (a *subagentAdapter) Capabilities() agentadapter.Capabilities {
	_, _, caps := a.live()
	return agentadapter.Capabilities{Structured: true, Steering: caps.Prompt, Image: caps.Prompt}
}
func (a *subagentAdapter) Events() <-chan eventlog.Event { return a.events }
func (a *subagentAdapter) Done() <-chan struct{}         { return a.done }

// Prompt runs one turn of the user's on the child over its root's connection
// (omp steers a running child, revives an idle one) and returns when it ends.
func (a *subagentAdapter) Prompt(ctx context.Context, blocks []agentadapter.PromptBlock) (string, error) {
	conn, ctl, err := a.promptable()
	if err != nil {
		slog.Warn("subagent prompt rejected", "session_id", a.id, "external_id", a.externalID, "error", err)
		return "", err
	}
	release, ok := a.retainRoot(conn)
	if !ok {
		return "", fmt.Errorf("%w: %w", errSubagentPrompt, errSubagentNotLive)
	}
	defer release()
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	slog.Info("subagent prompt sent to its agent", "session_id", a.id, "root_session_id", conn.rootID, "external_id", a.externalID)
	stopReason, err := ctl.PromptSubagent(ctx, a.externalID, a.id, blocks)
	if errors.Is(err, agentadapter.ErrSubagentUnavailable) {
		a.r.subagentUnavailable(a.id, conn)
	}
	return stopReason, err
}

// Steer sends the child a message without waiting for its turn to end: omp
// takes it as a steer of a running child (or a new turn of an idle one) and
// reports the turn on the child's own stream, so only a failure is recorded.
func (a *subagentAdapter) SteerAfterAdmission(ctx context.Context, blocks []agentadapter.PromptBlock, record func()) error {
	conn, ctl, err := a.promptable()
	if err != nil {
		slog.Warn("subagent steer rejected", "session_id", a.id, "external_id", a.externalID, "error", err)
		return err
	}
	release, ok := a.retainRoot(conn)
	if !ok {
		return fmt.Errorf("%w: %w", errSubagentPrompt, errSubagentNotLive)
	}
	record()
	a.inflight.Add(1)
	slog.Info("subagent steer sent to its agent", "session_id", a.id, "root_session_id", conn.rootID, "external_id", a.externalID)
	go func() {
		defer release()
		defer a.inflight.Add(-1)
		stopReason, err := ctl.PromptSubagent(context.WithoutCancel(ctx), a.externalID, a.id, blocks)
		if err == nil {
			slog.Info("subagent steered turn ended", "session_id", a.id, "external_id", a.externalID, "stop_reason", stopReason)
			return
		}
		if errors.Is(err, agentadapter.ErrSubagentUnavailable) {
			a.r.subagentUnavailable(a.id, conn)
		}
		slog.Warn("subagent steer failed", "session_id", a.id, "external_id", a.externalID, "error", err)
		a.report(agentadapter.ErrorEvent{Message: err.Error()})
	}()
	return nil
}

// ValidatePrompt rejects a prompt the child cannot take before a user
// message is recorded.
func (a *subagentAdapter) ValidatePrompt(blocks []agentadapter.PromptBlock) error {
	_, ctl, err := a.promptable()
	if err != nil {
		return err
	}
	return ctl.ValidateSubagentPrompt(a.id, blocks)
}
func (a *subagentAdapter) SendInput([]byte) error      { return errSubagentPrompt }
func (a *subagentAdapter) Resize(uint16, uint16) error { return nil }

// Interrupt cancels only the child's run, when its agent allows it.
func (a *subagentAdapter) Interrupt() error {
	conn, ctl, caps := a.live()
	if ctl == nil {
		return fmt.Errorf("%w: %w", errSubagentInterrupt, errSubagentNotLive)
	}
	if !caps.Cancel {
		return fmt.Errorf("%w: its agent does not allow cancelling it right now", errSubagentInterrupt)
	}
	slog.Info("subagent interrupt sent to its agent", "session_id", a.id, "root_session_id", conn.rootID, "external_id", a.externalID)
	return ctl.CancelSubagent(a.externalID)
}
func (a *subagentAdapter) ExternalSessionID() string { return a.externalID }
func (a *subagentAdapter) PID() int                  { return 0 }

// RespondPermission forwards to the parent session; the request is pending
// on the root session's ACP connection.
func (a *subagentAdapter) RespondPermission(reqID, optionID string) error {
	parent := a.r.roster.get(a.parentID)
	if parent == nil {
		return fmt.Errorf("subagent parent session %s is not live", a.parentID)
	}
	return parent.RespondPermission(reqID, optionID)
}

// RespondElicitation forwards to the parent session, as RespondPermission does.
func (a *subagentAdapter) RespondElicitation(reqID string, answer elicitation.Answer) error {
	parent := a.r.roster.get(a.parentID)
	if parent == nil {
		return fmt.Errorf("subagent parent session %s is not live", a.parentID)
	}
	return parent.RespondElicitation(reqID, answer, "")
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

// subagentUnavailable records that the agent refused a message for the
// child it can no longer revive, so the child stops offering prompts until
// the agent re-advertises it.
func (r *Registry) subagentUnavailable(id string, conn *subagentRouter) {
	if r.subagents.refusePrompts(id, conn) {
		slog.Info("subagent session can no longer take messages", "session_id", id)
		r.notifySubagentsChanged()
	}
}

// SubagentSendToParent hands the latest reply of subagent session id, or
// text when it is not empty, to its parent agent (omp's
// `_omp/subagent/send_to_parent`) and returns the agent's delivery: "turn"
// when the agent opened a turn on the idle root session for it (the root
// reports working until that turn ends), else "injected", "woken", or
// "revived". The delivery shows in the parent's transcript through its
// normal updates.
func (r *Registry) SubagentSendToParent(ctx context.Context, id, text string) (string, error) {
	child := r.subagents.adapter(id)
	if child == nil {
		return "", fmt.Errorf("%s is not a live subagent session", id)
	}
	conn, ctl, caps := child.live()
	switch {
	case ctl == nil:
		return "", fmt.Errorf("%w: %w", errSubagentSendToParent, errSubagentNotLive)
	case !caps.sendToParent:
		return "", fmt.Errorf("%w: its agent does not support it", errSubagentSendToParent)
	}
	release, ok := child.retainRoot(conn)
	if !ok {
		return "", fmt.Errorf("%w: %w", errSubagentSendToParent, errSubagentNotLive)
	}
	defer release()
	slog.Info("subagent send to parent requested", "session_id", id, "parent_session_id", child.parentID, "root_session_id", conn.rootID, "external_id", child.externalID, "with_text", text != "")
	delivery, err := ctl.SendSubagentToParent(ctx, child.externalID, text)
	if err != nil {
		slog.Warn("subagent send to parent failed", "session_id", id, "external_id", child.externalID, "error", err)
		return "", err
	}
	slog.Info("subagent result sent to its parent", "session_id", id, "parent_session_id", child.parentID, "delivery", delivery.Delivery, "stop_reason", delivery.StopReason)
	return delivery.Delivery, nil
}
