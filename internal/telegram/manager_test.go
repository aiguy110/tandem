package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

const testPaddler = "research"

type botCall struct {
	method   string
	ChatID   int64     `json:"chat_id"`
	Topic    int64     `json:"message_thread_id"`
	Text     string    `json:"text"`
	Keyboard *Keyboard `json:"reply_markup"`
	Rich     struct {
		HTML string `json:"html"`
	} `json:"rich_message"`
	Menu struct {
		WebApp struct {
			URL string `json:"url"`
		} `json:"web_app"`
	} `json:"menu_button"`
	FileID    string `json:"file_id"`
	messageID int64
	// caption, fileName and file are those of an upload.
	caption, fileName, file string
}

// readUpload fills call from an upload's form.
func (call *botCall) readUpload(r *http.Request) error {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return err
	}
	call.ChatID, _ = strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
	call.Topic, _ = strconv.ParseInt(r.FormValue("message_thread_id"), 10, 64)
	call.caption = r.FormValue("caption")
	if kb := r.FormValue("reply_markup"); kb != "" {
		if err := json.Unmarshal([]byte(kb), &call.Keyboard); err != nil {
			return err
		}
	}
	for field, files := range r.MultipartForm.File {
		if want := strings.ToLower(strings.TrimPrefix(call.method, "send")); field != want {
			return fmt.Errorf("%s got its file as %s", call.method, field)
		}
		f, err := files[0].Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		call.fileName, call.file = files[0].Filename, string(data)
	}
	return nil
}

type fakeBotAPI struct {
	calls  []botCall
	topic  int64
	topics bool
	// mainApp: the bot has a Main Mini App.
	mainApp bool
	// refuseChat makes calls about that chat fail as if the bot was removed.
	refuseChat int64
	// refused is called for each call refused that way.
	refused func()
	// refuseRich makes Telegram reject formatted messages.
	refuseRich bool
	// refuseLinks makes Telegram reject messages with a link button.
	refuseLinks bool
	// upload answers each upload: an error code, 0 for success, or -1 for a
	// connection that breaks.
	upload func(botCall) int
	// updates are the answers to successive getUpdates calls.
	updates [][]Update
}

func (f *fakeBotAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if id, ok := strings.CutPrefix(r.URL.Path, "/file/bot100:test/files/"); ok {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data of " + id))}, nil
	}
	defer r.Body.Close()
	call := botCall{method: path.Base(r.URL.Path)}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := call.readUpload(r); err != nil {
			return nil, err
		}
	} else if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		return nil, err
	}
	if f.refuseChat != 0 && call.ChatID == f.refuseChat {
		if f.refused != nil {
			f.refused()
		}
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked"}`))}, nil
	}
	var result any = true
	switch call.method {
	case "getChatMember":
		result = ChatMember{Status: "member"}
	case "getMe":
		result = User{ID: 100, IsBot: true, Username: "research_bot", HasTopicsEnabled: f.topics, HasMainWebApp: f.mainApp}
	case "getWebhookInfo":
		result = map[string]string{"url": ""}
	case "getFile":
		result = map[string]string{"file_path": "files/" + call.FileID}
	case "getUpdates":
		result = f.updates[0]
		f.updates = f.updates[1:]
	case "sendMessage", "sendRichMessage":
		if f.refuseLinks && call.Keyboard != nil && call.Keyboard.linksOnly() {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: inline keyboard button URL is invalid"}`))}, nil
		}
		if f.refuseRich && call.method == "sendRichMessage" {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse"}`))}, nil
		}
		call.messageID = int64(len(f.calls) + 1)
		result = Message{MessageID: call.messageID, Chat: Chat{ID: call.ChatID, Type: "private"}, MessageThreadID: call.Topic, IsTopicMessage: call.Topic != 0}
	case "sendPhoto", "sendDocument":
		f.calls = append(f.calls, call)
		code := 0
		if f.upload != nil {
			code = f.upload(call)
		}
		if code < 0 {
			return nil, fmt.Errorf("connection to %s broke", r.URL)
		}
		if code > 0 {
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"ok":false,"error_code":%d,"description":"refused"}`, code)))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`))}, nil
	case "createForumTopic":
		f.topic++
		result = ForumTopic{MessageThreadID: f.topic}
	case "answerCallbackQuery", "editMessageText", "editMessageReplyMarkup", "setChatMenuButton":
	default:
		return nil, fmt.Errorf("unexpected Bot API method %s", call.method)
	}
	f.calls = append(f.calls, call)
	body, err := json.Marshal(map[string]any{"ok": true, "result": result})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func (f *fakeBotAPI) count(method string) int {
	n := 0
	for _, call := range f.calls {
		if call.method == method {
			n++
		}
	}
	return n
}

