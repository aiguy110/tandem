package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// A request_attention card raised by a paddler's session is shown to the
// owner through that paddler's bot: its own topic, then one question at a
// time (buttons for a choice, the next message in the topic for text).
// When every question has an answer they are submitted like the web form's.

type cardDetails struct {
	Body      string               `json:"body"`
	Questions []attention.Question `json:"questions"`
}

func detailsOf(item attention.Item) cardDetails {
	var d cardDetails
	if len(item.Details) > 0 {
		_ = json.Unmarshal(item.Details, &d)
	}
	return d
}

func cardRevision(item attention.Item) string {
	h := sha256.New()
	h.Write([]byte(item.Title))
	h.Write([]byte{0})
	h.Write([]byte(item.Message))
	h.Write([]byte{0})
	h.Write(item.Details)
	return hex.EncodeToString(h.Sum(nil))
}

func (m *Manager) syncCards(ctx context.Context) {
	if m.opts.OpenCards == nil {
		return
	}
	cards, err := m.opts.Store.OpenTelegramCards("")
	if err != nil {
		slog.Error("telegram open cards load failed", "error", err)
		return
	}
	for _, card := range cards {
		item, ok := m.opts.Card(card.CardID)
		if !ok {
			item = attention.Item{ID: card.CardID, ResolvedAt: 1, Resolution: "expired"}
		}
		if item.ResolvedAt != 0 {
			m.handleCard(ctx, item)
		}
	}
	for _, item := range m.opts.OpenCards() {
		if ctx.Err() != nil {
			return
		}
		if item.Kind == "request_attention" {
			m.handleCard(ctx, item)
		}
	}
}

func (m *Manager) handleCard(ctx context.Context, item attention.Item) {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	log := slog.With("attention_id", item.ID, "session_id", item.Subject)
	revision := cardRevision(item)
	open, err := m.opts.Store.OpenTelegramCards(item.ID)
	if err != nil {
		log.Error("telegram card lookup failed", "error", err)
		return
	}
	for _, c := range open {
		if item.ResolvedAt != 0 || c.RaisedAt != item.RaisedAt || c.Revision != revision {
			m.closeCard(ctx, c, "This request was closed ("+firstNonEmpty(item.Resolution, "replaced")+").", log)
		}
	}
	if item.ResolvedAt != 0 || m.opts.PaddlerOfSession == nil {
		return
	}
	slug, ok := m.opts.PaddlerOfSession(item.Subject)
	if !ok {
		return
	}
	b, err := m.opts.Store.TelegramBot(slug)
	if err != nil || b == nil {
		if err != nil {
			log.Error("telegram bot lookup failed", "paddler", slug, "error", err)
		}
		return
	}
	owner, err := m.opts.Store.TelegramLinkByHandle(slug, messaging.OwnerHandle)
	if err != nil || owner == nil {
		if err != nil {
			log.Error("telegram owner link lookup failed", "paddler", slug, "error", err)
		}
		return
	}
	log = log.With("paddler", slug, "chat_id", owner.ChatID)
	id, inserted, err := m.opts.Store.AddTelegramCard(store.TelegramCard{CardID: item.ID, RaisedAt: item.RaisedAt, Revision: revision, Paddler: slug, ChatID: owner.ChatID})
	if err != nil || !inserted {
		if err != nil {
			log.Error("telegram card record failed", "error", err)
		}
		return
	}
	card, err := m.opts.Store.TelegramCard(id)
	if err != nil || card == nil {
		log.Error("telegram card reload failed", "card", id, "error", err)
		return
	}
	c := m.client(*b)
	if b.Topics {
		t, err := c.CreateForumTopic(ctx, owner.ChatID, "⚑ "+item.Title)
		if err != nil {
			log.Warn("telegram card topic creation failed; using the main chat", "error", err)
		} else {
			card.TopicID = t.MessageThreadID
		}
	}
	d := detailsOf(item)
	text := item.Title
	if body := firstNonEmpty(d.Body, item.Message); body != "" {
		text += "\n\n" + body
	}
	if _, err := c.SendMessage(ctx, owner.ChatID, card.TopicID, text, nil); err != nil {
		log.Warn("telegram card send failed", "topic_id", card.TopicID, "error", err)
		card.Closed = true
		if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
			log.Error("telegram card update failed", "error", err)
		}
		return
	}
	log.Info("telegram card sent", "topic_id", card.TopicID, "questions", len(d.Questions))
	m.askStep(ctx, c, card, d.Questions, log)
}

