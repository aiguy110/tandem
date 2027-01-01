package agentadapter

import (
	"encoding/json"

	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/lineage"
)

// The session events of an agent's work. Events whose fields need the types of
// another package, or that only one package emits, are declared there.

// SessionStatus is what a session is doing.
type SessionStatus string

const (
	StatusIdle    SessionStatus = "idle"
	StatusWorking SessionStatus = "working"
	StatusBlocked SessionStatus = "blocked"
	StatusError   SessionStatus = "error"
)

// ToolStatus is the state of a tool call or a compaction.
type ToolStatus string

const (
	ToolPending   ToolStatus = "pending"
	ToolRunning   ToolStatus = "running"
	ToolDone      ToolStatus = "done"
	ToolError     ToolStatus = "error"
	ToolCancelled ToolStatus = "cancelled"
)

// Active reports whether the call has not ended.
func (s ToolStatus) Active() bool { return s == ToolPending || s == ToolRunning }

// UserMessageEvent is a prompt or a steer, as the user sees it.
type UserMessageEvent struct {
	Text   string        `json:"text" ts:"optional"`
	Blocks []PromptBlock `json:"blocks" ts:"optional,nonnull"`
	// Set on the message that resumes a session after its rate limit; true
	// when the user queued no message of theirs with it.
	Automatic *bool `json:"automatic,omitempty"`
	// What made the daemon write this prompt, if the user did not.
	Orchestration *OrchestrationMarker `json:"orchestration,omitempty"`
}

func (UserMessageEvent) EventKind() string { return "user_message" }

// OrchestrationMarker names the trigger or paddler inbox item behind a prompt.
type OrchestrationMarker struct {
	// "trigger" or the kind of the inbox item.
	Source string `json:"source"`
	// The inbox item's event.
	EventID string `json:"eventId,omitempty"`
	// The trigger's ID and name.
	ID      string         `json:"id,omitempty"`
	Name    string         `json:"name,omitempty"`
	Lineage lineage.Source `json:"lineage" ts:"optional"`
}

// MessageChunkEvent is streamed text of the agent's reply.
type MessageChunkEvent struct {
	Text string `json:"text"`
	// The ACP message id, which a fork uses to cut the conversation after it.
	MessageID string `json:"messageId,omitempty"`
	// The tool call that spawned the emitter, e.g. a subagent's parent Task
	// call, normalized from an agent-specific `_meta` path. Absent for
	// top-level activity. It lets the transcript group subagent output under
	// its spawn.
	ParentID string `json:"parentId,omitempty"`
	// Set on replayed chunks the daemon merged into one event, whose own seq
	// is the last merged row; it is the block's first row.
	StartSeq int64 `json:"startSeq,omitempty"`
}

func (MessageChunkEvent) EventKind() string { return "message_chunk" }

// ThoughtChunkEvent is streamed text of the agent's reasoning.
type ThoughtChunkEvent MessageChunkEvent

func (ThoughtChunkEvent) EventKind() string { return "thought_chunk" }

// ToolCallDetails is what a tool call and an update to it have in common.
type ToolCallDetails struct {
	// The agent's ACP content blocks, with images moved to session assets.
	Content  any             `json:"content,omitempty"`
	RawInput json.RawMessage `json:"rawInput,omitempty"`
	ToolKind json.RawMessage `json:"toolKind,omitempty" ts:"string"`
	// A short statement of what the call is for.
	Intent     string `json:"intent,omitempty"`
	TerminalID string `json:"terminalId,omitempty"`
	ParentID   string `json:"parentId,omitempty"`
	// ACP ids of the subagent child sessions the call launched or operates on
	// (Summary.subagent.externalId); the transcript links to them.
	Subagents []string `json:"subagents,omitempty"`
}

// ToolCallEvent starts a tool call.
type ToolCallEvent struct {
	ID     string     `json:"id"`
	Title  string     `json:"title"`
	Status ToolStatus `json:"status"`
	ToolCallDetails
}

func (ToolCallEvent) EventKind() string { return "tool_call" }

// ToolCallUpdateEvent changes the fields it carries of an earlier tool_call.
type ToolCallUpdateEvent struct {
	ID     string     `json:"id"`
	Title  string     `json:"title,omitempty"`
	Status ToolStatus `json:"status,omitempty"`
	ToolCallDetails
}

func (ToolCallUpdateEvent) EventKind() string { return "tool_call_update" }

