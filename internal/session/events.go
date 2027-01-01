package session

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/wire"
)

// Record appends an event the daemon made, best effort like PushEvent.
func (s *Session) Record(payload wire.Event) {
	ev, err := eventlog.Encode(payload)
	if err != nil {
		slog.Error("session event not recorded", "session_id", s.ID, "error", err)
		return
	}
	s.emit(ev)
}

// userMessage is the event of a prompt the user typed.
func userMessage(blocks []agentadapter.PromptBlock) agentadapter.UserMessageEvent {
	text := ""
	for _, block := range blocks {
		if block.Type == "text" {
			text += block.Text
		}
	}
	return agentadapter.UserMessageEvent{Text: text, Blocks: blocks}
}

// asideStartedEvent opens an aside: a question answered by a fork of the
// session.
type asideStartedEvent struct {
	AsideID  string `json:"asideId"`
	Question string `json:"question"`
}

func (asideStartedEvent) EventKind() string { return "aside_started" }

type asideCompletedEvent struct {
	AsideID    string `json:"asideId"`
	StopReason string `json:"stopReason" ts:"optional"`
	Error      string `json:"error,omitempty"`
}

func (asideCompletedEvent) EventKind() string { return "aside_completed" }

// promptQueueEvent follows a prompt through the queue. A prompt that starts at
// once is never queued.
//
//wire:tags prompt_queued prompt_started prompt_removed
type promptQueueEvent struct {
	kind     string
	PromptID string                     `json:"promptId"`
	Blocks   []agentadapter.PromptBlock `json:"blocks" ts:"nonnull"`
	QueuedAt time.Time                  `json:"queuedAt"`
	// Place in the queue, from 1; 0 once the prompt left it.
	Position int `json:"position"`
	// Only on prompt_queued; see QueuedPrompt.
	Event json.RawMessage `json:"event,omitempty" ts:"Extract<SessionEvent, { kind: 'agent_message' | 'user_message' }>"`
}

func (e promptQueueEvent) EventKind() string { return e.kind }

// What drives a session: Tandem's transcript, the agent's own terminal UI, or
// neither while one replaces the other.
//
//ts:name ControlMode
const (
	ControlTranscript = "transcript"
	ControlSwitching  = "switching"
	ControlTerminal   = "terminal"
)

// controlStateEvent says what drives the session.
type controlStateEvent struct {
	Mode string `json:"mode" ts:"ControlMode"`
}

func (controlStateEvent) EventKind() string { return "control_state" }

// paddlerContextEvent records that the paddler context went out with a prompt,
// so a restored session does not send it again.
type paddlerContextEvent struct {
	Slug string `json:"slug"`
}

const paddlerContextKind = "paddler_context"

func (paddlerContextEvent) EventKind() string { return paddlerContextKind }
