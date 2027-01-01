package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

type steerableAdapter struct{ turnAdapter }

func (*steerableAdapter) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Steering: true}
}
func (*steerableAdapter) Steer(context.Context, []agentadapter.PromptBlock) error { return nil }

type oneSession struct{ s *session.Session }

func (o oneSession) Get(id string) *session.Session {
	if id == o.s.ID {
		return o.s
	}
	return nil
}
func (o oneSession) List() []*session.Session { return []*session.Session{o.s} }
func (oneSession) CWD(string) string          { return "/work" }

type rawEvent struct {
	kind    string
	payload map[string]any
}

func (e rawEvent) EventKind() string            { return e.kind }
func (e rawEvent) MarshalJSON() ([]byte, error) { return json.Marshal(e.payload) }

func TestWatchRequestsRecordsAskerAndTurn(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	log, err := eventlog.New("s", db, 16)
	if err != nil {
		t.Fatal(err)
	}
	a := &steerableAdapter{turnAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{}), release: make(chan struct{})}}
	s, err := session.New("s", "s", agentadapter.Spec{}, a, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Dispose(context.Background()) })
	msgs, err := messaging.New(messaging.Options{Store: db, Sessions: oneSession{s}, SelfID: "hostA", LocalName: "A",
		OnSummaryChange: func() {}, OnLinksChanged: func(string) {}, OnStateChanged: func() {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(msgs.Close)
	watchRequests(db, msgs, s)

	ctx := context.Background()
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: "work"}}
	event := func(kind string, payload map[string]any) func(string) wire.Event {
		return func(string) wire.Event { return rawEvent{kind, payload} }
	}
	typed, err := s.EnqueuePrompt(ctx, blocks)
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, session.Working, true)
	env := messaging.Envelope{ID: "msg_1", ThreadID: "thr_1", Kind: messaging.KindSend, Body: "also this",
		From: messaging.Address{Host: "hostB", Agent: "paddler:ops", Name: "Ops"}, To: messaging.Address{Host: "hostA", Agent: "s"}, FromSession: "ops-7"}
	if err := s.SteerWithEvent(ctx, blocks, event("agent_message", map[string]any{"direction": "in", "envelope": env})); err != nil {
		t.Fatal(err)
	}
	// What the session itself sends is no request.
	s.Record(event("agent_message", map[string]any{"direction": "out", "envelope": env})(""))
	script := lineage.Source{Kind: lineage.Script, Name: "nightly.ts", MessageID: "run-1"}
	queued, err := s.EnqueuePromptWithEvent(ctx, blocks, event("user_message", map[string]any{"text": "work", "orchestration": map[string]any{"lineage": script}}))
	if err != nil {
		t.Fatal(err)
	}
	close(a.release)
	if _, err := queued.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := db.SessionLineage("s", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Requests) != 2 {
		t.Fatalf("requests = %+v, want the steered message and the script", got.Requests)
	}
	if r := got.Requests[0]; r.Source != script || r.PromptID != queued.ID {
		t.Fatalf("script request = %+v, want turn %s", r, queued.ID)
	}
	want := lineage.Source{Kind: lineage.Message, Host: "hostB", Agent: "paddler:ops", Session: "ops-7", Name: "Ops", ThreadID: "thr_1", MessageID: "msg_1"}
	if r := got.Requests[1]; r.Source != want || r.PromptID != typed.ID {
		t.Fatalf("steered request = %+v, want %+v in the running turn %s", r, want, typed.ID)
	}
}
