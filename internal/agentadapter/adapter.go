// Package agentadapter defines the normalized lifecycle seam owned by sessions.
package agentadapter

import (
	"context"
	"encoding/json"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/workspace"
)

type Capabilities struct {
	Structured, Terminals, LoadSession, ForkSession, FS, Image, Steering bool
}

// SteeringAdapter is the optional ACP mid-turn input extension. Steer injects
// content into the currently running turn instead of starting another turn.
type SteeringAdapter interface {
	Steer(context.Context, []PromptBlock) error
}

// AsideAdapter is the optional ACP draft session/fork surface. The returned
// events are emitted by the adapter as durable aside_event wrappers.
type AsideAdapter interface {
	Aside(context.Context, string, []PromptBlock) (string, error)
}

type PromptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	AssetID  string `json:"assetId,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	Name     string `json:"name,omitempty"`
	// RefSeq/Role/Quote/Comment carry a "quote" block: a transcript annotation
	// sent as a citation of the original text plus the user's note (see
	// docs/transcript-annotations.md). ACP adapters don't understand this
	// variant; the daemon flattens it to a text block before handing prompts to
	// the adapter but keeps the rich block in the persisted user_message event.
	RefSeq  int64  `json:"refSeq,omitempty"`
	Role    string `json:"role,omitempty"`
	Quote   string `json:"quote,omitempty"`
	Comment string `json:"comment,omitempty"`
}

type ApprovalOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
}
type Approval struct {
	ReqID      string           `json:"reqId"`
	ToolCallID string           `json:"toolCallId"`
	Title      string           `json:"title"`
	Options    []ApprovalOption `json:"options"`
}

// Adapter is already started when returned by Factory. Implementations retain
// ownership of their subprocess; Session owns all calls and disposal.
type Adapter interface {
	Capabilities() Capabilities
	Events() <-chan eventlog.Event
	Done() <-chan struct{}
	Prompt(context.Context, []PromptBlock) (string, error)
	SendInput([]byte) error
	Resize(cols, rows uint16) error
	RespondPermission(reqID, optionID string) error
	Interrupt() error
	Close(context.Context) error
	ExternalSessionID() string
	PID() int
}

type Launch struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Env  map[string]string `json:"env,omitempty"`
	// ParentToolCallIDPath is the resolved `acp.meta.parentToolCallIdPath`: a
	// dotted path into an ACP session/update's `_meta` whose value is the parent
	// tool call's id. Empty = the agent exposes no such annotation.
	ParentToolCallIDPath string `json:"parentToolCallIdPath,omitempty"`
}
type TerminalLaunch struct {
	Cmd        string            `json:"cmd"`
	StartArgs  []string          `json:"startArgs,omitempty"`
	ResumeArgs []string          `json:"resumeArgs,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
}
type ResolvedLaunch struct {
	Agent        string          `json:"agent"`
	ACP          *Launch         `json:"acp,omitempty"`
	Terminal     *TerminalLaunch `json:"terminal,omitempty"`
	Distribution *Distribution   `json:"distribution,omitempty"`
}

// Distribution pins a daemon-managed ACP adapter to an immutable install.
// Persisting it with the session prevents a later update from changing the
// executable used when that session is restored.
type Distribution struct {
	Source    string `json:"source"`
	Package   string `json:"package"`
	Version   string `json:"version"`
	Integrity string `json:"integrity,omitempty"`
	Path      string `json:"path"`
}
type Spec struct {
	// HostID selects a registered federation host at the browser boundary. It
	// is consumed by wsserver and ignored by the local registry.
	HostID        string              `json:"hostId,omitempty"`
	Adapter       string              `json:"adapter"`
	Agent         string              `json:"agent,omitempty"`
	Harness       string              `json:"harness,omitempty"`
	ACPArgs       []string            `json:"acpArgs,omitempty"`
	TerminalArgs  []string            `json:"terminalArgs,omitempty"`
	Workspace     workspace.Workspace `json:"workspace"`
	Name          string              `json:"name,omitempty"`
	Task          string              `json:"task,omitempty"`
	SessionConfig json.RawMessage     `json:"sessionConfig,omitempty"`
	Preset        string              `json:"preset,omitempty"`
	// HandoffFrom is the agent id whose transcript should be rendered into this
	// agent's first user message (see internal/handoff). It is recorded on the
	// spec so a restored agent still shows where it came from.
	HandoffFrom string `json:"handoffFrom,omitempty"`
	// HandoffMode is "full" (default) or "brief"; see internal/handoff.Mode.
	HandoffMode    string          `json:"handoffMode,omitempty"`
	Profile        *ProfileSpec    `json:"profile,omitempty"`
	ResolvedLaunch *ResolvedLaunch `json:"resolvedLaunch,omitempty"`
	// Subagent marks a harness-owned child session (an ACP subagent) of
	// another Tandem session. Such a session has no process of its own: its
	// events arrive through its root session's adapter (docs/subagents.md).
	Subagent *SubagentSpec `json:"subagent,omitempty"`
}

