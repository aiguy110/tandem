package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/wire"
	"github.com/aiguy110/tandem/internal/workspace"
)

var sessionCommands = commands{
	"list_agents": {run: (*connection).listAgents, background: true},
	// Replacing a paddler's session first waits out its current turn.
	"spawn_agent": {run: (*connection).spawnAgent, laneFor: func(m clientMessage) lane {
		if m.Spec.Paddler != nil {
			return laneOwn
		}
		return laneCommands
	}, remoteTimeout: spawnTimeout, logReceipt: true},
	// The probe launches an ACP process and may first wait to provision the
	// agent's distribution, which on a changed managed distribution builds the
	// fork from source. A remote host finishes that work regardless; a short
	// deadline only fails the spawn that waited on it.
	"get_spawn_options": {run: (*connection).spawnOptions, background: true, remoteTimeout: within(10 * time.Minute), logReceipt: true},
	"resume_session": {run: (*connection).resumeSession, logReceipt: true, remoteRequest: func(m clientMessage, request map[string]any) {
		if m.ExternalSessionID != "" {
			request["sessionId"] = m.ExternalSessionID
		}
	}},
	"fork_session": {run: (*connection).forkSession, remoteTimeout: spawnTimeout, logReceipt: true},
	"close_agent":  {run: (*connection).closeAgent, logReceipt: true},
	// These two walk the worktree.
	"get_close_preview": {run: (*connection).closePreview, lane: laneOwn, logReceipt: true},
	"get_diff":          {run: (*connection).diff, lane: laneOwn},
	// A restart onto a changed managed distribution may build a fork from
	// source and install it before the replacement process starts, which
	// routinely takes minutes. A short deadline reports failure for work the
	// child goes on to complete.
	"restart_harness":         {run: (*connection).restartHarness, lane: laneOwn, remoteTimeout: within(10 * time.Minute)},
	"merge_back":              {run: (*connection).mergeBack},
	"rename_agent":            {run: (*connection).renameAgent},
	"resolve_name_suggestion": {run: (*connection).resolveNameSuggestion},
	// May first start the local title model.
	"generate_agent_name":    {run: (*connection).generateAgentName, lane: laneOwn, remoteTimeout: within(10 * time.Minute)},
	"reorder_session":        {run: (*connection).reorderSession},
	"mark_session_read":      {run: (*connection).markSessionRead},
	"set_mode":               {run: (*connection).setMode},
	"set_config_option":      {run: (*connection).setConfigOption},
	"list_workspace_entries": {run: (*connection).listWorkspaceEntries},
	"list_git_refs":          {run: (*connection).listGitRefs},
	"list_agent_catalog":     {run: (*connection).listAgentCatalog, parallelForward: true},
	"list_sessions":          {run: (*connection).listSessions, parallelForward: true},
}

type sessionFields struct {
	Accept            bool     `json:"accept,omitempty"`
	ModeID            string   `json:"modeId"`
	ConfigID          string   `json:"configId"`
	Value             any      `json:"value"`
	Harness           string   `json:"harness"`
	ACPArgs           []string `json:"acpArgs"`
	Force             bool     `json:"force"`
	DeleteWorktree    *bool    `json:"deleteWorktree"`
	DeinitSubmodules  bool     `json:"deinitSubmodules"`
	ExternalSessionID string   `json:"externalSessionId"`
	Source            string   `json:"source"`
	Edit              bool     `json:"edit"`
}

//wire:command set_mode
type setModeCommand struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
	anyCommand
}

//wire:command set_config_option
type setConfigOptionCommand struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     any    `json:"value" ts:"string | boolean"`
	anyCommand
}

//wire:command rename_agent
type renameAgentCommand struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	anyCommand
}

// Accepts (renames to) or dismisses an agent's pending auto-title suggestion.
//
//wire:command resolve_name_suggestion
type resolveNameSuggestionCommand struct {
	SessionID string `json:"sessionId"`
	Accept    bool   `json:"accept"`
	anyCommand
}

// Acknowledges completed turns through seq on every UI (and federation parent).
//
//wire:command mark_session_read
type markSessionReadCommand struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	anyCommand
}

//wire:command reorder_session
type reorderSessionCommand struct {
	SessionID       string `json:"sessionId"`
	TargetSessionID string `json:"targetSessionId"`
	After           bool   `json:"after"`
	anyCommand
}

//wire:command spawn_agent
type spawnAgentCommand struct {
	Spec agentadapter.Spec `json:"spec"`
	anyCommand
}

//wire:command get_spawn_options
type getSpawnOptionsCommand struct {
	Agent   string   `json:"agent"`
	Harness string   `json:"harness,omitempty"`
	ACPArgs []string `json:"acpArgs,omitempty"`
	CWD     string   `json:"cwd"`
	hostCommand
}