// lastSent returns the last message sent, formatted or not.
func (f *fakeBotAPI) lastSent(t *testing.T) botCall {
	t.Helper()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if m := f.calls[i].method; m == "sendMessage" || m == "sendRichMessage" {
			return f.calls[i]
		}
	}
	t.Fatal("nothing was sent")
	return botCall{}
}

func (f *fakeBotAPI) last(t *testing.T, method string) botCall {
	t.Helper()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method {
			return f.calls[i]
		}
	}
	t.Fatalf("no Bot API call to %s", method)
	return botCall{}
}

type telegramFixture struct {
	ctx     context.Context
	manager *Manager
	store   *store.Store
	api     *fakeBotAPI
	bot     store.TelegramBot
	client  *Client
}

func newTelegramFixture(t *testing.T, topics bool, opts Options) telegramFixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "telegram.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.UpsertPaddler(store.Paddler{Slug: testPaddler, Home: t.TempDir(), Status: "active"}); err != nil {
		t.Fatal(err)
	}
	api := &fakeBotAPI{topic: 400, topics: topics}
	opts.Store = s
	opts.HTTP = &http.Client{Transport: api}
	m := New(opts)
	if err := m.Connect(t.Context(), testPaddler, "100:test"); err != nil {
		t.Fatal(err)
	}
	b, err := s.TelegramBot(testPaddler)
	if err != nil || b == nil {
		t.Fatalf("connected bot = %+v, %v", b, err)
	}
	return telegramFixture{ctx: t.Context(), manager: m, store: s, api: api, bot: *b, client: m.client(*b)}
}

func (f telegramFixture) message(userID int64, chatType string, topic int64, text string) {
	f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{Message: &Message{
		From: &User{ID: userID, FirstName: fmt.Sprintf("User %d", userID)}, Chat: Chat{ID: userID, Type: chatType},
		MessageThreadID: topic, IsTopicMessage: topic != 0, Text: text,
	}})
}

func (f telegramFixture) invite(t *testing.T, handle string) string {
	t.Helper()
	invite, err := f.manager.Invite(testPaddler, handle)
	if err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(invite.Link)
	if err != nil {
		t.Fatal(err)
	}
	if code := link.Query().Get("start"); code != "" {
		return "/start " + code
	}
	t.Fatalf("invite link missing Telegram start code: %s", link.Host)
	return ""
}

func (f telegramFixture) link(t *testing.T, handle string, userID int64) store.TelegramLink {
	t.Helper()
	link, err := f.store.TelegramLinkByHandle(testPaddler, handle)
	if err != nil || link == nil || link.TgUserID != userID || link.ChatID != userID {
		t.Fatalf("link for %s = %+v, %v; want private chat for %d", handle, link, err, userID)
	}
	return *link
}

