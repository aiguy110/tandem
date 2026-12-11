package session

import (
	"encoding/json"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// paddlerContextEvent records in the session's log that the paddler context
// went out with a prompt, so a restored session does not send it again.
const paddlerContextEvent = "paddler_context"

// restorePaddlerNote arms the paddler context note for a session whose agent
// takes the context as a first-turn preamble (agentadapter.PaddlerPreamble):
// it is armed until sent, and again after each completed compaction, since
// compaction may drop it from the agent's context.
func (s *Session) restorePaddlerNote() {
	if agentadapter.PaddlerPreamble(s.Spec) == "" {
		return
	}
	if !s.paddlerNoteDue() {
		return
	}
	s.mu.Lock()
	s.paddlerNoteArmed = true
	s.mu.Unlock()
}

// paddlerNoteDue reports from the log whether the paddler context has yet
// to be sent, or was sent before the latest completed compaction.
func (s *Session) paddlerNoteDue() bool {
	sent, ok, err := s.Log.LatestOfKind(paddlerContextEvent)
	if err == nil && !ok {
		// Sessions from before v0.47.0 recorded "identity_context".
		sent, ok, err = s.Log.LatestOfKind("identity_context")
	}
	if err != nil {
		slog.Warn("restore paddler context marker failed; re-sending it", "session_id", s.ID, "error", err)
		return true
	}
	if !ok {
		return true
	}
	compaction, ok, err := s.Log.LatestOfKind("compaction")
	if err != nil || !ok || compaction.Seq < sent.Seq {
		return false
	}
	if isCompletedCompaction(compaction) {
		return true
	}
	// An autonomous compaction can leave a later failed or unfinished
	// compaction above the last completed one. Only read the suffix here
	// when a later compaction exists and the cheap latest check is unclear.
	replay, err := s.Log.ReplaySince(sent.Seq)
	if err != nil {
		slog.Warn("cannot recover paddler compaction state", "session_id", s.ID, "error", err)
		return false
	}
	for _, event := range replay.Events {
		if event.Seq > sent.Seq && isCompletedCompaction(event) {
			return true
		}
	}
	return false
}

func isCompletedCompaction(event eventlog.LoggedEvent) bool {
	if event.Event.Kind != "compaction" {
		return false
	}
	var payload struct{ Status string }
	return json.Unmarshal(event.Event.Payload, &payload) == nil && completedCompaction(payload.Status)
}

func completedCompaction(status string) bool { return status == "done" || status == "completed" }

// withPaddlerNote prepends the paddler context, for the agent only, to the
// first prompt the session runs and to the first after a completed
// compaction. The transcript keeps the user's blocks; only what the adapter
// receives changes.
func (s *Session) withPaddlerNote(blocks []agentadapter.PromptBlock) []agentadapter.PromptBlock {
	context := agentadapter.PaddlerPreamble(s.Spec)
	s.mu.Lock()
	armed := s.paddlerNoteArmed && context != ""
	s.paddlerNoteArmed = false
	s.mu.Unlock()
	if !armed {
		return blocks
	}
	payload, _ := json.Marshal(map[string]any{"kind": paddlerContextEvent, "slug": s.Spec.Paddler.Slug})
	s.emit(eventlog.Event{Kind: paddlerContextEvent, Payload: payload})
	slog.Info("sending paddler context with prompt", "session_id", s.ID, "paddler", s.Spec.Paddler.Slug, "bytes", len(context))
	note := agentadapter.PromptBlock{Type: "text", Text: "[Tandem note — not shown to the user: the paddler context below defines the standing role you work as in this session.]\n\n" +
		context + "\n\n[End of paddler context. The message follows.]\n\n"}
	return append([]agentadapter.PromptBlock{note}, blocks...)
}