// SessionMessageEvent is a message between this session and another session of
// its ACP subagent tree: a delegation to a child, a child's reply, or agent
// messaging.
type SessionMessageEvent struct {
	Direction string `json:"direction" ts:"'in' | 'out'"`
	// The other session's ACP id (a child's Summary.subagent.externalId).
	Peer      string `json:"peer"`
	Text      string `json:"text"`
	MessageID string `json:"messageId,omitempty"`
}

func (SessionMessageEvent) EventKind() string { return "session_message" }

// SpawnPromptEvent is a subagent's per-spawn system prompt block (omp: role,
// the parent's shared task context, plan and completion rules), which its
// transcript otherwise never shows. Sent once per child stream; the latest
// wins.
type SpawnPromptEvent struct {
	Text string `json:"text"`
}

func (SpawnPromptEvent) EventKind() string { return "spawn_prompt" }

// CompactionEvent reports ACP context compaction (unstable spec). Summary and
// error have patch semantics: absent = unchanged, empty = cleared, otherwise a
// full replacement.
type CompactionEvent struct {
	ID         string     `json:"id"`
	Status     ToolStatus `json:"status"`
	Summary    *string    `json:"summary,omitempty"`
	Error      *string    `json:"error,omitempty"`
	Trigger    string     `json:"trigger,omitempty"`
	PreTokens  *float64   `json:"preTokens,omitempty"`
	PostTokens *float64   `json:"postTokens,omitempty"`
	DurationMs *float64   `json:"durationMs,omitempty"`
}

func (CompactionEvent) EventKind() string { return "compaction" }

// CompactionSummaryChunkEvent appends to a compaction's summary.
type CompactionSummaryChunkEvent struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func (CompactionSummaryChunkEvent) EventKind() string { return "compaction_summary_chunk" }

// PlanEvent replaces the agent's plan.
type PlanEvent struct {
	Entries []PlanEntry `json:"entries" ts:"nonnull"`
	// The same tasks by phase, from agents that have phases (omp).
	Phases []PlanPhase `json:"phases,omitzero"`
}

func (PlanEvent) EventKind() string { return "plan" }

type PlanEntry struct {
	Label  string `json:"label"`
	Status string `json:"status" ts:"'pending' | 'in_progress' | 'done'"`
}

type PlanPhase struct {
	Name  string     `json:"name"`
	Tasks []PlanTask `json:"tasks" ts:"nonnull"`
}

type PlanTask struct {
	Content string `json:"content"`
	Status  string `json:"status" ts:"'pending' | 'in_progress' | 'completed' | 'abandoned'"`
}

// PermissionRequestEvent asks the user to choose an option.
type PermissionRequestEvent struct {
	ReqID      string           `json:"reqId"`
	ToolCallID string           `json:"toolCallId"`
	Title      string           `json:"title"`
	Options    []ApprovalOption `json:"options" ts:"nonnull"`
	// The script version the request asks to approve.
	Source *SourceChange `json:"source,omitempty"`
}

func (PermissionRequestEvent) EventKind() string { return "permission_request" }

// PermissionResolvedEvent ends a permission_request.
type PermissionResolvedEvent struct {
	ReqID      string `json:"reqId"`
	Resolution string `json:"resolution"`
}

func (PermissionResolvedEvent) EventKind() string { return "permission_resolved" }

// ElicitationRequestEvent is a form from an MCP server or the agent. It shares
// the pending list with permission requests.
type ElicitationRequestEvent struct {
	ReqID      string `json:"reqId"`
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title"`
	// Always empty.
	Options     []ApprovalOption    `json:"options" ts:"nonnull"`
	Elicitation elicitation.Request `json:"elicitation"`
}

func (ElicitationRequestEvent) EventKind() string { return "elicitation_request" }

// ElicitationResolvedEvent ends an elicitation_request.
type ElicitationResolvedEvent struct {
	ReqID      string         `json:"reqId"`
	Resolution string         `json:"resolution" ts:"'answered' | 'declined' | 'dismissed' | 'expired'"`
	Content    map[string]any `json:"content,omitempty" ts:"Record<string, string | number | boolean | string[]>"`
	// 'telegram' or the host the answer came from; absent for this daemon.
	Via string `json:"via,omitempty"`
}

func (ElicitationResolvedEvent) EventKind() string { return "elicitation_resolved" }