// askStep shows the card's current question, or submits the answers when
// none is left. The caller holds cardMu.
func (m *Manager) askStep(ctx context.Context, c *Client, card *store.TelegramCard, questions []attention.Question, log *slog.Logger) {
	if len(questions) == 0 {
		// Nothing to answer: replies in the topic go to the paddler.
		if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
			log.Error("telegram card update failed", "error", err)
		}
		return
	}
	if card.Step >= len(questions) {
		m.submit(ctx, c, card, log)
		return
	}
	q := questions[card.Step]
	prompt := q.Prompt
	if len(questions) > 1 {
		prompt = fmt.Sprintf("(%d/%d) %s", card.Step+1, len(questions), q.Prompt)
	}
	var kb *Keyboard
	if q.Type == attention.QuestionChoice {
		kb = choiceKeyboard(card, q, nil)
		if q.Multiple {
			prompt += "\n\nPick any, then Done."
		}
	} else {
		prompt += "\n\nReply with your answer."
	}
	msg, err := c.SendMessage(ctx, card.ChatID, card.TopicID, prompt, kb)
	if err != nil {
		log.Warn("telegram question send failed", "step", card.Step, "error", err)
	}
	card.MessageID = msg.MessageID
	if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
		log.Error("telegram card update failed", "error", err)
	}
}

// choiceKeyboard has one button per option ("✓" marks picked ones of a
// multiple choice) and Done for a multiple choice. Callback data is
// "a:<card>:<step>:<option>" or "d:<card>:<step>".
func choiceKeyboard(card *store.TelegramCard, q attention.Question, picked []string) *Keyboard {
	kb := &Keyboard{}
	for i, o := range q.Options {
		label := o
		if containsString(picked, o) {
			label = "✓ " + o
		}
		kb.InlineKeyboard = append(kb.InlineKeyboard, []Button{{Text: truncate(label, 64), CallbackData: fmt.Sprintf("a:%d:%d:%d", card.ID, card.Step, i)}})
	}
	if q.Multiple {
		kb.InlineKeyboard = append(kb.InlineKeyboard, []Button{{Text: "Done", CallbackData: fmt.Sprintf("d:%d:%d", card.ID, card.Step)}})
	}
	return kb
}

// openCard loads a card and its attention item, or reports why the card
// can no longer be answered.
func (m *Manager) openCard(id int64) (*store.TelegramCard, []attention.Question, string) {
	card, err := m.opts.Store.TelegramCard(id)
	if err != nil || card == nil || card.Closed {
		return nil, nil, "This request is closed."
	}
	item, ok := m.opts.Card(card.CardID)
	if !ok || item.ResolvedAt != 0 || item.RaisedAt != card.RaisedAt || cardRevision(item) != card.Revision {
		return nil, nil, "This request is closed."
	}
	return card, detailsOf(item).Questions, ""
}

func (m *Manager) handleCallback(ctx context.Context, c *Client, b store.TelegramBot, q CallbackQuery, log *slog.Logger) {
	log = log.With("tg_user_id", q.From.ID, "data", q.Data)
	toast := func(text string) {
		if err := c.AnswerCallbackQuery(ctx, q.ID, text); err != nil {
			log.Warn("telegram callback answer failed", "error", err)
		}
	}
	owner, err := m.opts.Store.TelegramLinkByHandle(b.Paddler, messaging.OwnerHandle)
	if err != nil || owner == nil || owner.TgUserID != q.From.ID {
		log.Info("telegram button press from someone other than the owner ignored")
		toast("Only the owner can answer.")
		return
	}
	parts := strings.Split(q.Data, ":")
	if len(parts) < 3 {
		toast("")
		return
	}
	cardID, err1 := strconv.ParseInt(parts[1], 10, 64)
	step, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		toast("")
		return
	}
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	card, questions, closed := m.openCard(cardID)
	if closed != "" || card.Paddler != b.Paddler {
		toast(firstNonEmpty(closed, "This request is closed."))
		if q.Message != nil {
			if err := c.EditMessageReplyMarkup(ctx, q.Message.Chat.ID, q.Message.MessageID, nil); err != nil {
				log.Debug("telegram stale keyboard removal failed", "error", err)
			}
		}
		return
	}
	log = log.With("attention_id", card.CardID, "step", step)
	if step != card.Step || step >= len(questions) || questions[step].Type != attention.QuestionChoice ||
		q.Message == nil || q.Message.Chat.Type != "private" || q.Message.Chat.ID != card.ChatID || q.Message.MessageID != card.MessageID {
		toast("Already answered.")
		return
	}
	question := questions[step]
	var picked []string
	_ = json.Unmarshal([]byte(card.Picked), &picked)
	switch parts[0] {
	case "a":
		if len(parts) != 4 {
			toast("")
			return
		}
		opt, err := strconv.Atoi(parts[3])
		if err != nil || opt < 0 || opt >= len(question.Options) {
			toast("")
			return
		}
		choice := question.Options[opt]
		if question.Multiple {
			if containsString(picked, choice) {
				picked = removeString(picked, choice)
			} else {
				picked = append(picked, choice)
			}
			raw, _ := json.Marshal(picked)
			card.Picked = string(raw)
			if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
				log.Error("telegram card update failed", "error", err)
			}
			if err := c.EditMessageReplyMarkup(ctx, card.ChatID, card.MessageID, choiceKeyboard(card, question, picked)); err != nil {
				log.Warn("telegram keyboard update failed", "error", err)
			}
			toast("")
			return
		}
		picked = []string{choice}
	case "d":
		if !question.Multiple {
			toast("")
			return
		}
	default:
		toast("")
		return
	}
	toast("")
	m.recordAnswer(ctx, c, card, questions, attention.Answer{ID: question.ID, Choices: picked}, log)
}

