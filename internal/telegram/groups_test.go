package telegram

import (
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	groupID  = int64(-1001)
	ownerTg  = int64(10)
	tienTg   = int64(11)
	guestTg  = int64(12)
	otherBot = "cook"
)

// groupFixture has the owner and Tien linked to both bots, privately.
type groupFixture struct {
	telegramFixture
	other telegramFixture
	sent  *[]inboundMessage
}

func newGroupFixture(t *testing.T) groupFixture {
	t.Helper()
	sent := &[]inboundMessage{}
	f := newTelegramFixture(t, true, Options{Messaging: fakeTelegramMessaging{receive: func(msg inboundMessage) { *sent = append(*sent, msg) }}})
	if err := f.store.UpsertPaddler(store.Paddler{Slug: otherBot, Home: t.TempDir(), Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PutTelegramBot(store.TelegramBot{Paddler: otherBot, Token: "200:test", BotID: 200, Username: "cook_bot", Topics: true}); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.TelegramBot(otherBot)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertPerson("tien", "Tien", []string{testPaddler, otherBot}); err != nil {
		t.Fatal(err)
	}
	other := f
	other.bot, other.client = *b, f.manager.client(*b)
	for _, bot := range []telegramFixture{f, other} {
		for handle, id := range map[string]int64{messaging.OwnerHandle: ownerTg, "tien": tienTg} {
			invite, err := f.manager.Invite(bot.bot.Paddler, handle)
			if err != nil {
				t.Fatal(err)
			}
			_, code, _ := strings.Cut(invite.Link, "?start=")
			bot.message(id, "private", 0, "/start "+code)
		}
	}
	return groupFixture{telegramFixture: f, other: other, sent: sent}
}

// say posts text in the group; both bots see it, as admins do.
func (f groupFixture) say(userID, topic int64, text string, edit ...func(*Message)) {
	msg := Message{
		From: &User{ID: userID, FirstName: "User"}, Chat: Chat{ID: groupID, Type: "supergroup", Title: "Family", IsForum: true},
		MessageThreadID: topic, IsTopicMessage: topic != 0, Text: text,
	}
	for _, name := range []string{"@research_bot", "@cook_bot"} {
		if i := strings.Index(text, name); i >= 0 {
			msg.Entities = append(msg.Entities, Entity{Type: "mention", Offset: len(utf16.Encode([]rune(text[:i]))), Length: len(name)})
		}
	}
	for _, e := range edit {
		e(&msg)
	}
	f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{Message: &msg})
	f.manager.handleUpdate(f.ctx, f.other.client, f.other.bot, Update{Message: &msg})
}

func (f groupFixture) groupCode(t *testing.T, slug string) string {
	t.Helper()
	invite, err := f.manager.InviteGroup(slug)
	if err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(invite.Link)
	if err != nil {
		t.Fatal(err)
	}
	return link.Query().Get("startgroup")
}

func (f groupFixture) authorize(t *testing.T) {
	t.Helper()
	f.say(ownerTg, 0, "/start@research_bot "+f.groupCode(t, testPaddler))
	f.say(ownerTg, 0, "/start@cook_bot "+f.groupCode(t, otherBot))
	groups, err := f.store.TelegramGroups("")
	if err != nil || len(groups) != 2 {
		t.Fatalf("authorized groups = %+v, %v; want one per bot", groups, err)
	}
}

// take returns what reached paddlers since the last call.
func (f groupFixture) take() []inboundMessage {
	out := *f.sent
	*f.sent = nil
	return out
}

func (f groupFixture) expect(t *testing.T, what, handle, paddler, body string) inboundMessage {
	t.Helper()
	got := f.take()
	if len(got) != 1 || got[0].handle != handle || got[0].allowed[0] != messaging.PaddlerEndpointID(paddler) || got[0].body != groupNote+body {
		t.Fatalf("%s: forwarded %+v; want %q from %s to %s", what, got, body, handle, paddler)
	}
	return got[0]
}

func (f groupFixture) expectNone(t *testing.T, what string) {
	t.Helper()
	if got := f.take(); len(got) != 0 {
		t.Fatalf("%s: forwarded %+v; want nothing", what, got)
	}
}

func TestTelegramUnauthorizedGroupExplained(t *testing.T) {
	f := newGroupFixture(t)
	added := func(id int64) func(*Message) {
		return func(m *Message) { m.NewChatMembers = []User{{ID: id, IsBot: true}} }
	}
	for _, tc := range []struct {
		what  string
		user  int64
		text  string
		edit  func(*Message)
		wants int
	}{
		{"mention", ownerTg, "@research_bot hello", nil, 1},
		{"mention by another linked person", tienTg, "@research_bot hello", nil, 1},
		{"bot added", ownerTg, "", added(f.bot.BotID), 1},
		{"group created with both bots", ownerTg, "", func(m *Message) { m.GroupChatCreated = true }, 2},
		{"someone else added", ownerTg, "", added(999), 0},
		{"ordinary message", ownerTg, "dinner?", nil, 0},
		{"mention by an unlinked member", guestTg, "@research_bot hello", nil, 0},
		{"added by an unlinked member", guestTg, "", added(f.bot.BotID), 0},
	} {
		calls := len(f.api.calls)
		if tc.edit == nil {
			f.say(tc.user, 0, tc.text)
		} else {
			f.say(tc.user, 0, tc.text, tc.edit)
		}
		if got := len(f.api.calls) - calls; got != tc.wants {
			t.Errorf("%s: %d replies; want %d", tc.what, got, tc.wants)
		} else if got > 0 {
			if reply := f.api.last(t, "sendMessage"); reply.ChatID != groupID || !strings.Contains(reply.Text, "not authorized") {
				t.Errorf("%s: reply = %+v", tc.what, reply)
			}
		}
		f.expectNone(t, tc.what)
	}

	invite, err := f.manager.InviteGroup(testPaddler)
	if err != nil {
		t.Fatal(err)
	}
	f.say(ownerTg, 0, invite.Command)
	if g, err := f.store.TelegramGroup(testPaddler, groupID); err != nil || g == nil {
		t.Fatalf("the invite's command did not authorize the group: %+v, %v", g, err)
	}
}

func TestTelegramGroupAuthorization(t *testing.T) {
	f := newGroupFixture(t)
	f.say(ownerTg, 0, "@research_bot hello")
	f.expectNone(t, "group without an invite")

	code := f.groupCode(t, testPaddler)
	f.message(ownerTg, "private", 0, "/start "+code)
	f.say(guestTg, 0, "/start@research_bot "+code)
	if g, err := f.store.TelegramGroup(testPaddler, groupID); err != nil || g != nil {
		t.Fatalf("an unlinked member authorized the group: %+v, %v", g, err)
	}
	f.say(ownerTg, 0, "/start@research_bot "+code)
	if g, err := f.store.TelegramGroup(testPaddler, groupID); err != nil || g == nil || g.Title != "Family" {
		t.Fatalf("group not authorized: %+v, %v", g, err)
	}
	if reply := f.api.last(t, "sendMessage"); reply.ChatID != groupID || !strings.Contains(reply.Text, "admin") {
		t.Fatalf("missing advice about admin rights: %+v", reply)
	}
	if err := f.store.RedeemTelegramGroupInvite(hashCode(code), testPaddler, groupID-1, "Second"); err != store.ErrTelegramInvite {
		t.Fatalf("reused group invite: %v", err)
	}

	f.say(ownerTg, 0, "@research_bot hello")
	f.expect(t, "owner", messaging.OwnerHandle, testPaddler, "hello")
	f.say(tienTg, 0, "@research_bot hi")
	f.expect(t, "Tien", "tien", testPaddler, "hi")
	calls := len(f.api.calls)
	f.say(guestTg, 0, "@research_bot let me in")
	f.say(guestTg, f.api.topic, "in a topic")
	f.expectNone(t, "unlinked member")
	if len(f.api.calls) != calls {
		t.Fatalf("bot answered an unlinked member: %+v", f.api.calls[calls:])
	}

	if _, err := f.store.RevokePersonGrant("tien", testPaddler); err != nil {
		t.Fatal(err)
	}
	f.say(tienTg, 0, "@research_bot still there?")
	f.expectNone(t, "revoked person")

	if _, err := f.manager.Admin(f.ctx, AdminRequest{Action: "unlink_group", Slug: testPaddler, ChatID: groupID}); err != nil {
		t.Fatal(err)
	}
	f.say(ownerTg, 0, "@research_bot hello again")
	f.expectNone(t, "unlinked group")
}

func TestTelegramGroupRepliesGoToTheThreadsTopic(t *testing.T) {
	f := newGroupFixture(t)
	f.authorize(t)
	f.say(ownerTg, 0, "🎄 @research_bot plan dinner")
	first := f.expect(t, "owner starts", messaging.OwnerHandle, testPaddler, "🎄 @research_bot plan dinner")
	topic := f.api.topic
	if echo := f.api.last(t, "sendMessage"); echo.ChatID != groupID || echo.Topic != topic || !strings.HasPrefix(echo.Text, "User wrote:") {
		t.Fatalf("topic does not open with the message: %+v", echo)
	}
	f.say(tienTg, topic, "I want pho")
	if second := f.expect(t, "Tien joins", "tien", testPaddler, "I want pho"); second.thread != first.thread {
		t.Fatalf("Tien's message is on thread %s, want %s", second.thread, first.thread)
	}

	deliver := func(handle, thread, text string) []botCall {
		t.Helper()
		link, err := f.store.TelegramLinkByHandle(testPaddler, handle)
		if err != nil {
			t.Fatal(err)
		}
		before := len(f.api.calls)
		if err := f.manager.deliver(f.ctx, f.client, f.bot, *link, messaging.UserMessage{ThreadID: thread, Body: text}, slog.Default()); err != nil {
			t.Fatal(err)
		}
		return f.api.calls[before:]
	}
	want := func(what string, calls []botCall, chat, topic int64) {
		t.Helper()
		if len(calls) == 0 || calls[len(calls)-1].ChatID != chat || calls[len(calls)-1].Topic != topic {
			t.Fatalf("%s: sent %+v; want chat %d topic %d", what, calls, chat, topic)
		}
	}
	want("reply to Tien", deliver("tien", first.thread, "Pho it is"), groupID, topic)
	if calls := deliver(messaging.OwnerHandle, first.thread, "Pho it is"); len(calls) != 0 {
		t.Fatalf("the same reply to the owner was shown twice: %+v", calls)
	}
	want("same person again", deliver("tien", first.thread, "Pho it is"), groupID, topic)
	want("thread the paddler started", deliver("tien", "thr_new", "By the way"), tienTg, f.api.topic)

	// A group that throws the bot out must not swallow replies.
	f.api.refuseChat = groupID
	want("bot removed from the group", deliver("tien", first.thread, "Anyone?"), tienTg, f.api.topic)
	f.api.refuseChat = 0

	// Turning a group into a supergroup changes its ID.
	const newID = groupID - 5
	f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{Message: &Message{Chat: Chat{ID: groupID, Type: "group"}, MigrateToChatID: newID}})
	want("migrated group", deliver("tien", first.thread, "Moved"), newID, topic)
	f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{Message: &Message{Chat: Chat{ID: newID, Type: "supergroup"}, MigrateFromChatID: groupID}})
	want("migration announced twice", deliver("tien", first.thread, "Still here"), newID, topic)
}

