// Package turnread gives automation scripts the transcript of one finished or
// running turn. Bus events never carry transcript text, only the session and
// prompt IDs this package looks up.
package turnread

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/turntriage"
)

const (
	// DefaultToolChars and MaxToolChars bound one tool input or output.
	DefaultToolChars = 2000
	MaxToolChars     = 20000

	maxTextBytes  = 200_000 // one prompt, reply or error
	maxToolsBytes = 1 << 20 // all tool inputs and outputs of a turn
)

// ErrNotFound reports a session or prompt this host has no events for.
var ErrNotFound = errors.New("turn not found")

// Entry types.
const (
	TypePrompt   = "prompt"
	TypeReply    = "reply"
	TypeToolCall = "tool_call"
	TypeError    = "error"
)

// Entry is one step of a turn. Times are Unix milliseconds.
type Entry struct {
	Type string `json:"type"`
	At   int64  `json:"at"`
	Text string `json:"text,omitempty"`

	// From and ThreadID describe a prompt another agent or a person sent.
	From     string `json:"from,omitempty"`
	ThreadID string `json:"threadId,omitempty"`
	// Request reports that the prompt asked for work: a script, timer or the
	// like sent it, or an agent or person did on a thread this session's side
	// did not open. Other messages are answers.
	Request bool `json:"request,omitempty"`

	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status,omitempty"`
	Input  string `json:"input,omitempty"` // the tool's arguments as JSON text
	Output string `json:"output,omitempty"`

	// Truncated reports that part of the text, input or output was left out.
	Truncated bool `json:"truncated,omitempty"`
}

// Turn is what one prompt led to, up to the agent going idle.
type Turn struct {
	SessionID   string `json:"sessionId"`
	SessionName string `json:"sessionName"`
	PromptID    string `json:"promptId"`
	StartedAt   int64  `json:"startedAt"`
	EndedAt     int64  `json:"endedAt,omitempty"`
	Ended       bool   `json:"ended"`
	// FinalReply is the agent's text after its last tool call or prompt.
	FinalReply string  `json:"finalReply"`
	Entries    []Entry `json:"entries"`
	// Triage is the decision model's verdict, with the user's correction. It is
	// nil until the turn is judged, a moment after it ends, if it ever is.
	Triage *attention.TurnTriage `json:"triage,omitempty"`
	// CardOpen reports whether this turn or a later one has an open turn-end
	// card: the user has not done what clears it, by default reading it.
	CardOpen bool `json:"cardOpen"`
}

// Store reads sessions and their events.
type Store interface {
	Session(id string) (*store.Session, error)
	EventsBefore(sessionID string, seq int64, kinds []string, visit func(store.StoredEvent) bool) error
	EventsAfter(sessionID string, seq int64, kinds []string, visit func(store.StoredEvent) bool) error
	TurnRequests(sessionID, promptID string) (map[int64]bool, error)
	TurnVerdict(sessionID string, seq int64) (*store.TurnVerdict, error)
	AttentionItemOpen(id string) (bool, error)
}

