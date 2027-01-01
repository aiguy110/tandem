package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

// Resume focuses an existing live session, restores a closed Tandem row, or
// imports an ACP/history session using only the selected agent's configured
// resume policy. Source disambiguates history policy from ACP discovery.
func (r *Registry) Resume(ctx context.Context, externalSessionID, agent, cwd, source string) (*session.Session, error) {
	// Tandem catalog rows send their durable session ID.  It is deliberately
	// distinct from the agent's opaque external ID, and lets us recover the
	// persisted worktree even when that external ID has changed or is missing
	// from a history-search result.
	if source == "tandem" {
		rec, err := r.store.Session(externalSessionID)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			slog.Info("resuming Tandem session by durable ID", "session_id", rec.ID, "workspace_cwd", rec.CWD)
			return r.resumeTandemRecord(ctx, rec)
		}
	}
	for _, s := range r.List() {
		if s.Spec.Subagent != nil {
			continue
		}
		sessionAgent := s.Spec.Agent
		if sessionAgent == "" {
			sessionAgent = r.config.ACP.Default
		}
		if s.ExternalSessionID() == externalSessionID && (agent == "" || sessionAgent == agent) {
			return s, nil
		}
	}
	rec, err := r.tandemSession(agent, externalSessionID)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		return r.resumeTandemRecord(ctx, rec)
	}
	if agent == "" || cwd == "" {
		return nil, errors.New("resume: unknown session — agent and cwd are required to resume an external session")
	}
	if source == "history" {
		return r.resumeHistory(ctx, agent, externalSessionID)
	}
	return r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
}

func (r *Registry) resumeTandemRecord(ctx context.Context, rec *store.Session) (*session.Session, error) {
	// A subagent resumes as part of its root session's tree.
	if root := r.subagents.root(rec.ID); root != rec.ID {
		parent, err := r.store.Session(root)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			return nil, fmt.Errorf("subagent session %s has no root session %s", rec.ID, root)
		}
		slog.Info("resuming subagent session through its root session", "session_id", rec.ID, "root_session_id", root)
		rec = parent
	}
	if live := r.Get(rec.ID); live != nil {
		return live, nil
	}
	var spec agentadapter.Spec
	if err := json.Unmarshal(rec.Spec, &spec); err != nil {
		return nil, err
	}
	originalCWD := rec.CWD
	_, statErr := os.Stat(originalCWD)
	missingWorktree := spec.Workspace.Kind == workspace.KindWorktree && os.IsNotExist(statErr)
	back, err := r.workspace.Reattach(ctx, spec.Workspace, rec.CWD)
	rec.CWD = back.CWD
	if err != nil {
		slog.Warn("failed to reattach Tandem session workspace", "session_id", rec.ID, "workspace_kind", spec.Workspace.Kind, "workspace_cwd", originalCWD, "branch", spec.Workspace.Branch, "error", err)
		return nil, err
	}
	if missingWorktree {
		slog.Info("reattached missing Tandem worktree", "session_id", rec.ID, "workspace_cwd", rec.CWD, "branch", spec.Workspace.Branch)
	}
	if err := r.store.ReopenSession(rec.ID); err != nil {
		return nil, err
	}
	rec.ClosedAt, rec.Status = nil, "idle"
	resume := ""
	if rec.ExternalSessionID != nil {
		resume = *rec.ExternalSessionID
	}
	// Same rationale as RestoreAll: an ACP session that never saw a prompt may
	// never have been persisted by the agent harness, so loading it after the
	// live connection is gone fails. Start a fresh ACP session in its durable
	// workspace instead.
	if prompted, err := hasUserMessage(r.store, rec.ID); err == nil && !prompted {
		resume = ""
	}
	s, err := r.start(ctx, *rec, spec, resume)
	if err != nil {
		return nil, err
	}
	noteRebuiltBranch(s, back.Rebuilt)
	// Its close cascaded to its subagents; bring their transcripts back too.
	r.reopenSubagents(rec.ID)
	return s, nil
}

func (r *Registry) tandemSession(agent, externalSessionID string) (*store.Session, error) {
	rows, err := r.store.AllSessions()
	if err != nil {
		return nil, err
	}
	var match *store.Session
	matchAgent := ""
	for i := range rows {
		rec := rows[i]
		if rec.ExternalSessionID == nil || *rec.ExternalSessionID != externalSessionID {
			continue
		}
		var spec agentadapter.Spec
		if json.Unmarshal(rec.Spec, &spec) != nil || spec.Subagent != nil {
			continue
		}
		specAgent := spec.Agent
		if specAgent == "" {
			specAgent = r.config.ACP.Default
		}
		if agent != "" && specAgent != agent {
			continue
		}
		copy := rec
		if agent != "" {
			// AllSessions is newest-first, matching catalog precedence among
			// multiple durable rows for one vendor identity.
			return &copy, nil
		}
		if match != nil && matchAgent != specAgent {
			return nil, errors.New("resume: session ID is ambiguous — agent is required")
		}
		if match == nil {
			match, matchAgent = &copy, specAgent
		}
	}
	return match, nil
}

