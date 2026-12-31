package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// A session blocked on the user is shown to the owner as a card with buttons:
// a permission request, or a form from an MCP server or the agent, one field
// at a time. A choice takes a button press and nothing else, so that no
// message can approve by accident. Any other field takes the next message in
// the card's topic, or in the main chat a reply to the card.

const (
	permissionPrefix  = "permission:"
	elicitationPrefix = "elicitation:"

	// maxChoiceButtons keeps a keyboard below Telegram's 100 buttons.
	maxChoiceButtons = 90
	buttonLabelLimit = 64
	// noteLimit bounds what is added to a message about its answer.
	noteLimit = 250
)

// isForm reports whether an attention item ID is that of a permission request
// or a form.
func isForm(id string) bool {
	return strings.HasPrefix(id, permissionPrefix) || strings.HasPrefix(id, elicitationPrefix)
}

// form is a permission request or an elicitation as shown in Telegram.
type form struct {
	// request is nil for a permission request.
	request *elicitation.Request
	intro   string
	steps   []formStep
	// tooLong means a step has more choices than fit on buttons, so the form
	// can only be answered in Tandem.
	tooLong bool
}

type formStep struct {
	elicitation.Field
	// buttons are the choices of a step that is not answered with text.
	buttons []elicitation.Choice
	// unnamed steps have nothing to say beyond the form's intro.
	unnamed bool
	// ownWords is the text field behind the "Other" button of the step before.
	ownWords bool
}

func (s formStep) text() bool { return s.buttons == nil }

// formOf reads the form of an attention item, or returns nil if it has none.
func formOf(item attention.Item) *form {
	if !isForm(item.ID) {
		return nil
	}
	var approval agentadapter.Approval
	if err := json.Unmarshal(item.Details, &approval); err != nil || approval.ReqID == "" {
		slog.Warn("telegram cannot read an approval", "attention_id", item.ID, "error", err)
		return nil
	}
	f := &form{request: approval.Elicitation}
	if f.request == nil {
		f.intro = "Permission requested\n\n" + strings.TrimSpace(approval.Title)
		buttons := make([]elicitation.Choice, len(approval.Options))
		for i, o := range approval.Options {
			label := o.Name
			if o.Group != "" {
				label = o.Group + ": " + label
			}
			buttons[i] = elicitation.Choice{Value: o.OptionID, Label: label}
		}
		f.steps = []formStep{{Field: elicitation.Field{Type: elicitation.TypeChoice, Required: true}, buttons: buttons, unnamed: true}}
	} else {
		asker := f.request.Asker()
		if f.request.Inferred {
			asker += " (probably)"
		}
		f.intro = asker + " asks for your input\n\n" + strings.TrimSpace(f.request.Message)
		f.steps = stepsOf(f.request.Fields)
	}
	f.tooLong = slices.ContainsFunc(f.steps, func(s formStep) bool { return len(s.buttons) > maxChoiceButtons })
	return f
}

func stepsOf(fields []elicitation.Field) []formStep {
	if len(fields) == 0 {
		return []formStep{{Field: elicitation.Field{Type: elicitation.TypeChoice, Required: true}, unnamed: true,
			buttons: []elicitation.Choice{{Value: elicitation.ActionAccept, Label: "Accept"}}}}
	}
	others := map[string]bool{}
	for _, field := range fields {
		if field.Other != "" {
			others[field.Other] = true
		}
	}
	steps := make([]formStep, 0, len(fields))
	for _, field := range fields {
		if others[field.Name] {
			continue // follows its choice
		}
		step := formStep{Field: field}
		switch field.Type {
		case elicitation.TypeChoice, elicitation.TypeChoices:
			step.buttons = field.Choices
		case elicitation.TypeBoolean:
			step.buttons = []elicitation.Choice{{Value: "true", Label: "Yes"}, {Value: "false", Label: "No"}}
		}
		steps = append(steps, step)
		if field.Other != "" {
			i := slices.IndexFunc(fields, func(f elicitation.Field) bool { return f.Name == field.Other })
			own := formStep{Field: fields[i], ownWords: field.Type == elicitation.TypeChoice}
			if own.Title == "" {
				own.Title = field.Label() + ", in your own words"
			}
			steps = append(steps, own)
		}
	}
	return steps
}

