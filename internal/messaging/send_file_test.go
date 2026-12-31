package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSendFileToAPerson(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	ids := setupPaddler(h)
	sess, _ := h.addSession("s1", "worker")
	ids.primary(sess)
	h.addSession("plain", "plain")
	if _, err := h.svc.UserSend(context.Background(), OwnerHandle, "telegram:x", nil, paddlerTestID, "send me the quote", "thr_1", nil, nil); err != nil {
		t.Fatal(err)
	}
	var pushed []FilePush
	var pushErr error
	h.svc.opts.PushFile = func(_ context.Context, p FilePush) (string, error) {
		pushed = append(pushed, p)
		return "telegram-file:x", pushErr
	}
	send := func(session string, extra map[string]any) (int, string) {
		t.Helper()
		req := map[string]any{"sessionId": session, "to": "@user:hostA/owner", "body": "Here it is", "threadId": "thr_1",
			"file": map[string]any{"name": "quote.pdf", "data": []byte("%PDF-1.7 " + strings.Repeat("x", 2<<20))}}
		for k, v := range extra {
			req[k] = v
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, Path+"send", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		h.svc.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	history := func() []UserMessage {
		t.Helper()
		msgs, err := h.svc.UserMessages(context.Background(), OwnerHandle, 0, "thr_1", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}

	code, out := send("s1", nil)
	if code != http.StatusOK || !strings.Contains(out, `"status":"delivered"`) {
		t.Fatalf("send: %d %s", code, out)
	}
	if len(pushed) != 1 || pushed[0].Handle != OwnerHandle || pushed[0].Slug != paddlerTestSlug || pushed[0].ThreadID != "thr_1" || pushed[0].SessionID != "s1" ||
		pushed[0].Caption != "Here it is" || pushed[0].File.Name != "quote.pdf" || pushed[0].File.MIMEType != "application/pdf" || len(pushed[0].File.Data) < 2<<20 {
		t.Fatalf("pushed %d files", len(pushed))
	}
	msgs := history()
	if last := msgs[len(msgs)-1]; len(msgs) != 2 || last.Body != "Here it is\n\n[Attached: quote.pdf]" || last.Channel != "telegram-file:x" {
		t.Fatalf("history = %+v", msgs)
	}
	// The person saw it, so no card, also after a restart.
	push := h.svc.opts.PushFile
	h.restart(nil)
	h.svc.SetPaddlers(ids)
	h.svc.opts.PushFile = push
	h.svc.RestoreUserCards()
	if cards := h.center.List(); len(cards) != 0 {
		t.Fatalf("cards = %+v", cards)
	}

	// What was not delivered is an error and leaves no message behind.
	pushErr = &Rejection{Code: ErrRecipientUnavailable, Message: "blocked"}
	if code, out := send("s1", nil); code != http.StatusBadRequest || !strings.Contains(out, "blocked") || len(history()) != 2 {
		t.Fatalf("failed push: %d %s; history %+v", code, out, history())
	}
	pushErr = errors.New("lookup failed")
	if code, out := send("s1", nil); code != http.StatusBadRequest || !strings.Contains(out, "lookup failed") {
		t.Fatalf("failed push: %d %s", code, out)
	}
	pushErr = nil

	before := len(pushed)
	for what, c := range map[string]struct {
		session string
		extra   map[string]any
	}{
		"a session without a paddler": {"plain", nil},
		"another agent":               {"s1", map[string]any{"to": "@session:hostA/plain"}},
		"a person of another host":    {"s1", map[string]any{"to": "hostB~user:owner"}},
		"a person without a link":     {"s1", map[string]any{"to": "@user:hostA/nobody"}},
		"an ask":                      {"s1", map[string]any{"expectsReply": true}},
		"a progress update":           {"s1", map[string]any{"progress": true}},
		"no text":                     {"s1", map[string]any{"body": " "}},
		"an empty file":               {"s1", map[string]any{"file": map[string]any{"name": "a"}}},
		"a file over the limit":       {"s1", map[string]any{"file": map[string]any{"name": "a", "data": make([]byte, MaxFileBytes+1)}}},
	} {
		if code, out := send(c.session, c.extra); code != http.StatusBadRequest || len(pushed) != before {
			t.Errorf("%s: %d %s, pushed %d", what, code, out, len(pushed)-before)
		}
	}
	h.svc.SetPaused(true)
	if code, out := send("s1", nil); code != http.StatusBadRequest || len(pushed) != before {
		t.Errorf("paused: %d %s", code, out)
	}
}
