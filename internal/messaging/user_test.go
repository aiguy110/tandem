package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func channelCall(t *testing.T, h *testHost, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	if strings.HasPrefix(path, ChannelAdminPath) {
		h.svc.ServeChannelAdmin(rec, req)
	} else {
		h.svc.ServeChannel(rec, req)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestUserEndpointRoundTripThroughChannel(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	_, bobAd := h.addSession("bob", "bob")
	h.addSession("carol", "carol")
	ctx := context.Background()

	// Before the user writes, an agent holds no link to them.
	if _, err := h.svc.Send(ctx, "bob", "@user:hostA/owner", "hello?", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("unsolicited message to the user: %v", err)
	}

	code, created := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "gemini", "allowedTo": []string{"@session:hostA/bob"}})
	if code != http.StatusOK {
		t.Fatalf("create channel: %d %v", code, created)
	}
	token, _ := created["token"].(string)

	code, sent := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "what's on today?"})
	if code != http.StatusOK || sent["to"] != "@session:hostA/bob" {
		t.Fatalf("send: %d %v", code, sent)
	}
	thread, _ := sent["threadId"].(string)
	eventually(t, "bob to receive the user's message", func() bool { return len(bobAd.promptTexts()) == 1 })
	prompt := bobAd.promptTexts()[0]
	for _, want := range []string{`from="@user:hostA/owner"`, "what's on today?", "from your user", `messages_send(to="@user:hostA/owner"`} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}

	// The channel may message only the agents it was issued for.
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"to": "carol", "body": "hi"}); code != http.StatusBadRequest || !strings.HasPrefix(out["error"].(string), ErrAccessDenied) {
		t.Fatalf("send to carol: %d %v", code, out)
	}

	// bob answers on the thread; the reply waits for the channel.
	done := make(chan map[string]any, 1)
	go func() {
		_, out := channelCall(t, h, token, http.MethodGet, ChannelPath+"messages?after=1&wait=5", nil)
		done <- out
	}()
	time.Sleep(20 * time.Millisecond)
	if _, err := h.svc.Send(ctx, "bob", "@user:hostA/owner", "two meetings", thread); err != nil {
		t.Fatal(err)
	}
	var page map[string]any
	select {
	case page = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("long poll did not wake on the reply")
	}
	msgs, _ := page["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages after the user's own = %v", page)
	}
	reply := msgs[0].(map[string]any)
	if reply["direction"] != "in" || reply["body"] != "two meetings" || reply["threadId"] != thread || reply["peer"] != "@session:hostA/bob" {
		t.Fatalf("reply = %v", reply)
	}

	// Without after, a read starts at the channel's acknowledged position.
	if _, out := channelCall(t, h, token, http.MethodGet, ChannelPath+"messages", nil); len(out["messages"].([]any)) != 2 {
		t.Fatalf("unacked read = %v", out)
	}
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"ack", map[string]any{"seq": reply["seq"]}); code != http.StatusOK || out["cursor"] != reply["seq"] {
		t.Fatalf("ack: %d %v", code, out)
	}
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"ack", map[string]any{"seq": 1}); code != http.StatusOK || out["cursor"] != reply["seq"] {
		t.Fatalf("ack must not move backward: %d %v", code, out)
	}
	if _, out := channelCall(t, h, token, http.MethodGet, ChannelPath+"messages", nil); len(out["messages"].([]any)) != 0 {
		t.Fatalf("read after ack = %v", out)
	}
}

func TestChannelCredentialsAreSeparateFromDaemonToken(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	h.addSession("bob", "bob")
	_, created := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "telegram", "user": "wife", "allowedTo": []string{"bob"}})
	token, _ := created["token"].(string)
	if token == "" {
		t.Fatalf("create = %v", created)
	}
	if code, _ := channelCall(t, h, "tok", http.MethodGet, ChannelPath+"me", nil); code != http.StatusUnauthorized {
		t.Fatalf("daemon token on the channel API: %d", code)
	}
	if code, _ := channelCall(t, h, token, http.MethodGet, ChannelAdminPath, nil); code != http.StatusUnauthorized {
		t.Fatalf("channel token on the admin API: %d", code)
	}
	if code, me := channelCall(t, h, token, http.MethodGet, ChannelPath+"me", nil); code != http.StatusOK || me["user"] != "@user:hostA/wife" {
		t.Fatalf("me: %d %v", code, me)
	}
	if code, _ := channelCall(t, h, "tok", http.MethodDelete, ChannelAdminPath+"?name=telegram", nil); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := channelCall(t, h, token, http.MethodGet, ChannelPath+"me", nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", code)
	}
}
