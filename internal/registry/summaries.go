package registry

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/workspace"
)

type SummaryWorkspace struct {
	Kind        workspace.Kind    `json:"kind"`
	Repo        string            `json:"repo"`
	RepoPath    string            `json:"repoPath"`
	Branch      string            `json:"branch"`
	CWD         string            `json:"cwd"`
	GitState    string            `json:"gitState,omitempty" ts:"'dirty' | 'ahead' | 'behind' | 'diverged' | 'merged' | 'synced' | 'target_missing' | 'unknown'"`
	Ahead       int               `json:"ahead" ts:"optional"`
	Behind      int               `json:"behind" ts:"optional"`
	TargetRef   string            `json:"targetRef,omitempty"`
	TargetKind  workspace.RefKind `json:"targetKind,omitempty"`
	StartCommit string            `json:"startCommit,omitempty"`
}

// SummaryProfile is the launch profile resolved for an agent. It is included
// in agent summaries so views outside the spawn flow can identify the exact
// settings the running session was created with.
type SummaryProfile struct {
	ID         string `json:"id,omitempty"`
	Model      string `json:"model,omitempty"`
	Effort     string `json:"effort,omitempty"`
	Permission string `json:"permission,omitempty"`
	Snapshot   string `json:"snapshot,omitempty"`
}

// Summary is a session as the session list shows it.
//
//ts:name SessionSummary
//ts:export
type Summary struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Agent            string           `json:"agent,omitempty"`
	Workspace        SummaryWorkspace `json:"workspace"`
	Status           session.Status   `json:"status"`
	PendingApprovals int              `json:"pendingApprovals"`
	ControlMode      string           `json:"controlMode" ts:"ControlMode"`
	// Adapter is the agent's stable adapter kind ("acp" or "pty"); it does not
	// change across an ACP↔CLI handoff. CanHandoff is true when the agent
	// supports swapping to its resumable CLI (the Chat tab's ACP/CLI switch).
	Adapter    string          `json:"adapter" ts:"'acp' | 'pty'"`
	CanHandoff bool            `json:"canHandoff"`
	Profile    *SummaryProfile `json:"profile,omitempty"`
	// WaitingOn lists this agent's open outbound asks (agent messaging);
	// OpenAsks counts inbound asks it has not answered yet.
	WaitingOn []messaging.WaitingOn `json:"waitingOn,omitempty"`
	OpenAsks  int                   `json:"openAsks,omitempty"`
	// Unlisted is true only when the agent is hidden from the messaging
	// directory (set_agent_listed), so UIs offer only listed agents as
	// message targets.
	Unlisted bool `json:"unlisted,omitempty"`
	// LinkedFrom lists the agents linked to message this one (its inbound
	// links, stored on this host); browsers draw link groups from them.
	LinkedFrom []messaging.LinkPeer `json:"linkedFrom,omitempty"`
	// ReadSeq is the highest transcript seq a user has acknowledged in any
	// Tandem UI (mark_session_read); browsers clear completed-turn
	// notifications at or below it.
	ReadSeq int64 `json:"readSeq,omitempty"`
	// ParentID and Subagent are set only on a subagent session: the Tandem id
	// of its immediate parent and its child-session state (docs/subagents.md).
	ParentID string           `json:"parentId,omitempty"`
	Subagent *SubagentSummary `json:"subagent,omitempty"`
	// Build compares the managed ACP build this session is pinned to with the
	// one a new session would get; nil for launches Tandem does not manage.
	Build *SummaryBuild `json:"build,omitempty"`
	// NameSource is how the name was chosen (store.Name*); NameSuggestion is a
	// fresh auto title offered in place of a drifted model-chosen name.
	NameSource     string `json:"nameSource,omitempty"`
	NameSuggestion string `json:"nameSuggestion,omitempty"`
	// HostID and HostName are set on sessions relayed from another host, by
	// the host relaying them.
	HostID   string `json:"hostId,omitempty"`
	HostName string `json:"hostName,omitempty"`
}

// SummaryBuild is a session's managed ACP build against the current one.
//
//ts:name SessionBuild
type SummaryBuild struct {
	// Pinned is the version the session's harness runs ("unpinned" for a
	// managed launch that predates pinning).
	Pinned string `json:"pinned"`
	// Current is the version a new session would get; empty when it cannot be
	// known without consulting the package registry.
	Current string `json:"current,omitempty"`
	// CurrentInstalled is false when moving onto Current first has to build or
	// install it.
	CurrentInstalled bool `json:"currentInstalled,omitempty"`
	Outdated         bool `json:"outdated,omitempty"`
	// UpdatesOnWake is set on an outdated session that will move onto Current
	// by itself when its harness next starts; any other outdated session moves
	// only through an explicit harness restart.
	UpdatesOnWake bool `json:"updatesOnWake,omitempty"`
}

