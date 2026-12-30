package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/store"
)

// A request_attention card raised by a paddler's session is shown to the
// owner through that paddler's bot: its own topic, then one question at a
// time (buttons for a choice, the next message in the topic for text).
// When every question has an answer they are submitted like the web form's.
// Anything else written in the card's topic, or as a Telegram reply to the
// card, goes to the session that raised it, on the card's own thread.

// The final reply of a turn that needs the owner is shown the same way
// (PushTurn), but in the topic its session already has, if any, and it closes
// without a note.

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
	if item.Kind != attention.TurnKind { // a correction does not change what was shown
		h.Write(attention.RequestContent(item.Details)) // nor does the end of a turn
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isTurnCard(card store.TelegramCard) bool {
	return strings.HasPrefix(card.CardID, attention.TurnKind+":")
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
		if isTurnCard(card) {
			if item.ResolvedAt != 0 || item.RaisedAt != card.RaisedAt {
				m.closeTurn(card)
			}
			continue
		}
		if item.ResolvedAt != 0 {
			if item.Resolution == "redundant" && item.RaisedAt == card.RaisedAt && m.showsTurn(card, item) {
				continue
			}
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

// showsTurn keeps the card of a request that its turn's final reply repeats:
// from now on it stands for that turn's card, so the owner can still answer it.
// When the turn is dealt with, the card closes without a note. It returns false
// if the request has to be closed the ordinary way.
func (m *Manager) showsTurn(card store.TelegramCard, request attention.Item) bool {
	log := slog.With("attention_id", request.ID, "card", card.ID, "session_id", request.Subject)
	turn, ok := m.opts.Card(attention.TurnKind + ":" + request.Subject)
	if !ok || turn.ResolvedAt != 0 || turn.RaisedAt > request.ResolvedAt {
		log.Info("telegram request card closed with its turn")
		m.closeTurn(card)
		return true
	}
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	if err := m.opts.Store.RepointTelegramCard(card.ID, turn.ID, turn.RaisedAt, cardRevision(turn)); err != nil {
		log.Error("telegram request card not moved to its turn", "error", err)
		return false
	}
	log.Info("telegram request card now stands for its turn")
	return true
}

// closeTurn marks a pushed turn as dealt with, or replaced by a newer one.
func (m *Manager) closeTurn(card store.TelegramCard) {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	log := slog.With("attention_id", card.CardID, "card", card.ID)
	current, err := m.opts.Store.TelegramCard(card.ID)
	if err != nil || current == nil {
		log.Error("telegram card reload failed", "error", err)
		return
	}
	current.Closed = true
	if err := m.opts.Store.UpdateTelegramCard(*current); err != nil {
		log.Error("telegram card update failed", "error", err)
		return
	}
	log.Info("telegram turn card closed")
}

// ownerChat finds the bot of the paddler a session speaks for and the owner's
// private chat with it. ok is false when either is missing.
func (m *Manager) ownerChat(sessionID string, log *slog.Logger) (bot store.TelegramBot, chatID int64, ok bool) {
	if m.opts.PaddlerOfSession == nil {
		return bot, 0, false
	}
	slug, ok := m.opts.PaddlerOfSession(sessionID)
	if !ok {
		return bot, 0, false
	}
	b, err := m.opts.Store.TelegramBot(slug)
	if err != nil || b == nil {
		if err != nil {
			log.Error("telegram bot lookup failed", "paddler", slug, "error", err)
		}
		return bot, 0, false
	}
	owner, err := m.opts.Store.TelegramLinkByHandle(slug, messaging.OwnerHandle)
	if err != nil || owner == nil {
		if err != nil {
			log.Error("telegram owner link lookup failed", "paddler", slug, "error", err)
		}
		return bot, 0, false
	}
	return *b, owner.ChatID, true
}

// PushTurn shows the owner a finished turn that needs them: the session's name
// and the agent's final reply. What they write back goes to that session.
func (m *Manager) PushTurn(ctx context.Context, item attention.Item, name, reply string) {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	log := slog.With("attention_id", item.ID, "session_id", item.Subject)
	b, chatID, ok := m.ownerChat(item.Subject, log)
	if !ok {
		return
	}
	log = log.With("paddler", b.Paddler, "chat_id", chatID)
	card := store.TelegramCard{CardID: item.ID, RaisedAt: item.RaisedAt, Revision: cardRevision(item), Paddler: b.Paddler,
		ChatID: chatID, Session: item.Subject, Title: name, Body: reply}
	if b.Topics {
		t, err := m.opts.Store.TelegramTopicOfSession(b.Paddler, chatID, item.Subject)
		if err != nil {
			log.Error("telegram session topic lookup failed", "error", err)
		} else if t != nil {
			card.TopicID, card.ThreadID = t.TopicID, t.ThreadID
		}
	}
	m.showCard(ctx, b, card, item, topicName(name), richText{Title: name, Body: reply}, log)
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
	if item.ResolvedAt != 0 {
		return
	}
	b, chatID, ok := m.ownerChat(item.Subject, log)
	if !ok {
		return
	}
	log = log.With("paddler", b.Paddler, "chat_id", chatID)
	d := detailsOf(item)
	card := m.showCard(ctx, b, store.TelegramCard{
		CardID: item.ID, RaisedAt: item.RaisedAt, Revision: revision, Paddler: b.Paddler, ChatID: chatID,
		Session: item.Subject, Title: item.Title, Body: requestBody(item),
	}, item, "⚑ "+item.Title, richText{Title: item.Title, Body: firstNonEmpty(d.Body, item.Message)}, log)
	if card != nil {
		m.askStep(ctx, m.client(b), card, d.Questions, log)
	}
}

// showCard records a card and sends it to the owner, in the card's topic or a
// new one called topicName. It returns nil if this raise of the card was
// recorded before or could not be sent. The caller holds cardMu.
func (m *Manager) showCard(ctx context.Context, b store.TelegramBot, recorded store.TelegramCard, item attention.Item, topicName string, text richText, log *slog.Logger) *store.TelegramCard {
	if recorded.ThreadID == "" {
		var err error
		if recorded.ThreadID, err = newThreadID(); err != nil {
			log.Error("telegram thread ID generation failed", "error", err)
			return nil
		}
	}
	id, inserted, err := m.opts.Store.AddTelegramCard(recorded)
	if err != nil || !inserted {
		if err != nil {
			log.Error("telegram card record failed", "error", err)
		}
		return nil
	}
	card, err := m.opts.Store.TelegramCard(id)
	if err != nil || card == nil {
		log.Error("telegram card reload failed", "card", id, "error", err)
		return nil
	}
	c := m.client(b)
	if b.Topics && card.TopicID == 0 {
		t, err := c.CreateForumTopic(ctx, card.ChatID, topicName)
		if err != nil {
			log.Warn("telegram card topic creation failed; using the main chat", "error", err)
		} else {
			card.TopicID = t.MessageThreadID
		}
	}
	// Replies must find the raising session as soon as the card is visible.
	if err := m.bindCard(card, item); err != nil {
		log.Error("telegram card thread not bound to its session", "topic_id", card.TopicID, "thread_id", card.ThreadID, "error", err)
	}
	const replyHint = "Reply to this message to answer."
	questions := len(detailsOf(item).Questions)
	if card.TopicID == 0 && questions == 0 {
		text.Footer = replyHint
	}
	link := m.sessionLink(card.Session)
	sent, err := c.SendRich(ctx, card.ChatID, card.TopicID, text, link)
	if err != nil && recorded.TopicID != 0 && len(sent) == 0 && IsAPIError(err, http.StatusBadRequest) {
		// The owner may have deleted the topic the session had.
		log.Warn("telegram send to topic failed; sending to the main chat", "topic_id", card.TopicID, "error", err)
		card.TopicID, text.Footer = 0, replyHint
		if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
			log.Error("telegram card update failed", "error", err)
		}
		sent, err = c.SendRich(ctx, card.ChatID, 0, text, link)
	}
	m.noteCardMessages(card, sent, log)
	if err != nil {
		log.Warn("telegram card send failed", "topic_id", card.TopicID, "error", err)
		card.Closed = true
		if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
			log.Error("telegram card update failed", "error", err)
		}
		return nil
	}
	log.Info("telegram card sent", "topic_id", card.TopicID, "thread_id", card.ThreadID, "questions", questions)
	return card
}

// requestBody is the request as a session that did not raise it needs it.
func requestBody(item attention.Item) string {
	d := detailsOf(item)
	body := firstNonEmpty(d.Body, item.Message)
	for _, q := range d.Questions {
		body += "\n\nQ: " + q.Prompt
		if len(q.Options) > 0 {
			body += "\n   Options: " + strings.Join(q.Options, " | ")
		}
	}
	return strings.TrimSpace(body)
}

// bindCard saves the card with its topic and maps its thread to the session
// that raised it. It fills in the thread and request of a card sent before
// those were recorded.
func (m *Manager) bindCard(card *store.TelegramCard, item attention.Item) error {
	if card.Session == "" {
		card.Session, card.Title, card.Body = item.Subject, item.Title, requestBody(item)
	}
	if card.ThreadID == "" {
		if card.TopicID != 0 {
			t, err := m.opts.Store.TelegramTopic(card.Paddler, card.ChatID, card.TopicID)
			if err != nil {
				return err
			}
			if t != nil {
				card.ThreadID = t.ThreadID
			}
		}
		if card.ThreadID == "" {
			var err error
			if card.ThreadID, err = newThreadID(); err != nil {
				return err
			}
		}
	}
	if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
		return err
	}
	if card.TopicID != 0 {
		if err := m.opts.Store.PutTelegramTopic(store.TelegramTopic{Paddler: card.Paddler, ChatID: card.ChatID, TopicID: card.TopicID, ThreadID: card.ThreadID}); err != nil {
			return err
		}
	}
	// A no-op while the thread has a holder, which may be the replacement of
	// a raising session that could not be reloaded.
	_, err := m.opts.Store.AddPaddlerThread(card.Paddler, card.ThreadID, card.Session)
	return err
}

