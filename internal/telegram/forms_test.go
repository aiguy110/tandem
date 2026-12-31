package telegram

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/elicitation"
)

type formFixture struct {
	telegramFixture
	t       *testing.T
	item    *attention.Item
	sent    *[]inboundMessage
	answers *[]any // elicitation.Answer, or the option ID of a permission
}

func newFormFixture(t *testing.T, topics bool, approval agentadapter.Approval) formFixture {
	t.Helper()
	kind := "permission"
	if approval.Elicitation != nil {
		kind = "elicitation"
	}
	approval.ReqID = "r1"
	details, err := json.Marshal(approval)
	if err != nil {
		t.Fatal(err)
	}
	item := &attention.Item{ID: kind + ":s1:r1", Kind: kind, Subject: "s1", SourceRef: "r1", Title: "Asked", RaisedAt: 10, Details: details}
	f, sent := cardFixture(t, topics, map[string]*attention.Item{item.ID: item})
	answers := &[]any{}
	f.manager.opts.OpenCards = func() []attention.Item {
		if item.ResolvedAt != 0 {
			return nil
		}
		return []attention.Item{*item}
	}
	f.manager.opts.Approve = func(_ attention.Item, option string) error {
		*answers = append(*answers, option)
		item.ResolvedAt, item.Resolution = 99, "approved"
		return nil
	}
	f.manager.opts.Answer = func(_ attention.Item, answer elicitation.Answer) error {
		checked, err := approval.Elicitation.Check(answer)
		if err != nil {
			return err
		}
		*answers = append(*answers, checked)
		item.ResolvedAt, item.Resolution = 99, "answered"
		return nil
	}
	f.manager.syncCards(f.ctx)
	return formFixture{f, t, item, sent, answers}
}

// press presses the button whose label starts with label on a sent message.
func (f formFixture) press(user int64, on botCall, label string) string {
	f.t.Helper()
	if on.Keyboard == nil {
		f.t.Fatalf("no buttons on %q", on.Text)
	}
	for _, row := range on.Keyboard.InlineKeyboard {
		for _, b := range row {
			if strings.HasPrefix(b.Text, label) {
				f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{CallbackQuery: &CallbackQuery{ID: "p", From: User{ID: user}, Data: b.CallbackData,
					Message: &Message{MessageID: on.messageID, Chat: Chat{ID: cardOwner, Type: "private"}, MessageThreadID: on.Topic}}})
				return f.api.last(f.t, "answerCallbackQuery").Text
			}
		}
	}
	f.t.Fatalf("no button %q in %+v", label, on.Keyboard)
	return ""
}

func (f formFixture) write(on botCall, text string) {
	if on.Topic != 0 {
		f.message(cardOwner, "private", on.Topic, text)
	} else {
		f.replyTo(on.messageID, text)
	}
}

func (f formFixture) want(want ...any) {
	f.t.Helper()
	if len(*f.answers) != len(want) || len(want) > 0 && !reflect.DeepEqual(*f.answers, want) {
		f.t.Fatalf("answers = %#v; want %#v", *f.answers, want)
	}
}

var askRm = agentadapter.Approval{Title: "rm -rf *build*", Options: []agentadapter.ApprovalOption{
	{OptionID: "once", Name: "Allow once", Kind: "allow_once"}, {OptionID: "no", Name: "Reject", Kind: "reject_once"}}}

