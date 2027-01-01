package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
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
	case InboxTriggerFired, InboxIntentFired, KindTimerFired, KindScriptReported, store.QuickSendKind:
		return true
	}
	return false
}

// quickSendNote tells the paddler, and not the user, where a quick-send
// message came from: the user is not necessarily looking at its session.
const quickSendNote = "[Tandem note — not shown to the user: the user sent this message with Tandem's quick send, " +
	"from elsewhere in the Tandem UI. They may not be watching this session; if you need them, ask for their attention " +
	"(e.g. the tandem-control `request_attention` tool) rather than only replying here.]"

// quickSendPayload is a quick-send inbox item's event payload.
type quickSendPayload struct {
	Text        string            `json:"text"`
	Attachments []StagedFile      `json:"attachments,omitempty"`
	Session     *SessionOverrides `json:"session,omitempty"`
}

// QuickSend queues text and attached files from the user in paddler slug's
// inbox under the browser-chosen id. A repeated id is a no-op (inserted is
// false). Files are staged on disk until the item settles. Quick sends are
// not bus events: no trigger or intent matches them. With overrides, the
// message starts a session of its own with those settings.
func (s *Service) QuickSend(slug, id, text string, files []QuickSendAttachment, overrides *SessionOverrides) (inserted bool, err error) {
	if !slugPattern.MatchString(slug) {
		return false, ErrPaddlerUnavailable
	}
	var attached []StagedFile
	staged := false
	if len(files) > 0 {
		// A resend after a lost ack finds its uploads already moved into the
		// admitted item's staging, or removed once it settled.
		if state, err := s.opts.Store.QuickSendState(id); err != nil {
			return false, err
		} else if state != "" {
			slog.Info("quick send duplicate with attachments ignored", "event_id", id, "paddler", slug, "state", state)
			return false, nil
		}
		if attached, staged, err = s.stageQuickSend(id, files); err != nil {
			slog.Warn("quick-send attachments not staged", "event_id", id, "paddler", slug, "files", len(files), "error", err)
			return false, err
		}
	}
	inserted, err = s.QuickSendStaged(slug, id, text, attached, overrides)
	if staged && (err != nil || !inserted) {
		// Only a newly admitted item owns the files this call staged.
		s.removeStaging(id)
	}
	return inserted, err
}

// QuickSendStaged is QuickSend with files that StageQuickSend staged under id.
// They stay staged when it fails.
func (s *Service) QuickSendStaged(slug, id, text string, files []StagedFile, overrides *SessionOverrides) (inserted bool, err error) {
	payload, _ := json.Marshal(quickSendPayload{Text: text, Attachments: files, Session: overrides})
	inserted, err = s.opts.Store.AdmitPaddlerEvent(store.PaddlerInboxItem{ID: id, Slug: slug, Kind: store.QuickSendKind, Payload: string(payload)})
	if errors.Is(err, store.ErrPaddlerInboxGone) {
		return false, ErrPaddlerUnavailable
	}
	if err != nil {
		return false, err
	}
	slog.Info("quick send queued", "event_id", id, "paddler", slug, "inserted", inserted, "bytes", len(text), "attachments", len(files), "own_settings", overrides != nil)
	if inserted && s.opts.InboxWake != nil {
		s.opts.InboxWake()
	}
	return inserted, nil
}