// prompt is the message that asks for step i. mainChat says that a text answer
// has to be a reply to it.
func (f *form) prompt(i int, mainChat bool) string {
	parts := make([]string, 0, 4)
	if i == 0 {
		parts = append(parts, f.intro)
	}
	if f.tooLong {
		return f.intro + "\n\nThis form is too long for Telegram. Answer it in Tandem."
	}
	s := f.steps[i]
	if !s.unnamed {
		question := s.Label()
		if len(f.steps) > 1 {
			question = fmt.Sprintf("(%d/%d) %s", i+1, len(f.steps), question)
		}
		if !s.Required && !s.ownWords {
			question += " (optional)"
		}
		if s.Description != "" {
			question += "\n" + s.Description
		}
		parts = append(parts, question)
	}
	if s.listed() {
		lines := make([]string, len(s.buttons))
		for n, c := range s.buttons {
			lines[n] = fmt.Sprintf("%d. %s", n+1, c.Label)
			if c.Description != "" {
				lines[n] += "\n    " + c.Description
			}
		}
		parts = append(parts, strings.Join(lines, "\n"))
	}
	if hint := s.hint(mainChat); hint != "" {
		parts = append(parts, hint)
	}
	return strings.Join(parts, "\n\n")
}

// listed reports whether the choices are spelled out in the message, because
// their buttons cannot show everything.
func (s formStep) listed() bool {
	return slices.ContainsFunc(s.buttons, func(c elicitation.Choice) bool {
		return c.Description != "" || utf8.RuneCountInString(c.Label) > buttonLabelLimit-4
	})
}

func (s formStep) hint(mainChat bool) string {
	var hints []string
	if suggested := s.shown(s.Default); suggested != "" {
		hints = append(hints, "Suggested: "+suggested)
	}
	switch {
	case s.Type == elicitation.TypeChoices:
		hints = append(hints, "Pick any, then Done.")
	case s.text():
		where := "in this topic"
		if mainChat {
			where = "in a reply to this message"
		}
		what := "Write your answer " + where
		switch {
		case s.Type == elicitation.TypeInteger:
			what = "Write a whole number " + where
		case s.Type == elicitation.TypeNumber:
			what = "Write a number " + where
		case s.Format == "date":
			what += ", as a date like 2026-01-31"
		case s.Format == "date-time":
			what += ", as a date and time like 2026-01-31T15:04:05Z"
		case s.Format == "email":
			what += ", as an email address"
		case s.Format == "uri":
			what += ", as a full URL"
		}
		hints = append(hints, what+".")
	}
	return strings.Join(hints, "\n")
}

// shown is an answer to the step in words, or "" for none.
func (s formStep) shown(value any) string {
	label := func(v string) string {
		for _, c := range s.buttons {
			if c.Value == v {
				return c.Label
			}
		}
		return v
	}
	switch v := value.(type) {
	case nil:
		return ""
	case []string:
		labels := make([]string, len(v))
		for i := range v {
			labels[i] = label(v[i])
		}
		return strings.Join(labels, ", ")
	case []any:
		labels := make([]string, len(v))
		for i := range v {
			labels[i] = label(fmt.Sprint(v[i]))
		}
		return strings.Join(labels, ", ")
	default:
		return label(fmt.Sprint(v))
	}
}