func TestTelegramInviteGrantAndReplay(t *testing.T) {
	f := newTelegramFixture(t, false, Options{})
	const person = "alex"
	if err := f.store.UpsertPerson(person, "Alex", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Invite(testPaddler, person); err == nil {
		t.Fatal("created an invite for a person without a grant")
	}
	if err := f.store.UpsertPerson(person, "Alex", []string{testPaddler}); err != nil {
		t.Fatal(err)
	}
	oldSeq, err := f.store.AddUserMessage(store.UserMessage{Handle: person, ID: "old-message", Direction: "out", Body: "Before linking"})
	if err != nil {
		t.Fatal(err)
	}
	code := f.invite(t, person)
	f.message(10, "group", 0, code)
	if link, err := f.store.TelegramLinkByUser(testPaddler, 10); err != nil || link != nil {
		t.Fatalf("group start created a link: %+v, %v", link, err)
	}
	f.message(10, "private", 0, code)
	f.link(t, person, 10)
	if cursor, err := f.store.UserCursor(person, ChannelPrefix+testPaddler); err != nil || cursor != oldSeq {
		t.Fatalf("cursor = %d, %v; want %d so history does not replay", cursor, err, oldSeq)
	}
	f.message(11, "private", 0, code)
	f.link(t, person, 10)
	if link, err := f.store.TelegramLinkByUser(testPaddler, 11); err != nil || link != nil {
		t.Fatalf("replayed invite linked a second user: %+v, %v", link, err)
	}
	if reply := f.api.last(t, "sendMessage"); reply.ChatID != 11 || !strings.Contains(reply.Text, "expired") {
		t.Fatalf("unexpected replay response: %+v", reply)
	}

	// A grant revoked after issuing an invite must not allow redemption to
	// overwrite either the caller's existing link or the intended recipient's.
	f.message(12, "private", 0, f.invite(t, messaging.OwnerHandle))
	revokedCode := f.invite(t, person)
	if revoked, err := f.store.RevokePersonGrant(person, testPaddler); err != nil || !revoked {
		t.Fatalf("revoke grant: %v, %v", revoked, err)
	}
	f.message(12, "private", 0, revokedCode)
	f.link(t, messaging.OwnerHandle, 12)
	if link, err := f.store.TelegramLinkByHandle(testPaddler, person); err != nil || link != nil {
		t.Fatalf("revoked grant left a Telegram link: %+v, %v", link, err)
	}
	bots, err := f.manager.Status(testPaddler)
	if err != nil || len(bots) != 1 || bots[0].Paddler != testPaddler || bots[0].Username != "research_bot" {
		t.Fatalf("status for %s = %+v, %v", testPaddler, bots, err)
	}
	names := make(map[string]string)
	for _, link := range bots[0].Links {
		names[link.Person] = link.TelegramName
	}
	if len(names) != 1 || names[messaging.OwnerHandle] != "User 12" {
		t.Fatalf("status lists wrong Telegram users: %v", names)
	}
}

type inboundMessage struct {
	handle, channel  string
	allowed          []string
	to, body, thread string
	answers          *messaging.RequestRef
	files            []messaging.File
}

type fakeTelegramMessaging struct {
	Messaging
	receive func(inboundMessage)
}

func (s fakeTelegramMessaging) UserSend(_ context.Context, handle, channel string, allowed []string, to, body, thread string, answers *messaging.RequestRef, files []messaging.File) (messaging.UserSendResult, error) {
	s.receive(inboundMessage{handle: handle, channel: channel, allowed: allowed, to: to, body: body, thread: thread, answers: answers, files: files})
	return messaging.UserSendResult{ThreadID: thread}, nil
}

// deliveryMessaging hands deliverLoop one batch, then ends the loop.
type deliveryMessaging struct {
	Messaging
	batch     []messaging.UserMessage
	stop      context.CancelFunc
	delivered []int64
}

func (d *deliveryMessaging) UserMessages(ctx context.Context, _ string, after int64, _ string, _ int, _ time.Duration) ([]messaging.UserMessage, error) {
	if after > 0 {
		d.stop()
		return nil, ctx.Err()
	}
	return d.batch, nil
}

func (d *deliveryMessaging) UserMessageDelivered(_, _ string, seq int64) {
	d.delivered = append(d.delivered, seq)
}

func TestTelegramReportsOnlyDeliveredMessages(t *testing.T) {
	for _, refused := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		endpoint := messaging.PaddlerEndpointID(testPaddler)
		d := &deliveryMessaging{stop: cancel, batch: []messaging.UserMessage{
			{Seq: 1, Direction: "in", PeerEndpoint: "paddler:other", Body: "not this bot's"},
			{Seq: 2, Direction: "in", PeerEndpoint: endpoint, Body: "hello"},
			{Seq: 3, Direction: "in", PeerEndpoint: endpoint, Body: "for Gemini", Channel: "gemini"},
			{Seq: 4, Direction: "in", PeerEndpoint: endpoint, Body: "for Telegram", Channel: ChannelPrefix + testPaddler},
		}}
		f := newTelegramFixture(t, false, Options{Messaging: d})
		f.message(10, "private", 0, f.invite(t, messaging.OwnerHandle))
		want := []int64{2, 4}
		if refused {
			f.api.refuseChat = 10
			want = nil
		}
		f.manager.deliverLoop(ctx, f.bot, f.link(t, messaging.OwnerHandle, 10))
		if !reflect.DeepEqual(d.delivered, want) {
			t.Errorf("refused=%v: delivered = %v; want %v", refused, d.delivered, want)
		}
	}
}