func TestTelegramGroupSharedByBots(t *testing.T) {
	f := newGroupFixture(t)
	f.authorize(t)
	replyTo := func(botID int64) func(*Message) {
		return func(m *Message) { m.ReplyTo = &Message{From: &User{ID: botID, IsBot: true}} }
	}
	f.say(ownerTg, 0, "just talking to Tien")
	f.expectNone(t, "no default paddler")
	f.say(ownerTg, 0, "@cook_bot dinner?")
	cook := f.expect(t, "mention", messaging.OwnerHandle, otherBot, "dinner?")
	cookTopic := f.api.topic
	f.say(tienTg, cookTopic, "@research_bot what do you think?")
	if got := f.expect(t, "another bot's topic", "tien", otherBot, "@research_bot what do you think?"); got.thread != cook.thread {
		t.Fatalf("topic lost its thread: %+v", got)
	}
	f.say(ownerTg, 0, "and this?", replyTo(100))
	f.expect(t, "reply-to", messaging.OwnerHandle, testPaddler, "and this?")

	setDefault := func(slug string, on bool) {
		t.Helper()
		if _, err := f.manager.Admin(f.ctx, AdminRequest{Action: "default_group", Slug: slug, ChatID: groupID, Default: on}); err != nil {
			t.Fatal(err)
		}
	}
	setDefault(testPaddler, true)
	setDefault(otherBot, true) // Replaces the first.
	f.say(tienTg, 0, "anyone?")
	f.expect(t, "default", "tien", otherBot, "anyone?")
	f.say(tienTg, 0, "@research_bot you", replyTo(200))
	f.expect(t, "mention beats reply and default", "tien", testPaddler, "you")
	f.say(tienTg, 0, "not for Tandem", replyTo(999))
	f.expectNone(t, "reply to a foreign bot")

	// A topic a member opened goes to the first bot addressed in it.
	setDefault(otherBot, false)
	const handmade = 9000
	f.say(ownerTg, handmade, "chatting")
	f.expectNone(t, "unowned topic")
	f.say(ownerTg, handmade, "@research_bot @cook_bot help")
	claimed := f.expect(t, "claim", messaging.OwnerHandle, testPaddler, "@cook_bot help")
	f.say(tienTg, handmade, "thanks")
	if got := f.expect(t, "claimed topic", "tien", testPaddler, "thanks"); got.thread != claimed.thread {
		t.Fatalf("claimed topic lost its thread: %+v", got)
	}

	// A plain group has one conversation per bot, in the main chat.
	plain := func(m *Message) { m.Chat.IsForum = false }
	creates := f.api.count("createForumTopic")
	f.say(ownerTg, 0, "@research_bot one", plain)
	one := f.expect(t, "plain group", messaging.OwnerHandle, testPaddler, "one")
	f.say(tienTg, 0, "@cook_bot two", plain)
	two := f.expect(t, "plain group, second bot", "tien", otherBot, "two")
	f.say(tienTg, 0, "@research_bot three", plain)
	if three := f.expect(t, "plain group again", "tien", testPaddler, "three"); three.thread != one.thread || two.thread == one.thread || f.api.count("createForumTopic") != creates {
		t.Fatalf("plain group threads: %s, %s, %s", one.thread, two.thread, three.thread)
	}
	calls := f.api.calls
	f.say(ownerTg, handmade, "") // A service message, such as a pin.
	if len(f.api.calls) != len(calls) {
		t.Fatalf("bot answered a service message: %+v", f.api.calls[len(calls):])
	}
}