// keyboard has a button per choice ("✓" marks picked ones of a multiple
// choice) and the ways past the question. Callback data is
// "<action>:<card>:<step>" and for a choice ":<index>" after that.
func (f *form) keyboard(card *store.TelegramCard, picked []string) *Keyboard {
	kb := &Keyboard{}
	data := func(action string) string { return fmt.Sprintf("%s:%d:%d", action, card.ID, card.Step) }
	row := func(buttons ...Button) { kb.InlineKeyboard = append(kb.InlineKeyboard, buttons) }
	s := f.steps[card.Step]
	if !f.tooLong {
		listed := s.listed()
		for i, c := range s.buttons {
			label := c.Label
			if listed {
				label = fmt.Sprintf("%d. %s", i+1, label)
			}
			if slices.Contains(picked, c.Value) {
				label = "✓ " + label
			}
			row(Button{Text: truncate(label, buttonLabelLimit), CallbackData: fmt.Sprintf("%s:%d", data("a"), i)})
		}
		if s.Type == elicitation.TypeChoice && s.Other != "" {
			row(Button{Text: "Other…", CallbackData: data("o")})
		}
		if s.Type == elicitation.TypeChoices {
			row(Button{Text: "Done", CallbackData: data("d")})
		}
	}
	if f.request == nil {
		return kb
	}
	past := []Button{{Text: "Decline", CallbackData: data("x")}}
	if !f.tooLong && !s.Required && !s.ownWords && s.Type != elicitation.TypeChoices {
		past = append([]Button{{Text: "Skip", CallbackData: data("s")}}, past...)
	}
	row(past...)
	return kb
}

// sendStep asks for the card's current step.
func (m *Manager) sendStep(ctx context.Context, c *Client, card *store.TelegramCard, f *form) ([]Message, error) {
	sent, err := c.sendParts(ctx, card.ChatID, card.TopicID, f.prompt(card.Step, card.TopicID == 0), f.keyboard(card, nil))
	card.MessageID = 0
	if len(sent) > 0 {
		card.MessageID = sent[len(sent)-1].MessageID
	}
	return sent, err
}

// openForm loads a card and the form it shows, or reports why the card can no
// longer be answered.
func (m *Manager) openForm(id int64) (*store.TelegramCard, attention.Item, *form, string) {
	const closed = "This request is closed."
	card, err := m.opts.Store.TelegramCard(id)
	if err != nil || card == nil || card.Closed {
		return nil, attention.Item{}, nil, closed
	}
	item, ok := m.currentItem(*card)
	if !ok {
		return nil, attention.Item{}, nil, closed
	}
	f := formOf(item)
	if f == nil || card.Step >= len(f.steps) {
		return nil, attention.Item{}, nil, closed
	}
	return card, item, f, ""
}