// answerText takes the owner's message as the answer to a text question
// open in that chat topic. It reports whether the message was an answer.
func (m *Manager) answerText(ctx context.Context, c *Client, b store.TelegramBot, chatID, topic int64, text string, log *slog.Logger) bool {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	open, err := m.opts.Store.OpenTelegramCardIn(b.Paddler, chatID, topic)
	if err != nil {
		log.Error("telegram open card lookup failed", "error", err)
		return false
	}
	if open == nil {
		return false
	}
	card, questions, closed := m.openCard(open.ID)
	if closed != "" || card.Step >= len(questions) || questions[card.Step].Type != attention.QuestionText {
		return false
	}
	m.recordAnswer(ctx, c, card, questions, attention.Answer{ID: questions[card.Step].ID, Text: text}, log.With("attention_id", card.CardID, "step", card.Step))
	return true
}

// recordAnswer saves the answer to the current question, closes its
// keyboard and moves on. The caller holds cardMu.
func (m *Manager) recordAnswer(ctx context.Context, c *Client, card *store.TelegramCard, questions []attention.Question, a attention.Answer, log *slog.Logger) {
	var answers []attention.Answer
	_ = json.Unmarshal([]byte(card.Answers), &answers)
	answers = append(answers, a)
	raw, _ := json.Marshal(answers)
	card.Answers = string(raw)
	card.Picked = "[]"
	q := questions[card.Step]
	if q.Type == attention.QuestionChoice && card.MessageID != 0 {
		shown := strings.Join(a.Choices, ", ")
		if shown == "" {
			shown = "(none)"
		}
		if err := c.EditMessageText(ctx, card.ChatID, card.MessageID, q.Prompt+"\n\n→ "+shown, nil); err != nil {
			log.Warn("telegram answered question update failed", "error", err)
		}
	}
	card.Step++
	log.Info("telegram card question answered", "question", q.ID)
	m.askStep(ctx, c, card, questions, log)
}

// submit sends the collected answers to the attention service.
func (m *Manager) submit(ctx context.Context, c *Client, card *store.TelegramCard, log *slog.Logger) {
	var answers []attention.Answer
	_ = json.Unmarshal([]byte(card.Answers), &answers)
	card.Closed = true
	if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
		log.Error("telegram card update failed", "error", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	reply := "Answers sent."
	item, ok := m.opts.Card(card.CardID)
	var submitErr error
	if !ok || item.ResolvedAt != 0 || item.RaisedAt != card.RaisedAt || cardRevision(item) != card.Revision {
		submitErr = fmt.Errorf("this request is closed or was replaced")
	} else {
		submitErr = m.opts.Submit(sctx, item, answers)
	}
	if err := submitErr; err != nil {
		log.Warn("telegram card answers not submitted", "error", err)
		reply = "Answers not sent: " + err.Error()
	} else {
		log.Info("telegram card answered", "answers", len(answers))
	}
	if _, err := c.SendMessage(ctx, card.ChatID, card.TopicID, reply, nil); err != nil {
		log.Warn("telegram reply failed", "error", err)
	}
}

// closeCard marks a card closed because it was resolved elsewhere and
// removes its keyboard.
func (m *Manager) closeCard(ctx context.Context, card store.TelegramCard, note string, log *slog.Logger) {
	card.Closed = true
	if err := m.opts.Store.UpdateTelegramCard(card); err != nil {
		log.Error("telegram card update failed", "error", err)
		return
	}
	b, err := m.opts.Store.TelegramBot(card.Paddler)
	if err != nil || b == nil {
		return
	}
	owner, err := m.opts.Store.TelegramLinkByHandle(card.Paddler, messaging.OwnerHandle)
	if err != nil || owner == nil || owner.ChatID != card.ChatID {
		return
	}
	c := m.client(*b)
	if card.MessageID != 0 {
		if err := c.EditMessageReplyMarkup(ctx, card.ChatID, card.MessageID, nil); err != nil {
			log.Debug("telegram closed card keyboard removal failed", "error", err)
		}
	}
	if _, err := c.SendMessage(ctx, card.ChatID, card.TopicID, note, nil); err != nil {
		log.Warn("telegram card close note failed", "error", err)
	}
	log.Info("telegram card closed", "card", card.ID)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func removeString(list []string, v string) []string {
	out := list[:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}
