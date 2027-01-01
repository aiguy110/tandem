package session

import (
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// QuietReply is the whole final reply with which an eligible turn declares it
// has nothing for the user (docs/orchestration.md, "Inbox and quiet runs").
const QuietReply = "NO_REPLY"

// quietTextLimit bounds the final-reply text kept while a quiet-eligible turn
// runs; anything longer cannot be QuietReply.
const quietTextLimit = 64

// quietTurn follows the final assistant reply of the running prompt turn.
type quietTurn struct {
	promptID string
	eligible bool
	// working is set once the turn has reported "working". An idle status
	// before that belongs to a harness that was just woken, not to this turn.
	working  bool
	text     []byte
	overflow bool
}

// beginQuietTurn resets quiet tracking for the prompt about to start.
func (s *Session) beginQuietTurn(promptID string) {
	s.mu.Lock()
	s.quiet = quietTurn{promptID: promptID}
	s.mu.Unlock()
}

// ArmQuietTurn makes the starting prompt's turn quiet if its final reply is
// exactly QuietReply: the turn's closing idle status then carries
// "quiet": true, which clients take as no completed-turn notification and no
// unread marker. Call it from the prompt's beforeStart hook; it reports
// false when promptID is not the prompt being started.
func (s *Session) ArmQuietTurn(promptID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quiet.promptID != promptID {
		return false
	}
	s.quiet.eligible = true
	return true
}

// observeQuietLocked follows a quiet-eligible turn's final reply and returns
// the event to append, marked quiet if it is the turn's closing idle status
// after exactly QuietReply. Called with s.mu held.
func (s *Session) observeQuietLocked(ev eventlog.Event, kind, status, text, parentID string) eventlog.Event {
	if !s.quiet.eligible {
		return ev
	}
	switch kind {
	case "message_chunk":
		if parentID != "" {
			return ev
		}
		if len(s.quiet.text)+len(text) > quietTextLimit {
			s.quiet.overflow = true
			return ev
		}
		s.quiet.text = append(s.quiet.text, text...)
	case "tool_call":
		// Only the reply after the last tool call is the final reply.
		s.quiet.text, s.quiet.overflow = s.quiet.text[:0], false
	case "status":
		if status == string(Working) {
			s.quiet.working = true
		}
		if status != string(Idle) && status != string(Error) {
			return ev
		}
		if status == string(Idle) && !s.quiet.working {
			slog.Debug("idle status before the quiet-eligible turn started", "session_id", s.ID, "prompt_id", s.quiet.promptID)
			return ev
		}
		quiet := status == string(Idle) && !s.quiet.overflow && strings.TrimSpace(string(s.quiet.text)) == QuietReply
		promptID := s.quiet.promptID
		s.quiet = quietTurn{}
		if !quiet {
			return ev
		}
		var payload agentadapter.StatusEvent
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			slog.Error("quiet turn end not marked", "session_id", s.ID, "prompt_id", promptID, "error", err)
			return ev
		}
		payload.Quiet, payload.PromptID = true, promptID
		marked, err := eventlog.Encode(payload)
		if err != nil {
			slog.Error("quiet turn end not marked", "session_id", s.ID, "prompt_id", promptID, "error", err)
			return ev
		}
		ev = marked
		slog.Info("agent turn ended quietly", "session_id", s.ID, "prompt_id", promptID)
	}
	return ev
}

// PromptNoteSource returns an agent-only note for the prompt about to be sent,
// or "". It runs on the prompt-queue goroutine just before every prompt.
type PromptNoteSource func(*Session) string

// AddPromptNoteSource adds a source of agent-only notes that ride along with
// this session's prompts: orchestration's injected intent notes and the
// reminder of open attention requests.
func (s *Session) AddPromptNoteSource(source PromptNoteSource) {
	s.mu.Lock()
	s.promptNotes = append(s.promptNotes, source)
	s.mu.Unlock()
}

// withPromptNotes prepends the sources' notes, for the agent only. The
// transcript keeps the user's blocks. A slash command must stay first for the
// harness to see it, so its notes wait for the next prompt.
func (s *Session) withPromptNotes(blocks []agentadapter.PromptBlock) []agentadapter.PromptBlock {
	if len(blocks) > 0 && blocks[0].Type == "text" && strings.HasPrefix(blocks[0].Text, "/") {
		return blocks
	}
	s.mu.RLock()
	sources := s.promptNotes
	s.mu.RUnlock()
	var notes []agentadapter.PromptBlock
	for _, source := range sources {
		if note := source(s); note != "" {
			notes = append(notes, agentadapter.PromptBlock{Type: "text", Text: note})
		}
	}
	if len(notes) == 0 {
		return blocks
	}
	return append(notes, blocks...)
}
