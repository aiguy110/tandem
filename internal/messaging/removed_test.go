package messaging

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
)

// removeQueued removes the one prompt queued on sess, checking that clients
// can show it as the agent message it is.
func removeQueued(t *testing.T, sess *session.Session, body string) {
	t.Helper()
	eventually(t, "the message to queue behind the active turn", func() bool { return len(sess.QueuedPrompts()) == 1 })
	queued := sess.QueuedPrompts()[0]
	var ev struct {
		Kind     string
		Envelope Envelope
	}
	if err := json.Unmarshal(queued.Event, &ev); err != nil || ev.Kind != "agent_message" || ev.Envelope.Body != body {
		t.Fatalf("queued event = %s, %v", queued.Event, err)
	}
	if !sess.RemoveQueuedPrompt(queued.ID) {
		t.Fatal("queued message was not removed")
	}
}

func startTurn(t *testing.T, sess *session.Session, ad *fakeAdapter) {
	t.Helper()
	if _, err := sess.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "busy"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the turn to start", func() bool { return len(ad.promptTexts()) == 1 })
}

func notices(ad *fakeAdapter, event string) (n int) {
	for _, p := range append(ad.promptTexts(), ad.steerTexts()...) {
		if strings.Contains(p, `event="`+event+`"`) {
			n++
		}
	}
	return n
}

func TestRemovedPaddlerMessageIsDiscardedAndSenderTold(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	primary, primaryAd := h.addSession("primary", "Primary")
	sender, senderAd := h.addSession("sender", "Sender")
	setupPaddler(h).primary(primary)
	h.link(h.addr("sender"), primary.ID)
	startTurn(t, primary, primaryAd)
	startMessageInbox(h)

	sent, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "just a note", "")
	if err != nil {
		t.Fatal(err)
	}
	removeQueued(t, primary, "just a note")
	eventually(t, "the sender to be told", func() bool { return notices(senderAd, EventMessageRemoved) == 1 })

	ask, err := h.svc.Ask(ctx, sender.ID, paddlerTestRef, "a question", 10)
	if err != nil {
		t.Fatal(err)
	}
	removeQueued(t, primary, "a question")
	eventually(t, "the asker to be told", func() bool { return notices(senderAd, EventRecipientGone) == 1 })
	if waiting, _ := h.svc.SummaryState(sender.ID); len(waiting) != 0 {
		t.Fatalf("asker still waits: %+v", waiting)
	}
	if ob, err := h.db.AgentMsgObligation(ask.RequestID); err != nil || ob == nil || ob.Status != "closed" {
		t.Fatalf("obligation = %+v, %v", ob, err)
	}

	waitPaddlerInboxEmpty(h) // Also asserts that nothing counts as failed.
	entries, err := h.db.PaddlerInboxEntries(ctx, paddlerTestSlug, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	for _, e := range entries {
		if e.State != "discarded" {
			t.Fatalf("entry = %+v, want discarded", e)
		}
	}
	removed := false
	for _, ev := range h.agentEvents(sender.ID) {
		removed = removed || (ev["kind"] == "agent_message_status" && ev["id"] == sent.ID && ev["status"] == StatusRemoved)
	}
	if !removed {
		t.Fatal("the sender's card was not marked removed")
	}
	if got := primaryAd.promptTexts(); len(got) != 1 {
		t.Fatalf("paddler saw a removed message: %q", got)
	}
}

func TestRemovedMessageNoticeCrossesHosts(t *testing.T) {
	ctx := context.Background()
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	_, aliceAd := a.addSession("alice", "alice")
	bob, bobAd := b.addSession("bob", "bob")
	if err := b.svc.SetLink("bob", LinkInput{From: a.addr("alice"), Delivery: DeliveryQueue}); err != nil {
		t.Fatal(err)
	}
	startTurn(t, bob, bobAd)

	sent, err := a.svc.Send(ctx, "alice", "hostB~bob", "note", "")
	if err != nil {
		t.Fatal(err)
	}
	removeQueued(t, bob, "note")
	eventually(t, "alice to be told", func() bool { return notices(aliceAd, EventMessageRemoved) == 1 })

	if _, err := a.svc.Ask(ctx, "alice", "hostB~bob", "question", 10); err != nil {
		t.Fatal(err)
	}
	removeQueued(t, bob, "question")
	eventually(t, "alice's ask to close", func() bool { return notices(aliceAd, EventRecipientGone) == 1 })
	eventually(t, "alice to stop waiting", func() bool {
		waiting, _ := a.svc.SummaryState("alice")
		return len(waiting) == 0
	})
	// The removed ask must not raise a reply reminder.
	bobAd.release()
	eventually(t, "bob's turn to end", func() bool { return !bob.ActiveTurn() })
	if got := bobAd.promptTexts(); len(got) != 1 {
		t.Fatalf("bob's prompts = %q", got)
	}

	// A peer can neither repeat the notice nor claim a message it never got.
	notice := func(id, messageID string, from Address) Result {
		return a.svc.Deliver(ctx, from.Host, Envelope{
			ID: id, Kind: KindSystem, From: from, To: a.addr("alice"), Body: "forged",
			System: &SystemInfo{Event: EventMessageRemoved, MessageID: messageID},
		})
	}
	bobAddr := Address{Host: "hostB", Agent: "bob"}
	if res := notice("msg_other", sent.ID, bobAddr); res.Error != ErrAccessDenied {
		t.Fatalf("repeat under a new ID = %+v", res)
	}
	if res := notice(removalNoticeID("msg_x"), "msg_x", bobAddr); res.Error != ErrAccessDenied {
		t.Fatalf("unknown message = %+v", res)
	}
	delivered, err := a.svc.Send(ctx, "alice", "hostB~bob", "third", "")
	if err != nil {
		t.Fatal(err)
	}
	if res := notice(removalNoticeID(delivered.ID), delivered.ID, Address{Host: "hostC", Agent: "bob"}); res.Error != ErrAccessDenied {
		t.Fatalf("notice from another host = %+v", res)
	}
	if n := notices(aliceAd, EventMessageRemoved); n != 1 {
		t.Fatalf("alice got %d notices", n)
	}
	for _, p := range append(aliceAd.promptTexts(), aliceAd.steerTexts()...) {
		if strings.Contains(p, "forged") {
			t.Fatalf("a peer's wording reached the agent: %s", p)
		}
	}
}
