package wsserver

import (
	"context"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/orchestration"
)

type fakeHeld struct {
	Held
	agent string
	p     held.Payload
}

func (f *fakeHeld) Hold(id, agent string, p held.Payload, _ []orchestration.QuickSendAttachment) (held.Info, error) {
	f.agent, f.p = agent, p
	return held.Info{ID: id, State: "waiting"}, nil
}

func TestHoldMessageNamesItsAgent(t *testing.T) {
	f := &fakeHeld{}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Held = f })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "hold_message", "corrId": "1", "id": "m", "sessionId": "gone", "text": "x"})
	if got := recv(t, c); got["error"] == nil {
		t.Fatalf("held for an unknown session: %#v", got)
	}
	send(t, c, map[string]any{"t": "hold_message", "corrId": "2", "id": "m", "sessionId": "a", "blocks": []any{map[string]any{"type": "text", "text": "x"}}})
	if got := recv(t, c); got["held"] == nil || f.agent != "a" || len(f.p.Blocks) != 1 {
		t.Fatalf("session: %#v, %q %+v", got, f.agent, f.p)
	}
	send(t, c, map[string]any{"t": "hold_message", "corrId": "3", "id": "m", "slug": "visa", "text": "x"})
	if got := recv(t, c); got["held"] == nil || f.agent != "paddler:visa" || f.p.Text != "x" {
		t.Fatalf("quick send: %#v, %q %+v", got, f.agent, f.p)
	}
}

func TestPromptOnceSendsARequestOnce(t *testing.T) {
	db, b, _, _, _ := setupWS(t, 0)
	prompted := 0
	h := New(Options{PromptRequests: db, Token: "secret", Registry: b, OnUserPrompt: func(string) { prompted++ }})
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: "hi"}}
	for range 2 {
		if err := h.PromptOnce(context.Background(), "a", "held-1", blocks); err != nil {
			t.Fatal(err)
		}
	}
	if prompted != 1 {
		t.Fatalf("queued %d times", prompted)
	}
	if err := h.PromptOnce(context.Background(), "gone", "held-1", blocks); err == nil {
		t.Fatal("sent to a session that is not open")
	}
	// A daemon that died between claiming and sending does not know the result.
	if _, _, err := db.ClaimPromptRequest("a", "held-2", "x"); err != nil {
		t.Fatal(err)
	}
	if err := h.PromptOnce(context.Background(), "a", "held-2", blocks); err == nil {
		t.Fatal("sent again what may have gone out")
	}
}