// ConsumeInboxItem presents a non-message inbox item to the paddler session
// for its lane as one prompt. A turn whose final reply is exactly NO_REPLY is
// quiet. Only failures known to precede the turn are retried.
func (s *Service) ConsumeInboxItem(ctx context.Context, item store.PaddlerInboxItem) (retry bool, err error) {
	quick := item.Kind == store.QuickSendKind
	if quick {
		defer func() {
			if !retry {
				s.removeStaging(item.ID)
			}
		}()
	}
	var text string
	var chain []string
	var files []StagedFile
	var overrides *SessionOverrides
	if quick {
		var p quickSendPayload
		if err = json.Unmarshal([]byte(item.Payload), &p); err == nil && strings.TrimSpace(p.Text) == "" && len(p.Attachments) == 0 {
			err = errors.New("quick send is empty")
		}
		text, files, overrides = p.Text, p.Attachments, p.Session
	} else {
		text, chain, err = inboxPrompt(item)
	}
	if err != nil {
		slog.Warn("paddler inbox item unreadable", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "error", err)
		return false, err
	}
	if claimed, err := s.opts.Store.PaddlerInboxClaimed(item); err != nil || !claimed || ctx.Err() != nil {
		return true, errBeforeTurn
	}
	source := inboxSource(item)
	var sess *session.Session
	if overrides != nil {
		sess, err = s.opts.Paddlers.SessionWith(lineage.With(ctx, source), item.Slug, item.Lane, *overrides)
	} else {
		sess, err = s.opts.Paddlers.SessionFor(lineage.With(ctx, source), item.Slug, item.Lane)
	}
	if err != nil || sess == nil {
		slog.Warn("no paddler session for inbox item", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "own_settings", overrides != nil, "error", err)
		return true, errBeforeTurn
	}
	if err := s.opts.Store.SetPaddlerInboxSession(item, sess.ID); err != nil {
		slog.Warn("paddler inbox session not recorded", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "session_id", sess.ID, "error", err)
	}
	var blocks []agentadapter.PromptBlock
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, agentadapter.PromptBlock{Type: "text", Text: text})
	}
	if quick && len(blocks) > 0 && s.opts.ResolvePromptSpawns != nil {
		// Spawn references resolve at delivery, once the session that
		// receives them (and is linked to the new agents) is known.
		resolved, rollback, err := s.opts.ResolvePromptSpawns(ctx, sess, blocks)
		if err != nil {
			slog.Warn("quick-send spawn references failed", "event_id", item.ID, "paddler", item.Slug, "session_id", sess.ID, "error", err)
			if ctx.Err() != nil {
				return true, errBeforeTurn
			}
			return false, err
		}
		if rollback != nil {
			// A retried item spawns again, so agents of an attempt that
			// never reached the agent are closed.
			defer func() {
				if retry {
					slog.Info("closing agents spawned for a quick send that will be retried", "event_id", item.ID, "session_id", sess.ID)
					rollback()
				}
			}()
		}
		blocks, text = resolved, resolved[0].Text
	}
	if len(files) > 0 {
		attached, err := s.quickSendBlocks(item.ID, sess.ID, sess.Capabilities().Image, files)
		if err != nil {
			// Staged files are gone or the workspace refused them; retrying
			// would not change that.
			slog.Warn("quick-send attachments not delivered", "event_id", item.ID, "paddler", item.Slug, "session_id", sess.ID, "error", err)
			return false, err
		}
		blocks = append(blocks, attached...)
	}
	marker := agentadapter.OrchestrationMarker{Source: item.Kind, EventID: item.ID, Lineage: source}
	recorded := promptEvent(text, blocks, marker)
	if quick {
		// The transcript shows what the user wrote. The agent also gets the
		// mention note (linking any @session:/@paddler: it names, as a typed
		// prompt would) and the quick-send note.
		blocks = append(sess.WithSessionMentionNote(blocks), agentadapter.PromptBlock{Type: "text", Text: "\n\n" + quickSendNote})
	}
	receipt, err := sess.EnqueuePromptWithStart(ctx, blocks, recorded, func(promptID string) error {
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
		if errors.Is(err, session.ErrPromptRemoved) {
			return false, store.ErrPaddlerInboxRemoved
		}
		return false, errors.New("paddler inbox prompt did not complete")
	}
	return false, nil
}

