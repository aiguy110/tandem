package telegram

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
)

const linkOrigin = "https://host.example"

func linkOf(call botCall) string {
	if call.Keyboard == nil || len(call.Keyboard.InlineKeyboard) == 0 {
		return ""
	}
	return call.Keyboard.InlineKeyboard[0][0].URL
}

// Only the owner, in their private chat, gets a link to the sending session.
func TestTelegramMessagesLinkToTheirSession(t *testing.T) {
	f := newGroupFixture(t)
	f.manager.opts.PublicURL = linkOrigin
	deliver := func(person, session, body string) botCall {
		t.Helper()
		link, err := f.store.TelegramLinkByHandle(testPaddler, person)
		if err != nil || link == nil {
			t.Fatalf("link of %s: %+v, %v", person, link, err)
		}
		if err := f.manager.deliver(f.ctx, f.client, f.bot, *link, messaging.UserMessage{ThreadID: "thr_1", SessionID: session, Body: body}, slog.Default()); err != nil {
			t.Fatal(err)
		}
		return f.api.lastSent(t)
	}
	const want = linkOrigin + "/#/session/s%201"
	if got := linkOf(deliver(messaging.OwnerHandle, "s 1", "plain")); got != want {
		t.Fatalf("plain message links to %q", got)
	}
	if got := linkOf(deliver(messaging.OwnerHandle, "s 1", "**rich**")); got != want {
		t.Fatalf("formatted message links to %q", got)
	}
	if got := linkOf(deliver("tien", "s 1", "plain")); got != "" {
		t.Fatalf("someone else got %q", got)
	}
	if got := linkOf(deliver(messaging.OwnerHandle, "", "from a script")); got != "" {
		t.Fatalf("a message without a session links to %q", got)
	}
	f.manager.opts.PublicURL = ""
	if got := linkOf(deliver(messaging.OwnerHandle, "s 1", "plain")); got != "" {
		t.Fatalf("without an address the link is %q", got)
	}
}

func TestTelegramCardsLinkToTheirSession(t *testing.T) {
	item := attention.Item{ID: attention.TurnKind + ":s1", Kind: attention.TurnKind, Subject: "s1", RaisedAt: 10}
	f, _, _ := cardFixture(t, true, map[string]*attention.Item{item.ID: &item})
	f.manager.opts.PublicURL = linkOrigin
	f.manager.PushTurn(f.ctx, item, "Ship it", "Built. Shall I deploy?")
	if got := linkOf(f.api.lastSent(t)); got != linkOrigin+"/#/session/s1" {
		t.Fatalf("pushed turn links to %q", got)
	}
}

// An address Telegram refuses must not cost the owner the message.
func TestTelegramRefusedLinkStillDelivers(t *testing.T) {
	f := newTelegramFixture(t, false, Options{PublicURL: "https://localhost"})
	f.api.refuseLinks = true
	for _, body := range []string{"plain", "**rich**", strings.Repeat("long ", textLimit/4)} {
		before := len(f.api.calls)
		if err := sendInTopic(f.ctx, f.client, 7, 0, body, f.manager.sessionLink("s1"), slog.Default()); err != nil {
			t.Fatal(err)
		}
		var got string
		for _, call := range f.api.calls[before:] {
			got += call.Text
			if call.Keyboard != nil {
				t.Fatalf("kept the refused link: %+v", call)
			}
		}
		if strings.ReplaceAll(got, " ", "") != strings.ReplaceAll(body, " ", "") {
			t.Fatalf("delivered %d of %d bytes", len(got), len(body))
		}
	}
}