func TestTelegramPrivateRoutingAndStrangerNotice(t *testing.T) {
	var sent []inboundMessage
	var notices []attention.Item
	f := newTelegramFixture(t, false, Options{
		Messaging: fakeTelegramMessaging{receive: func(msg inboundMessage) { sent = append(sent, msg) }},
		Raise:     func(item attention.Item) { notices = append(notices, item) },
	})
	f.message(10, "private", 0, f.invite(t, messaging.OwnerHandle))
	f.message(10, "group", 0, "not private")
	f.message(11, "group", 0, "also not private")
	if len(notices) != 0 {
		t.Fatalf("group messages raised attention: %+v", notices)
	}
	f.message(11, "private", 0, "unknown sender")
	f.message(11, "private", 0, "same sender again")
	// The once-only notice survives a manager restart and spans strangers.
	f.manager = New(f.manager.opts)
	f.message(12, "private", 0, "another unknown sender")
	if len(notices) != 1 || notices[0].Kind != "telegram_stranger" || notices[0].Subject != "paddler:"+testPaddler || !strings.Contains(notices[0].Message, "Telegram ID 11") {
		t.Fatalf("stranger notices = %+v; want one about the first private stranger", notices)
	}
	f.message(10, "private", 0, "  hello  ")
	if len(sent) != 1 {
		t.Fatalf("forwarded messages = %+v; want only the linked private message", sent)
	}
	want := inboundMessage{handle: messaging.OwnerHandle, channel: ChannelPrefix + testPaddler, allowed: []string{messaging.PaddlerEndpointID(testPaddler)}, body: "hello", thread: sent[0].thread}
	if !reflect.DeepEqual(sent[0], want) {
		t.Fatalf("forwarded message = %+v; want %+v", sent[0], want)
	}
}

func TestTelegramTopicContinuity(t *testing.T) {
	for _, topics := range []bool{true, false} {
		name := "main chat"
		if topics {
			name = "forum topics"
		}
		t.Run(name, func(t *testing.T) {
			const userID = 10
			var f telegramFixture
			var topic int64
			var sent []inboundMessage
			f = newTelegramFixture(t, topics, Options{Messaging: fakeTelegramMessaging{receive: func(msg inboundMessage) {
				actualTopic := topic
				if topics && len(sent) == 0 {
					actualTopic = f.api.topic
				}
				mapped, err := f.store.TelegramTopic(testPaddler, userID, actualTopic)
				if err != nil || mapped == nil || mapped.ThreadID == "" || mapped.ThreadID != msg.thread {
					t.Fatalf("topic %d not mapped to incoming thread %q before routing: %+v, %v", actualTopic, msg.thread, mapped, err)
				}
				sent = append(sent, msg)
			}}})
			f.message(userID, "private", 0, f.invite(t, messaging.OwnerHandle))
			link := f.link(t, messaging.OwnerHandle, userID)
			f.message(userID, "private", 0, "start a conversation")
			if len(sent) != 1 {
				t.Fatalf("initial conversation not forwarded: %+v", sent)
			}
			if topics {
				topic = f.api.topic
				if echo := f.api.last(t, "sendMessage"); echo.Topic != topic || !strings.Contains(echo.Text, sent[0].body) {
					t.Fatalf("initial message not echoed to its topic: %+v", echo)
				}
			}
			deliver := func(thread, text string, wantTopic int64) {
				t.Helper()
				msg := messaging.UserMessage{ThreadID: thread, Body: text}
				if err := f.manager.deliver(f.ctx, f.client, f.bot, link, msg, slog.Default()); err != nil {
					t.Fatal(err)
				}
				if last := f.api.last(t, "sendMessage"); last.ChatID != userID || last.Topic != wantTopic || last.Text != text {
					t.Fatalf("delivery = %+v; want %q in topic %d", last, text, wantTopic)
				}
			}
			firstThread := sent[0].thread
			deliver(firstThread, "paddler reply", topic)
			f.message(userID, "private", topic, "person replies again")
			if len(sent) != 2 || sent[1].thread != firstThread {
				t.Fatalf("incoming reply lost its thread: %+v", sent)
			}
			wantCreates := 0
			if topics {
				wantCreates = 2
				topic++
			}
			const otherThread = "thr_paddler_initiated"
			deliver(otherThread, "new paddler conversation", topic)
			f.message(userID, "private", topic, "person replies to new conversation")
			deliver(otherThread, "paddler follows up", topic)
			if len(sent) != 3 || sent[2].thread != otherThread || f.api.count("createForumTopic") != wantCreates {
				t.Fatalf("outbound conversation was not reused: incoming %+v, API calls %+v", sent, f.api.calls)
			}
		})
	}
}