// Read collects the turn promptID started. Thoughts and what subagents did
// are left out; the tool call that ran a subagent is there.
func Read(db Store, sessionID, promptID string, toolChars int) (Turn, error) {
	rec, err := db.Session(sessionID)
	if err != nil {
		return Turn{}, fmt.Errorf("read session: %w", err)
	}
	if rec == nil {
		return Turn{}, fmt.Errorf("%w: this host has no session %q", ErrNotFound, sessionID)
	}
	requests, err := db.TurnRequests(sessionID, promptID)
	if err != nil {
		return Turn{}, fmt.Errorf("read turn requests: %w", err)
	}
	r := reader{promptID: promptID, tools: map[string]int{}, requests: requests}
	r.turn = Turn{SessionID: sessionID, SessionName: rec.Name, PromptID: promptID, Entries: []Entry{}}

	var start int64
	err = db.EventsBefore(sessionID, 1<<62, []string{"prompt_started"}, func(ev store.StoredEvent) bool {
		var p struct {
			PromptID string
			Blocks   []agentadapter.PromptBlock
		}
		if r.err = json.Unmarshal([]byte(ev.Payload), &p); r.err != nil {
			return false
		}
		if p.PromptID != promptID {
			return true
		}
		start, r.turn.StartedAt, r.prompt = ev.Seq, ev.TS, turntriage.PromptText(p.Blocks)
		return false
	})
	if err = errors.Join(err, r.err); err != nil {
		return Turn{}, fmt.Errorf("read turn start: %w", err)
	}
	if start == 0 {
		return Turn{}, fmt.Errorf("%w: session %q never started prompt %q", ErrNotFound, sessionID, promptID)
	}
	err = db.EventsAfter(sessionID, start, []string{"prompt_started", "user_message", "agent_message", "paddler_flush", "thought_chunk", "message_chunk", "tool_call", "tool_call_update", "error", "status"}, r.visit)
	if err = errors.Join(err, r.err); err != nil {
		return Turn{}, fmt.Errorf("read turn: %w", err)
	}
	if r.endSeq != 0 {
		verdict, err := db.TurnVerdict(sessionID, r.endSeq)
		if err != nil {
			return Turn{}, fmt.Errorf("read turn verdict: %w", err)
		}
		if verdict != nil {
			triage := turntriage.Placement(*verdict)
			r.turn.Triage = &triage
		}
	}
	if r.turn.CardOpen, err = db.AttentionItemOpen(attention.TurnKind + ":" + sessionID); err != nil {
		return Turn{}, fmt.Errorf("read turn card: %w", err)
	}
	if !r.turn.CardOpen && r.endSeq != 0 { // its card may have been kept past newer turns
		if r.turn.CardOpen, err = db.AttentionItemOpen(fmt.Sprintf("%s:%s:%d", attention.TurnKind, sessionID, r.endSeq)); err != nil {
			return Turn{}, fmt.Errorf("read turn card: %w", err)
		}
	}
	r.finish(toolChars)
	return r.turn, nil
}

type reader struct {
	turn     Turn
	promptID string
	prompt   string // the queued prompt's text
	prompted bool   // the message that starts the turn was seen
	acted    bool   // the agent did something with it
	waking   bool   // the turn looks ended, but the agent may only be starting up
	endSeq   int64  // the idle status that ended the turn
	reply    string // message ID of the reply entry being collected
	tools    map[string]int
	requests map[int64]bool // by event seq
	lastTS   int64
	err      error
}

func (r *reader) add(e Entry) { r.turn.Entries = append(r.turn.Entries, e) }

func (r *reader) end(ts int64) { r.turn.Ended, r.turn.EndedAt = true, ts }