func (r *Registry) resumeHistory(ctx context.Context, agent, externalSessionID string) (*session.Session, error) {
	var imported *store.HistorySession
	history, err := r.store.HistorySessions("history")
	if err != nil {
		return nil, err
	}
	for i := range history {
		if history[i].Agent == agent && history[i].ExternalID == externalSessionID {
			imported = &history[i]
			break
		}
	}
	if imported == nil {
		return nil, errors.New("resume: selected history session is no longer indexed")
	}
	// A subagent transcript resumes as part of its root session's tree.
	if imported.ParentExternalID != "" {
		root, ok := historyRoot(*imported, history)
		if !ok {
			return nil, errors.New("resume: the subagent transcript's root session is not indexed")
		}
		slog.Info("resuming history subagent through its root session", "agent", agent, "external_id", externalSessionID, "root_external_id", root.ExternalID)
		return r.Resume(ctx, root.ExternalID, agent, root.CWD, "history")
	}
	entry := r.historyCatalogSession(*imported)
	if !entry.Resumable {
		return nil, fmt.Errorf("resume: %s", entry.ResumeError)
	}
	// The indexed source, not mutable client input, owns the workspace used to
	// resume imported history.
	s, err := r.spawnHistory(ctx, agent, imported.CWD, externalSessionID)
	if err != nil {
		return nil, err
	}
	r.materializeHistorySubagents(s.ID, *imported, history)
	return s, nil
}

// spawnHistory starts an imported history session with its agent's
// configured resume policy.
func (r *Registry) spawnHistory(ctx context.Context, agent, cwd, externalSessionID string) (*session.Session, error) {
	def := r.config.Agents[agent]
	switch def.History.Resume {
	case "acp":
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
	case "terminal":
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
	default:
		if def.ACP != nil || r.config.ACP.Override != nil {
			s, acpErr := r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
			if acpErr == nil {
				return s, nil
			}
			if def.Terminal != nil && len(def.Terminal.Args) > 0 {
				s, terminalErr := r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
				if terminalErr == nil {
					return s, nil
				}
				return nil, fmt.Errorf("resume: ACP load failed (%v); terminal fallback failed (%v)", acpErr, terminalErr)
			}
			return nil, fmt.Errorf("resume: ACP load failed: %w", acpErr)
		}
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
	}
}

func (r *Registry) spawnResumed(ctx context.Context, agent, cwd, externalSessionID, adapter string) (*session.Session, error) {
	spec, err := r.resolve(agentadapter.Spec{Adapter: adapter, Agent: agent, Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
	if err != nil {
		return nil, err
	}
	name := r.roster.claimName("")
	p, err := r.provisionOrJoin(ctx, spec.Workspace, name)
	if err != nil {
		r.roster.releaseName(name)
		return nil, err
	}
	spec.Name, spec.Workspace = name, p.Workspace
	if adapter == "pty" {
		terminal := spec.ResolvedLaunch.Terminal
		if terminal == nil || len(terminal.ResumeArgs) == 0 {
			r.rollback(ctx, spec.Workspace, p)
			r.roster.releaseName(name)
			return nil, fmt.Errorf("agent has no resumable terminal command configured: %s", agent)
		}
		terminal.StartArgs = expand(terminal.ResumeArgs, name, name, p.CWD, externalSessionID)
	}
	raw, _ := json.Marshal(spec)
	rec := store.Session{ID: name, Name: name, Spec: raw, CWD: p.CWD, ExternalSessionID: &externalSessionID, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err = r.store.UpsertSession(rec); err == nil {
		r.recordOrigin(name, lineage.From(ctx))
		var s *session.Session
		if adapter == "acp" {
			s, err = r.start(ctx, rec, spec, externalSessionID, true)
		} else {
			s, err = r.start(ctx, rec, spec, "")
		}
		if err == nil {
			return s, nil
		}
	}
	_ = r.store.DeleteSession(name)
	r.rollback(ctx, spec.Workspace, p)
	r.roster.releaseName(name)
	return nil, err
}
