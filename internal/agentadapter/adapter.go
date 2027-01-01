// Package agentadapter defines the normalized lifecycle seam owned by sessions.
package agentadapter

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/aiguy110/tandem/internal/elicitation"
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

// PromptBlock is one part of a prompt. Only the fields of its Type apply.
//
//ts:type { type: 'text'; text: string }
//ts:type | { type: 'image'; assetId: string; mimeType: string; name?: string }
//ts:type | { type: 'quote'; refSeq: number; role: string; quote: string; comment: string }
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
	Kind     string `json:"kind,omitempty"`
	// Group labels alternatives of one choice: consecutive options sharing it
	// render as a single control (a picker of their names), not as buttons.
	Group string `json:"group,omitempty"`
}
type Approval struct {
	ReqID      string           `json:"reqId"`
	ToolCallID string           `json:"toolCallId"`
	Title      string           `json:"title"`
	Options    []ApprovalOption `json:"options" ts:"nonnull"`
	// Elicitation is set when the request is a form instead of options.
	Elicitation *elicitation.Request `json:"elicitation,omitempty"`
	// Source is the script version a daemon-owned request asks to approve.
	Source *SourceChange `json:"source,omitempty"`
}

// SourceChange is a file's proposed text next to the current one ("" when the
// file is new).
type SourceChange struct {
	Path string `json:"path"`
	Old  string `json:"old,omitempty"`
	New  string `json:"new"`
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
	// RespondElicitation answers a form, checking the answer against it.
	RespondElicitation(reqID string, answer elicitation.Answer) error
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
	// FSReadDisabled / FSWriteDisabled resolve `acp.fs.readTextFile: false` /
	// `acp.fs.writeTextFile: false`: Tandem withholds that ACP filesystem
	// capability. Zero values advertise both, as sessions persisted before
	// these fields existed expect.
	FSReadDisabled  bool `json:"fsReadDisabled,omitempty"`
	FSWriteDisabled bool `json:"fsWriteDisabled,omitempty"`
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

// Spec is what to start, and how.
//
//ts:name SpawnSpec
type Spec struct {
	// HostID selects a registered federation host at the browser boundary. It
	// is consumed by wsserver and ignored by the local registry.
	HostID        string              `json:"hostId,omitempty"`
	Adapter       string              `json:"adapter" ts:"'acp' | 'pty'"`
	Agent         string              `json:"agent,omitempty"`
	Harness       string              `json:"harness,omitempty"`
	ACPArgs       []string            `json:"acpArgs,omitempty"`
	TerminalArgs  []string            `json:"terminalArgs,omitempty"`
	Workspace     workspace.Workspace `json:"workspace"`
	Name          string              `json:"name,omitempty"`
	Task          string              `json:"task,omitempty"`
	SessionConfig json.RawMessage     `json:"sessionConfig,omitempty" ts:"{ modeId?: string; configOptions?: Record<string, string | boolean> }"`
	Preset        string              `json:"preset,omitempty"`
	// HandoffFrom is the agent id whose transcript should be rendered into this
	// agent's first user message (see internal/handoff). It is recorded on the
	// spec so a restored agent still shows where it came from.
	HandoffFrom string `json:"handoffFrom,omitempty"`
	// HandoffMode is "full" (default) or "brief"; see internal/handoff.Mode.
	HandoffMode    string          `json:"handoffMode,omitempty" ts:"'full' | 'brief'"`
	Profile        *ProfileSpec    `json:"profile,omitempty"`
	ResolvedLaunch *ResolvedLaunch `json:"resolvedLaunch,omitempty" ts:"-"`
	// Subagent marks a harness-owned child session (an ACP subagent) of
	// another Tandem session. Such a session has no process of its own: its
	// events arrive through its root session's adapter (docs/subagents.md).
	Subagent *SubagentSpec `json:"subagent,omitempty" ts:"-"`
	// Paddler marks a session of a standing paddler (docs/orchestration.md).
	// Its Context is fixed at spawn so the injected charter and memory
	// snapshot stay stable for the session's lifetime.
	Paddler *PaddlerSpec `json:"paddler,omitempty" ts:"{ slug: string }"`
}

// PaddlerSpec ties a session to a paddler. Primary marks the paddler's
// inbox-consuming session; Context is the charter and memory snapshot built at
// spawn ("" when the session already has it, e.g. a promoted session).
type PaddlerSpec struct {
	Slug    string `json:"slug"`
	Primary bool   `json:"primary"`
	Context string `json:"context"`
	// Browser is the id of the saved browser profile the session's default
	// browser starts from (paddler.md `browser:`), or "" for a fresh one.
	Browser string `json:"browser,omitempty"`
}

// acceptsSystemPromptAppend reports which ACP bridges append
// `_meta.systemPrompt.append` to the harness system prompt at session start.
func acceptsSystemPromptAppend(spec Spec) bool {
	return spec.Adapter != "pty" && (spec.Agent == "claude" || spec.Agent == "omp")
}

// PaddlerSystemPrompt returns the paddler context to append to the agent's
// system prompt, or "" when the session has none or its agent cannot take one.
func PaddlerSystemPrompt(spec Spec) string {
	if spec.Paddler == nil || !acceptsSystemPromptAppend(spec) {
		return ""
	}
	return spec.Paddler.Context
}

// PaddlerPreamble returns the paddler context to send as an agent-only
// note with the session's first prompt, or "" when the agent takes it as a
// system prompt instead (see PaddlerSystemPrompt) or there is none.
func PaddlerPreamble(spec Spec) string {
	if spec.Paddler == nil || acceptsSystemPromptAppend(spec) {
		return ""
	}
	return spec.Paddler.Context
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
// unchanged, with StopReason accompanying "idle". Capabilities is nil when the
// update did not say what the client may do with the child.
type SubagentUpdate struct {
	ExternalID, ParentExternalID string
	Title, Description           *string
	State, StopReason            string
	Capabilities                 *SubagentCapabilities
	// SendToParent was advertised at initialize on this connection.
	SendToParent bool
}

// SubagentCapabilities is a patch of a child's prompt and cancel capabilities.
// These describe the current process and are never persisted.
type SubagentCapabilities struct {
	Prompt, Cancel bool
}

// SubagentDelivery is how the agent delivered a subagent's result to its
// parent: "turn" (the idle root session ran a turn for it; StopReason is set
// when the turn had already ended), "injected" (into the parent's running
// turn), "woken", or "revived" (a parked subagent parent).
type SubagentDelivery struct {
	Delivery, StopReason string
}

// ErrSubagentUnavailable reports that the agent can no longer take messages
// for a subagent (omp `-32600` `subagent_unavailable`).
var ErrSubagentUnavailable = errors.New("this subagent can no longer take messages")

// SubagentController drives the subagent sessions announced on one adapter
// connection. Every call addresses a child by its ACP session id and goes
// over the connection that announced it.
type SubagentController interface {
	// ValidateSubagentPrompt checks blocks without starting a turn; images
	// resolve against the assets of the Tandem session sessionID.
	ValidateSubagentPrompt(sessionID string, blocks []PromptBlock) error
	// PromptSubagent runs one client turn on the child (`session/prompt`
	// with its id) and returns its stop reason when that turn ends.
	PromptSubagent(ctx context.Context, externalID, sessionID string, blocks []PromptBlock) (string, error)
	// CancelSubagent cancels only the child's current run.
	CancelSubagent(externalID string) error
	// SendSubagentToParent hands the child's latest reply, or text when it
	// is not empty, to its parent. When the agent opens a turn on the root
	// session for it, the call returns once that turn has started; the
	// adapter reports the root busy until it ends.
	SendSubagentToParent(ctx context.Context, externalID, text string) (SubagentDelivery, error)
}

// SubagentRouter hosts the subagent (ACP child) sessions announced on one
// adapter's connection. The adapter calls SubagentUpdate and SubagentEvent
// from its single read loop, in wire order.
type SubagentRouter interface {
	// BindSubagentController names the controller that drives the children
	// announced on this connection. The adapter binds itself before it
	// starts reading the connection.
	BindSubagentController(SubagentController)
	// SubagentUpdate creates or updates the announced child. It reports false
	// when the child cannot be hosted (its parent stream is unknown).
	SubagentUpdate(SubagentUpdate) bool
	// SubagentEvent delivers a normalized event addressed to a child. It
	// reports false when externalID is not a known child.
	SubagentEvent(externalID string, ev eventlog.Event) bool
	// SubagentsDetached reports that the adapter's connection ended, so no
	// child it announced can still be running or be driven.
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
	// OneOff keeps this spawn out of the project's recently used profiles,
	// which later spawns without a profile of their own start from.
	OneOff bool `json:"-"`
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