// Starts a new agent on a conversation-only fork of sessionId (the workspace is
// shared, not rolled back). seq anchors it to a user message; edit replaces
// that message with blocks instead of keeping its turn.
//
//wire:command fork_session
type forkSessionCommand struct {
	SessionID string                     `json:"sessionId"`
	Seq       int64                      `json:"seq,omitempty"`
	Edit      bool                       `json:"edit,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	anyCommand
}

//wire:command resume_session
type resumeSessionCommand struct {
	ExternalSessionID string `json:"externalSessionId"`
	Source            string `json:"source" ts:"'tandem' | 'acp' | 'history'"`
	Agent             string `json:"agent"`
	CWD               string `json:"cwd,omitempty"`
	hostCommand
}

//wire:command close_agent
type closeAgentCommand struct {
	SessionID        string `json:"sessionId"`
	Force            bool   `json:"force,omitempty"`
	DeleteWorktree   *bool  `json:"deleteWorktree,omitempty"`
	DeinitSubmodules bool   `json:"deinitSubmodules,omitempty"`
	anyCommand
}

// Entries in a session's workspace, or (quick send) under the repository a
// paddler's sessions start in.
//
//wire:command list_workspace_entries
type listWorkspaceEntriesCommand struct {
	SessionID string `json:"sessionId,omitempty"`
	Paddler   string `json:"paddler,omitempty"`
	Path      string `json:"path"`
	hostCommand
}

//wire:command list_git_refs
type listGitRefsCommand struct {
	Repo string `json:"repo"`
	hostCommand
}

// spawnOptions answers get_spawn_options. It runs off the read loop, so its
// duration is logged here rather than by handle's slow-command check.
func (c *connection) spawnOptions(m clientMessage) {
	started := time.Now()
	options, err := c.server.opts.Registry.SpawnOptions(context.Background(), m.Agent, m.Harness, m.ACPArgs, m.CWD)
	elapsed := time.Since(started)
	if err != nil {
		slog.Warn("websocket spawn options failed", "connection_id", c.id, "agent", m.Agent, "harness", m.Harness, "elapsed_ms", elapsed.Milliseconds(), "error", err)
		c.send(spawnOptionsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	if elapsed >= 3*time.Second {
		slog.Warn("websocket slow spawn options", "connection_id", c.id, "agent", m.Agent, "harness", m.Harness, "elapsed_ms", elapsed.Milliseconds())
	}
	c.send(spawnOptionsMessage{reply: replyTo(m), Options: &options})
}

// sessionSummaries combines local sessions with the current snapshots received
// from child tunnels. Remote IDs are namespaced, avoiding collisions between
// otherwise ordinary local agent names on different hosts. Only hosts see
// allows are included.
func (h *Handler) sessionSummaries(see func(string) bool) []any {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	local := h.opts.Registry.Summaries(ctx)
	out := make([]any, 0, len(local))
	for _, summary := range local {
		out = append(out, summary)
	}
	if h.opts.Federation == nil {
		return out
	}
	for _, host := range h.opts.Federation.Hosts() {
		if len(host.Snapshot) == 0 || !see(host.ID) {
			continue
		}
		var snapshot struct {
			Agents []map[string]any `json:"agents"`
		}
		if json.Unmarshal(host.Snapshot, &snapshot) != nil {
			continue
		}
		for _, agent := range snapshot.Agents {
			id, _ := agent["id"].(string)
			if id == "" {
				continue
			}
			agent["id"] = remoteSessionID(host.ID, id)
			// A subagent's parent lives on the same host; namespace the
			// link exactly like the id so the UI can nest it.
			if parentID, _ := agent["parentId"].(string); parentID != "" {
				agent["parentId"] = remoteSessionID(host.ID, parentID)
			}
			agent["hostId"] = host.ID
			agent["hostName"] = host.Name
			out = append(out, agent)
		}
	}
	return out
}

func (h *Handler) broadcastClosed(sessionID string) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.mu.Lock()
		sub := c.subs[sessionID]
		if sub != nil {
			sub.stop()
			delete(c.subs, sessionID)
		}
		c.mu.Unlock()
		if sub != nil {
			c.send(agentClosedMessage{sessionRef: sessionRef{sessionID}})
		}
	}
}

// BroadcastAgents pushes the current agent list to every connected client.
func (h *Handler) BroadcastAgents() { h.broadcastAgents() }

func (h *Handler) broadcastAgents() {
	h.agentsMu.Lock()
	defer h.agentsMu.Unlock()
	h.broadcastVisible(func(see func(string) bool) wire.Message {
		return agentsMessage{Agents: h.sessionSummaries(see)}
	})
}

// agentsRefreshDelay batches status-driven session-list refreshes. Every
// connection subscribed to a session sees each status event, and a turn
// emits several in quick succession; each refresh sends the whole list to
// every browser.
const agentsRefreshDelay = 250 * time.Millisecond

// scheduleAgentsBroadcast sends one session-list refresh after
// agentsRefreshDelay, however many requests arrive meanwhile.
func (h *Handler) scheduleAgentsBroadcast() {
	if !h.agentsRefreshPending.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(agentsRefreshDelay, func() {
		h.agentsRefreshPending.Store(false)
		h.broadcastAgents()
	})
}

// sendWorkspaceEntries answers list_workspace_entries for a session's
// workspace or, from quick send, the repository a paddler's sessions start in.
func (c *connection) sendWorkspaceEntries(m clientMessage) {
	var entries []registry.WorkspaceEntry
	var err error
	switch {
	case m.SessionID != "":
		entries, err = c.server.opts.Registry.ListWorkspaceEntries(context.Background(), m.SessionID, m.Path)
	case m.Paddler != "" && c.server.opts.Paddlers != nil:
		var root string
		if root, err = c.server.opts.Paddlers.Workspace(context.Background(), m.Paddler); err == nil {
			entries, err = registry.ListDirEntries(context.Background(), root, m.Path)
		}
	default:
		err = errors.New("sessionId or paddler is required")
	}
	if err != nil {
		slog.Debug("workspace entries unavailable", "session_id", m.SessionID, "paddler", m.Paddler, "path", m.Path, "err", err)
		c.send(workspaceEntriesMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	if entries == nil {
		entries = []registry.WorkspaceEntry{}
	}
	c.send(workspaceEntriesMessage{reply: replyTo(m), Entries: entries})
}

func (c *connection) listAgents(m clientMessage) {
	started := time.Now()
	c.server.agentsMu.Lock()
	sessions := c.server.sessionSummaries(c.server.sees(c.scope))
	c.send(agentsMessage{reply: replyTo(m), Agents: sessions})
	c.server.agentsMu.Unlock()
	slog.Info("websocket session listing completed", "connection_id", c.id, "sessions", len(sessions), "elapsed_ms", time.Since(started).Milliseconds())
}

func (c *connection) spawnAgent(m clientMessage) {
	// The adapter may retain a context derived from spawnCtx, so stop
	// forwarding reports once the spawn has been acknowledged.
	var spawnDone atomic.Bool
	spawnCtx := progress.With(context.Background(), func(phase string) {
		if spawnDone.Load() {
			return
		}
		slog.Info("spawn progress", "corr_id", strings.Trim(string(m.CorrID), `"`), "agent", m.Spec.Agent, "phase", phase)
		c.send(spawnProgressMessage{reply: replyTo(m), Phase: phase})
	})
	sess, err := c.server.launch(spawnCtx, m.Spec)
	spawnDone.Store(true)
	if err != nil {
		c.commandError(m, err)
		return
	}
	if c.server.opts.Federation != nil {
		c.server.broadcastAgents()
	}
	c.commandAck(m, sess.ID)
	// The spawn recorded a profile use; refresh every cached palette.
	c.server.broadcastProfiles("spawn_agent")
}

