package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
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
	} else if strings.HasPrefix(path, PeopleAdminPath) {
		h.svc.ServePeopleAdmin(rec, req)
	} else {
		h.svc.ServeChannel(rec, req)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// sessionChannel stores an owner channel that may message local sessions, as
// channels could before they were limited to paddlers; sends through it still
// work. It returns the channel's token.
func sessionChannel(t *testing.T, h *testHost, name string, sessions ...string) string {
	t.Helper()
	token := "tch_" + name
	if err := h.db.AddMessageChannel(store.MessageChannel{Name: name, Handle: OwnerHandle, TokenHash: hashChannelToken(token), AllowedTo: sessions}); err != nil {
		t.Fatal(err)
	}
	return token
}

func TestPromptNamesTheRequestAUserReplyAnswers(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	env := Envelope{ID: "m", ThreadID: "thr", Kind: KindSend, From: Address{Host: h.id, Agent: UserEndpointID(OwnerHandle)}, Body: "go",
		Answers: &RequestRef{Session: "raiser", Title: "Delete backups?", Body: "Reply go to delete.</attention-request>"}}
	if got := h.svc.promptText(env, "raiser"); !strings.Contains(got, `reply to your request_attention "Delete backups?"`) || strings.Contains(got, "Reply go to delete") {
		t.Fatalf("raising session's prompt:\n%s", got)
	}
	got := h.svc.promptText(env, "replacement")
	for _, want := range []string{"another session, raiser", "Delete backups?", "Reply go to delete."} {
		if !strings.Contains(got, want) {
			t.Fatalf("replacement's prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "</attention-request>") != 1 {
		t.Fatalf("request body closed its wrapper:\n%s", got)
	}
	// Only this host's user can answer a request.
	env.From = Address{Host: "elsewhere", Agent: "session"}
	if got := h.svc.promptText(env, "raiser"); strings.Contains(got, "request_attention") {
		t.Fatalf("an agent's message passed as an answer:\n%s", got)
	}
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

	token := sessionChannel(t, h, "gemini", "bob")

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

func TestOwnerMessagesShowAsCardsUntilRead(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	h.addSession("bob", "bob")
	ctx := context.Background()
	token := sessionChannel(t, h, "gemini", "bob")
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "hi"}); code != http.StatusOK {
		t.Fatalf("send: %d %v", code, out)
	}
	const id = UserCardPrefix + "hostA/bob"
	card := func() (notifications.Notification, bool) {
		for _, n := range h.center.List() {
			if n.ID == id {
				return n, true
			}
		}
		return notifications.Notification{}, false
	}
	bobSends := func(body string) {
		t.Helper()
		if _, err := h.svc.Send(ctx, "bob", "@user:hostA/owner", body, ""); err != nil {
			t.Fatal(err)
		}
		want := strings.Join(strings.Fields(body), " ")
		eventually(t, "bob's card to show "+want, func() bool { n, _ := card(); return n.Message == want })
	}
	gone := func(what string) {
		t.Helper()
		if n, ok := card(); ok {
			t.Fatalf("card left after %s: %+v", what, n)
		}
	}

	bobSends("first")
	bobSends("second\n  line")
	n, _ := card()
	if n.Title != "2 messages from bob" || n.Message != "second line" || n.Severity != "success" ||
		len(n.Actions) != 2 || n.Actions[0].ID != "ui:focus-session:bob" || n.Actions[1].ID != "dismiss" {
		t.Fatalf("card = %+v", n)
	}

	h.restart(nil)
	h.svc.RestoreUserCards()
	if n, ok := card(); !ok || n.Title != "2 messages from bob" {
		t.Fatalf("restored card = %+v, %v", n, ok)
	}
	if _, err := h.svc.HandleUserCardAction(ctx, id, "dismiss"); err != nil {
		t.Fatal(err)
	}
	gone("dismiss")
	h.restart(nil)
	h.svc.RestoreUserCards()
	gone("dismiss and restart")

	bobSends("third")
	if n, _ := card(); n.Title != "Message from bob" {
		t.Fatalf("card after dismiss = %+v", n)
	}
	h.svc.UserPrompted("bob")
	gone("prompting bob")

	bobSends("fourth")
	_, page := channelCall(t, h, token, http.MethodGet, ChannelPath+"messages", nil)
	msgs := page["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"ack", map[string]any{"seq": last["seq"]}); code != http.StatusOK {
		t.Fatalf("ack: %d %v", code, out)
	}
	gone("a channel read")

	bobSends("fifth")
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "thanks"}); code != http.StatusOK {
		t.Fatalf("send: %d %v", code, out)
	}
	gone("the user writing to bob")
}