func (r *Registry) Summaries(ctx context.Context) []Summary {
	// An agent still being restored is listed from its durable row so the
	// client's list is complete while the daemon finishes relaunching it.
	items, restoring := r.roster.snapshot()
	reqs := make([]gitStateRequest, 0, len(items)+len(restoring))
	for _, item := range items {
		reqs = append(reqs, gitStateRequest{id: item.s.ID, cwd: item.cwd, ws: item.s.Spec.Workspace})
	}
	for _, pending := range restoring {
		reqs = append(reqs, gitStateRequest{id: pending.rec.ID, cwd: pending.rec.CWD, ws: pending.spec.Workspace})
	}
	states := r.gitStates(ctx, reqs)
	out := make([]Summary, 0, len(items)+len(restoring))
	currents := map[string]*runtimeinstall.CurrentBuild{}
	for _, item := range items {
		s := item.s
		summary := r.summary(s.ID, s.DisplayName(), s.Spec, item.cwd, states[s.ID], s.Status(), len(s.PendingApprovals()), s.ControlMode())
		summary.NameSource, summary.NameSuggestion = r.titles.info(s.ID)
		summary.Build = r.buildSummary(s.ID, s.Spec, s.Distribution(), currents)
		out = append(out, summary)
	}
	for _, pending := range restoring {
		summary := r.summary(pending.rec.ID, pending.rec.Name, pending.spec, pending.rec.CWD, states[pending.rec.ID], session.Status(pending.rec.Status), 0, session.ControlTranscript)
		summary.NameSource = pending.rec.NameSource
		var pinned *agentadapter.Distribution
		if pending.spec.ResolvedLaunch != nil {
			pinned = pending.spec.ResolvedLaunch.Distribution
		}
		summary.Build = r.buildSummary(pending.rec.ID, pending.spec, pinned, currents)
		out = append(out, summary)
	}
	r.rail.sort(out)
	return out
}

// buildSummary compares a session's pinned managed ACP build with the current
// one. currents memoizes the current build per agent for one Summaries pass, so
// a rail of many sessions reads config.yml and the lockfile once per agent.
func (r *Registry) buildSummary(id string, spec agentadapter.Spec, pinned *agentadapter.Distribution, currents map[string]*runtimeinstall.CurrentBuild) *SummaryBuild {
	if spec.Adapter != "acp" || spec.Subagent != nil || !managedLaunch(spec) {
		return nil
	}
	current, seen := currents[spec.Agent]
	if !seen {
		build, ok, err := runtimeinstall.CurrentDistribution(r.config, spec.Agent)
		if err != nil {
			// Summaries are recomputed on every rail refresh; one broken
			// config.yml would otherwise flood the log.
			slog.Debug("could not read the current managed ACP build", "agent", spec.Agent, "error", err)
		}
		if ok {
			current = &build
		}
		currents[spec.Agent] = current
	}
	out := &SummaryBuild{Pinned: distributionVersion(pinned)}
	if current == nil {
		return out
	}
	out.Current, out.CurrentInstalled, out.Outdated = current.Version, current.Installed, current.Outdated(pinned)
	if out.Outdated {
		out.UpdatesOnWake = r.repins.planned(id)
	}
	return out
}

// managedLaunch reports whether spec launches its agent's Tandem-managed ACP
// package, the only kind of launch a distribution can be repinned under.
func managedLaunch(spec agentadapter.Spec) bool {
	return spec.ResolvedLaunch != nil && spec.ResolvedLaunch.ACP != nil &&
		runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args)
}

func (r *Registry) summary(id, name string, spec agentadapter.Spec, cwd string, state workspace.GitState, status session.Status, pendingApprovals int, controlMode string) Summary {
	ws := spec.Workspace
	repoPath, repo, branch := ws.Repo, filepath.Base(ws.Repo), ws.Branch
	if ws.Kind == workspace.KindExisting {
		repoPath, repo, branch = ws.CWD, filepath.Base(ws.CWD), ""
	}
	if ws.Kind == workspace.KindSandbox {
		repoPath, repo, branch = "", "sandbox "+ws.Sandbox, ""
	}
	agent := spec.Agent
	if agent == "" {
		agent = r.config.ACP.Default
	}
	summary := Summary{ID: id, Name: name, Agent: agent, Status: status, PendingApprovals: pendingApprovals, ControlMode: controlMode, Adapter: spec.Adapter, CanHandoff: canHandoff(spec), ReadSeq: r.read.get(id)}
	if m := r.hooks.messagingHooks(); m != nil {
		summary.WaitingOn, summary.OpenAsks = m.SummaryState(id)
		summary.Unlisted = m.Unlisted(id)
		summary.LinkedFrom = m.LinkedFrom(id)
	}
	if p := spec.Profile; p != nil {
		summary.Profile = &SummaryProfile{ID: p.ID, Model: p.Model, Effort: p.Effort, Permission: p.Permission, Snapshot: p.Snapshot}
	}
	if link := spec.Subagent; link != nil {
		summary.ParentID = link.ParentID
		summary.Subagent = r.subagentSummary(id, link)
	}
	summary.Workspace = SummaryWorkspace{Kind: ws.Kind, Repo: repo, RepoPath: repoPath, Branch: branch, CWD: cwd, GitState: state.Status, Ahead: state.Ahead, Behind: state.Behind, TargetRef: state.TargetRef}
	if ws.Integration != nil {
		summary.Workspace.TargetKind = ws.Integration.Kind
		if summary.Workspace.TargetRef == "" {
			summary.Workspace.TargetRef = ws.Integration.Ref
		}
	}
	if ws.Source != nil {
		summary.Workspace.StartCommit = ws.Source.Commit
	}
	return summary
}
