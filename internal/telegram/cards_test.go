package telegram

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// cardFixture serves the attention items in items to a linked owner's bot.
func cardFixture(t *testing.T, topics bool, items map[string]*attention.Item) (telegramFixture, *[]inboundMessage) {
	t.Helper()
	sent := &[]inboundMessage{}
	f := newTelegramFixture(t, topics, Options{
		PaddlerOfSession: func(string) (string, bool) { return testPaddler, true },
		Card: func(id string) (attention.Item, bool) {
			if item := items[id]; item != nil {
				return *item, true
			}
			return attention.Item{}, false
		},
		Replied:   func(shown attention.Item) error { items[shown.ID].ResolvedAt = 99; return nil },
		Messaging: fakeTelegramMessaging{receive: func(msg inboundMessage) { *sent = append(*sent, msg) }},
	})
	f.message(cardOwner, "private", 0, f.invite(t, messaging.OwnerHandle))
	return f, sent
}

const cardOwner = 10

func request(id, session, title, body string) *attention.Item {
	details, _ := json.Marshal(map[string]any{"body": body})
	return &attention.Item{ID: id, Kind: "request_attention", Subject: session, Title: title, RaisedAt: 10, Details: details}
}

// replyTo sends the owner's main-chat reply to an earlier message.
func (f telegramFixture) replyTo(messageID int64, text string) {
	f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{Message: &Message{
		From: &User{ID: cardOwner}, Chat: Chat{ID: cardOwner, Type: "private"}, Text: text, ReplyTo: &Message{MessageID: messageID},
	}})
}

func (f telegramFixture) wantCardReply(t *testing.T, got inboundMessage, body string, item *attention.Item, closed bool) {
	t.Helper()
	if got.body != body || got.answers == nil || got.answers.Session != item.Subject || got.answers.Title != item.Title || got.answers.Body == "" || got.answers.Closed != closed {
		t.Fatalf("forwarded %+v (request %+v); want %q answering %q, closed %v", got, got.answers, body, item.Title, closed)
	}
	held, err := f.store.PaddlerThread(testPaddler, got.thread)
	if err != nil || held == nil || held.Session != item.Subject {
		t.Fatalf("thread %s held by %+v, %v; want %s", got.thread, held, err, item.Subject)
	}
}

func TestTelegramCardRepliesReachTheRaisingSession(t *testing.T) {
	for _, topics := range []bool{true, false} {
		t.Run(map[bool]string{true: "topics", false: "main chat"}[topics], func(t *testing.T) {
			first := request("first", "session-1", "Delete backups?", "Reply go to delete.")
			second := request("second", "session-2", "Ship it?", "Reply go to ship.")
			f, sent := cardFixture(t, topics, map[string]*attention.Item{"first": first, "second": second})
			f.manager.handleCard(f.ctx, *first)
			a := f.api.lastSent(t)
			f.manager.handleCard(f.ctx, *second)
			b := f.api.lastSent(t)

			// A message tied to neither card names both and answers neither.
			f.message(cardOwner, "private", 0, "go")
			loose := (*sent)[0]
			if loose.answers != nil || !strings.HasSuffix(loose.body, "\n\ngo") || !strings.Contains(loose.body, first.Title) || !strings.Contains(loose.body, second.Title) {
				t.Fatalf("untied message = %+v; want a warning naming both requests", loose)
			}
			if held, err := f.store.PaddlerThread(testPaddler, loose.thread); err != nil || held != nil {
				t.Fatalf("untied message went to %+v, %v", held, err)
			}
			if first.ResolvedAt != 0 || second.ResolvedAt != 0 {
				t.Fatal("untied message resolved a request")
			}

			if topics {
				f.message(cardOwner, "private", a.Topic, "go")
			} else {
				f.replyTo(a.messageID, "go")
			}
			f.wantCardReply(t, (*sent)[1], "go", first, false)
			if first.ResolvedAt == 0 || second.ResolvedAt != 0 {
				t.Fatalf("resolved first=%d second=%d; want only the first", first.ResolvedAt, second.ResolvedAt)
			}
			f.replyTo(b.messageID, "wait")
			f.wantCardReply(t, (*sent)[2], "wait", second, false)
			f.replyTo(a.messageID, "done?")
			f.wantCardReply(t, (*sent)[3], "done?", first, true)
			if (*sent)[1].thread == (*sent)[2].thread || (*sent)[3].thread != (*sent)[1].thread {
				t.Fatalf("threads mixed: %+v", *sent)
			}

			// With nothing pending, a plain message carries no warning.
			f.message(cardOwner, "private", 0, "hello")
			if got := (*sent)[4]; got.body != "hello" || got.answers != nil {
				t.Fatalf("plain message = %+v", got)
			}
		})
	}
}

