package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// maxNotes is how many injected notes a paddler keeps.
	maxNotes = 10
	// maxNoteLen bounds one injected note.
	maxNoteLen  = 500
	quietFooter = "Reply " + session.QuietReply + " if nothing needs doing."
)

var errBeforeTurn = errors.New("paddler inbox turn could not start")

// HandlesInboxKind reports whether ConsumeInboxItem presents this kind.
func HandlesInboxKind(kind string) bool {
	switch kind {
	case InboxTriggerFired, InboxIntentFired, KindTimerFired, KindScriptReported:
		return true
	}
	return false
}

// ConsumeInboxItem presents a non-message inbox item to the paddler session
// for its lane as one prompt. A turn whose final reply is exactly NO_REPLY is
// quiet. Only failures known to precede the turn are retried.
func (s *Service) ConsumeInboxItem(ctx context.Context, item store.PaddlerInboxItem) (bool, error) {
	text, chain, err := inboxPrompt(item)
	if err != nil {
		slog.Warn("paddler inbox item unreadable", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "error", err)
		return false, err
	}
	if claimed, err := s.opts.Store.PaddlerInboxClaimed(item); err != nil || !claimed || ctx.Err() != nil {
		return true, errBeforeTurn
	}
	sess, err := s.opts.Paddlers.SessionFor(ctx, item.Slug, item.Lane)
	if err != nil || sess == nil {
		return true, errBeforeTurn
	}
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: text}}
	marker := map[string]any{"source": item.Kind, "eventId": item.ID}
	receipt, err := sess.EnqueuePromptWithStart(ctx, blocks, promptEvent(text, blocks, marker), func(promptID string) error {
		return s.startInboxTurn(ctx, item, sess, promptID, chain)
	})
	if err != nil {
		return true, errBeforeTurn
	}
	slog.Info("paddler inbox item queued as a prompt", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "session_id", sess.ID, "prompt_id", receipt.ID)
	if _, err := receipt.Wait(ctx); err != nil {
		if errors.Is(err, errBeforeTurn) || ctx.Err() != nil {
			return true, errBeforeTurn
		}
		return false, errors.New("paddler inbox prompt did not complete")
	}
	return false, nil
}

func (s *Service) startInboxTurn(ctx context.Context, item store.PaddlerInboxItem, sess *session.Session, promptID string, chain []string) error {
	// The claim can be superseded while the session wakes or another prompt
	// runs ahead. Never present it to a rotated session or a paused paddler.
	canStart := func() bool {
		if ctx.Err() != nil || sess.ControlMode() != "transcript" {
			return false
		}
		if current, ok := s.opts.Paddlers.PaddlerOfSession(sess.ID); !ok || current != item.Slug {
			return false
		}
		claimed, err := s.opts.Store.PaddlerInboxClaimed(item)
		return err == nil && claimed
	}
	if !canStart() {
		return errBeforeTurn
	}
	if sess.Dormant() {
		if err := sess.Wake(ctx); err != nil || !canStart() {
			return errBeforeTurn
		}
	}
	sess.ArmQuietTurn(promptID)
	s.startChain(sess.ID, promptID, chain)
	return nil
}

// promptEvent records an orchestration prompt in the transcript as a user
// message marked with its source.
func promptEvent(text string, blocks []agentadapter.PromptBlock, marker map[string]any) func(string) eventlog.Event {
	return func(string) eventlog.Event {
		payload, _ := json.Marshal(map[string]any{"kind": "user_message", "text": text, "blocks": blocks, "orchestration": marker})
		return eventlog.Event{Kind: "user_message", Payload: payload}
	}
}

// inboxPrompt renders an item as a short header naming its kind and source,
// its event summaries, any instructions, and the quiet footer.
func inboxPrompt(item store.PaddlerInboxItem) (string, []string, error) {
	var b strings.Builder
	var chain []string
	switch item.Kind {
	case InboxTriggerFired, InboxIntentFired:
		var f Fired
		if err := json.Unmarshal([]byte(item.Payload), &f); err != nil {
			return "", nil, err
		}
		if item.Kind == InboxTriggerFired {
			fmt.Fprintf(&b, "[Tandem trigger_fired — trigger %s matched %d event(s):]\n", quote(f.Name), f.Total)
		} else {
			fmt.Fprintf(&b, "[Tandem intent_fired — your standing intent %s matched:]\n", quote(f.Name))
		}
		b.WriteString(renderSummaries(f.Summaries, f.Total))
		if f.Prompt != "" {
			b.WriteString("\n" + f.Prompt + "\n")
		}
		chain = f.Chain
	case KindTimerFired, KindScriptReported:
		var ev Event
		if err := json.Unmarshal([]byte(item.Payload), &ev); err != nil {
			return "", nil, err
		}
		if item.Kind == KindTimerFired {
			if name, ok := strings.CutPrefix(ev.Fields["timerId"], schedulePrefix); ok {
				fmt.Fprintf(&b, "[Tandem timer_fired — your paddler.md wake schedule %s is due.]\nNote: %s\n", quote(name), ev.Text)
			} else {
				fmt.Fprintf(&b, "[Tandem timer_fired — a timer you set is due.]\nNote: %s\n", ev.Text)
			}
		} else {
			fmt.Fprintf(&b, "[Tandem script_reported — %s]\n", ev.summary(item.Slug))
			if ev.Detail != "" {
				b.WriteString("\n" + ev.Detail + "\n")
			}
		}
		chain = ev.Chain
	default:
		return "", nil, fmt.Errorf("orchestration does not present %s inbox items", item.Kind)
	}
	b.WriteString("\n" + quietFooter)
	return b.String(), chain, nil
}

// intentNote is the injected note text for an intent match.
func intentNote(description, summary string) string {
	return clip("Standing intent "+quote(oneLine(description))+" matched: "+summary, maxNoteLen)
}

// promptNotes hands a paddler session its paddler's pending injected notes, consuming
// them. It runs on the session's prompt-queue goroutine before every prompt.
func (s *Service) promptNotes(sess *session.Session) string {
	slug, err := s.opts.Store.PaddlerSlugForSession(sess.ID)
	if err != nil {
		slog.Warn("intent note lookup failed", "session_id", sess.ID, "error", err)
		return ""
	}
	if slug == "" {
		return ""
	}
	notes, err := s.opts.Store.TakeOrchestrationNotes(slug)
	if err != nil {
		slog.Warn("intent notes not taken", "session_id", sess.ID, "paddler", slug, "error", err)
		return ""
	}
	if len(notes) == 0 {
		return ""
	}
	ids := make([]string, 0, len(notes))
	var b strings.Builder
	b.WriteString("[Tandem note — not shown to the user: your standing intents matched these events since your last prompt. Act on them only if they matter now.]\n")
	for _, n := range notes {
		ids = append(ids, n.IntentID)
		b.WriteString("- " + n.Text + "\n")
	}
	b.WriteString("[End of intent notes. The message follows.]\n\n")
	payload, _ := json.Marshal(map[string]any{"kind": "intent_notes", "count": len(notes), "intentIds": ids})
	sess.PushEvent(eventlog.Event{Kind: "intent_notes", Payload: payload})
	slog.Info("intent notes sent with prompt", "session_id", sess.ID, "paddler", slug, "count", len(notes))
	return b.String()
}
