package turntriage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// EventSource walks a session's events backwards.
type EventSource interface {
	EventsBefore(sessionID string, seq int64, kinds []string, visit func(store.StoredEvent) bool) error
}

// ReadTurn collects the turn that ended at seq: the agent's final reply (the
// text after its last tool call) and the message that led to it. FinalReply is
// empty when the turn ended without one, or with only session.QuietReply;
// PreviousEnd is then set unless a user's message started the turn.
func ReadTurn(events EventSource, sessionID string, seq int64) (Turn, error) {
	var turn Turn
	var chunks []string // newest first
	var decodeErr error
	pastReply := false
	silent := func() bool {
		for _, chunk := range slices.Backward(chunks) {
			turn.FinalReply += chunk
		}
		chunks = nil
		turn.FinalReply = strings.TrimSpace(turn.FinalReply)
		return strings.TrimSpace(strings.ReplaceAll(turn.FinalReply, session.QuietReply, "")) == ""
	}
	err := events.EventsBefore(sessionID, seq, []string{"message_chunk", "tool_call", "user_message", "status"}, func(ev store.StoredEvent) bool {
		switch ev.Kind {
		case "message_chunk":
			var p struct{ Text, ParentID, ParentToolCallID string }
			if decodeErr = json.Unmarshal([]byte(ev.Payload), &p); decodeErr != nil {
				return false
			}
			if !pastReply && p.ParentID == "" && p.ParentToolCallID == "" { // not a subagent's text
				chunks = append(chunks, p.Text)
			}
			return true
		case "tool_call":
			// Text before this is not the final reply. Only a silent turn
			// needs its start.
			if !pastReply {
				pastReply = true
				return silent()
			}
			return true
		case "status":
			// The previous turn's end; a turn also passes through working
			// and blocked.
			var p struct{ Status session.Status }
			if decodeErr = json.Unmarshal([]byte(ev.Payload), &p); decodeErr != nil {
				return false
			}
			if p.Status == session.Idle {
				turn.PreviousEnd = ev.Seq
			}
			return p.Status != session.Idle && p.Status != session.Error
		default:
			return false
		}
	})
	if err == nil {
		err = decodeErr
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read final reply: %w", err)
	}
	if silent() {
		return Turn{PreviousEnd: turn.PreviousEnd}, nil
	}
	err = events.EventsBefore(sessionID, seq, []string{"user_message", "agent_message"}, func(ev store.StoredEvent) bool {
		text, ok := messageText(ev)
		turn.UserMessage = text
		return !ok
	})
	if err != nil {
		return Turn{}, fmt.Errorf("read user message: %w", err)
	}
	err = events.EventsBefore(sessionID, seq, []string{"prompt_started", "agent_message", "status"}, func(ev store.StoredEvent) bool {
		var p struct {
			PromptID  string
			Direction string
			Status    string
			Envelope  struct {
				To struct{ Agent string }
			}
		}
		if decodeErr = json.Unmarshal([]byte(ev.Payload), &p); decodeErr != nil {
			return false
		}
		switch ev.Kind {
		case "prompt_started":
			turn.PromptID = p.PromptID
			return false
		case "agent_message":
			if p.Direction == "out" && p.Status != messaging.StatusRejected && strings.HasPrefix(p.Envelope.To.Agent, messaging.UserEndpointID("")) {
				turn.MessagedPerson = true
			}
			return true
		default:
			return p.Status != string(session.Idle) && p.Status != string(session.Error)
		}
	})
	if err == nil {
		err = decodeErr
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read turn start: %w", err)
	}
	return turn, nil
}

// EndedPrompt returns the ID of the prompt whose turn ended at seq, silent or
// not, or "" when no prompt started it.
func EndedPrompt(events EventSource, sessionID string, seq int64) (string, error) {
	for {
		var promptID string
		var status session.Status
		var decodeErr error
		err := events.EventsBefore(sessionID, seq, []string{"prompt_started", "status"}, func(ev store.StoredEvent) bool {
			var p struct {
				PromptID string
				Status   session.Status
			}
			if decodeErr = json.Unmarshal([]byte(ev.Payload), &p); decodeErr != nil {
				return false
			}
			promptID, status, seq = p.PromptID, p.Status, ev.Seq
			return ev.Kind == "status" && status != session.Idle && status != session.Error
		})
		if err == nil {
			err = decodeErr
		}
		if err != nil {
			return "", fmt.Errorf("read turn start: %w", err)
		}
		if status != session.Idle {
			return promptID, nil
		}
		// An idle status ended an earlier turn, unless the agent had done
		// nothing for the prompt yet: then it was only starting up for it.
		starting := false
		err = events.EventsBefore(sessionID, seq, []string{"prompt_started", "thought_chunk", "message_chunk", "tool_call"}, func(ev store.StoredEvent) bool {
			starting = ev.Kind == "prompt_started"
			return false
		})
		if err != nil {
			return "", fmt.Errorf("read turn start: %w", err)
		}
		if !starting {
			return "", nil
		}
	}
}

// UserStarted reports whether the user's own message, typed in the session or
// sent through a channel, was part of the turn that ended at seq.
func UserStarted(events EventSource, sessionID string, seq int64) (bool, error) {
	promptID, err := EndedPrompt(events, sessionID, seq)
	if err != nil || promptID == "" {
		return false, err
	}
	started := false
	var decodeErr error
	err = events.EventsBefore(sessionID, seq, []string{"prompt_started", "user_message", "agent_message"}, func(ev store.StoredEvent) bool {
		if ev.Kind == "prompt_started" {
			return false
		}
		var p struct {
			Orchestration json.RawMessage
			Automatic     bool
			Direction     string
			Envelope      struct{ From struct{ Agent string } }
		}
		if decodeErr = json.Unmarshal([]byte(ev.Payload), &p); decodeErr != nil {
			return false
		}
		if ev.Kind == "user_message" {
			started = len(p.Orchestration) == 0 && !p.Automatic
		} else {
			started = p.Direction == "in" && p.Envelope.From.Agent == messaging.UserEndpointID(messaging.OwnerHandle)
		}
		return !started
	})
	if err == nil {
		err = decodeErr
	}
	if err != nil {
		return false, fmt.Errorf("read who started the turn: %w", err)
	}
	return started, nil
}

// messageText returns a message's text, and false for one the agent sent.
func messageText(ev store.StoredEvent) (string, bool) {
	if ev.Kind == "agent_message" {
		var p struct {
			Direction string
			Envelope  struct {
				From struct{ Name string }
				Body string
			}
		}
		if json.Unmarshal([]byte(ev.Payload), &p) != nil || p.Direction != "in" {
			return "", false
		}
		return "[Message from another agent, " + p.Envelope.From.Name + "] " + p.Envelope.Body, true
	}
	var p struct {
		Text   string
		Blocks []agentadapter.PromptBlock
	}
	if json.Unmarshal([]byte(ev.Payload), &p) != nil {
		return "", false
	}
	if text := PromptText(p.Blocks); text != "" {
		return text, true
	}
	return p.Text, true
}

// PromptText returns a prompt's blocks as text, naming images.
func PromptText(blocks []agentadapter.PromptBlock) string {
	var parts []string
	for _, block := range blocks {
		switch block.Type {
		case "text":
			parts = append(parts, block.Text)
		case "quote":
			parts = append(parts, "> "+block.Quote+"\n"+block.Comment)
		case "image":
			parts = append(parts, "[image]")
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
