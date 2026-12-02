package registry

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

func strPtr(s string) *string { return &s }

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// spawnSubagentParent spawns an ACP session and returns it with the subagent
// router its adapter was launched with.
func spawnSubagentParent(t *testing.T, r *Registry, f *fakeFactory) (*session.Session, agentadapter.SubagentRouter) {
	t.Helper()
	parent, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	router := f.requests[parent.ID].Subagents
	f.mu.Unlock()
	if router == nil {
		t.Fatal("ACP launch carries no subagent router")
	}
	return parent, router
}

func summaryOf(t *testing.T, r *Registry, id string) Summary {
	t.Helper()
	for _, s := range r.Summaries(context.Background()) {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no summary for %s", id)
	return Summary{}
}

func logKinds(t *testing.T, s *session.Session) []string {
	t.Helper()
	history, err := s.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, len(history))
	for i, e := range history {
		kinds[i] = e.Event.Kind
	}
	return kinds
}

func hasKind(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func chunk(text string) eventlog.Event {
	payload, _ := json.Marshal(map[string]any{"kind": "message_chunk", "text": text})
	return eventlog.Event{Kind: "message_chunk", Payload: payload}
}

func subagentRows(t *testing.T, db *store.Store) []store.Session {
	t.Helper()
	rows, err := db.AllSessions()
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Session
	for _, rec := range rows {
		var spec agentadapter.Spec
		if json.Unmarshal(rec.Spec, &spec) == nil && spec.Subagent != nil {
			out = append(out, rec)
		}
	}
	return out
}

func TestSubagentAnnouncementHostsNestedReadOnlyChildSessions(t *testing.T) {
	f := &fakeFactory{}
	r, db, _ := setup(t, f)
	var changes atomic.Int32
	r.onSubagentsChanged = func() { changes.Add(1) }
	parent, router := spawnSubagentParent(t, r, f)

	ext := parent.ExternalSessionID() + "/0-Task"
	if !router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, Title: strPtr("0-Task"), Description: strPtr("find the bug"), State: "running"}) {
		t.Fatal("announcement rejected")
	}
	rows := subagentRows(t, db)
	if len(rows) != 1 {
		t.Fatalf("subagent rows = %d, want 1", len(rows))
	}
	childID := rows[0].ID
	child := r.Get(childID)
	if child == nil || child.ExternalSessionID() != ext {
		t.Fatalf("child session = %v", child)
	}
	if r.CWD(childID) != r.CWD(parent.ID) {
		t.Fatalf("child cwd = %q, want the parent's %q", r.CWD(childID), r.CWD(parent.ID))
	}
	waitUntil(t, "child working", func() bool { return child.Status() == session.Working })
	got := summaryOf(t, r, childID)
	if got.ParentID != parent.ID || got.Subagent == nil || got.Subagent.ExternalID != ext || got.Subagent.Title != "0-Task" || got.Subagent.Description != "find the bug" || got.Subagent.State != "running" || got.Subagent.CanPrompt {
		t.Fatalf("child summary = %+v / %+v", got, got.Subagent)
	}
	if got.CanHandoff {
		t.Fatal("a subagent session must not offer a CLI hand-off")
	}
	if top := summaryOf(t, r, parent.ID); top.ParentID != "" || top.Subagent != nil {
		t.Fatalf("parent summary carries subagent fields: %+v", top)
	}

	// Child traffic lands in the child's own log only.
	if !router.SubagentEvent(ext, chunk("looking")) {
		t.Fatal("child event rejected")
	}
	waitUntil(t, "child message", func() bool { return hasKind(logKinds(t, child), "message_chunk") })
	if hasKind(logKinds(t, parent), "message_chunk") {
		t.Fatal("child traffic leaked into the parent's log")
	}
	if router.SubagentEvent("nope/1", chunk("lost")) {
		t.Fatal("event for an unknown child accepted")
	}

	// Read-only in Release 1.
	if _, err := child.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "hi"}}); !errors.Is(err, errSubagentPrompt) {
		t.Fatalf("prompting a child = %v", err)
	}
	if hasKind(logKinds(t, child), "user_message") {
		t.Fatal("a rejected prompt was recorded")
	}
	if _, err := r.Close(context.Background(), childID, false, false, false); !errors.Is(err, errSubagentClose) {
		t.Fatalf("closing a child directly = %v", err)
	}

	// A grandchild nests under the child that announced it.
	grandExt := parent.ExternalSessionID() + "/1-Sub"
	if !router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: grandExt, ParentExternalID: ext, State: "running"}) {
		t.Fatal("grandchild rejected")
	}
	rows = subagentRows(t, db)
	if len(rows) != 2 {
		t.Fatalf("subagent rows = %d, want 2", len(rows))
	}
	grandID := r.subIndex.ids[grandExt]
	if g := summaryOf(t, r, grandID); g.ParentID != childID {
		t.Fatalf("grandchild parent = %q, want %q", g.ParentID, childID)
	}
	if router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: "x/2", ParentExternalID: "unknown/9"}) {
		t.Fatal("child of an unknown parent accepted")
	}

	// End state: idle with the stop reason recorded and persisted.
	router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, State: "idle", StopReason: "error"})
	waitUntil(t, "child idle", func() bool { return child.Status() == session.Idle })
	if s := summaryOf(t, r, childID).Subagent; s.State != "idle" || s.StopReason != "error" {
		t.Fatalf("idle summary = %+v", s)
	}
	rec, _ := db.Session(childID)
	var spec agentadapter.Spec
	_ = json.Unmarshal(rec.Spec, &spec)
	if spec.Subagent == nil || spec.Subagent.StopReason != "error" || spec.Subagent.ParentID != parent.ID || spec.Subagent.Title != "0-Task" {
		t.Fatalf("persisted link = %+v", spec.Subagent)
	}
	if changes.Load() == 0 {
		t.Fatal("subagent changes never refreshed the agent list")
	}

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range catalog.Sessions {
		if entry.SessionID == childID || entry.SessionID == grandID {
			t.Fatalf("resume catalog lists subagent %s", entry.SessionID)
		}
	}
	if !r.hasRunningSubagents(parent.ID) {
		t.Fatal("running grandchild not seen below the parent")
	}
}