func (c *connection) resumeSession(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		Resume(context.Context, string, string, string, string) (*session.Session, error)
	})
	if !ok {
		c.commandError(m, errors.New("session resume is unsupported"))
		return
	}
	sess, err := backend.Resume(lineage.With(context.Background(), lineage.Source{Kind: lineage.User}), m.ExternalSessionID, m.Agent, m.CWD, m.Source)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, sess.ID)
}

func (c *connection) forkSession(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		Fork(context.Context, registry.ForkRequest) (*session.Session, error)
	})
	if !ok {
		c.commandError(m, errors.New("session fork is unsupported"))
		return
	}
	slog.Info("fork requested", "session_id", m.SessionID, "seq", m.Seq, "edit", m.Edit)
	sess, err := backend.Fork(context.Background(), registry.ForkRequest{SourceID: m.SessionID, AtSeq: m.Seq, Edit: m.Edit, Blocks: m.Blocks})
	if sess != nil {
		c.server.broadcastAgents()
	}
	if err != nil {
		if sess != nil {
			c.send(ackMessage{reply: replyTo(m), SessionID: &sess.ID, Error: err.Error()})
			return
		}
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) closeAgent(m clientMessage) {
	deleteWorktree := true
	if m.DeleteWorktree != nil {
		deleteWorktree = *m.DeleteWorktree
	}
	slog.Info("closing agent", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "deinit_submodules", m.DeinitSubmodules)
	children := c.server.opts.Registry.SubagentIDs(m.SessionID)
	closed, err := c.server.opts.Registry.Close(context.Background(), m.SessionID, m.Force, deleteWorktree, m.DeinitSubmodules)
	if err != nil {
		slog.Warn("close agent failed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "deinit_submodules", m.DeinitSubmodules, "error", err)
		c.commandError(m, err)
		return
	}
	if !closed {
		// Deleting a session that is already gone is the outcome the user
		// asked for. Re-announce the close so any stale view drops it.
		slog.Info("close agent found no open session; treating as already closed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree)
	}
	slog.Info("agent closed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "subagents", len(children))
	c.server.broadcastClosed(m.SessionID)
	for _, child := range children {
		c.server.broadcastClosed(child)
	}
	if c.server.opts.Federation != nil || len(children) > 0 {
		c.server.broadcastAgents()
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) closePreview(m clientMessage) {
	preview, err := c.server.opts.Registry.ClosePreview(context.Background(), m.SessionID)
	if err != nil {
		c.send(closePreviewMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	if preview == nil {
		// Already closed (e.g. a stale list on another client or relay):
		// nothing is at risk, so let the close go through as a no-op.
		slog.Info("close preview for session that is already gone", "session_id", m.SessionID)
		preview = &workspace.ClosePreview{}
	}
	c.send(closePreviewMessage{reply: replyTo(m), Preview: preview})
}

func (c *connection) diff(m clientMessage) {
	diff, err := c.server.opts.Registry.Diff(context.Background(), m.SessionID)
	if err != nil {
		c.send(diffMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(diffMessage{reply: replyTo(m), Diff: diff})
}

func (c *connection) restartHarness(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if err := c.server.opts.Registry.RestartHarness(context.Background(), m.SessionID); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) mergeBack(m clientMessage) {
	c.send(ackMessage{reply: replyTo(m), SessionID: &m.SessionID, Error: "merge_back not implemented yet"})
}

func (c *connection) renameAgent(m clientMessage) {
	if err := c.server.opts.Registry.Rename(m.SessionID, m.Name); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) resolveNameSuggestion(m clientMessage) {
	if err := c.server.opts.Registry.ResolveNameSuggestion(m.SessionID, m.Accept); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) generateAgentName(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if _, err := c.server.opts.Registry.GenerateName(c.ctx, m.SessionID); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) reorderSession(m clientMessage) {
	if err := c.server.opts.Registry.Reorder(m.SessionID, m.TargetSessionID, m.After); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) markSessionRead(m clientMessage) {
	changed, err := c.server.opts.Registry.MarkRead(m.SessionID, m.Seq)
	if err != nil {
		c.commandError(m, err)
		return
	}
	if c.server.opts.OnSessionRead != nil {
		c.server.opts.OnSessionRead(m.SessionID, m.Seq)
	}
	// The marker rides in agent summaries, which a federation host also
	// relays to its parent, so acknowledging a turn on any UI clears it on
	// every other one.
	if changed {
		c.server.broadcastAgents()
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) setMode(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if m.ModeID == "" {
		c.commandError(m, errors.New("modeId is required"))
		return
	}
	if err := c.server.opts.Registry.SetMode(context.Background(), sess.ID, m.ModeID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) setConfigOption(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if m.ConfigID == "" || m.Value == nil {
		c.commandError(m, errors.New("configId and value are required"))
		return
	}
	if err := c.server.opts.Registry.SetConfigOption(context.Background(), sess.ID, m.ConfigID, m.Value); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) listWorkspaceEntries(m clientMessage) {
	if m.SessionID == "" && m.Paddler != "" {
		// Resolving a paddler's workspace reads its home through Git;
		// keep that off the read loop.
		go c.sendWorkspaceEntries(m)
		return
	}
	c.sendWorkspaceEntries(m)
}

func (c *connection) listGitRefs(m clientMessage) {
	refs, err := c.server.opts.Registry.ListGitRefs(context.Background(), m.Repo)
	if err != nil {
		c.send(gitRefsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	if refs == nil {
		refs = []workspace.GitRefInfo{}
	}
	c.send(gitRefsMessage{reply: replyTo(m), Refs: refs})
}

func (c *connection) listAgentCatalog(m clientMessage) {
	c.send(agentCatalogMessage{reply: replyTo(m), Catalog: c.server.opts.Registry.AgentCatalog()})
}

func (c *connection) listSessions(m clientMessage) {
	if c.server.opts.History != nil {
		c.server.opts.History.TriggerStale("")
	}
	backend, ok := c.server.opts.Registry.(interface {
		ResumeCatalog(context.Context) (registry.ResumeCatalog, error)
	})
	if !ok {
		c.commandError(m, errors.New("session resume is unsupported"))
		return
	}
	if c.server.opts.Semantic != nil {
		// The Resume palette lists sessions as it opens; a search follows.
		c.server.opts.Semantic.Warm()
	}
	// Listing launches every agent to ask for its sessions, which must not
	// hold up the searches typed meanwhile.
	go func() {
		catalog, err := backend.ResumeCatalog(context.Background())
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.send(sessionsMessage{reply: replyTo(m), Catalog: catalog})
	}()
}
