package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/uploads"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

// Save stores a browser-selected file in the live agent's workspace.
func (r *Registry) Save(id, name string, data []byte) (string, error) {
	r.awaitRestore(id)
	_, cwd := r.roster.lookup(id)
	if cwd == "" {
		return "", errors.New("no such live agent")
	}
	return uploads.Save(cwd, uploads.SessionDir(r.config.UploadsDir, id), name, data)
}

// removeUploads deletes a closed session's upload scratch directory.
func (r *Registry) removeUploads(id string) {
	dir := uploads.SessionDir(r.config.UploadsDir, id)
	if dir == "" {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove closed session's uploads failed", "session", id, "dir", dir, "error", err)
	}
}

// HasConfiguredDirectory reports whether an agent's workspace opted into
// retaining uploads in a repository-relative directory.
func (r *Registry) HasConfiguredDirectory(id string) (bool, error) {
	r.awaitRestore(id)
	_, cwd := r.roster.lookup(id)
	if cwd == "" {
		return false, errors.New("no such live agent")
	}
	return uploads.HasConfiguredDirectory(cwd)
}

// WorkspaceEntry is one immediate file-system completion candidate. Paths are
// relative to an agent workspace, or begin with ../ when browsing its parent.
// Directory paths are distinguished so the UI can continue into them without
// having to infer their type from a trailing slash.
type WorkspaceEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

func (r *Registry) ListDirs(ctx context.Context) ([]workspace.RepoInfo, error) {
	live := r.List()
	repos := make(map[string]bool, len(live))
	for _, s := range live {
		if s.Spec.Workspace.Kind == workspace.KindSandbox {
			continue
		}
		p := s.Spec.Workspace.Repo
		if s.Spec.Workspace.Kind == workspace.KindExisting {
			p = s.Spec.Workspace.CWD
		}
		if abs, err := filepath.Abs(p); err == nil {
			repos[abs] = true
		}
	}
	return workspace.ListRepos(ctx, r.config.ProjectRoots, r.config.DirScanDepth, func(p string) bool { abs, _ := filepath.Abs(p); return repos[abs] })
}

// ListWorkspaceEntries returns the direct children of dir in a live agent's
// workspace, its immediate parent, or the daemon user's home directory. The
// workspacefs boundary protects each root from path and symlink escapes even
// though this is a browser-facing convenience API.
func (r *Registry) ListWorkspaceEntries(ctx context.Context, id, dir string) ([]WorkspaceEntry, error) {
	r.awaitRestore(id)
	_, cwd := r.roster.lookup(id)
	if cwd == "" {
		return nil, errors.New("no such live agent")
	}
	return ListDirEntries(ctx, cwd, dir)
}

// ListDirEntries returns the direct children of dir resolved against cwd,
// its immediate parent, or the daemon user's home directory, under the same
// rules as ListWorkspaceEntries. Quick send uses it with a paddler's
// workspace, which has no live session to name.
func ListDirEntries(ctx context.Context, cwd, dir string) ([]WorkspaceEntry, error) {
	// This browser protocol is deliberately relative even though workspacefs can
	// safely accept an absolute path within the root. Keeping the public result
	// relative makes it directly insertable as an @ mention and prevents a
	// malformed client request from changing that contract. A single leading
	// "../" opts into the workspace's immediate parent, and "~/" opts into the
	// daemon user's home directory; neither can escape its selected root.
	if filepath.IsAbs(dir) {
		return nil, errors.New("workspace path must be relative")
	}
	root, fsDir := cwd, ""
	if dir == "~" || strings.HasPrefix(dir, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("find user home directory: %w", err)
		}
		root = home
		fsDir = strings.TrimPrefix(dir, "~")
		fsDir = strings.TrimPrefix(fsDir, string(filepath.Separator))
		fsDir = filepath.Clean(fsDir)
		if fsDir == "." {
			fsDir = ""
		}
		if fsDir == ".." || strings.HasPrefix(fsDir, ".."+string(filepath.Separator)) {
			return nil, errors.New("home path escapes its root")
		}
		dir = "~"
		if fsDir != "" {
			dir = filepath.Join(dir, fsDir)
		}
	} else {
		dir = filepath.Clean(dir)
		if dir == "." {
			dir = ""
		}
		fsDir = dir
	}
	if dir == ".." {
		root, fsDir = filepath.Dir(cwd), ""
	} else if strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
		root, fsDir = filepath.Dir(cwd), strings.TrimPrefix(dir, ".."+string(filepath.Separator))
		if fsDir == ".." || strings.HasPrefix(fsDir, ".."+string(filepath.Separator)) {
			return nil, errors.New("workspace path escapes its parent")
		}
	}
	fsys, err := workspacefs.Open(root)
	if err != nil {
		return nil, err
	}
	defer fsys.Close()
	entries, err := fsys.ReadDir(fsDir)
	if err != nil {
		return nil, err
	}
	result := make([]WorkspaceEntry, 0, len(entries))
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		// Git internals are not useful prompt references and can be enormous.
		if entry.Name() == ".git" {
			continue
		}
		result = append(result, WorkspaceEntry{
			Path:  filepath.ToSlash(filepath.Join(dir, entry.Name())),
			IsDir: entry.IsDir(),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return strings.ToLower(result[i].Path) < strings.ToLower(result[j].Path)
	})
	return result, nil
}