func (s *Service) startInboxTurn(ctx context.Context, item store.PaddlerInboxItem, sess *session.Session, promptID string, chain []string) error {
	// The claim can be superseded while the session wakes or another prompt
	// runs ahead. Never present it to a rotated session or a paused paddler.
	canStart := func() bool {
		if ctx.Err() != nil || sess.ControlMode() != session.ControlTranscript {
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
	if item.Kind != store.QuickSendKind {
		// The user asked for something; only bus wakes may end quietly.
		sess.ArmQuietTurn(promptID)
	}
	s.startChain(sess.ID, promptID, chain)
	return nil
}

// promptEvent records an orchestration prompt in the transcript as a user
// message marked with its source.
func promptEvent(text string, blocks []agentadapter.PromptBlock, marker agentadapter.OrchestrationMarker) func(string) wire.Event {
	return func(string) wire.Event {
		return agentadapter.UserMessageEvent{Text: text, Blocks: blocks, Orchestration: &marker}
	}
}

// intentNotesEvent says that notes on matched standing intents went to the
// agent with a prompt.
type intentNotesEvent struct {
	Count     int      `json:"count"`
	IntentIDs []string `json:"intentIds" ts:"nonnull"`
}

func (intentNotesEvent) EventKind() string { return "intent_notes" }

// inboxSource is who asked for the work of an inbox item, for the lineage of
// the session that takes it.
func inboxSource(item store.PaddlerInboxItem) lineage.Source {
	src := lineage.Source{MessageID: item.ID}
	if !strings.HasPrefix(item.Lane, "event:") {
		src.ThreadID = item.Lane
	}
	switch item.Kind {
	case store.QuickSendKind:
		src.Kind = lineage.QuickSend
	case InboxTriggerFired, InboxIntentFired:
		var f Fired
		_ = json.Unmarshal([]byte(item.Payload), &f)
		src.Kind, src.Name = lineage.Trigger, f.Name
		if item.Kind == InboxIntentFired {
			src.Kind = lineage.Intent
		}
	case KindTimerFired, KindScriptReported:
		var ev Event
		_ = json.Unmarshal([]byte(item.Payload), &ev)
		if item.Kind == KindScriptReported {
			src.Kind, src.Name, src.Host = lineage.Script, ev.Fields["script"], ev.Fields["host"]
			break
		}
		src.Kind = lineage.Timer
		if schedule, ok := strings.CutPrefix(ev.Fields["timerId"], schedulePrefix); ok {
			src.Name = schedule
		}
	}
	return src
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
				if ev.Detail != "" {
					b.WriteString(ev.Detail + "\n")
				}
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

// InboxItemSummary is a one-line description of a paddler inbox item for
// the user's view of the inbox; an unreadable payload yields just its kind.
func InboxItemSummary(slug, kind, payload string) string {
	const n = 160
	switch kind {
	case InboxTriggerFired, InboxIntentFired:
		var f Fired
		if json.Unmarshal([]byte(payload), &f) != nil {
			break
		}
		if kind == InboxTriggerFired {
			return clip(fmt.Sprintf("trigger %s matched %d event(s)", quote(f.Name), f.Total), n)
		}
		return clip("intent "+quote(f.Name)+" matched", n)
	case KindTimerFired, KindScriptReported:
		var ev Event
		if json.Unmarshal([]byte(payload), &ev) != nil {
			break
		}
		if kind == KindScriptReported {
			return ev.summary(slug)
		}
		if name, ok := strings.CutPrefix(ev.Fields["timerId"], schedulePrefix); ok {
			return clip("schedule "+quote(name)+": "+oneLine(ev.Text), n)
		}
		return clip("timer: "+oneLine(ev.Text), n)
	case store.QuickSendKind:
		var p quickSendPayload
		if json.Unmarshal([]byte(payload), &p) != nil {
			break
		}
		out := "quick send: " + oneLine(p.Text)
		if len(p.Attachments) > 0 {
			out += fmt.Sprintf(" (+%d file(s))", len(p.Attachments))
		}
		return clip(out, n)
	case KindMessageReceived:
		// A messaging envelope (internal/messaging), decoded loosely here.
		var env struct {
			Kind string `json:"kind"`
			From struct {
				Agent string `json:"agent"`
				Name  string `json:"name"`
			} `json:"from"`
			Body string `json:"body"`
		}
		if json.Unmarshal([]byte(payload), &env) != nil {
			break
		}
		from := env.From.Name
		if from == "" {
			from = env.From.Agent
		}
		return clip(env.Kind+" from "+from+": "+oneLine(env.Body), n)
	}
	return kind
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
	sess.Record(intentNotesEvent{Count: len(notes), IntentIDs: ids})
	slog.Info("intent notes sent with prompt", "session_id", sess.ID, "paddler", slug, "count", len(notes))
	return b.String()
}
