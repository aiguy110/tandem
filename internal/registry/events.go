package registry

import (
	"github.com/aiguy110/tandem/internal/handoff"
	"github.com/aiguy110/tandem/internal/workspace"
)

// audioPreferenceEvent turns spoken replies on or off.
type audioPreferenceEvent struct {
	Enabled bool `json:"enabled"`
}

func (audioPreferenceEvent) EventKind() string { return "audio_preference" }

// handoffReceivedEvent says what conversation a handed-off session starts from.
type handoffReceivedEvent struct {
	SourceSessionID string `json:"sourceSessionId"`
	CutoffSeq       int64  `json:"cutoffSeq"`
	Mode            string `json:"mode" ts:"'full' | 'brief'"`
	RendererVersion int    `json:"rendererVersion"`
	SourceWasActive bool   `json:"sourceWasActive"`
	// State of the source's subagent tasks at the cutoff.
	Delegations handoff.DelegationSummary `json:"delegations"`
}

func (handoffReceivedEvent) EventKind() string { return "handoff_received" }

// mcpAuthRequiredEvent says that an HTTP MCP server was withheld from this
// session because it needs a sign-in Tandem does not hold yet
// (docs/mcp-auth.md).
type mcpAuthRequiredEvent struct {
	Server    string `json:"server"`
	ServerKey string `json:"serverKey"`
}

func (mcpAuthRequiredEvent) EventKind() string { return "mcp_auth_required" }

// workspaceRebuiltEvent says that resuming found the worktree's branch deleted
// and recreated it at `commit` (docs/spawn-and-workspaces.md).
type workspaceRebuiltEvent struct {
	workspace.RebuiltBranch
}

func (workspaceRebuiltEvent) EventKind() string { return "workspace_rebuilt" }