func (r *Registry) ListGitRefs(ctx context.Context, repo string) ([]workspace.GitRefInfo, error) {
	refs, err := workspace.ListGitRefs(ctx, repo)
	if err != nil {
		return nil, err
	}
	repoRoot, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	rows, err := r.store.AllSessions()
	if err != nil {
		return nil, err
	}
	byBranch := make(map[string]workspace.GitRefTandem)
	for _, row := range rows {
		var spec agentadapter.Spec
		if json.Unmarshal(row.Spec, &spec) != nil || spec.Workspace.Kind != workspace.KindWorktree || spec.Workspace.Branch == "" {
			continue
		}
		storedRoot, absErr := filepath.Abs(spec.Workspace.Repo)
		if absErr != nil || storedRoot != repoRoot {
			continue
		}
		ref := "refs/heads/" + spec.Workspace.Branch
		if _, exists := byBranch[ref]; exists {
			continue
		}
		meta := workspace.GitRefTandem{SessionID: row.ID, SessionName: row.Name, Live: r.Get(row.ID) != nil, Closed: row.ClosedAt != nil}
		if integration := spec.Workspace.Integration; integration != nil {
			meta.IntegrationRef, meta.IntegrationKind = integration.Ref, integration.Kind
		}
		byBranch[ref] = meta
	}
	for i := range refs {
		if meta, ok := byBranch[refs[i].Ref]; ok {
			copy := meta
			refs[i].Tandem = &copy
		}
	}
	return refs, nil
}

// OpenUserShell lazily spawns the user's escape-hatch shell (Terminal tab) in
// the agent's worktree. It runs independently of the agent adapter, so it is
// unaffected by ACP↔CLI handoffs.
func (r *Registry) OpenUserShell(id string, cols, rows uint16) error {
	r.awaitRestore(id)
	s, cwd := r.roster.lookup(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if ws := s.Spec.Workspace; ws.Kind == workspace.KindSandbox {
		return s.OpenUserShellCommand(func() ([]string, []string, error) {
			cmd, err := sandboxCommand(r.sandboxes, ws, id, cwd, []string{"/bin/sh", "-c", "command -v bash >/dev/null && exec bash; exec sh"}, nil, true)
			return cmd.Argv(), cmd.Env, err
		}, cols, rows)
	}
	return s.OpenUserShell(cwd, cols, rows)
}

// OpenAuthTerminal runs the agent's terminal sign-in method in the session's
// Terminal tab (ACP auth methods; see session.OpenAuthTerminal).
func (r *Registry) OpenAuthTerminal(ctx context.Context, id, methodID string, cols, rows uint16) error {
	r.awaitRestore(id)
	s, cwd := r.roster.lookup(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	return s.OpenAuthTerminal(ctx, cwd, methodID, cols, rows)
}

// ClosePreview reports what closing an agent would discard. It returns nil
// when no open session (live or durable) remains under id: closing it is a
// no-op.
func (r *Registry) ClosePreview(ctx context.Context, id string) (*workspace.ClosePreview, error) {
	r.awaitRestore(id)
	s, cwd := r.roster.lookup(id)
	var ws workspace.Workspace
	if s != nil {
		ws = s.Spec.Workspace
	} else {
		// A durable row whose ACP child could not be restored is still
		// closable (see Close), and its worktree still deserves a preview.
		rec, err := r.store.Session(id)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return nil, nil
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, fmt.Errorf("decode orphaned agent workspace: %w", err)
		}
		ws, cwd = spec.Workspace, rec.CWD
		if _, err := os.Stat(cwd); errors.Is(err, os.ErrNotExist) {
			slog.Info("close preview for orphaned session with missing workspace", "session_id", id, "cwd", cwd)
			return &workspace.ClosePreview{Kind: ws.Kind}, nil
		}
	}
	preview, err := r.workspace.ClosePreview(ctx, cwd, ws)
	if err != nil {
		return nil, err
	}
	preview.Cohabitants = r.Cohabitants(cwd, id)
	return &preview, nil
}

func (r *Registry) Diff(ctx context.Context, id string) (*workspace.Diff, error) {
	s := r.Get(id)
	if s == nil {
		return nil, fmt.Errorf("no such agent: %s", id)
	}
	diff, err := r.workspace.Diff(ctx, r.CWD(id), s.Spec.Workspace)
	return &diff, err
}
