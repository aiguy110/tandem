// Package lineage describes who started a session and who asked it for work
// (docs/session-overview.md, "Lineage"). The origin of a session being started
// travels through a context, so the code that starts sessions needs no
// parameter for it.
package lineage

import "context"

// Source kinds: how a session was started, or a request reached it.
//
//ts:name LineageKind
const (
	// User: the user started it in Tandem.
	User = "user"
	// Message: an agent or a person sent a message.
	Message = "message"
	// Mention: a prompt in Session named a new session to start.
	Mention = "mention"
	// Fork and Handoff: the user continued Session in a new one.
	Fork    = "fork"
	Handoff = "handoff"
	// Dashboard: the user confirmed a start asked for by a paddler's dashboard.
	Dashboard = "dashboard"
	Script    = "script"
	Trigger   = "trigger"
	Intent    = "intent"
	Timer     = "timer"
	QuickSend = "quick_send"
	// Tandem: the daemon started it by itself.
	Tandem = "tandem"
)

// Source is who asked, and how.
//
//ts:name LineageSource
type Source struct {
	Kind string `json:"kind" ts:"LineageKind"`
	// Host is the node ID of the host the asker is on, "" for the host that
	// holds the record.
	Host string `json:"host,omitempty"`
	// Agent is the messaging endpoint that asked: a session ID,
	// "paddler:<slug>" or "user:<handle>".
	Agent string `json:"agent,omitempty"`
	// Session is the session behind the request, on Host, when there is one.
	Session string `json:"session,omitempty"`
	// Name is what to call the asker: an agent's name, a script's path, a
	// trigger's name.
	Name string `json:"name,omitempty"`
	// ThreadID and MessageID are the messaging thread and message, or for
	// orchestration the inbox thread and event.
	ThreadID  string `json:"threadId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
}

type key struct{}

// With returns a context whose session starts are attributed to src.
func With(ctx context.Context, src Source) context.Context {
	return context.WithValue(ctx, key{}, src)
}

// From returns the source ctx's session starts are attributed to, by default
// Tandem itself.
func From(ctx context.Context) Source {
	if src, ok := ctx.Value(key{}).(Source); ok {
		return src
	}
	return Source{Kind: Tandem}
}