func TestSubagentReannouncementReusesSessionAcrossAdapterSwaps(t *testing.T) {
	f := &fakeFactory{}
	r, db, _ := setup(t, f)
	parent, router := spawnSubagentParent(t, r, f)
	ext := parent.ExternalSessionID() + "/0-Task"
	router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, State: "running"})
	childID := subagentRows(t, db)[0].ID

	// The connection ends (hibernation, restart, hand-off): running work died.
	router.SubagentsDetached()
	waitUntil(t, "detached child idle", func() bool { return r.Get(childID).Status() == session.Idle })
	if s := summaryOf(t, r, childID).Subagent; s.State != "idle" || s.StopReason != "cancelled" {
		t.Fatalf("detached summary = %+v", s)
	}

	// The replacement adapter's router re-announces the same ACP child.
	next := r.newSubagentRouter(parent.ID)
	if !next.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, Title: strPtr("again"), State: "running"}) {
		t.Fatal("re-announcement rejected")
	}
	if rows := subagentRows(t, db); len(rows) != 1 || rows[0].ID != childID {
		t.Fatalf("re-announcement created a duplicate: %+v", rows)
	}
	if !next.SubagentEvent(ext, chunk("resumed")) {
		t.Fatal("event after re-announcement rejected")
	}
	waitUntil(t, "child working again", func() bool { return r.Get(childID).Status() == session.Working })
}