// StatusEvent is a change of the session's status.
type StatusEvent struct {
	Status SessionStatus `json:"status"`
	// How a subagent's turn, or one its result opened on its parent, ended.
	StopReason *string `json:"stopReason,omitempty"`
	// An inbox-driven turn that replied exactly NO_REPLY; it raises no
	// completed-turn notification or unread marker (docs/orchestration.md).
	Quiet bool `json:"quiet,omitempty"`
	// The prompt of a quiet turn.
	PromptID string `json:"promptId,omitempty"`
}

func (StatusEvent) EventKind() string { return "status" }

// ErrorEvent is a failure to show in the transcript.
type ErrorEvent struct {
	Message string `json:"message"`
	// The prompt that failed.
	PromptID string `json:"promptId,omitempty"`
	// The agent rejected the prompt for missing credentials.
	AuthRequired bool `json:"authRequired,omitempty"`
	// The agent's terminal sign-in methods (auth_terminal).
	AuthMethods []AuthMethod `json:"authMethods,omitzero"`
}

func (ErrorEvent) EventKind() string { return "error" }

// SessionConfigEvent is the agent's current modes and options.
type SessionConfigEvent struct {
	Modes         json.RawMessage   `json:"modes" ts:"SessionModeState | null"`
	ConfigOptions []json.RawMessage `json:"configOptions" ts:"SessionConfigOption[]"`
}

func (SessionConfigEvent) EventKind() string { return "session_config" }

// SessionModeState describes the modes an agent reports. They are passed on as
// received.
//
//ts:export
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes" ts:"nonnull"`
}

type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionConfigOption describes one config option an agent reports, with
// grouped choices flattened.
//
//ts:export
type SessionConfigOption struct {
	ID           string                      `json:"id"`
	Name         string                      `json:"name"`
	Description  string                      `json:"description,omitempty"`
	Category     string                      `json:"category,omitempty"`
	Type         string                      `json:"type" ts:"'select' | 'boolean'"`
	CurrentValue any                         `json:"currentValue" ts:"string | boolean"`
	Options      []SessionConfigSelectOption `json:"options,omitempty"`
}

type SessionConfigSelectOption struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// AvailableCommandsEvent replaces the agent's slash commands.
type AvailableCommandsEvent struct {
	Commands []SlashCommand `json:"commands" ts:"nonnull"`
}

func (AvailableCommandsEvent) EventKind() string { return "available_commands" }

type SlashCommand struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	// A hint for the command's argument.
	Input *string `json:"input,omitempty"`
}

// PromptCapabilitiesEvent says what prompts may contain.
type PromptCapabilitiesEvent struct {
	Image bool `json:"image"`
}

func (PromptCapabilitiesEvent) EventKind() string { return "prompt_capabilities" }

// AsideCapabilitiesEvent says whether the agent can answer asides.
type AsideCapabilitiesEvent struct {
	Fork bool `json:"fork"`
}

func (AsideCapabilitiesEvent) EventKind() string { return "aside_capabilities" }

// SteeringCapabilitiesEvent says whether a running turn takes messages.
type SteeringCapabilitiesEvent struct {
	Supported bool `json:"supported"`
}

func (SteeringCapabilitiesEvent) EventKind() string { return "steering_capabilities" }

// AsideEvent wraps an event of the fork that answers an aside.
type AsideEvent struct {
	AsideID string          `json:"asideId"`
	Event   json.RawMessage `json:"event" ts:"SessionEvent"`
}

func (AsideEvent) EventKind() string { return "aside_event" }

// UsageEvent is how full the agent's context is, and what the session cost.
type UsageEvent struct {
	Used float64 `json:"used"`
	Size float64 `json:"size"`
	// Null when the agent says it does not know the cost.
	Cost json.RawMessage `json:"cost,omitempty" ts:"{ amount: number; currency: string } | null"`
	// Billed to a subscription, so that cost is notional.
	Subscription bool            `json:"subscription,omitempty"`
	Markers      []ContextMarker `json:"markers,omitempty"`
	// When the totals last changed, in Unix milliseconds. The session sets it,
	// so that every client reads the same age.
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

func (UsageEvent) EventKind() string { return "usage" }

// ContextMarker is a context gauge point the agent reports with usage: a
// compaction threshold ('auto_compact', 'compaction_speculation') or an
// extension's mark (omp's self-compact plugin: 'soft_breakpoint',
// 'self_compact_min'). Other kinds may appear and are drawn with a default
// style.
type ContextMarker struct {
	Tokens float64 `json:"tokens"`
	Kind   string  `json:"kind"`
	Label  string  `json:"label,omitempty"`
}
