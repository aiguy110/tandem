package attention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

// A request_attention call may carry questions for the user to answer in the
// session's attention panel. The call then blocks until the user submits the
// form or AnswerWait passes; an answer submitted after the call returned is
// delivered to the session as an ordinary user message instead.

const (
	// MaxQuestions bounds the questions one card may ask.
	MaxQuestions = 10
	// MaxOptions bounds a choice question's options.
	MaxOptions = 20
	// QuestionLimit bounds a question's prompt; OptionLimit an option label.
	QuestionLimit = 500
	OptionLimit   = 200
	// AnswerLimit bounds one free-text answer.
	AnswerLimit = 4000

	// DefaultAnswerWait is how long a call with questions blocks when
	// Options.AnswerWait is unset.
	DefaultAnswerWait = 5 * time.Minute

	QuestionChoice = "choice"
	QuestionText   = "text"

	// The result texts the tandem-control MCP returns to the agent.
	UnansweredText = "User didn't answer yet. You will be notified when they do."
	DismissedText  = "The user dismissed the request without answering."
	ReplacedText   = "This request was replaced by a newer request_attention call with the same key before the user answered."
	ExpiredText    = "The request was closed before the user answered."
)

// Question is one input on an attention card: a choice among Options (one,
// or several when Multiple), or free text.
type Question struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Prompt   string   `json:"prompt"`
	Options  []string `json:"options,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
}

// Answer is the user's reply to the question with ID: the chosen options for
// a choice question, Text for a free-text one.
type Answer struct {
	ID      string   `json:"id"`
	Choices []string `json:"choices,omitempty"`
	Text    string   `json:"text,omitempty"`
}

// Outcome is how a blocking request_attention call ended.
type Outcome struct {
	NotificationID string `json:"notificationId"`
	// Status is answered, unanswered (the wait passed), dismissed, replaced
	// or expired.
	Status  string   `json:"status"`
	Answers []Answer `json:"answers,omitempty"`
	// Text is the tool result for the agent.
	Text string `json:"text"`
}

// cardForm is an open card's questions and the call blocked on it, if any.
type cardForm struct {
	title     string
	questions []Question
	// waiter receives the outcome while the raising call still blocks; nil
	// once that call has returned.
	waiter chan Outcome
	// submitting guards against two submits delivering the same answers.
	submitting bool
}

var errNoForm = errors.New("this attention request has no open questions")

// normalizeQuestions validates the agent's questions and assigns missing IDs.
func normalizeQuestions(in []Question) ([]Question, error) {
	if len(in) > MaxQuestions {
		return nil, fmt.Errorf("%w: at most %d questions", errInvalid, MaxQuestions)
	}
	out := make([]Question, 0, len(in))
	seen := make(map[string]bool, len(in))
	for i, q := range in {
		q.Prompt = strings.TrimSpace(q.Prompt)
		if q.Prompt == "" {
			return nil, fmt.Errorf("%w: question %d needs a prompt", errInvalid, i+1)
		}
		if utf8.RuneCountInString(q.Prompt) > QuestionLimit {
			return nil, fmt.Errorf("%w: question %d prompt exceeds %d characters", errInvalid, i+1, QuestionLimit)
		}
		q.ID = strings.TrimSpace(q.ID)
		if q.ID == "" {
			q.ID = fmt.Sprintf("q%d", i+1)
		}
		if seen[q.ID] {
			return nil, fmt.Errorf("%w: duplicate question id %q", errInvalid, q.ID)
		}
		seen[q.ID] = true
		if q.Type == "" {
			if len(q.Options) > 0 {
				q.Type = QuestionChoice
			} else {
				q.Type = QuestionText
			}
		}
		switch q.Type {
		case QuestionText:
			if len(q.Options) > 0 || q.Multiple {
				return nil, fmt.Errorf("%w: text question %q takes no options", errInvalid, q.ID)
			}
		case QuestionChoice:
			if len(q.Options) < 2 || len(q.Options) > MaxOptions {
				return nil, fmt.Errorf("%w: choice question %q needs 2-%d options", errInvalid, q.ID, MaxOptions)
			}
			opts := make(map[string]bool, len(q.Options))
			for j, o := range q.Options {
				o = strings.TrimSpace(o)
				if o == "" || utf8.RuneCountInString(o) > OptionLimit {
					return nil, fmt.Errorf("%w: option %d of question %q must be 1-%d characters", errInvalid, j+1, q.ID, OptionLimit)
				}
				if opts[o] {
					return nil, fmt.Errorf("%w: question %q repeats option %q", errInvalid, q.ID, o)
				}
				opts[o] = true
				q.Options[j] = o
			}
		default:
			return nil, fmt.Errorf("%w: question %q type must be %q or %q", errInvalid, q.ID, QuestionChoice, QuestionText)
		}
		out = append(out, q)
	}
	return out, nil
}

// normalizeAnswers checks answers against the card's questions and returns
// them in question order, one per question (empty when unanswered).
func normalizeAnswers(questions []Question, in []Answer) ([]Answer, error) {
	byID := make(map[string]Answer, len(in))
	for _, a := range in {
		if _, dup := byID[a.ID]; dup {
			return nil, fmt.Errorf("duplicate answer for question %q", a.ID)
		}
		byID[a.ID] = a
	}
	out := make([]Answer, 0, len(questions))
	for _, q := range questions {
		a, ok := byID[q.ID]
		delete(byID, q.ID)
		a.ID = q.ID
		if !ok {
			out = append(out, a)
			continue
		}
		switch q.Type {
		case QuestionText:
			if len(a.Choices) > 0 {
				return nil, fmt.Errorf("question %q takes text, not choices", q.ID)
			}
			a.Text = strings.TrimSpace(a.Text)
			if utf8.RuneCountInString(a.Text) > AnswerLimit {
				return nil, fmt.Errorf("answer to %q exceeds %d characters", q.ID, AnswerLimit)
			}
		case QuestionChoice:
			if a.Text != "" {
				return nil, fmt.Errorf("question %q takes choices, not text", q.ID)
			}
			if len(a.Choices) > 1 && !q.Multiple {
				return nil, fmt.Errorf("question %q takes one choice", q.ID)
			}
			picked := make(map[string]bool, len(a.Choices))
			for _, c := range a.Choices {
				if picked[c] {
					return nil, fmt.Errorf("question %q repeats choice %q", q.ID, c)
				}
				picked[c] = true
			}
			// Keep the options' order, whatever order they were clicked in.
			choices := make([]string, 0, len(a.Choices))
			for _, o := range q.Options {
				if picked[o] {
					choices = append(choices, o)
					delete(picked, o)
				}
			}
			for c := range picked {
				return nil, fmt.Errorf("%q is not an option of question %q", c, q.ID)
			}
			a.Choices = choices
		}
		out = append(out, a)
	}
	for id := range byID {
		return nil, fmt.Errorf("no question %q on this request", id)
	}
	return out, nil
}

// formatAnswers renders the questions and the user's answers as plain text,
// both for a tool result and for a late answer's user message.
func formatAnswers(questions []Question, answers []Answer) string {
	var b strings.Builder
	for i, q := range questions {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("Q: ")
		b.WriteString(q.Prompt)
		if q.Type == QuestionChoice {
			b.WriteString("\n   Options: ")
			b.WriteString(strings.Join(q.Options, " | "))
		}
		b.WriteString("\nA: ")
		var a Answer
		if i < len(answers) {
			a = answers[i]
		}
		switch {
		case len(a.Choices) > 0:
			b.WriteString(strings.Join(a.Choices, ", "))
		case a.Text != "":
			b.WriteString(strings.ReplaceAll(a.Text, "\n", "\n   "))
		default:
			b.WriteString("(no answer)")
		}
	}
	return b.String()
}

func answeredText(questions []Question, answers []Answer) string {
	return "The user answered:\n\n" + formatAnswers(questions, answers)
}

// lateAnswerMessage is the user message carrying answers submitted after the
// raising call stopped waiting.
func lateAnswerMessage(title string, questions []Question, answers []Answer) string {
	return fmt.Sprintf("[Answers to your earlier request_attention %q]\n\n%s", title, formatAnswers(questions, answers))
}

// await blocks the raising call until its card is answered, dismissed,
// replaced or closed, the wait passes, or ctx ends (the call was abandoned).
func (s *Service) await(ctx context.Context, id string, waiter chan Outcome, wait time.Duration) Outcome {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case out := <-waiter:
		return out
	case <-timer.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Outcomes are sent under mu as the form's waiter is cleared, so either
	// this call is still the waiter or its outcome is already buffered.
	if form := s.forms[id]; form != nil && form.waiter == waiter {
		form.waiter = nil
		reason := "timeout"
		if ctx.Err() != nil {
			reason = "call_abandoned"
		}
		slog.Info("attention questions detached; a later answer becomes a user message", "id", id, "reason", reason, "waited", wait)
		return Outcome{NotificationID: id, Status: "unanswered", Text: UnansweredText}
	}
	return <-waiter
}

// signalLocked ends a blocked call on the card, if any.
func (s *Service) signalLocked(id string, out Outcome) {
	form := s.forms[id]
	if form == nil || form.waiter == nil {
		return
	}
	out.NotificationID = id
	form.waiter <- out
	form.waiter = nil
}

// Submit records the user's answers to a card's questions. A call still
// blocked on the card returns them; otherwise they reach the session as a
// user message. The card resolves as answered either way.
func (s *Service) Submit(ctx context.Context, id string, in []Answer) error {
	return s.submit(ctx, id, nil, in)
}

// SubmitCurrent answers the exact form shown by an external channel, not a
// replacement raised under the same key after the user saw it.
func (s *Service) SubmitCurrent(ctx context.Context, shown Item, in []Answer) error {
	return s.submit(ctx, shown.ID, &shown, in)
}

// Replied resolves the exact request shown by an external channel as
// answered, after the channel sent the user's reply to it. A request with
// questions stays open until they are submitted.
func (s *Service) Replied(shown Item) error {
	s.mu.Lock()
	current, ok := s.opts.Feed.Get(shown.ID)
	sessionID, open := s.cards[shown.ID]
	if !ok || !open || s.forms[shown.ID] != nil || !sameRequest(current, shown) {
		s.mu.Unlock()
		return nil
	}
	if err := s.resolveLocked(shown.ID, sessionID, "answered"); err != nil {
		s.mu.Unlock()
		return err
	}
	cleared, _ := s.opts.Feed.Get(shown.ID)
	s.mu.Unlock()
	slog.Info("attention cleared", "session_id", sessionID, "id", shown.ID, "reason", "channel_reply")
	s.cleared(cleared)
	return nil
}

func (s *Service) submit(ctx context.Context, id string, shown *Item, in []Answer) error {
	s.mu.Lock()
	if shown != nil {
		current, ok := s.opts.Feed.Get(id)
		if !ok || current.ResolvedAt != 0 || !sameRequest(current, *shown) {
			s.mu.Unlock()
			return errNoForm
		}
	}
	form := s.forms[id]
	sessionID, open := s.cards[id]
	if form == nil || !open {
		s.mu.Unlock()
		return errNoForm
	}
	if form.submitting {
		s.mu.Unlock()
		return errors.New("these answers are already being sent")
	}
	answers, err := normalizeAnswers(form.questions, in)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if form.waiter != nil {
		s.signalLocked(id, Outcome{Status: "answered", Answers: answers, Text: answeredText(form.questions, answers)})
		err := s.resolveLocked(id, sessionID, "answered")
		s.mu.Unlock()
		slog.Info("attention questions answered", "session_id", sessionID, "id", id, "questions", len(form.questions), "delivery", "tool_result")
		return err
	}
	form.submitting = true
	text := lateAnswerMessage(form.title, form.questions, answers)
	s.mu.Unlock()

	var deliverErr error
	if s.opts.Deliver == nil {
		deliverErr = errors.New("late answers cannot be delivered on this host")
	} else {
		deliverErr = s.opts.Deliver(ctx, sessionID, text)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	form.submitting = false
	if deliverErr != nil {
		slog.Warn("attention answer delivery failed", "session_id", sessionID, "id", id, "error", deliverErr)
		return fmt.Errorf("send answers to the session: %w", deliverErr)
	}
	slog.Info("attention questions answered", "session_id", sessionID, "id", id, "questions", len(form.questions), "delivery", "user_message")
	if s.forms[id] != form {
		// The agent replaced or closed the card meanwhile; the answers were
		// still delivered.
		return nil
	}
	return s.resolveLocked(id, sessionID, "answered")
}

// questionsOf reads the questions saved in a card's details.
func questionsOf(item Item) []Question {
	var d struct {
		Questions []Question `json:"questions"`
	}
	if len(item.Details) == 0 || json.Unmarshal(item.Details, &d) != nil {
		return nil
	}
	return d.Questions
}
