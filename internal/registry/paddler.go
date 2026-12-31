package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// PaddlerSpawn describes a session of a standing paddler
// (docs/orchestration.md). Repo is the repository the session gets a fresh
// worktree of. Profile is a launch profile reference (id or unique name); ""
// uses the repo's most recent profile, else the default harness, like an
// `@new-repo-session:` spawn. PermissionMode, when set, overrides the
// profile's harness permission mode.
type PaddlerSpawn struct {
	Repo           string
	Profile        string
	PermissionMode string
	Paddler        agentadapter.PaddlerSpec
	Task           string
	// Name is the session's display name; empty names it after the slug as
	// a placeholder the auto-titler replaces from the first prompt.
	Name string
	// Browser is a saved browser profile reference (id or unique name) the
	// session's default browser starts from; "" starts it fresh.
	Browser string
	// Sandbox, when set, names the sandbox the session runs in, replacing any
	// other workspace, a configured one included (docs/sandboxes.md).
	Sandbox string
	// OneOff means Profile was chosen for this session alone, so it does not
	// become the repo's most recent profile.
	OneOff bool
	// Launch, when set, is the launch the user configured. Its workspace,
	// harness, settings and name replace Repo, Profile, PermissionMode and
	// Name, and a browser profile it names replaces Browser.
	Launch *agentadapter.Spec
}

// ErrSpawnRollback means a failed launch may have left a session behind.
var ErrSpawnRollback = errors.New("could not roll back the session launch")

// SpawnPaddler starts a session of a paddler in a fresh worktree of
// req.Repo, named req.Name or else after the paddler's slug.
func (r *Registry) SpawnPaddler(ctx context.Context, req PaddlerSpawn) (*session.Session, error) {
	if req.Repo == "" || req.Paddler.Slug == "" {
		return nil, errors.New("paddler spawn needs a repo and a slug")
	}
	if l := req.Launch; l != nil {
		req.Name = l.Name
		if l.Profile != nil && l.Profile.Snapshot != "" {
			req.Browser = l.Profile.Snapshot
		}
	}
	name, nameSource := req.Paddler.Slug, store.NameGenerated
	if req.Name != "" {
		nameSource = store.NameFixed
		if r.nameTaken(req.Name) {
			return nil, fmt.Errorf("an agent named %q already exists", req.Name)
		}
		name = req.Name
	}
	ident := req.Paddler
	if req.Browser != "" {
		snap, err := r.ResolveBrowserProfile(req.Browser)
		if err != nil {
			return nil, fmt.Errorf("paddler browser: %w", err)
		}
		ident.Browser = snap.ID
	}
	spec := agentadapter.Spec{
		Adapter:   "acp",
		Name:      name,
		Workspace: workspace.Workspace{Kind: workspace.KindWorktree, Repo: req.Repo},
		Paddler:   &ident,
	}
	profileRef := req.Profile
	if req.Launch != nil {
		profileRef = ""
		spec = *req.Launch
		spec.Name, spec.Paddler = name, &ident
		if spec.Profile != nil {
			profileRef = spec.Profile.ID
		}
	} else {
		profile, err := r.paddlerLaunchProfile(req.Repo, profileRef)
		if err != nil {
			return nil, err
		}
		if profile != nil {
			profileRef = profile.ID
			spec.Agent, spec.Harness = profile.Agent, profile.Harness
			spec.Profile = &agentadapter.ProfileSpec{
				ID: profile.ID, Model: profile.Model, Effort: profile.Effort,
				Permission: profile.Permission, Snapshot: profile.SnapshotID, OneOff: req.OneOff,
			}
		} else if req.PermissionMode != "" {
			profile = &store.Profile{Name: "default harness"}
		}
		if profile != nil {
			if req.PermissionMode != "" {
				profile.Permission = req.PermissionMode
			}
			spec.SessionConfig, err = r.profileSessionConfig(ctx, *profile, req.Repo)
			if err != nil {
				return nil, err
			}
		}
	}
	if req.Sandbox != "" {
		spec.Workspace = workspace.Workspace{Kind: workspace.KindSandbox, Sandbox: req.Sandbox}
	}
	slog.Info("spawning paddler session", "paddler", ident.Slug, "primary", ident.Primary, "configured", req.Launch != nil, "workspace_kind", spec.Workspace.Kind, "sandbox", spec.Workspace.Sandbox, "repo", spec.Workspace.Repo, "cwd", spec.Workspace.CWD, "profile", profileRef, "permission_mode", req.PermissionMode, "browser_profile", ident.Browser, "context_bytes", len(ident.Context))
	s, err := r.spawn(ctx, spec, nameSource)
	if err != nil {
		slog.Warn("paddler session spawn failed", "paddler", ident.Slug, "repo", spec.Workspace.Repo, "cwd", spec.Workspace.CWD, "error", err)
		return nil, err
	}
	slog.Info("paddler session spawned", "paddler", ident.Slug, "session_id", s.ID, "agent", s.Spec.Agent, "primary", ident.Primary)
	if req.Task != "" {
		go s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: req.Task}})
	}
	return s, nil
}

// paddlerLaunchProfile is shared by fresh paddler spawns and quota lookups.
func (r *Registry) paddlerLaunchProfile(repo, ref string) (*store.Profile, error) {
	if ref == "" {
		recent, err := r.store.ProfileRecency(repo)
		if err != nil || len(recent) == 0 {
			return nil, err
		}
		ref = recent[0]
	}
	return r.resolveProfileRef(ref)
}

// SessionPaddler returns the paddler recorded on a session's stored spec,
// or nil. Unlike the live session's Spec it reflects a promotion.
func (r *Registry) SessionPaddler(sessionID string) *agentadapter.PaddlerSpec {
	if s := r.Get(sessionID); s != nil && s.Spec.Paddler != nil {
		return s.Spec.Paddler
	}
	rec, err := r.store.Session(sessionID)
	if err != nil || rec == nil {
		return nil
	}
	var spec struct {
		Paddler *agentadapter.PaddlerSpec `json:"paddler"`
	}
	if json.Unmarshal(rec.Spec, &spec) != nil {
		return nil
	}
	return spec.Paddler
}