// SubagentSpec is the durable parent link of a subagent session. ParentID is
// the Tandem id of the immediate parent session; ExternalID is the child's ACP
// session id, the identity a later re-announcement is matched on.
type SubagentSpec struct {
	ParentID    string `json:"parentId"`
	ExternalID  string `json:"externalId"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	StopReason  string `json:"stopReason,omitempty"`
}

// SubagentUpdate is one ACP `subagent_update` (unstable "Subagent Sessions"
// RFD). ParentExternalID is the ACP session id of the stream that announced
// the child, or "" when that is the adapter's own main session. Title and
// Description are nil when the update did not carry them; State is the RFD
// work state ("running", "requires_action", "idle", "unknown") or "" when
// unchanged, with StopReason accompanying "idle".
type SubagentUpdate struct {
	ExternalID, ParentExternalID string
	Title, Description           *string
	State, StopReason            string
}

// SubagentRouter hosts the subagent (ACP child) sessions announced on one
// adapter's connection. The adapter calls it from its single read loop, in
// wire order.
type SubagentRouter interface {
	// SubagentUpdate creates or updates the announced child. It reports false
	// when the child cannot be hosted (its parent stream is unknown).
	SubagentUpdate(SubagentUpdate) bool
	// SubagentEvent delivers a normalized event addressed to a child. It
	// reports false when externalID is not a known child.
	SubagentEvent(externalID string, ev eventlog.Event) bool
	// SubagentsDetached reports that the adapter's connection ended, so no
	// child it announced can still be running.
	SubagentsDetached()
}

// ProfileSpec carries the human-facing settings that identify and name a
// daemon-owned Profile, plus the browser snapshot to seed. Model/Effort/
// Permission mirror what SessionConfig applies to the ACP session; they are kept
// here in canonical form for profile identity and auto-naming. Snapshot is a
// browser snapshot id ("" = fresh browser state). When present, the daemon
// resolves-or-creates a Profile from these settings at spawn.
type ProfileSpec struct {
	// ID selects an existing profile when its settings still match exactly;
	// otherwise the daemon resolves or creates one and fills in the id.
	ID string `json:"id,omitempty"`
	// Name, when set, names a new profile explicitly (and matches only a
	// user-named profile with these settings). Empty means auto-named.
	Name       string `json:"name,omitempty"`
	Model      string `json:"model,omitempty"`
	Effort     string `json:"effort,omitempty"`
	Permission string `json:"permission,omitempty"`
	Snapshot   string `json:"snapshot,omitempty"`
}

type StartRequest struct {
	SessionID, CWD, ResumeSessionID string
	CaptureReplay                   bool
	// Fork, when set, starts the adapter on a new ACP session/fork of an
	// existing external session instead of creating or loading one.
	Fork *ForkPoint
	Spec Spec
	Log  *eventlog.Log
	// Subagents, when set, hosts the subagent sessions the agent announces;
	// adapters that cannot host them advertise no subagent support.
	Subagents SubagentRouter
}

// ForkPoint names the external session to fork and, optionally, the agent
// message the fork's history ends with. An empty MessageID forks the whole
// conversation.
type ForkPoint struct {
	SessionID string
	MessageID string
}

type Factory interface {
	Start(context.Context, StartRequest) (Adapter, error)
}

// EventBinder is implemented by adapters whose client services also produce
// normalized events (notably daemon-owned ACP terminals). Session binds those
// producers to its single append/fan-out sink immediately after construction.
type EventBinder interface {
	BindEventSink(func(eventlog.Event) (eventlog.LoggedEvent, error))
}