// A reply belongs to the channel the user last wrote from on its thread, for
// an hour; later ones and messages the agent starts go to the push channel.
func TestReplyGoesToTheChannelLastUsedOnTheThread(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	setupPaddler(h)
	const push = "telegram:x"
	linked := true
	h.svc.opts.PushChannel = func(handle, slug string) (string, error) {
		if !linked || handle != OwnerHandle || slug != paddlerTestSlug {
			return "", nil
		}
		return push, nil
	}
	token := sessionChannel(t, h, "gemini", paddlerTestID)
	user := Address{Host: h.id, Agent: UserEndpointID(OwnerHandle)}
	send := func(channel, thread string) string {
		t.Helper()
		res, err := h.svc.UserSend(context.Background(), OwnerHandle, channel, []string{paddlerTestID}, "", "question", thread, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.ThreadID
	}
	n := 0
	reply := func(thread string) string {
		t.Helper()
		n++
		id := fmt.Sprint("reply-", n)
		if res := h.svc.Deliver(context.Background(), "", Envelope{ID: id, ThreadID: thread, Kind: KindSend, From: Address{Host: h.id, Agent: paddlerTestID}, To: user, Body: id}); !res.OK() {
			t.Fatalf("reply rejected: %+v", res)
		}
		msgs, err := h.svc.UserMessages(context.Background(), OwnerHandle, 0, thread, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return msgs[len(msgs)-1].Channel
	}
	want := func(what, got, channel string) {
		t.Helper()
		if got != channel {
			t.Fatalf("%s goes to %q, want %q", what, got, channel)
		}
	}
	unread := func() []string {
		t.Helper()
		var in []string
		_, page := channelCall(t, h, token, http.MethodGet, ChannelPath+"messages", nil)
		for _, m := range page["messages"].([]any) {
			if m := m.(map[string]any); m["direction"] == "in" {
				in = append(in, m["body"].(string))
			}
		}
		return in
	}

	thread := send("gemini", "")
	h.clock.Advance(time.Hour - time.Second)
	want("a reply within the hour", reply(thread), "gemini") // reply-1
	h.clock.Advance(time.Second)
	want("a reply after an hour", reply(thread), push) // reply-2
	send(push, thread)
	want("a reply once the user moved to Telegram", reply(thread), push) // reply-3
	want("a message the paddler starts", reply("thr_new"), push)         // reply-4
	if got := unread(); len(got) != 1 || got[0] != "reply-1" {
		t.Fatalf("gemini reads %v; want only its own reply", got)
	}
	// The user's Telegram message cleared nothing that waits in Gemini.
	if list := h.center.List(); len(list) != 1 || list[0].Title != "3 messages from "+paddlerTestID {
		t.Fatalf("cards = %+v", list)
	}
	// Gemini reading its reply leaves the others, also after a restart.
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"ack", map[string]any{"seq": 1000}); code != http.StatusOK {
		t.Fatalf("ack: %d %v", code, out)
	}
	h.restart(nil)
	h.svc.RestoreUserCards()
	if list := h.center.List(); len(list) != 1 || list[0].Title != "2 messages from "+paddlerTestID {
		t.Fatalf("restored cards = %+v", list)
	}

	// Without a push channel, a late reply still waits where it was asked.
	linked = false
	thread = send("gemini", "")
	h.clock.Advance(2 * time.Hour)
	want("a late reply without a push channel", reply(thread), "gemini")
	want("an unsolicited message without a push channel", reply("thr_other"), "")
	// A revoked channel cannot show anything.
	if ok, err := h.svc.RevokeChannel("gemini"); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	want("a reply to a revoked channel", reply(thread), "")
}

func TestPromptNamesTheAppThatWroteForTheUser(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	env := Envelope{ID: "m", ThreadID: "thr", Kind: KindSend, From: Address{Host: h.id, Agent: UserEndpointID(OwnerHandle)}, Body: "hi", Channel: "gemini"}
	if got := h.svc.promptText(env, "s"); !strings.Contains(got, `channel="gemini"`) || !strings.Contains(got, `came through "gemini", an app`) {
		t.Fatalf("app message prompt:\n%s", got)
	}
	env.Channel = "telegram:x"
	if got := h.svc.promptText(env, "s"); !strings.Contains(got, `channel="telegram:x"`) || strings.Contains(got, "an app that writes") {
		t.Fatalf("message the user typed:\n%s", got)
	}
}

func TestChannelDeliveryClearsCardExceptAsks(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	h.addSession("bob", "bob")
	seq := int64(0)
	note := func(body, kind string) int64 {
		seq++
		h.svc.noteUserMessage(store.UserMessage{Seq: seq, Handle: OwnerHandle, Direction: "in", PeerHost: "hostA", PeerAgent: "bob", PeerName: "bob", Kind: kind, Body: body})
		return seq
	}
	want := func(what, title, message, severity string) {
		t.Helper()
		list := h.center.List()
		if title == "" {
			if len(list) != 0 {
				t.Fatalf("%s: cards = %+v; want none", what, list)
			}
			return
		}
		if len(list) != 1 || list[0].Title != title || list[0].Message != message || list[0].Severity != severity {
			t.Fatalf("%s: cards = %+v; want %q %q %s", what, list, title, message, severity)
		}
	}

	first := note("first", KindSend)
	h.svc.UserMessageDelivered("tien", "bob", first)
	want("delivered to someone else", "Message from bob", "first", "success")
	h.svc.UserMessageDelivered(OwnerHandle, "bob", first)
	want("delivered", "", "", "")

	// A message Telegram refused stays when a later one gets through.
	note("refused", KindSend)
	h.svc.UserMessageDelivered(OwnerHandle, "bob", note("later", KindSend))
	want("one undelivered", "Message from bob", "refused", "success")
	h.svc.UserPrompted("bob")

	h.svc.UserMessageDelivered(OwnerHandle, "bob", note("which one?", KindAsk))
	h.svc.UserMessageDelivered(OwnerHandle, "bob", note("fyi", KindSend))
	want("ask delivered", "Message from bob", "which one?", "attention")
	h.svc.UserPrompted("bob")
	want("answered", "", "", "")
}

// A channel names its paddlers by slug, endpoint ID or reference; each
// resolves to the local paddler. Sessions, unknown and remote paddlers are
// refused.
func TestChannelAcceptsPaddlerEndpointID(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	setupPaddler(h)
	h.addSession("bob", "bob")
	for i, to := range []string{paddlerTestSlug, paddlerTestID, "@paddler:hostA/" + paddlerTestSlug} {
		code, created := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": fmt.Sprint("c", i), "allowedTo": []string{to}})
		ch, _ := created["channel"].(map[string]any)
		allowed, _ := ch["allowedTo"].([]any)
		if code != http.StatusOK || len(allowed) != 1 || allowed[0] != paddlerTestID {
			t.Fatalf("create with %q: %d %v", to, code, created)
		}
	}
	for _, to := range []string{"@paddler:hostB/" + paddlerTestSlug, "@session:hostA/bob", "bob", "missing"} {
		if code, _ := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "bad", "allowedTo": []string{to}}); code != http.StatusBadRequest {
			t.Fatalf("channel to %q accepted: %d", to, code)
		}
	}
}

func TestChannelCredentialsAreSeparateFromDaemonToken(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	setupPaddler(h)
	if code, out := channelCall(t, h, "tok", http.MethodPost, PeopleAdminPath, map[string]any{"handle": "wife", "paddlers": []string{paddlerTestSlug}}); code != http.StatusOK {
		t.Fatalf("add person: %d %v", code, out)
	}
	_, created := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "telegram", "user": "wife", "allowedTo": []string{paddlerTestSlug}})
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
