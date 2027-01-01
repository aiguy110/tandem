package registry

import (
	"encoding/json"
	"sync"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/store"
)

// subagentTree is which session each subagent session belongs to, and the
// runtime state of the live ones. Its methods touch no other part; the
// Registry methods in subagents.go act on what they return.
type subagentTree struct {
	// changes serializes hosting, restoring and detaching children; see
	// exclusive.
	changes sync.Mutex

	mu sync.RWMutex
	// live is the runtime state of live children, by Tandem session id.
	live map[string]*subagentChild
	// ids maps an ACP child session id to its Tandem session id; parents maps
	// a subagent's Tandem session id to its immediate parent's. Both cover
	// every subagent row in the store, closed ones included, so a
	// re-announced ACP child id reuses its Tandem session.
	ids, parents map[string]string
}

// subagentChild is one live subagent session. Its adapter never changes and
// knows the session's id, parent and ACP id.
type subagentChild struct {
	adapter *subagentAdapter
	subagentState
}

// subagentState is what the agent last announced about a child.
type subagentState struct {
	title, description string
	state, stopReason  string
	// conn is the router of the live connection that last announced the
	// child, nil once that connection ended or when none has since the
	// child was restored; caps is what conn allows.
	conn *subagentRouter
	caps subagentCapabilities
}

func newSubagentTree(rows []store.Session) *subagentTree {
	t := &subagentTree{live: map[string]*subagentChild{}, ids: map[string]string{}, parents: map[string]string{}}
	for _, rec := range rows {
		var spec struct {
			Subagent *agentadapter.SubagentSpec `json:"subagent"`
		}
		if json.Unmarshal(rec.Spec, &spec) != nil || spec.Subagent == nil {
			continue
		}
		if _, seen := t.ids[spec.Subagent.ExternalID]; !seen {
			t.ids[spec.Subagent.ExternalID] = rec.ID // rows are newest first
		}
		t.parents[rec.ID] = spec.Subagent.ParentID
	}
	return t
}

// exclusive waits until no other child is being hosted, restored or detached
// and returns the release, so one ACP id never gets two sessions. It is held
// while a child session registers; the tree's other methods stay usable.
func (t *subagentTree) exclusive() func() {
	t.changes.Lock()
	return t.changes.Unlock
}

// has reports whether id is a subagent session (live or closed).
func (t *subagentTree) has(id string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.parents[id]
	return ok
}

// root returns the top-level session id of id's subagent tree (id itself for
// an ordinary session).
func (t *subagentTree) root(id string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for range len(t.parents) + 1 {
		parent, ok := t.parents[id]
		if !ok {
			return id
		}
		id = parent
	}
	return id
}

// children lists the immediate subagent sessions of parentID.
func (t *subagentTree) children(parentID string) []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []string
	for id, parent := range t.parents {
		if parent == parentID {
			out = append(out, id)
		}
	}
	return out
}

// find returns the session hosting an ACP child id ("" when none ever did)
// and its adapter, nil unless it is live.
func (t *subagentTree) find(externalID string) (string, *subagentAdapter) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	id := t.ids[externalID]
	if c := t.live[id]; c != nil {
		return id, c.adapter
	}
	return id, nil
}

// adapter returns a live child's adapter, nil when id is not one.
func (t *subagentTree) adapter(id string) *subagentAdapter {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c := t.live[id]; c != nil {
		return c.adapter
	}
	return nil
}

// state returns a copy of a live child's announced state.
func (t *subagentTree) state(id string) (subagentState, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c := t.live[id]; c != nil {
		return c.subagentState, true
	}
	return subagentState{}, false
}

// connection returns the connection that announced a's child and what it
// allows, nothing once another adapter has taken the child over.
func (t *subagentTree) connection(a *subagentAdapter) (*subagentRouter, subagentCapabilities) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c := t.live[a.id]; c != nil && c.adapter == a {
		return c.conn, c.caps
	}
	return nil, subagentCapabilities{}
}

// add makes a child live and records where it belongs.
func (t *subagentTree) add(a *subagentAdapter, state subagentState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live[a.id] = &subagentChild{adapter: a, subagentState: state}
	t.ids[a.externalID] = a.id
	t.parents[a.id] = a.parentID
}

// drop ends a child's live state; it stays recorded under its parent.
func (t *subagentTree) drop(id string) {
	t.mu.Lock()
	delete(t.live, id)
	t.mu.Unlock()
}

// subagentChange is what one announcement changed about a child.
type subagentChange struct {
	// persist is set when the child's durable spec is out of date.
	persist, state, caps bool
	now                  subagentState
}

// apply records an announcement about a live child. conn is the connection
// that made it, nil for one Tandem made itself.
func (t *subagentTree) apply(id string, u agentadapter.SubagentUpdate, conn *subagentRouter) subagentChange {
	t.mu.Lock()
	defer t.mu.Unlock()
	child := t.live[id]
	if child == nil {
		return subagentChange{}
	}
	var change subagentChange
	if u.Title != nil && *u.Title != child.title {
		child.title, change.persist = *u.Title, true
	}
	if u.Description != nil && *u.Description != child.description {
		child.description, change.persist = *u.Description, true
	}
	if u.State != "" {
		stopReason := ""
		if u.State == "idle" {
			stopReason = u.StopReason
		}
		if u.State != child.state || stopReason != child.stopReason {
			change.state = true
			change.persist = change.persist || stopReason != child.stopReason
			child.state, child.stopReason = u.State, stopReason
		}
	}
	before := child.caps
	if conn != nil {
		if child.conn != conn {
			// A new connection announces the child; what an earlier one
			// allowed no longer holds.
			child.conn, child.caps = conn, subagentCapabilities{}
		}
		child.caps.sendToParent = u.SendToParent
		if u.Capabilities != nil {
			child.caps.SubagentCapabilities = *u.Capabilities
		}
	}
	change.caps = child.caps != before
	change.now = child.subagentState
	return change
}

// detach ends conn's hold on a child. It returns the child's adapter and the
// state it was in, or nil when conn is not the one that last announced it.
// settled is set when unfinished work was marked cancelled.
func (t *subagentTree) detach(externalID string, conn *subagentRouter) (a *subagentAdapter, before subagentState, settled bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	child := t.live[t.ids[externalID]]
	if child == nil || child.conn != conn {
		return nil, subagentState{}, false
	}
	before = child.subagentState
	settled = before.state != "idle" && before.state != ""
	child.conn, child.caps = nil, subagentCapabilities{}
	if settled {
		child.state, child.stopReason = "idle", "cancelled"
	}
	return child.adapter, before, settled
}

// refusePrompts records that conn no longer takes messages for a child,
// reporting whether it did before.
func (t *subagentTree) refusePrompts(id string, conn *subagentRouter) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	child := t.live[id]
	if child == nil || child.conn != conn || !child.caps.Prompt {
		return false
	}
	child.caps.Prompt = false
	return true
}