func TestTelegramPushedTurnContinuesItsSession(t *testing.T) {
	turn := func(raisedAt int64) attention.Item {
		return attention.Item{ID: attention.TurnKind + ":s1", Kind: attention.TurnKind, Subject: "s1", Title: "Turn complete", RaisedAt: raisedAt,
			Details: json.RawMessage(`{"seq":1,"triage":{"bin":"next_steps","score":0.8}}`)}
	}
	for _, topics := range []bool{true, false} {
		t.Run(map[bool]string{true: "topics", false: "main chat"}[topics], func(t *testing.T) {
			item := turn(10)
			f, sent := cardFixture(t, topics, map[string]*attention.Item{item.ID: &item})
			f.manager.opts.OpenCards = func() []attention.Item { return []attention.Item{item} }
			say := func(call botCall, text string) inboundMessage {
				t.Helper()
				n := len(*sent)
				if topics {
					f.message(cardOwner, "private", call.Topic, text)
				} else {
					f.replyTo(call.messageID, text)
				}
				if len(*sent) != n+1 {
					t.Fatalf("%q was not forwarded once", text)
				}
				return (*sent)[n]
			}
			f.manager.PushTurn(f.ctx, item, "Ship it", "Built. Shall I deploy?")
			first := f.api.lastSent(t)
			if !strings.Contains(first.Text+first.Rich.HTML, "Shall I deploy?") {
				t.Fatalf("pushed %+v", first)
			}
			// The user correcting the card does not close it.
			item.Details = json.RawMessage(`{"seq":1,"triage":{"bin":"blocked","score":0.8,"corrected":true}}`)
			f.manager.syncCards(f.ctx)
			got := say(first, "yes")
			if got.answers == nil || !got.answers.Turn || got.answers.Closed || got.answers.Session != "s1" || item.ResolvedAt == 0 {
				t.Fatalf("reply %+v (%+v), card %+v", got, got.answers, item)
			}
			held, err := f.store.PaddlerThread(testPaddler, got.thread)
			if err != nil || held == nil || held.Session != "s1" {
				t.Fatalf("reply went to %+v, %v", held, err)
			}

			// The next turn replaces the card quietly, in the same topic.
			messages := len(f.api.calls)
			item = turn(20)
			f.manager.PushTurn(f.ctx, item, "Ship it", "Deployed. Tag it?")
			second := f.api.lastSent(t)
			if second.Topic != first.Topic || (topics && len(f.api.calls) != messages+1) {
				t.Fatalf("second turn: %+v after %+v", second, first)
			}
			item.ResolvedAt = 99
			messages = len(f.api.calls)
			f.manager.syncCards(f.ctx)
			if len(f.api.calls) != messages {
				t.Fatalf("closing a turn sent %+v", f.api.calls[messages:])
			}
			later := say(second, "thanks")
			if later.thread != got.thread && topics {
				t.Fatalf("later message on thread %s, want %s", later.thread, got.thread)
			}
			if topics && later.answers != nil {
				t.Fatalf("a plain message in the topic answered %+v", later.answers)
			}
			if !topics && (later.answers == nil || !later.answers.Closed) {
				t.Fatalf("a reply to a closed turn answered %+v", later.answers)
			}
		})
	}
}

func TestTelegramReplyToCardSentBeforeThreadsWereRecorded(t *testing.T) {
	item := request("old", "session-1", "Old request", "From before the upgrade.")
	f, sent := cardFixture(t, true, map[string]*attention.Item{"old": item})
	id, _, err := f.store.AddTelegramCard(store.TelegramCard{CardID: item.ID, RaisedAt: item.RaisedAt, Revision: cardRevision(*item), Paddler: testPaddler, ChatID: cardOwner, TopicID: 77})
	if err != nil || id == 0 {
		t.Fatal(id, err)
	}
	f.message(cardOwner, "private", 77, "go")
	f.wantCardReply(t, (*sent)[0], "go", item, false)
}

func TestTelegramRedundantRequestStaysAnswerable(t *testing.T) {
	for _, topics := range []bool{true, false} {
		t.Run(map[bool]string{true: "topics", false: "main chat"}[topics], func(t *testing.T) {
			item := request("attention:s1", "s1", "Deploy?", "Shall I deploy?")
			turn := &attention.Item{ID: attention.TurnKind + ":s1", Kind: attention.TurnKind, Subject: "s1", Title: "Turn complete", RaisedAt: 20,
				Details: json.RawMessage(`{"seq":1}`)}
			f, sent := cardFixture(t, topics, map[string]*attention.Item{item.ID: item, turn.ID: turn})
			f.manager.opts.OpenCards = func() []attention.Item { return nil }
			f.manager.handleCard(f.ctx, *item)
			shown := f.api.lastSent(t)

			// The end of a turn does not change what the owner was shown.
			item.Details, _ = json.Marshal(attention.RequestDetails{Body: "Shall I deploy?", TurnSeq: 1})
			unmarked := *item
			unmarked.Details, _ = json.Marshal(attention.RequestDetails{Body: "Shall I deploy?"})
			if cardRevision(*item) != cardRevision(unmarked) {
				t.Fatal("a turn's end changed the card's revision")
			}

			item.ResolvedAt, item.Resolution = 30, "redundant"
			messages := len(f.api.calls)
			f.manager.syncCards(f.ctx)
			f.manager.PushTurn(f.ctx, *turn, "Ship it", "Shall I deploy?")
			if len(f.api.calls) != messages {
				t.Fatalf("clearing a redundant request sent %+v", f.api.calls[messages:])
			}
			if topics {
				f.message(cardOwner, "private", shown.Topic, "yes")
			} else {
				f.replyTo(shown.messageID, "yes")
			}
			if len(*sent) != 1 {
				t.Fatalf("forwarded %+v", *sent)
			}
			f.wantCardReply(t, (*sent)[0], "yes", item, false)
			if turn.ResolvedAt == 0 {
				t.Fatal("the reply left the turn's card open")
			}
		})
	}
}