func TestSubagentsRestoreIdleUnderTheirParentAndCloseWithIt(t *testing.T) {
	f := &fakeFactory{}
	r, db, cfg := setup(t, f)
	parent, router := spawnSubagentParent(t, r, f)
	parentID := parent.ID
	ext := parent.ExternalSessionID() + "/0-Task"
	grandExt := parent.ExternalSessionID() + "/1-Sub"
	router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, Title: strPtr("0-Task"), State: "running"})
	router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: grandExt, ParentExternalID: ext, State: "running"})
	childID, grandID := r.subIndex.ids[ext], r.subIndex.ids[grandExt]
	router.SubagentEvent(ext, chunk("before restart"))
	child := r.Get(childID)
	waitUntil(t, "child persisted working", func() bool {
		rec, _ := db.Session(childID)
		return rec.Status == "working" && hasKind(logKinds(t, child), "message_chunk")
	})

	// Daemon restart: a fresh registry over the same store.
	if err := r.DisposeAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	f2 := &fakeFactory{}
	r2, err := New(Options{Store: db, Config: cfg, Factory: f2, RingCapacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r2.DisposeAll(context.Background()) })
	if err := r2.RestoreAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f2.startCount(); n != 0 {
		t.Fatalf("restore launched %d harnesses", n)
	}
	restored := r2.Get(childID)
	if restored == nil || restored.Dormant() || restored.Status() != session.Idle {
		t.Fatalf("child not restored idle: %v", restored)
	}
	if !hasKind(logKinds(t, restored), "message_chunk") {
		t.Fatal("restored child lost its transcript")
	}
	if s := summaryOf(t, r2, childID); s.ParentID != parentID || s.Subagent == nil || s.Subagent.Title != "0-Task" || s.Subagent.State != "idle" {
		t.Fatalf("restored summary = %+v / %+v", s, s.Subagent)
	}
	if s := summaryOf(t, r2, grandID); s.ParentID != childID {
		t.Fatalf("restored grandchild parent = %q", s.ParentID)
	}
	if err := restored.Wake(context.Background()); err != nil || f2.startCount() != 0 {
		t.Fatalf("waking a child = %v, starts = %d", err, f2.startCount())
	}

	// The woken parent's new connection re-announces the same child.
	if err := r2.Get(parentID).Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	f2.mu.Lock()
	router2 := f2.requests[parentID].Subagents
	f2.mu.Unlock()
	if !router2.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, State: "running"}) || r2.subIndex.ids[ext] != childID || len(subagentRows(t, db)) != 2 {
		t.Fatal("re-announcement after restart did not reuse the child session")
	}

	// Closing the parent closes its whole tree.
	if ok, err := r2.Close(context.Background(), parentID, false, false, false); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, id := range []string{childID, grandID} {
		if r2.Get(id) != nil {
			t.Fatalf("%s still live after its parent closed", id)
		}
		if rec, _ := db.Session(id); rec == nil || rec.ClosedAt == nil {
			t.Fatalf("%s row not closed: %+v", id, rec)
		}
	}

	// Resuming the parent brings its subagents' transcripts back.
	if _, err := r2.Resume(context.Background(), parentID, "", "", "tandem"); err != nil {
		t.Fatal(err)
	}
	if c := r2.Get(childID); c == nil || c.Status() != session.Idle || r2.Get(grandID) == nil {
		t.Fatal("subagents not reopened with their resumed parent")
	}
	// Resuming a subagent resumes its root.
	if s, err := r2.Resume(context.Background(), grandID, "", "", "tandem"); err != nil || s.ID != parentID {
		t.Fatalf("resuming a subagent = %v, %v", s, err)
	}
}

// Claude (claude-agent-acp's RFD form) names a child by its agent id and
// reports `requires_action` while the child waits on a permission request.
func TestSubagentRequiresActionBlocksAndDetachSettlesIt(t *testing.T) {
	f := &fakeFactory{}
	r, _, _ := setup(t, f)
	parent, router := spawnSubagentParent(t, r, f)

	const ext = "a4f2c9e1b7d30a55"
	if !router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, Title: strPtr("Find the flaky test"), Description: strPtr("Explore"), State: "running"}) {
		t.Fatal("announcement rejected")
	}
	childID := r.SubagentIDs(parent.ID)[0]
	if childID != parent.ID+"-"+ext {
		t.Fatalf("child id = %q", childID)
	}
	child := r.Get(childID)
	router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: ext, State: "requires_action"})
	waitUntil(t, "child blocked", func() bool { return child.Status() == session.Blocked })
	if got := summaryOf(t, r, childID).Subagent; got == nil || got.State != "requires_action" || got.StopReason != "" {
		t.Fatalf("summary subagent = %+v", got)
	}
	if !r.hasRunningSubagents(parent.ID) {
		t.Fatal("a child waiting on the user must keep its parent's process up")
	}

	router.SubagentsDetached()
	waitUntil(t, "detached child idle", func() bool { return child.Status() == session.Idle })
	if got := summaryOf(t, r, childID).Subagent; got.State != "idle" || got.StopReason != "cancelled" {
		t.Fatalf("detached summary = %+v", got)
	}
	if r.hasRunningSubagents(parent.ID) {
		t.Fatal("settled child still counts as running")
	}
}
