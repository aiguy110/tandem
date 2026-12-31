package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// A request_attention card raised by a paddler's session is shown to the
// owner through that paddler's bot, in its own topic. What the owner writes in
// the card's topic, or as a Telegram reply to the card, goes to the session
// that raised it, on the card's own thread.

// The final reply of a turn that needs the owner is shown the same way
// (PushTurn), but in the topic its session already has, if any, and it closes
// without a note.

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
		switch {
		case item.Kind == attention.RequestKind:
			m.handleCard(ctx, item)
		case isForm(item.ID):
			m.handleForm(ctx, item)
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
	if current.CardID != card.CardID { // the turn's card was kept past a newer turn, under a new ID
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
	card := m.inSessionTopic(b, store.TelegramCard{CardID: item.ID, RaisedAt: item.RaisedAt, Revision: cardRevision(item), Paddler: b.Paddler,
		ChatID: chatID, Session: item.Subject, Title: name, Body: reply}, log)
	m.showCard(ctx, b, card, item, topicName(name), m.sendText(ctx, b, richText{Title: name, Body: reply}), log)
}

func (m *Manager) handleCard(ctx context.Context, item attention.Item) {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	log := slog.With("attention_id", item.ID, "session_id", item.Subject)
	if !m.closeOutdated(ctx, item, log) || item.ResolvedAt != 0 {
		return
	}
	b, chatID, ok := m.ownerChat(item.Subject, log)
	if !ok {
		return
	}
	log = log.With("paddler", b.Paddler, "chat_id", chatID)
	body := requestBody(item)
	m.showCard(ctx, b, store.TelegramCard{
		CardID: item.ID, RaisedAt: item.RaisedAt, Revision: cardRevision(item), Paddler: b.Paddler, ChatID: chatID,
		Session: item.Subject, Title: item.Title, Body: body,
	}, item, "⚑ "+item.Title, m.sendText(ctx, b, richText{Title: item.Title, Body: body}), log)
}

// handleForm shows the owner a permission request or form that a session is
// blocked on, unless the paddler opted out.
func (m *Manager) handleForm(ctx context.Context, item attention.Item) {
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	log := slog.With("attention_id", item.ID, "session_id", item.Subject)
	if !m.closeOutdated(ctx, item, log) || item.ResolvedAt != 0 {
		return
	}
	b, chatID, ok := m.ownerChat(item.Subject, log)
	if !ok {
		return
	}
	if !b.Approvals {
		open, err := m.opts.Store.OpenTelegramCards(item.ID)
		if err != nil {
			log.Error("telegram card lookup failed", "error", err)
		}
		for _, card := range open {
			m.closeCard(ctx, card, "Approvals in Telegram were turned off. Answer in Tandem.", log)
		}
		return
	}
	f := formOf(item)
	if f == nil {
		return
	}
	log = log.With("paddler", b.Paddler, "chat_id", chatID)
	c := m.client(b)
	m.showCard(ctx, b, m.inSessionTopic(b, store.TelegramCard{
		CardID: item.ID, RaisedAt: item.RaisedAt, Revision: cardRevision(item), Paddler: b.Paddler, ChatID: chatID,
		Session: item.Subject, Title: item.Title, Body: f.intro,
	}, log), item, "⚑ "+item.Title, func(card *store.TelegramCard) ([]Message, error) {
		return m.sendStep(ctx, c, card, f)
	}, log)
}

// closeOutdated closes the open cards of an item that was resolved, replaced
// or changed. It returns false if they could not be looked up. The caller
// holds cardMu.
func (m *Manager) closeOutdated(ctx context.Context, item attention.Item, log *slog.Logger) bool {
	revision := cardRevision(item)
	open, err := m.opts.Store.OpenTelegramCards(item.ID)
	if err != nil {
		log.Error("telegram card lookup failed", "error", err)
		return false
	}
	for _, card := range open {
		if item.ResolvedAt == 0 && card.RaisedAt == item.RaisedAt && card.Revision == revision {
			continue
		}
		note := "This request was closed (" + firstNonEmpty(item.Resolution, "replaced") + ")."
		if isForm(item.ID) {
			switch item.Resolution {
			case "approved", "denied", "answered", "declined", "dismissed":
				note = "Answered in Tandem (" + item.Resolution + ")."
			default:
				note = "No longer waiting for an answer."
			}
		}
		m.closeCard(ctx, card, note, log)
	}
	return true
}

// inSessionTopic puts a new card in the topic its session already has, if any.
func (m *Manager) inSessionTopic(b store.TelegramBot, card store.TelegramCard, log *slog.Logger) store.TelegramCard {
	if !b.Topics {
		return card
	}
	t, err := m.opts.Store.TelegramTopicOfSession(b.Paddler, card.ChatID, card.Session)
	if err != nil {
		log.Error("telegram session topic lookup failed", "error", err)
	} else if t != nil {
		card.TopicID, card.ThreadID = t.TopicID, t.ThreadID
	}
	return card
}

// sendText sends a card that is answered in words, with a link to its session.
func (m *Manager) sendText(ctx context.Context, b store.TelegramBot, text richText) func(*store.TelegramCard) ([]Message, error) {
	c := m.client(b)
	return func(card *store.TelegramCard) ([]Message, error) {
		text.Footer = ""
		if card.TopicID == 0 {
			text.Footer = "Reply to this message to answer."
		}
		return c.SendRich(ctx, card.ChatID, card.TopicID, text, m.sessionLink(card.Session))
	}
}

// showCard records a card and sends it to the owner, in the card's topic or a
// new one called topicName, unless this raise of the card was recorded before.
// send sends its messages to the topic the card has by then. The caller holds
// cardMu.
func (m *Manager) showCard(ctx context.Context, b store.TelegramBot, recorded store.TelegramCard, item attention.Item, topicName string, send func(*store.TelegramCard) ([]Message, error), log *slog.Logger) {
	if recorded.ThreadID == "" {
		var err error
		if recorded.ThreadID, err = newThreadID(); err != nil {
			log.Error("telegram thread ID generation failed", "error", err)
			return
		}
	}
	id, inserted, err := m.opts.Store.AddTelegramCard(recorded)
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
	sent, err := send(card)
	if err != nil && recorded.TopicID != 0 && len(sent) == 0 && IsAPIError(err, http.StatusBadRequest) {
		// The owner may have deleted the topic the session had.
		log.Warn("telegram send to topic failed; sending to the main chat", "topic_id", card.TopicID, "error", err)
		card.TopicID = 0
		m.saveCard(card, log)
		sent, err = send(card)
	}
	m.noteCardMessages(card, sent, log)
	if err != nil {
		log.Warn("telegram card send failed", "topic_id", card.TopicID, "error", err)
		card.Closed = true
		m.saveCard(card, log)
		return
	}
	m.saveCard(card, log)
	log.Info("telegram card sent", "topic_id", card.TopicID, "thread_id", card.ThreadID)
}

// requestBody is the request as a session that did not raise it needs it.
func requestBody(item attention.Item) string {
	var d attention.RequestDetails
	if len(item.Details) > 0 {
		_ = json.Unmarshal(item.Details, &d)
	}
	return strings.TrimSpace(firstNonEmpty(d.Body, item.Message))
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
func (m *Manager) ownerReply(ctx context.Context, c *Client, b store.TelegramBot, msg Message, topic int64, text string, files bool, log *slog.Logger) (reply *cardReply, answered bool, err error) {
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
	item, open := m.currentItem(*card)
	if isForm(card.CardID) {
		if open && b.Approvals {
			f := formOf(item)
			if f != nil && !f.tooLong && card.Step < len(f.steps) && f.steps[card.Step].text() {
				m.textAnswer(ctx, c, card, item, f, text, files, log)
				return nil, true, nil
			}
			hint := "This message goes to the agent and does not answer the request. Use its buttons for that."
			if _, err := c.SendMessage(ctx, card.ChatID, card.TopicID, hint, nil); err != nil {
				log.Warn("telegram reply failed", "error", err)
			}
		}
		if topic != 0 {
			return nil, false, nil // the topic has the session's thread
		}
	} else if !open && isTurnCard(*card) && topic != 0 {
		// The topic is the session's own, so this is just its next message.
		return nil, false, nil
	}
	item, known := m.opts.Card(card.CardID)
	if card.Session == "" && !known {
		log.Warn("telegram message is about a card whose session is no longer known")
		return nil, false, nil
	}
	if err := m.bindCard(card, item); err != nil {
		return nil, false, err
	}
	return &cardReply{card: *card, item: item, open: open}, false, nil
}

// replied resolves a card once the owner's reply to it was sent on. A message
// never resolves a form: only its own answer does.
func (m *Manager) replied(r cardReply, log *slog.Logger) {
	if !r.open || isForm(r.card.CardID) {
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
		". If this message reads like an answer or approval, do not act on it or pass it on as one: ask which request is meant. Only the request's own card, in Telegram or Tandem, answers it.]\n\n", nil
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
	if isForm(card.CardID) {
		// Noted on the message itself: most of these are answered in Tandem,
		// and a message about each would be noise.
		var f *form
		if item, ok := m.opts.Card(card.CardID); ok && item.RaisedAt == card.RaisedAt && cardRevision(item) == card.Revision {
			f = formOf(item)
		}
		noted := m.markStep(ctx, c, &card, f, note, log)
		log.Info("telegram card closed", "card", card.ID, "noted", noted)
		return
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