// currentItem returns the item a card shows if it is still open.
func (m *Manager) currentItem(card store.TelegramCard) (attention.Item, bool) {
	item, ok := m.opts.Card(card.CardID)
	return item, ok && !card.Closed && item.ResolvedAt == 0 && item.RaisedAt == card.RaisedAt && cardRevision(item) == card.Revision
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
	stepNo, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		toast("")
		return
	}
	m.cardMu.Lock()
	defer m.cardMu.Unlock()
	card, item, f, closed := m.openForm(cardID)
	if closed == "" && card.Paddler != b.Paddler {
		closed = "This request is closed."
	}
	if closed == "" {
		// The setting may have changed since this poller started.
		if current, err := m.opts.Store.TelegramBot(b.Paddler); err != nil || current == nil || !current.Approvals {
			log.Info("telegram button press ignored; approvals are off for this paddler", "error", err)
			closed = "Approvals in Telegram are off. Answer in Tandem."
		}
	}
	if closed != "" {
		toast(closed)
		if q.Message != nil {
			if err := c.EditMessageReplyMarkup(ctx, q.Message.Chat.ID, q.Message.MessageID, nil); err != nil {
				log.Debug("telegram stale keyboard removal failed", "error", err)
			}
		}
		return
	}
	log = log.With("attention_id", card.CardID, "session_id", card.Session, "step", stepNo)
	if stepNo != card.Step || q.Message == nil || q.Message.Chat.Type != "private" || q.Message.Chat.ID != card.ChatID || q.Message.MessageID != card.MessageID {
		toast("Already answered.")
		return
	}
	s := f.steps[stepNo]
	after := stepNo + 1
	if s.Type == elicitation.TypeChoice && s.Other != "" {
		after++ // past the field for the owner's own words
	}
	var picked []string
	_ = json.Unmarshal([]byte(card.Picked), &picked)
	switch action := parts[0]; {
	case action == "x" && f.request != nil:
		toast("")
		m.submit(ctx, c, card, item, f, elicitation.Answer{Action: elicitation.ActionDecline}, "Declined", log)
		return
	case f.tooLong:
		toast("")
		return
	case action == "s" && !s.Required && !s.ownWords:
		toast("")
		m.recordAnswer(ctx, c, card, item, f, nil, after, log)
		return
	case action == "o" && s.Type == elicitation.TypeChoice && s.Other != "":
		toast("")
		m.recordAnswer(ctx, c, card, item, f, nil, stepNo+1, log)
		return
	case action == "d" && s.Type == elicitation.TypeChoices:
		value, err := s.Check(picked)
		if err != nil {
			toast("This " + err.Error() + ".")
			return
		}
		toast("")
		m.recordAnswer(ctx, c, card, item, f, value, after, log)
		return
	case action != "a" || len(parts) != 4:
		toast("")
		return
	}
	i, err := strconv.Atoi(parts[3])
	if err != nil || i < 0 || i >= len(s.buttons) {
		toast("")
		return
	}
	toast("")
	choice := s.buttons[i].Value
	switch s.Type {
	case elicitation.TypeChoices:
		if at := slices.Index(picked, choice); at >= 0 {
			picked = slices.Delete(picked, at, at+1)
		} else {
			picked = append(picked, choice)
		}
		raw, _ := json.Marshal(picked)
		card.Picked = string(raw)
		m.saveCard(card, log)
		if err := c.EditMessageReplyMarkup(ctx, card.ChatID, card.MessageID, f.keyboard(card, picked)); err != nil {
			log.Warn("telegram keyboard update failed", "error", err)
		}
	case elicitation.TypeBoolean:
		m.recordAnswer(ctx, c, card, item, f, choice == "true", after, log)
	default:
		m.recordAnswer(ctx, c, card, item, f, choice, after, log)
	}
}

// textAnswer takes the owner's message as the answer to the card's current
// step. The caller holds cardMu.
func (m *Manager) textAnswer(ctx context.Context, c *Client, card *store.TelegramCard, item attention.Item, f *form, text string, files bool, log *slog.Logger) {
	s := f.steps[card.Step]
	var value any = text
	var err error
	switch {
	case files:
		err = errors.New("can only be text, not a file")
	case s.Type == elicitation.TypeNumber || s.Type == elicitation.TypeInteger:
		if number, perr := strconv.ParseFloat(text, 64); perr == nil {
			value = number
		}
	}
	if err == nil {
		value, err = s.Check(value)
	}
	if err != nil {
		log.Info("telegram answer refused", "field", s.Name, "error", err)
		sent, serr := c.sendParts(ctx, card.ChatID, card.TopicID, "The answer "+err.Error()+".\n\n"+s.hint(card.TopicID == 0), nil)
		if serr != nil {
			log.Warn("telegram reply failed", "error", serr)
		}
		m.noteCardMessages(card, sent, log)
		return
	}
	m.recordAnswer(ctx, c, card, item, f, value, card.Step+1, log)
}

