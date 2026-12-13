package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

func TestQuickSendQueuesOnceAndRefusesUnavailablePaddlers(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("gone", "archived")
	if inserted, err := h.svc.QuickSend("visa", "qs-1", "hello"); err != nil || !inserted {
		t.Fatalf("first send: %v %v", inserted, err)
	}
	if inserted, err := h.svc.QuickSend("visa", "qs-1", "hello"); err != nil || inserted {
		t.Fatalf("resend: %v %v", inserted, err)
	}
	if h.wakes != 1 {
		t.Fatalf("inbox wakes = %d, want 1", h.wakes)
	}
	for _, slug := range []string{"gone", "missing", "../x"} {
		if _, err := h.svc.QuickSend(slug, "qs-"+strings.Trim(slug, "./"), "hello"); !errors.Is(err, ErrPaddlerUnavailable) {
			t.Fatalf("send to %q: err = %v", slug, err)
		}
	}
}

func TestQuickSendIsDeliveredAsTheUsersMessage(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	adapter.setReply("NO_REPLY")
	const text = "renew my passport, see @session:local/primary"
	if _, err := h.svc.QuickSend("visa", "qs-1", text); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	h.finish(claim)
	prompts := adapter.promptTexts()
	if len(prompts) != 1 || !strings.HasPrefix(prompts[0], text) || !strings.Contains(prompts[0], "quick send") {
		t.Fatalf("prompt = %q", prompts)
	}
	history, err := sess.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Text          string
		Orchestration map[string]string
	}
	quietIdle := false
	for _, ev := range history {
		switch ev.Event.Kind {
		case "user_message":
			if err := json.Unmarshal(ev.Event.Payload, &recorded); err != nil {
				t.Fatal(err)
			}
		case "status":
			var p struct{ Quiet bool }
			quietIdle = quietIdle || (json.Unmarshal(ev.Event.Payload, &p) == nil && p.Quiet)
		}
	}
	// The transcript shows the user's words, not the agent-only notes.
	if recorded.Text != text || recorded.Orchestration["source"] != store.QuickSendKind || recorded.Orchestration["eventId"] != "qs-1" {
		t.Fatalf("recorded = %+v", recorded)
	}
	if quietIdle {
		t.Fatal("a user's quick send ended quietly")
	}
	if state, err := h.db.QuickSendState("qs-1"); err != nil || state != "done" {
		t.Fatalf("state = %q, %v", state, err)
	}
}