func (r *reader) visit(ev store.StoredEvent) bool {
	var p struct {
		PromptID, Status, Text, Message, MessageID string
		ParentID, ParentToolCallID                 string
		Blocks                                     []agentadapter.PromptBlock

		Direction string
		Envelope  struct {
			ThreadID, Body string
			From           struct{ Name string }
		}

		ID, Title, ToolKind string
		RawInput, Content   json.RawMessage
	}
	if r.err = json.Unmarshal([]byte(ev.Payload), &p); r.err != nil {
		return false
	}
	switch ev.Kind {
	case "prompt_started":
		if !r.turn.Ended {
			r.end(r.lastTS)
		}
		return false
	case "status":
		// Waking a stopped agent passes through idle, before or after the
		// message is recorded. An idle the agent did nothing before ends the
		// turn only if no work follows.
		idle := p.Status == string(session.Idle)
		switch {
		case r.waking && p.Status == string(session.Working):
			r.waking, r.endSeq = false, 0
			r.turn.Ended, r.turn.EndedAt = false, 0
		case !r.turn.Ended && r.prompted && (idle || p.Status == string(session.Error)):
			r.end(ev.TS)
			if idle {
				r.waking, r.endSeq = !r.acted, ev.Seq
			}
		}
		return true
	case "error":
		own := p.PromptID == r.promptID
		if own || !r.turn.Ended {
			r.add(Entry{Type: TypeError, At: ev.TS, Text: p.Message})
		}
		if own && !r.turn.Ended {
			r.end(ev.TS)
		}
		return !r.turn.Ended
	}
	if r.turn.Ended {
		return false // a turn the agent started by itself
	}
	r.lastTS = ev.TS
	switch ev.Kind {
	case "thought_chunk", "message_chunk", "tool_call":
		r.acted = true
	}
	switch ev.Kind {
	case "user_message", "paddler_flush":
		text := turntriage.PromptText(p.Blocks)
		if text == "" {
			text = p.Text
		}
		if text == "" && !r.prompted {
			text = r.prompt
		}
		r.prompted = true
		r.add(Entry{Type: TypePrompt, At: ev.TS, Text: text, Request: r.requests[ev.Seq]})
	case "agent_message":
		if p.Direction != "in" {
			return true // the tool call that sent it is there
		}
		r.prompted = true
		r.add(Entry{Type: TypePrompt, At: ev.TS, Text: p.Envelope.Body, From: p.Envelope.From.Name, ThreadID: p.Envelope.ThreadID, Request: r.requests[ev.Seq]})
	case "message_chunk":
		if p.ParentID != "" || p.ParentToolCallID != "" {
			return true
		}
		if n := len(r.turn.Entries); n > 0 && r.turn.Entries[n-1].Type == TypeReply && r.reply == p.MessageID {
			r.turn.Entries[n-1].Text += p.Text
		} else {
			r.reply = p.MessageID
			r.add(Entry{Type: TypeReply, At: ev.TS, Text: p.Text})
		}
	case "tool_call", "tool_call_update":
		if p.ParentID != "" || p.ParentToolCallID != "" {
			return true
		}
		i, known := r.tools[p.ID]
		if !known {
			if ev.Kind == "tool_call_update" {
				return true // a subagent's, or left over from an earlier turn
			}
			i = len(r.turn.Entries)
			r.tools[p.ID] = i
			r.add(Entry{Type: TypeToolCall, At: ev.TS, ID: p.ID})
		}
		e := &r.turn.Entries[i]
		if p.Title != "" {
			e.Title = p.Title
		}
		if p.ToolKind != "" {
			e.Kind = p.ToolKind
		}
		if p.Status != "" {
			e.Status = p.Status
		}
		// Content and input stay raw until the last update is known.
		if len(p.RawInput) > 0 && string(p.RawInput) != "null" {
			e.Input = string(p.RawInput)
		}
		if len(p.Content) > 0 && string(p.Content) != "null" {
			e.Output = string(p.Content)
		}
	}
	return true
}

func (r *reader) finish(toolChars int) {
	if !r.prompted && r.prompt != "" { // the agent never got the prompt
		r.turn.Entries = append([]Entry{{Type: TypePrompt, At: r.turn.StartedAt, Text: r.prompt}}, r.turn.Entries...)
	}
	var final []string
	for i := range r.turn.Entries {
		e := &r.turn.Entries[i]
		switch e.Type {
		case TypeReply:
			if text := strings.TrimSpace(e.Text); text != "" {
				final = append(final, text)
			}
		case TypePrompt, TypeToolCall:
			final = nil
		}
		if e.Type != TypeToolCall {
			e.Text, e.Truncated = clip(e.Text, maxTextBytes)
		}
	}
	r.turn.FinalReply, _ = clip(strings.Join(final, "\n\n"), maxTextBytes)

	// The end of a turn says most about its outcome, so it is served first.
	budget := maxToolsBytes
	for i := len(r.turn.Entries) - 1; i >= 0; i-- {
		e := &r.turn.Entries[i]
		if e.Type != TypeToolCall {
			continue
		}
		var cutIn, cutOut bool
		e.Output, cutOut = clip(outputText(e.Output), min(toolChars, budget))
		budget -= min(budget, len(e.Output))
		e.Input, cutIn = clip(e.Input, min(toolChars, budget))
		budget -= min(budget, len(e.Input))
		e.Truncated = cutIn || cutOut
	}
}

// outputText returns the text in a tool call's ACP content.
func outputText(raw string) string {
	var items []struct {
		Type    string
		Path    string
		Content struct{ Type, Text string }
	}
	if raw == "" || json.Unmarshal([]byte(raw), &items) != nil {
		return ""
	}
	var parts []string
	for _, item := range items {
		switch {
		case item.Type == "diff":
			parts = append(parts, "[changed "+item.Path+"]")
		case item.Content.Type == "text":
			parts = append(parts, item.Content.Text)
		case item.Content.Type != "":
			parts = append(parts, "["+item.Content.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// clip cuts the middle out of text longer than limit bytes.
func clip(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	const gap = "\n[…]\n"
	if limit <= len(gap) {
		return "", true
	}
	head := (limit - len(gap)) / 2
	tail := len(text) - (limit - len(gap) - head)
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + gap + text[tail:], true
}
