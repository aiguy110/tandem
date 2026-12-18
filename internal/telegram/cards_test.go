package telegram

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
)

func TestTelegramCardChoiceAndText(t *testing.T) {
	const ownerID = 10
	details, err := json.Marshal(map[string]any{
		"body": "Tell me what to ship.",
		"questions": []attention.Question{
			{ID: "targets", Type: attention.QuestionChoice, Prompt: "Pick targets", Options: []string{"Linux", "Mac", "Windows"}, Multiple: true},
			{ID: "note", Type: attention.QuestionText, Prompt: "Release note?"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := attention.Item{ID: "release", Kind: "request_attention", Subject: "session", Title: "Release", RaisedAt: 10, Details: details}
	var submissions [][]attention.Answer
	var forwarded []inboundMessage
	f := newTelegramFixture(t, true, Options{
		PaddlerOfSession: func(sessionID string) (string, bool) { return testPaddler, sessionID == item.Subject },
		Card:             func(id string) (attention.Item, bool) { return item, id == item.ID },
		Submit: func(_ context.Context, shown attention.Item, answers []attention.Answer) error {
			id := shown.ID
			if id != item.ID {
				t.Fatalf("submitted to %q, want %q", id, item.ID)
			}
			submissions = append(submissions, answers)
			return nil
		},
		Messaging: fakeTelegramMessaging{receive: func(msg inboundMessage) { forwarded = append(forwarded, msg) }},
	})
	f.message(ownerID, "private", 0, f.invite(t, messaging.OwnerHandle))
	f.manager.handleCard(f.ctx, item)
	choice := f.api.last(t, "sendMessage")
	if choice.ChatID != ownerID || choice.Topic == 0 || choice.Keyboard == nil || len(choice.Keyboard.InlineKeyboard) != 4 {
		t.Fatalf("missing choice prompt in the owner's topic: %+v", choice)
	}
	buttons := choice.Keyboard.InlineKeyboard
	for i, label := range []string{"Linux", "Mac", "Windows", "Done"} {
		if len(buttons[i]) != 1 || buttons[i][0].Text != label || buttons[i][0].CallbackData == "" {
			t.Fatalf("button for %q = %+v", label, buttons[i])
		}
	}
	press := func(userID int64, button int) {
		f.manager.handleUpdate(f.ctx, f.client, f.bot, Update{CallbackQuery: &CallbackQuery{
			ID: "pressed", From: User{ID: userID}, Data: buttons[button][0].CallbackData,
			Message: &Message{MessageID: choice.messageID, Chat: Chat{ID: ownerID, Type: "private"}, MessageThreadID: choice.Topic, IsTopicMessage: true},
		}})
	}
	press(11, 1) // A stranger must not add Mac to the owner's selection.
	if reply := f.api.last(t, "answerCallbackQuery"); !strings.Contains(reply.Text, "owner") {
		t.Fatalf("unexpected response to non-owner: %+v", reply)
	}
	press(ownerID, 0)
	press(ownerID, 1)
	press(ownerID, 1) // Toggle Mac back off.
	press(ownerID, 2)
	press(ownerID, 3)
	textPrompt := f.api.last(t, "sendMessage")
	if textPrompt.Topic != choice.Topic || !strings.Contains(textPrompt.Text, "Release note?") || len(submissions) != 0 {
		t.Fatalf("expected text question in the same topic without submitting: %+v, submissions %+v", textPrompt, submissions)
	}
	press(ownerID, 0)
	if reply := f.api.last(t, "answerCallbackQuery"); !strings.Contains(reply.Text, "Already answered") {
		t.Fatalf("unexpected response to old question: %+v", reply)
	}
	f.message(ownerID, "private", choice.Topic+100, "wrong topic")
	if len(submissions) != 0 || len(forwarded) != 1 || forwarded[0].body != "wrong topic" {
		t.Fatalf("wrong-topic message was not routed normally: submissions %+v, forwarded %+v", submissions, forwarded)
	}
	f.message(ownerID, "private", choice.Topic, "Stability fixes")
	want := [][]attention.Answer{{{ID: "targets", Choices: []string{"Linux", "Windows"}}, {ID: "note", Text: "Stability fixes"}}}
	if !reflect.DeepEqual(submissions, want) || len(forwarded) != 1 {
		t.Fatalf("submissions = %+v; want %+v with no forwarded answer (forwarded %+v)", submissions, want, forwarded)
	}
	if reply := f.api.last(t, "sendMessage"); reply.Topic != choice.Topic || reply.Text != "Answers sent." {
		t.Fatalf("missing confirmation in card topic: %+v", reply)
	}
	press(ownerID, 3)
	if reply := f.api.last(t, "answerCallbackQuery"); !strings.Contains(reply.Text, "closed") || !reflect.DeepEqual(submissions, want) {
		t.Fatalf("stale button did not stay closed: %+v, submissions %+v", reply, submissions)
	}
	f.message(ownerID, "private", choice.Topic, "ordinary follow-up")
	if len(forwarded) != 2 || forwarded[1].body != "ordinary follow-up" || !reflect.DeepEqual(submissions, want) {
		t.Fatalf("closed card intercepted a follow-up: submissions %+v, forwarded %+v", submissions, forwarded)
	}
}