func (m *Manager) noteCardMessages(card *store.TelegramCard, sent []Message, log *slog.Logger) {
	for _, msg := range sent {
		if err := m.opts.Store.AddTelegramCardMessage(card.ID, msg.MessageID); err != nil {
			log.Error("telegram card message not recorded", "message_id", msg.MessageID, "error", err)
		}
	}
}

// cardReply is a message about a card that did not answer its question.
type cardReply struct {
	card store.TelegramCard
	item attention.Item
	// open reports that the request was still waiting for the owner.
	open bool
}

// ownerReply finds the card the owner's message is about and records the
// message if it answers the card's open text question. Otherwise it returns
// the card for the message to be forwarded to, or nil when the message is
// about no card: such a message is never taken as an answer.
func (m *Manager) ownerReply(ctx context.Context, c *Client, b store.TelegramBot, msg Message, topic int64, text string, files []messaging.File, log *slog.Logger) (reply *cardReply, answered bool, err error) {
	replyTo := int64(0)
	if msg.ReplyTo != nil {
		replyTo = msg.ReplyTo.MessageID
	}
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	card, err := m.opts.Store.TelegramCardFor(b.Paddler, msg.Chat.ID, topic, replyTo)
	if err != nil || card == nil {
		return nil, false, err
	}
	log = log.With("attention_id", card.CardID, "step", card.Step)
	_, questions, closed := m.openCard(card.ID)
	if closed != "" && isTurnCard(*card) && topic != 0 {
		// The topic is the session's own, so this is just its next message.
		return nil, false, nil
	}
	if closed == "" && card.Step < len(questions) && questions[card.Step].Type == attention.QuestionText {
		if len(files) > 0 {
			// A form's answers are text, so the files go to the session first.
			note, err := m.saveFiles(card.Session, files)
			if err != nil {
				return nil, false, err
			}
			text = strings.TrimSpace(text + "\n\n" + note)
		}
		m.recordAnswer(ctx, c, card, questions, attention.Answer{ID: questions[card.Step].ID, Text: text}, log)
		return nil, true, nil
	}
	item, known := m.opts.Card(card.CardID)
	if card.Session == "" && !known {
		log.Warn("telegram message is about a card whose session is no longer known")
		return nil, false, nil
	}
	if err := m.bindCard(card, item); err != nil {
		return nil, false, err
	}
	return &cardReply{card: *card, item: item, open: closed == ""}, false, nil
}

