package registry

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

// OnSessionClosed registers cb to run after a session is closed by a user (not
// when the daemon merely shuts down). It runs synchronously on the closing
// goroutine and must not block.
func (r *Registry) OnSessionClosed(cb func(sessionID string)) {
	r.messagingMu.Lock()
	r.closeHooks = append(r.closeHooks, cb)
	r.messagingMu.Unlock()
}

// OnSessionStarted registers cb to run for every session as it starts,
// including restores and subagent sessions. Register before restoring agents
// so every session is observed. It runs synchronously and must not block.
func (r *Registry) OnSessionStarted(cb func(*session.Session)) {
	r.messagingMu.Lock()
	r.startHooks = append(r.startHooks, cb)
	r.messagingMu.Unlock()
}

func (r *Registry) runStartHooks(s *session.Session) {
	r.messagingMu.RLock()
	hooks := append([]func(*session.Session){}, r.startHooks...)
	r.messagingMu.RUnlock()
	for _, hook := range hooks {
		hook(s)
	}
}

func (r *Registry) runCloseHooks(sessionID string) {
	r.messagingMu.RLock()
	hooks := append([]func(string){}, r.closeHooks...)
	r.messagingMu.RUnlock()
	for _, hook := range hooks {
		hook(sessionID)
	}
}

// IdentitySpawn describes a session of a standing identity
// (docs/orchestration.md). Repo is the repository the session gets a fresh
// worktree of. Profile is a launch profile reference (id or unique name); ""
// uses the repo's most recent profile, else the default harness, like an
// `@new-repo-session:` spawn. PermissionMode, when set, overrides the
// profile's harness permission mode.
type IdentitySpawn struct {
	Repo           string
	Profile        string
	PermissionMode string
	Identity       agentadapter.IdentitySpec
	Task           string
}

// SpawnIdentity starts a session of an identity in a fresh worktree of
// req.Repo, named after the identity's slug.
func (r *Registry) SpawnIdentity(ctx context.Context, req IdentitySpawn) (*session.Session, error) {
	if req.Repo == "" || req.Identity.Slug == "" {
		return nil, errors.New("identity spawn needs a repo and a slug")
	}
	ident := req.Identity
	spec := agentadapter.Spec{
		Adapter:   "acp",
		Name:      ident.Slug,
		Workspace: workspace.Workspace{Kind: workspace.KindWorktree, Repo: req.Repo},
		Identity:  &ident,
	}
	profileRef := req.Profile
	if profileRef == "" {
		recent, err := r.store.ProfileRecency(req.Repo)
		if err != nil {
			return nil, err
		}
		if len(recent) > 0 {
			profileRef = recent[0]
		}
	}
	if profileRef != "" {
		profile, err := r.resolveProfileRef(profileRef)
		if err != nil {
			return nil, err
		}
		launch := *profile
		if req.PermissionMode != "" {
			// Validated against the harness's modes like a profile's own.
			launch.Permission = req.PermissionMode
		}
		config, err := r.profileSessionConfig(ctx, launch, req.Repo)
		if err != nil {
			return nil, err
		}
		spec.Agent, spec.Harness, spec.SessionConfig = profile.Agent, profile.Harness, config
		spec.Profile = &agentadapter.ProfileSpec{
			ID: profile.ID, Model: profile.Model, Effort: profile.Effort,
			Permission: profile.Permission, Snapshot: profile.SnapshotID,
		}
	} else if req.PermissionMode != "" {
		config, err := r.profileSessionConfig(ctx, store.Profile{Name: "default harness", Permission: req.PermissionMode}, req.Repo)
		if err != nil {
			return nil, err
		}
		spec.SessionConfig = config
	}
	slog.Info("spawning identity session", "identity", ident.Slug, "primary", ident.Primary, "repo", req.Repo, "profile", profileRef, "permission_mode", req.PermissionMode, "context_bytes", len(ident.Context))
	s, err := r.Spawn(ctx, spec)
	if err != nil {
		slog.Warn("identity session spawn failed", "identity", ident.Slug, "repo", req.Repo, "error", err)
		return nil, err
	}
	slog.Info("identity session spawned", "identity", ident.Slug, "session_id", s.ID, "agent", s.Spec.Agent, "primary", ident.Primary)
	if req.Task != "" {
		go s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: req.Task}})
	}
	return s, nil
}

// SessionIdentity returns the identity recorded on a session's stored spec,
// or nil. Unlike the live session's Spec it reflects a promotion.
func (r *Registry) SessionIdentity(sessionID string) *agentadapter.IdentitySpec {
	if s := r.Get(sessionID); s != nil && s.Spec.Identity != nil {
		return s.Spec.Identity
	}
	rec, err := r.store.Session(sessionID)
	if err != nil || rec == nil {
		return nil
	}
	var spec struct {
		Identity *agentadapter.IdentitySpec `json:"identity"`
	}
	if json.Unmarshal(rec.Spec, &spec) != nil {
		return nil
	}
	return spec.Identity
}