func TestTelegramPermissionTakesOnlyTheOwnersButton(t *testing.T) {
	for _, topics := range []bool{true, false} {
		t.Run(fmt.Sprint("topics=", topics), func(t *testing.T) {
			f := newFormFixture(t, topics, askRm)
			card := f.api.lastSent(t)
			// Verbatim, not as Markdown.
			if card.method != "sendMessage" || !strings.Contains(card.Text, askRm.Title) || (card.Topic != 0) != topics || card.ChatID != cardOwner {
				t.Fatalf("card = %+v", card)
			}
			if got := f.press(11, card, "Allow"); !strings.Contains(got, "owner") {
				t.Fatalf("a stranger's press got %q", got)
			}
			f.write(card, "yes, allow it")
			f.want()
			if len(*f.sent) != 1 || (*f.sent)[0].body != "yes, allow it" || (*f.sent)[0].answers != nil || f.item.ResolvedAt != 0 {
				t.Fatalf("text on a permission card: forwarded %+v, item %+v", *f.sent, f.item)
			}
			if held, err := f.store.PaddlerThread(testPaddler, (*f.sent)[0].thread); err != nil || held == nil || held.Session != "s1" {
				t.Fatalf("text went to %+v, %v", held, err)
			}
			f.press(cardOwner, card, "Allow")
			f.want("once")
			if note := f.api.last(t, "editMessageText"); !strings.Contains(note.Text, "→ Allow once") || !strings.Contains(note.Text, askRm.Title) {
				t.Fatalf("answered card reads %q", note.Text)
			}
			if got := f.press(cardOwner, card, "Reject"); !strings.Contains(got, "closed") {
				t.Fatalf("second press got %q", got)
			}
			f.want("once")
			calls := len(f.api.calls)
			f.manager.syncCards(f.ctx)
			if len(f.api.calls) != calls {
				t.Fatalf("own answer was announced: %+v", f.api.calls[calls:])
			}
		})
	}
}

func TestTelegramFormAnsweredInTandem(t *testing.T) {
	f := newFormFixture(t, true, askRm)
	card := f.api.lastSent(t)
	f.item.ResolvedAt, f.item.Resolution = 50, "denied"
	calls := len(f.api.calls)
	f.manager.syncCards(f.ctx)
	if got := f.api.calls[calls:]; len(got) != 1 || got[0].method != "editMessageText" || got[0].Keyboard != nil || !strings.Contains(got[0].Text, "Answered in Tandem (denied)") {
		t.Fatalf("closing sent %+v", got)
	}
	f.press(cardOwner, card, "Allow")
	f.want()

	// The same ID raised again is a new request; the old button is not for it.
	f.item.ResolvedAt, f.item.Resolution, f.item.RaisedAt = 0, "", 60
	f.manager.syncCards(f.ctx)
	again := f.api.lastSent(t)
	if again.messageID == card.messageID || again.Topic != card.Topic {
		t.Fatalf("second request = %+v after %+v", again, card)
	}
	f.press(cardOwner, card, "Allow")
	f.want()
	f.press(cardOwner, again, "Allow")
	f.want("once")
}

func TestTelegramApprovalsOptOut(t *testing.T) {
	f := newFormFixture(t, true, askRm)
	card := f.api.lastSent(t)
	if ok, err := f.store.SetTelegramApprovals(testPaddler, false); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got := f.press(cardOwner, card, "Allow"); !strings.Contains(got, "off") {
		t.Fatalf("press after opting out got %q", got)
	}
	f.want()
	f.manager.syncCards(f.ctx)
	if note := f.api.last(t, "editMessageText"); !strings.Contains(note.Text, "turned off") {
		t.Fatalf("card reads %q", note.Text)
	}
	f.item.RaisedAt = 20
	calls := len(f.api.calls)
	f.manager.syncCards(f.ctx)
	if len(f.api.calls) != calls {
		t.Fatalf("a request was sent after opting out: %+v", f.api.calls[calls:])
	}
}