// saveFiles saves files for the session that asked and says where they are.
func (m *Manager) saveFiles(sessionID string, files []messaging.File) (string, error) {
	if m.opts.SaveUpload == nil {
		return "", errors.New("attachments are not supported on this host")
	}
	paths := make([]string, len(files))
	for i, f := range files {
		var err error
		if paths[i], err = m.opts.SaveUpload(sessionID, f.Name, f.Data); err != nil {
			return "", fmt.Errorf("save attachment: %w", err)
		}
	}
	return promptfiles.SavedNote(paths), nil
}

// replied resolves a card without questions once the owner's reply to it was
// sent on.
func (m *Manager) replied(r cardReply, log *slog.Logger) {
	if !r.open || len(detailsOf(r.item).Questions) > 0 {
		return
	}
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	card := r.card
	// Closed first: the owner needs no note that their own reply closed it.
	card.Closed = true
	if err := m.opts.Store.UpdateTelegramCard(card); err != nil {
		log.Error("telegram card update failed", "error", err)
	}
	if m.opts.Replied == nil {
		return
	}
	if err := m.opts.Replied(r.item); err != nil {
		log.Error("attention request not resolved after its reply", "error", err)
	}
}

// pendingNote warns the paddler that a message the owner wrote outside every
// card is not an answer to one, or is "" when no request is open. chatID is
// the owner's private chat. In a group it names no request, because the
// paddler's replies there are not private.
func (m *Manager) pendingNote(paddler string, chatID int64, group bool) (string, error) {
	cards, err := m.opts.Store.OpenTelegramCards("")
	if err != nil {
		return "", err
	}
	var open []string
	for _, c := range cards {
		if c.Paddler != paddler || c.ChatID != chatID {
			continue
		}
		item, ok := m.opts.Card(c.CardID)
		if ok && item.ResolvedAt == 0 {
			open = append(open, fmt.Sprintf("%q (session %s)", item.Title, item.Subject))
		}
	}
	if len(open) == 0 {
		return "", nil
	}
	waiting := strings.Join(open, "; ")
	if group {
		waiting = fmt.Sprintf("%d, shown to the user in private; do not describe them here", len(open))
	}
	return "[Not written as a reply to any attention request. Still waiting for an answer: " + waiting +
		". If this message reads like an answer or approval, do not act on it or pass it on as one: ask which request is meant. Replying to the request's card in Telegram answers it directly.]\n\n", nil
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
	prompt := richText{Body: q.Prompt}
	if len(questions) > 1 {
		prompt.Body = fmt.Sprintf("(%d/%d) %s", card.Step+1, len(questions), q.Prompt)
	}
	var kb *Keyboard
	if q.Type == attention.QuestionChoice {
		kb = choiceKeyboard(card, q, nil)
		if q.Multiple {
			prompt.Footer = "Pick any, then Done."
		}
	} else {
		if card.TopicID == 0 {
			prompt.Footer = "Reply to this message with your answer."
		} else {
			prompt.Footer = "Reply with your answer."
		}
	}
	sent, err := c.SendRich(ctx, card.ChatID, card.TopicID, prompt, kb)
	if err != nil {
		log.Warn("telegram question send failed", "step", card.Step, "error", err)
	}
	m.noteCardMessages(card, sent, log)
	card.MessageID = 0
	if len(sent) > 0 {
		card.MessageID = sent[len(sent)-1].MessageID
	}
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
		if err := c.EditRich(ctx, card.ChatID, card.MessageID, richText{Body: q.Prompt, Footer: "→ " + shown}); err != nil {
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