// recordAnswer saves the answer to the current step (nil for none) and goes on
// to step next, or answers the request after the last one. The caller holds
// cardMu.
func (m *Manager) recordAnswer(ctx context.Context, c *Client, card *store.TelegramCard, item attention.Item, f *form, value any, next int, log *slog.Logger) {
	content := map[string]any{}
	_ = json.Unmarshal([]byte(card.Answers), &content)
	s := f.steps[card.Step]
	if value != nil {
		content[s.Name] = value
	}
	log.Info("telegram card step answered", "field", s.Name, "given", value != nil)
	outcome := s.shown(value)
	switch {
	case value == nil && next == card.Step+1 && s.Other != "" && s.Type == elicitation.TypeChoice:
		outcome = "Other"
	case value == nil:
		outcome = "Skipped"
	case outcome == "":
		outcome = "(none)"
	}
	if next >= len(f.steps) {
		answer := elicitation.Answer{Action: elicitation.ActionAccept, Content: content}
		if s.unnamed && f.request != nil {
			answer.Content = nil
		}
		m.submit(ctx, c, card, item, f, answer, outcome, log)
		return
	}
	m.markStep(ctx, c, card, f, "→ "+outcome, log)
	raw, err := json.Marshal(content)
	if err != nil {
		log.Error("telegram card answers not encoded", "error", err)
		return
	}
	card.Answers, card.Picked, card.Step = string(raw), "[]", next
	sent, err := m.sendStep(ctx, c, card, f)
	if err != nil {
		log.Warn("telegram question send failed", "step", next, "error", err)
	}
	m.noteCardMessages(card, sent, log)
	m.saveCard(card, log)
}

// submit answers the request. The caller holds cardMu.
func (m *Manager) submit(ctx context.Context, c *Client, card *store.TelegramCard, item attention.Item, f *form, answer elicitation.Answer, outcome string, log *slog.Logger) {
	// Closed first: the owner needs no note that their own answer closed it.
	card.Closed = true
	m.saveCard(card, log)
	var err error
	if f.request == nil {
		option, _ := answer.Content[f.steps[0].Name].(string)
		err = m.opts.Approve(item, option)
	} else {
		err = m.opts.Answer(item, answer)
	}
	note := "→ " + outcome
	if err != nil {
		log.Warn("telegram answer not accepted", "action", answer.Action, "error", err)
		note = "Not sent: " + err.Error()
	} else {
		log.Info("telegram card answered", "action", answer.Action, "fields", len(answer.Content))
	}
	marked := m.markStep(ctx, c, card, f, note, log)
	if err == nil && (marked || len(f.steps) == 1) {
		return
	}
	if err == nil {
		note = "Answers sent."
	} else {
		note += ". If the request is still open, answer it in Tandem."
	}
	if _, err := c.SendMessage(ctx, card.ChatID, card.TopicID, note, nil); err != nil {
		log.Warn("telegram reply failed", "error", err)
	}
}

// markStep notes on the current step's message what became of it and removes
// its buttons. It reports whether the note is visible.
func (m *Manager) markStep(ctx context.Context, c *Client, card *store.TelegramCard, f *form, note string, log *slog.Logger) bool {
	if card.MessageID == 0 {
		return false
	}
	note = truncate(note, noteLimit)
	if f != nil && card.Step < len(f.steps) {
		// A longer prompt was split, and only its last part can be edited.
		if text := f.prompt(card.Step, card.TopicID == 0); len(splitText(text, textLimit)) == 1 {
			err := c.EditMessageText(ctx, card.ChatID, card.MessageID, truncate(text, textLimit-noteLimit-2)+"\n\n"+note, nil)
			if err == nil {
				return true
			}
			log.Warn("telegram answered question update failed", "error", err)
		}
	}
	if err := c.EditMessageReplyMarkup(ctx, card.ChatID, card.MessageID, nil); err != nil {
		log.Debug("telegram closed card keyboard removal failed", "error", err)
	}
	return false
}

func (m *Manager) saveCard(card *store.TelegramCard, log *slog.Logger) {
	if err := m.opts.Store.UpdateTelegramCard(*card); err != nil {
		log.Error("telegram card update failed", "error", err)
	}
}