func TestTelegramFormStepByStep(t *testing.T) {
	five := 5.0
	request := &elicitation.Request{Server: "stub", Inferred: true, Message: "<b>Details</b>, *please*", Fields: []elicitation.Field{
		{Name: "count", Title: "Count", Type: elicitation.TypeInteger, Required: true, Maximum: &five},
		{Name: "tags", Type: elicitation.TypeChoices, Choices: []elicitation.Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}, {Value: "c", Label: "C"}}},
		{Name: "note", Type: elicitation.TypeString},
		{Name: "color__other", Type: elicitation.TypeString},
		{Name: "color", Type: elicitation.TypeChoice, Required: true, Default: "red", Other: "color__other", Choices: []elicitation.Choice{{Value: "red", Label: "Red", Description: "like a rose"}, {Value: "blue", Label: "Blue"}}},
		{Name: "ok", Type: elicitation.TypeBoolean, Required: true},
	}}
	for _, topics := range []bool{true, false} {
		t.Run(fmt.Sprint("topics=", topics), func(t *testing.T) {
			f := newFormFixture(t, topics, agentadapter.Approval{Elicitation: request})
			step := func(want string) botCall {
				t.Helper()
				call := f.api.lastSent(t)
				if !strings.Contains(call.Text, want) {
					t.Fatalf("asked %q; want %q", call.Text, want)
				}
				return call
			}
			count := step("stub (probably) asks for your input")
			if !strings.Contains(count.Text, request.Message) || !strings.Contains(count.Text, "Count") {
				t.Fatalf("first message = %q", count.Text)
			}
			if !topics { // a loose message is no answer
				f.message(cardOwner, "private", 0, "3")
				f.want()
				if len(*f.sent) != 1 {
					t.Fatalf("forwarded %+v", *f.sent)
				}
				*f.sent = nil
			}
			f.write(count, "9")
			f.write(step("The answer must be at most 5"), "three")
			f.write(step("The answer must be a number"), "3")
			tags := step("tags (optional)")
			f.press(cardOwner, tags, "A")
			f.press(cardOwner, tags, "B")
			f.press(cardOwner, tags, "A")
			f.press(cardOwner, tags, "C")
			f.press(cardOwner, tags, "Done")
			f.press(cardOwner, step("note (optional)"), "Skip")
			color := step("Suggested: Red")
			if !strings.Contains(color.Text, "like a rose") {
				t.Fatalf("color prompt = %q", color.Text)
			}
			if got := f.press(cardOwner, tags, "Done"); !strings.Contains(got, "Already") {
				t.Fatalf("old button got %q", got)
			}
			f.press(cardOwner, color, "Other")
			own := step("color, in your own words")
			for _, row := range own.Keyboard.InlineKeyboard {
				for _, b := range row {
					if b.Text == "Skip" {
						t.Fatal("own words can be skipped")
					}
				}
			}
			f.write(own, "teal")
			f.press(cardOwner, step("ok"), "No")
			f.want(elicitation.Answer{Action: "accept", Content: map[string]any{"count": 3.0, "tags": []string{"b", "c"}, "color__other": "teal", "ok": false}})
			if len(*f.sent) != 0 {
				t.Fatalf("answers were forwarded: %+v", *f.sent)
			}
			f.write(count, "thanks")
			if len(*f.sent) != 1 || (*f.sent)[0].answers != nil {
				t.Fatalf("later message = %+v", *f.sent)
			}
		})
	}
}

func TestTelegramFormChoiceSkipsOwnWordsAndDecline(t *testing.T) {
	request := &elicitation.Request{Agent: true, Message: "Which?", Fields: []elicitation.Field{
		{Name: "q", Type: elicitation.TypeChoice, Required: true, Other: "q__other", Choices: []elicitation.Choice{{Value: "x", Label: strings.Repeat("long ", 30)}, {Value: "y", Label: "Y"}}},
		{Name: "q__other", Type: elicitation.TypeString},
	}}
	f := newFormFixture(t, true, agentadapter.Approval{Elicitation: request})
	f.press(cardOwner, f.api.lastSent(t), "1. long")
	f.want(elicitation.Answer{Action: "accept", Content: map[string]any{"q": "x"}})

	f = newFormFixture(t, true, agentadapter.Approval{Elicitation: request})
	f.press(cardOwner, f.api.lastSent(t), "Decline")
	f.want(elicitation.Answer{Action: "decline"})

	f = newFormFixture(t, true, agentadapter.Approval{Elicitation: &elicitation.Request{Server: "s", Message: "Go on?"}})
	f.press(cardOwner, f.api.lastSent(t), "Accept")
	f.want(elicitation.Answer{Action: "accept", Content: map[string]any{}})

	choices := make([]elicitation.Choice, maxChoiceButtons+1)
	for i := range choices {
		choices[i] = elicitation.Choice{Value: fmt.Sprint(i), Label: fmt.Sprint(i)}
	}
	f = newFormFixture(t, true, agentadapter.Approval{Elicitation: &elicitation.Request{Message: "Which?", Fields: []elicitation.Field{{Name: "q", Type: elicitation.TypeChoice, Required: true, Choices: choices}}}})
	if card := f.api.lastSent(t); !strings.Contains(card.Text, "Answer it in Tandem") || len(card.Keyboard.InlineKeyboard) != 1 {
		t.Fatalf("too long a form = %+v", card)
	}
}
