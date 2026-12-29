package messaging

import (
	"context"
	"testing"

	"github.com/aiguy110/tandem/internal/lineage"
)

// A message is a request unless it answers one, and names the session that
// sent it even when a paddler is the sender.
func TestLineageRequestTellsRequestsFromAnswers(t *testing.T) {
	ctx := context.Background()
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	ids := setupPaddler(a)
	ops, _ := a.addSession("ops-1", "Ops session")
	ids.primary(ops)
	a.addSession("alice", "alice")
	b.addSession("bob", "bob")
	paddler := Address{Host: a.id, Agent: paddlerTestID}
	a.link(b.addr("bob"), "alice")
	b.link(a.addr("alice"), "bob")
	b.link(paddler, "bob")

	accepted := make(chan Envelope, 8)
	for _, h := range []*testHost{a, b} {
		h.svc.SetMessageObserver(func(env Envelope, _ bool) { accepted <- env })
	}
	request := func(h *testHost) (lineage.Source, bool) { return h.svc.LineageRequest(<-accepted) }

	opened, err := a.svc.Send(ctx, "alice", "bob@hostB", "please do this", "")
	if err != nil {
		t.Fatal(err)
	}
	src, ok := request(b)
	if want := (lineage.Source{Kind: lineage.Message, Host: "hostA", Agent: "alice", Session: "alice", Name: "alice", ThreadID: opened.ThreadID, MessageID: opened.ID}); !ok || src != want {
		t.Fatalf("request = %+v %v, want %+v", src, ok, want)
	}
	if _, err := b.svc.Send(ctx, "bob", "alice@hostA", "done", opened.ThreadID); err != nil {
		t.Fatal(err)
	}
	if src, ok := request(a); ok {
		t.Fatalf("an answer on alice's own thread counted as a request: %+v", src)
	}
	if _, err := a.svc.Send(ctx, "alice", "bob@hostB", "now this", opened.ThreadID); err != nil {
		t.Fatal(err)
	}
	if _, ok := request(b); !ok {
		t.Fatal("a further request on the asker's thread was not counted")
	}

	ask, err := a.svc.Ask(ctx, ops.ID, "bob@hostB", "status?", 0)
	if err != nil {
		t.Fatal(err)
	}
	if src, ok := request(b); !ok || src.Agent != paddlerTestID || src.Session != ops.ID || src.Host != "hostA" || src.ThreadID != ask.ThreadID {
		t.Fatalf("paddler request = %+v %v", src, ok)
	}
	if _, err := b.svc.Reply(ctx, "bob", ask.RequestID, "fine"); err != nil {
		t.Fatal(err)
	}
	if src, ok := request(a); ok {
		t.Fatalf("a reply counted as a request: %+v", src)
	}
}
