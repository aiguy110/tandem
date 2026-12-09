package session

import (
	"encoding/json"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// identityContextEvent records in the session's log that the identity context
// went out with a prompt, so a restored session does not send it again.
const identityContextEvent = "identity_context"

// restoreIdentityNote arms the identity context note for a session whose agent
// takes the context as a first-turn preamble (agentadapter.IdentityPreamble):
// it is armed until sent, and again after each completed compaction, since
// compaction may drop it from the agent's context.
func (s *Session) restoreIdentityNote() {
	if agentadapter.IdentityPreamble(s.Spec) == "" {
		return
	}
	if !s.identityNoteDue() {
		return
	}
	s.mu.Lock()
	s.identityNoteArmed = true
	s.mu.Unlock()
}

// identityNoteDue reports from the log whether the identity context has yet
// to be sent, or was sent before the latest completed compaction.
func (s *Session) identityNoteDue() bool {
	sent, ok, err := s.Log.LatestOfKind(identityContextEvent)
	if err != nil {
		slog.Warn("restore identity context marker failed; re-sending it", "session_id", s.ID, "error", err)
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
		slog.Warn("cannot recover identity compaction state", "session_id", s.ID, "error", err)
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

// withIdentityNote prepends the identity context, for the agent only, to the
// first prompt the session runs and to the first after a completed
// compaction. The transcript keeps the user's blocks; only what the adapter
// receives changes.
func (s *Session) withIdentityNote(blocks []agentadapter.PromptBlock) []agentadapter.PromptBlock {
	context := agentadapter.IdentityPreamble(s.Spec)
	s.mu.Lock()
	armed := s.identityNoteArmed && context != ""
	s.identityNoteArmed = false
	s.mu.Unlock()
	if !armed {
		return blocks
	}
	payload, _ := json.Marshal(map[string]any{"kind": identityContextEvent, "slug": s.Spec.Identity.Slug})
	s.emit(eventlog.Event{Kind: identityContextEvent, Payload: payload})
	slog.Info("sending identity context with prompt", "session_id", s.ID, "identity", s.Spec.Identity.Slug, "bytes", len(context))
	note := agentadapter.PromptBlock{Type: "text", Text: "[Tandem note — not shown to the user: the identity context below defines the standing role you work as in this session.]\n\n" +
		context + "\n\n[End of identity context. The message follows.]\n\n"}
	return append([]agentadapter.PromptBlock{note}, blocks...)
}
