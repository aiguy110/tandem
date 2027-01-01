// Package workspace manages Tandem's isolated Git worktrees and repository discovery.
package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

//ts:name WorkspaceKind
type Kind string

const (
	KindWorktree Kind = "worktree"
	KindExisting Kind = "existing"
	// KindSandbox is a directory only the session's container writes to
	// (docs/sandboxes.md). Its content is untrusted: Git must never run on it
	// on the host, where repository config and hooks would execute.
	KindSandbox Kind = "sandbox"
)

//ts:name GitRefKind
type RefKind string

const (
	RefLocalBranch  RefKind = "local-branch"
	RefRemoteBranch RefKind = "remote-branch"
	RefTag          RefKind = "tag"
	RefDetached     RefKind = "detached"
)

//ts:name WorkspaceSource
type Source struct {
	Ref    string `json:"ref"`
	Commit string `json:"commit,omitempty"`
}

//ts:name WorkspaceIntegration
type Integration struct {
	Kind RefKind `json:"kind"`
	Ref  string  `json:"ref"`
}

// Workspace deliberately mirrors the Node SpawnSpec workspace JSON. Fields not
// applicable to KindExisting are omitted, preserving persisted-record compatibility.
type Workspace struct {
	Kind        Kind         `json:"kind"`
	CWD         string       `json:"cwd,omitempty"`
	Repo        string       `json:"repo,omitempty"`
	Branch      string       `json:"branch,omitempty"`
	BranchMode  string       `json:"branchMode,omitempty" ts:"'create' | 'attach'"`
	Source      *Source      `json:"source,omitempty"`
	Integration *Integration `json:"integration,omitempty"`
	BaseRef     string       `json:"baseRef,omitempty"`
	// Sandbox names the sandbox definition of a KindSandbox workspace.
	Sandbox string `json:"sandbox,omitempty"`
}

type Config struct {
	WorktreesDir string
	// SandboxesDir holds KindSandbox workspaces.
	SandboxesDir string
}
type Manager struct {
	worktreesDir string
	sandboxesDir string
	git          GitRunner
}
type ProvisionResult struct {
	CWD           string
	Workspace     Workspace
	CreatedBranch bool
	// Shared marks a checkout this agent joined rather than provisioned. It is
	// owned by an earlier agent, so neither rollback nor teardown may touch it
	// on this agent's behalf.
	Shared bool
}

type Error struct{ Code, Detail string }

func (e *Error) Error() string           { return e.Code + ": " + e.Detail }
func IsCode(err error, code string) bool { var e *Error; return errors.As(err, &e) && e.Code == code }

// GitRunner centralizes cancellable, shell-free Git invocation and diagnostics.
type GitRunner struct{ Path string }

// gitEnv keeps reads such as `git status` and `git diff` from taking
// index.lock just to refresh the index. One killed at a deadline would leave
// the lock behind and block every later write to that repository.
func gitEnv() []string { return append(os.Environ(), "GIT_OPTIONAL_LOCKS=0") }

func (g GitRunner) Run(ctx context.Context, cwd string, args ...string) (string, error) {
	bin := g.Path
	if bin == "" {
		bin = "git"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cwd
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("git %s (cwd=%s) failed: %s", strings.Join(args, " "), cwd, detail)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func New(config Config) *Manager {
	return NewWithGit(config, GitRunner{})
}
func NewWithGit(config Config, git GitRunner) *Manager {
	return &Manager{worktreesDir: config.WorktreesDir, sandboxesDir: config.SandboxesDir, git: git}
}

// InSandbox reports whether path lies in the directories sandboxed agents
// write to, which no host process may use as its working directory.
func (m *Manager) InSandbox(path string) bool {
	if m.sandboxesDir == "" || path == "" {
		return false
	}
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		return p
	}
	rel, err := filepath.Rel(resolve(m.sandboxesDir), resolve(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (m *Manager) provisionSandbox(ws Workspace, sessionName string) (ProvisionResult, error) {
	if m.sandboxesDir == "" || ws.Sandbox == "" || ws.Sandbox != filepath.Base(ws.Sandbox) || ws.Sandbox == ".." || ws.Sandbox == "." {
		return ProvisionResult{}, &Error{"invalid_workspace", "a sandbox workspace needs a sandbox name"}
	}
	session := filepath.Join(m.sandboxesDir, ws.Sandbox, "sessions", url.PathEscape(sessionName))
	if err := os.MkdirAll(filepath.Dir(session), 0o700); err != nil {
		return ProvisionResult{}, err
	}
	// A leftover directory holds another session's files and access grant.
	if err := os.Mkdir(session, 0o700); err != nil {
		return ProvisionResult{}, &Error{"sandbox_exists", fmt.Sprintf("cannot create the sandbox directory of %s: %v", sessionName, err)}
	}
	cwd := filepath.Join(session, "work")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		return ProvisionResult{}, err
	}
	return ProvisionResult{CWD: cwd, Workspace: Workspace{Kind: KindSandbox, Sandbox: ws.Sandbox, CWD: cwd}}, nil
}

// removeSandbox deletes a session's sandbox directory: its home, work
// directory and access grant.
func (m *Manager) removeSandbox(cwd string) error {
	session := filepath.Dir(cwd)
	if m.sandboxesDir == "" || filepath.Base(cwd) != "work" || filepath.Base(filepath.Dir(session)) != "sessions" ||
		filepath.Dir(filepath.Dir(filepath.Dir(session))) != filepath.Clean(m.sandboxesDir) {
		return &Error{"unmanaged_sandbox", "refusing to remove a directory that is not a session's sandbox: " + cwd}
	}
	err := os.RemoveAll(session)
	if errors.Is(err, os.ErrPermission) {
		// The agent owns its files and may have made directories unreadable.
		_ = filepath.WalkDir(session, func(path string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
		err = os.RemoveAll(session)
	}
	if err != nil {
		return fmt.Errorf("remove sandbox files: %w", err)
	}
	slog.Info("removed sandbox files", "dir", session)
	return nil
}

func (m *Manager) Provision(ctx context.Context, ws Workspace, sessionName string) (ProvisionResult, error) {
	if ws.Kind == KindExisting {
		return m.provisionExisting(ws)
	}
	if ws.Kind == KindSandbox {
		return m.provisionSandbox(ws, sessionName)
	}
	if ws.Kind != KindWorktree {
		return ProvisionResult{}, &Error{"invalid_workspace", fmt.Sprintf("unknown workspace kind: %s", ws.Kind)}
	}
	return m.provisionWorktree(ctx, ws, sessionName)
}

func (m *Manager) provisionExisting(ws Workspace) (ProvisionResult, error) {
	cwd, err := filepath.Abs(ws.CWD)
	if err != nil {
		return ProvisionResult{}, err
	}
	if m.InSandbox(cwd) {
		return ProvisionResult{}, &Error{"sandbox_dir", "a sandbox's files cannot be used as a host workspace: " + cwd}
	}
	info, statErr := os.Stat(cwd)
	if statErr != nil || !info.IsDir() {
		return ProvisionResult{}, &Error{"no_such_dir", "directory does not exist: " + cwd}
	}
	return ProvisionResult{CWD: cwd, Workspace: Workspace{Kind: KindExisting, CWD: cwd}}, nil
}

func (m *Manager) provisionWorktree(ctx context.Context, ws Workspace, sessionName string) (ProvisionResult, error) {
	repo, err := m.git.Run(ctx, ws.Repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return ProvisionResult{}, err
	}
	cwd := filepath.Join(m.worktreesDir, filepath.Base(repo), sessionName)
	if _, err := os.Stat(cwd); err == nil {
		return ProvisionResult{}, &Error{"worktree_exists", "worktree path already exists: " + cwd}
	}
	if err := os.MkdirAll(filepath.Dir(cwd), 0o755); err != nil {
		return ProvisionResult{}, err
	}

	requestedSource := "HEAD"
	if ws.Source != nil && ws.Source.Ref != "" {
		requestedSource = ws.Source.Ref
	} else if ws.BaseRef != "" {
		requestedSource = ws.BaseRef
	}
	source, err := resolveRef(ctx, m.git, repo, requestedSource)
	if err != nil {
		return ProvisionResult{}, err
	}
	requestedIntegration := source.Ref
	if ws.Integration != nil && ws.Integration.Ref != "" {
		requestedIntegration = ws.Integration.Ref
	}
	target, err := resolveRef(ctx, m.git, repo, requestedIntegration)
	if err != nil {
		return ProvisionResult{}, err
	}
	integration := &Integration{Kind: integrationKind(target.Kind), Ref: target.Ref}

	explicit := ws.Branch != ""
	branch := normalizeLocalBranch(ws.Branch)
	if branch == "" {
		branch = defaultAgentBranch(integration.Ref, sessionName)
		// A repository with its own `tandem` branch (an ACP fork's branch, say)
		// cannot hold refs under `tandem/`: git stores refs as paths, so a ref
		// cannot be both a file and a directory. Flatten the name instead.
		if blocker := m.branchPathBlocker(ctx, repo, branch); blocker != "" {
			flat := strings.ReplaceAll(branch, "/", "-")
			slog.Info("workspace: default agent branch namespace blocked; flattening", "repo", repo, "branch", branch, "blocking_ref", blocker, "fallback", flat)
			branch = flat
		}
	}
	if _, err := m.git.Run(ctx, repo, "check-ref-format", "--branch", branch); err != nil {
		return ProvisionResult{}, &Error{"invalid_branch", "invalid branch name: " + branch}
	}
	exists := m.branchExists(ctx, repo, branch)
	mode := ws.BranchMode
	if mode == "" {
		if explicit && exists {
			mode = "attach"
		} else {
			mode = "create"
		}
	}
	if mode != "create" && mode != "attach" {
		return ProvisionResult{}, &Error{"invalid_branch_mode", "branchMode must be create or attach"}
	}
	checkedOut, _ := checkedOutPath(ctx, m.git, repo, "refs/heads/"+branch)
	created := false
	if mode == "attach" {
		if !exists {
			return ProvisionResult{}, &Error{"branch_missing", "local branch does not exist: " + branch}
		}
		if checkedOut != "" {
			return ProvisionResult{}, &Error{"branch_checked_out", fmt.Sprintf(`branch %q is already checked out at %s`, branch, checkedOut)}
		}
		source, err = resolveRef(ctx, m.git, repo, "refs/heads/"+branch)
		if err == nil {
			_, err = m.git.Run(ctx, repo, "worktree", "add", cwd, branch)
		}
	} else {
		if exists && explicit {
			return ProvisionResult{}, &Error{"branch_exists", fmt.Sprintf("local branch already exists: %s — choose Continue existing branch or a different agent branch", branch)}
		}
		if exists {
			for i := 2; ; i++ {
				candidate := branch + "-" + strconv.Itoa(i)
				if !m.branchExists(ctx, repo, candidate) {
					branch = candidate
					break
				}
			}
		}
		_, err = m.git.Run(ctx, repo, "worktree", "add", "-b", branch, cwd, source.Commit)
		created = err == nil
	}
	if err != nil {
		return ProvisionResult{}, err
	}
	resolved := Workspace{Kind: KindWorktree, Repo: repo, Branch: branch, BranchMode: mode, Source: &Source{Ref: source.Ref, Commit: source.Commit}, Integration: integration, BaseRef: source.Commit}
	return ProvisionResult{CWD: cwd, Workspace: resolved, CreatedBranch: created}, nil
}

// branchPathBlocker returns an existing local branch that makes creating
// branch impossible because one is a path prefix of the other, or "" if none.
func (m *Manager) branchPathBlocker(ctx context.Context, repo, branch string) string {
	parts := strings.Split(branch, "/")
	for i := 1; i < len(parts); i++ {
		if prefix := strings.Join(parts[:i], "/"); m.branchExists(ctx, repo, prefix) {
			return prefix
		}
	}
	out, _ := m.git.Run(ctx, repo, "for-each-ref", "--count=1", "--format=%(refname:short)", "refs/heads/"+branch+"/")
	return strings.TrimSpace(out)
}

func (m *Manager) branchExists(ctx context.Context, repo, branch string) bool {
	_, err := m.git.Run(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}
func (m *Manager) IsDirty(ctx context.Context, cwd string) (bool, error) {
	out, err := m.git.Run(ctx, cwd, "status", "--porcelain")
	return out != "", err
}

type GitState struct {
	Status    string `json:"status"`
	Ahead     int    `json:"ahead"`
	Behind    int    `json:"behind"`
	TargetRef string `json:"targetRef,omitempty"`
}

func (m *Manager) GitState(ctx context.Context, cwd string, ws Workspace) (GitState, error) {
	if ws.Kind == KindSandbox {
		return GitState{}, nil
	}
	dirty, err := m.IsDirty(ctx, cwd)
	if err != nil {
		return GitState{}, err
	}
	if ws.Kind != KindWorktree {
		status := "synced"
		if dirty {
			status = "dirty"
		}
		return GitState{Status: status}, nil
	}
	target, err := m.targetRef(ctx, ws)
	if err != nil {
		return GitState{}, err
	}
	if _, err := m.git.Run(ctx, ws.Repo, "rev-parse", "--verify", target+"^{commit}"); err != nil {
		status := "target_missing"
		if dirty {
			status = "dirty"
		}
		return GitState{Status: status, TargetRef: target}, nil
	}
	ahead, behind, err := aheadBehind(ctx, m.git, cwd, target, "HEAD")
	if err != nil {
		return GitState{}, err
	}
	status := "synced"
	switch {
	case dirty:
		status = "dirty"
	case ahead > 0 && behind > 0:
		status = "diverged"
	case ahead > 0:
		status = "ahead"
	case behind > 0:
		head, e := m.git.Run(ctx, cwd, "rev-parse", "HEAD")
		if e != nil {
			return GitState{}, e
		}
		status = "behind"
		if ws.Source != nil && ws.Source.Commit != "" && head != ws.Source.Commit {
			status = "merged"
		}
	}
	return GitState{Status: status, Ahead: ahead, Behind: behind, TargetRef: target}, nil
}

type ClosePreview struct {
	Kind        Kind                    `json:"kind"`
	Uncommitted string                  `json:"uncommitted"`
	Unmerged    string                  `json:"unmerged"`
	Submodules  []SubmoduleClosePreview `json:"submodules,omitempty"`
	// LeftoverModules holds work in repositories of deinitialized submodules,
	// deleted along with the worktree.
	LeftoverModules []LeftoverModule `json:"leftoverModules,omitempty"`
	TargetRef       string           `json:"targetRef,omitempty"`
	Ahead           *int             `json:"ahead,omitempty"`
	Behind          *int             `json:"behind,omitempty"`
	NotGitRepo      bool             `json:"notGitRepo,omitempty"`
	// Cohabitants names other open agents working in the same directory. While
	// any remain, closing this agent leaves the checkout in place.
	Cohabitants []string `json:"cohabitants,omitempty"`
}

// SubmoduleClosePreview identifies work that could be lost when a submodule is
// deinitialized in order to remove its containing worktree.
type SubmoduleClosePreview struct {
	Path         string `json:"path"`
	Uncommitted  string `json:"uncommitted,omitempty"`
	Untracked    string `json:"untracked,omitempty"`
	LocalCommits string `json:"localCommits,omitempty"`
	Stashes      string `json:"stashes,omitempty"`
	// Head is the checked-out commit's short hash; Branch is empty when the
	// submodule is on a detached HEAD, as `git submodule update` leaves it.
	Head   string `json:"head,omitempty"`
	Branch string `json:"branch,omitempty"`
	// Upstream is the branch's tracking ref, or the remote's default branch for
	// a detached HEAD. Ahead/Behind compare HEAD against it and are omitted
	// when no upstream can be resolved.
	Upstream string `json:"upstream,omitempty"`
	Ahead    *int   `json:"ahead,omitempty"`
	Behind   *int   `json:"behind,omitempty"`
}

// HasWork reports whether the submodule holds work deinitializing it or
// removing its containing worktree could lose.
func (s SubmoduleClosePreview) HasWork() bool {
	return s.Uncommitted != "" || s.Untracked != "" || s.LocalCommits != "" || s.Stashes != ""
}

// LeftoverModule is the repository of a deinitialized submodule that remains
// in a worktree's gitdir. Removing the worktree deletes it, losing any commits
// that are on no remote and its stashes. Only repositories holding such work
// are reported.
type LeftoverModule struct {
	Name         string `json:"name"`
	LocalCommits string `json:"localCommits,omitempty"`
	Stashes      string `json:"stashes,omitempty"`
}

// Diff separates work that still needs committing from commits that have not
// reached the workspace's integration target. Both fields are unified patches.
//
//ts:name WorkspaceDiff
type Diff struct {
	Uncommitted string `json:"uncommitted"`
	Committed   string `json:"committed"`
	TargetRef   string `json:"targetRef,omitempty"`
}

func (m *Manager) Diff(ctx context.Context, cwd string, ws Workspace) (Diff, error) {
	if ws.Kind == KindSandbox {
		return Diff{}, &Error{"sandbox_dir", "changes in a sandbox cannot be shown; use Git in the session's terminal"}
	}
	uncommitted, err := m.git.runPatch(ctx, cwd, "diff", "--no-ext-diff", "--binary", "HEAD", "--")
	if err != nil {
		return Diff{}, err
	}
	untracked, err := m.git.Run(ctx, cwd, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return Diff{}, err
	}
	for _, path := range strings.Split(untracked, "\n") {
		if path == "" {
			continue
		}
		patch, patchErr := m.git.runPatch(ctx, cwd, "diff", "--no-index", "--binary", "--", "/dev/null", path)
		if patchErr != nil {
			return Diff{}, patchErr
		}
		if uncommitted != "" && patch != "" {
			uncommitted += "\n"
		}
		uncommitted += patch
	}
	result := Diff{Uncommitted: uncommitted}
	if ws.Kind != KindWorktree {
		return result, nil
	}
	result.TargetRef, err = m.targetRef(ctx, ws)
	if err != nil {
		return Diff{}, err
	}
	result.Committed, err = m.git.runPatch(ctx, cwd, "diff", "--no-ext-diff", "--binary", result.TargetRef+"...HEAD", "--")
	return result, err
}

func (m *Manager) ClosePreview(ctx context.Context, cwd string, ws Workspace) (ClosePreview, error) {
	if ws.Kind == KindSandbox {
		return ClosePreview{Kind: ws.Kind, NotGitRepo: true}, nil
	}
	uncommitted, err := m.git.Run(ctx, cwd, "status", "--short")
	if err != nil {
		if ws.Kind == KindExisting && strings.Contains(err.Error(), "not a git repository") {
			return ClosePreview{Kind: ws.Kind, NotGitRepo: true}, nil
		}
		return ClosePreview{}, err
	}
	p := ClosePreview{Kind: ws.Kind, Uncommitted: uncommitted}
	p.Submodules, err = m.submoduleClosePreview(ctx, cwd)
	if err != nil {
		return ClosePreview{}, err
	}
	if ws.Kind != KindWorktree {
		return p, nil
	}
	// Only a worktree's gitdir is deleted with it; an existing checkout's
	// module repositories stay.
	if p.LeftoverModules, err = m.leftoverModules(ctx, cwd); err != nil {
		return ClosePreview{}, err
	}
	p.TargetRef, err = m.targetRef(ctx, ws)
	if err != nil {
		return ClosePreview{}, err
	}
	a, b, countErr := aheadBehind(ctx, m.git, cwd, p.TargetRef, "HEAD")
	if countErr != nil {
		p.Unmerged = "[integration target missing: " + p.TargetRef + "]"
		return p, nil
	}
	p.Ahead, p.Behind = &a, &b
	p.Unmerged, err = m.git.Run(ctx, cwd, "log", "--oneline", p.TargetRef+"..HEAD")
	return p, err
}

func (m *Manager) submoduleClosePreview(ctx context.Context, cwd string) ([]SubmoduleClosePreview, error) {
	paths, err := m.initializedSubmodulePaths(ctx, cwd)
	if err != nil {
		return nil, err
	}
	var previews []SubmoduleClosePreview
	for _, path := range paths {
		submoduleDir := filepath.Join(cwd, path)
		uncommitted, statusErr := m.git.Run(ctx, submoduleDir, "status", "--short", "--untracked-files=no")
		if statusErr != nil { // A raced/deleted checkout is safe to ignore.
			continue
		}
		untracked, untrackedErr := m.git.Run(ctx, submoduleDir, "ls-files", "--others", "--exclude-standard")
		if untrackedErr != nil {
			return nil, untrackedErr
		}
		// Commits on no remote, including a detached HEAD's, and stashes live
		// only in the submodule's repository inside the worktree's gitdir,
		// which removing the worktree deletes.
		localCommits, stashes, workErr := m.moduleRepoWork(ctx, submoduleDir)
		if workErr != nil {
			return nil, workErr
		}
		preview := SubmoduleClosePreview{Path: path, Uncommitted: uncommitted, Untracked: untracked, LocalCommits: localCommits, Stashes: stashes}
		m.fillSubmoduleSync(ctx, submoduleDir, &preview)
		previews = append(previews, preview)
	}
	return previews, nil
}

// moduleRepoWork lists the commits of the repository at dir that no remote
// has, and its stashes. dir is a checkout or a bare gitdir.
func (m *Manager) moduleRepoWork(ctx context.Context, dir string, gitArgs ...string) (commits, stashes string, err error) {
	commits, err = m.git.Run(ctx, dir, append(gitArgs, "log", "--oneline", "HEAD", "--branches", "--not", "--remotes")...)
	if err != nil { // An unborn or broken HEAD: branches still count.
		if commits, err = m.git.Run(ctx, dir, append(gitArgs, "log", "--oneline", "--branches", "--not", "--remotes")...); err != nil {
			return "", "", err
		}
	}
	stashes, err = m.git.Run(ctx, dir, append(gitArgs, "stash", "list")...)
	return commits, stashes, err
}

// leftoverModules reports work in the repositories of deinitialized
// submodules left in the worktree's gitdir (<gitdir>/modules/<name>, nested
// as <name>/modules/<name>). Git refuses an unforced removal while any
// exist, and a forced one deletes them unchecked.
func (m *Manager) leftoverModules(ctx context.Context, cwd string) ([]LeftoverModule, error) {
	gitDir, err := m.git.Run(ctx, cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(gitDir, "modules")); os.IsNotExist(err) {
		return nil, nil
	}
	paths, err := m.initializedSubmodulePaths(ctx, cwd)
	if err != nil {
		return nil, err
	}
	initialized := map[string]bool{}
	for _, path := range paths {
		if dir, err := m.git.Run(ctx, filepath.Join(cwd, path), "rev-parse", "--absolute-git-dir"); err == nil {
			initialized[filepath.Clean(dir)] = true
		}
	}
	var repos, names []string
	var walk func(dir, name string) error
	walk = func(dir, name string) error {
		if isGitDir(dir) {
			if !initialized[filepath.Clean(dir)] {
				repos, names = append(repos, dir), append(names, name)
			}
			name += "/"
			dir = filepath.Join(dir, "modules")
		} else if name != "" {
			name += "/"
		}
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() {
				if err := walk(filepath.Join(dir, e.Name()), name+e.Name()); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(filepath.Join(gitDir, "modules"), ""); err != nil {
		return nil, err
	}
	var leftovers []LeftoverModule
	for i, repo := range repos {
		commits, stashes, err := m.moduleRepoWork(ctx, repo, "--git-dir="+repo)
		if err != nil {
			return nil, fmt.Errorf("inspect deinitialized submodule repository %s: %w", names[i], err)
		}
		if commits != "" || stashes != "" {
			leftovers = append(leftovers, LeftoverModule{Name: names[i], LocalCommits: commits, Stashes: stashes})
		}
	}
	return leftovers, nil
}

func isGitDir(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil || st.IsDir() {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "objects"))
	return err == nil && st.IsDir()
}

// fillSubmoduleSync records where a submodule's HEAD sits relative to its
// upstream. Every lookup is best-effort: a submodule without a branch, remote,
// or fetched default branch simply reports less.
func (m *Manager) fillSubmoduleSync(ctx context.Context, dir string, p *SubmoduleClosePreview) {
	p.Head, _ = m.git.Run(ctx, dir, "rev-parse", "--short", "HEAD")
	p.Branch, _ = m.git.Run(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
	if p.Branch != "" {
		p.Upstream, _ = m.git.Run(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	}
	if p.Upstream == "" {
		p.Upstream, _ = m.git.Run(ctx, dir, "symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD")
	}
	if p.Upstream == "" {
		return
	}
	ahead, behind, err := aheadBehind(ctx, m.git, dir, p.Upstream, "HEAD")
	if err != nil {
		slog.Warn("submodule upstream comparison failed", "submodule", dir, "upstream", p.Upstream, "error", err)
		return
	}
	p.Ahead, p.Behind = &ahead, &behind
}

func (m *Manager) initializedSubmodulePaths(ctx context.Context, cwd string) ([]string, error) {
	return m.collectSubmodulePaths(ctx, cwd, "", nil)
}

// collectSubmodulePaths walks submodules level by level instead of using
// `git submodule status --recursive`, which aborts entirely when any nested
// repository has a gitlink without a .gitmodules mapping. Such an orphaned
// gitlink can never be initialized, so inside a submodule it is logged and
// that level's descendants are skipped. At the top level the error is still
// returned, because hiding it could let a removal discard real submodules.
func (m *Manager) collectSubmodulePaths(ctx context.Context, root, prefix string, paths []string) ([]string, error) {
	dir := filepath.Join(root, prefix)
	status, err := m.git.Run(ctx, dir, "submodule", "status")
	if err != nil {
		if prefix != "" && strings.Contains(err.Error(), "no submodule mapping found") {
			slog.Warn("skipping nested submodules with unmapped gitlink", "worktree", root, "submodule", prefix, "error", err)
			return paths, nil
		}
		return nil, err
	}
	for _, line := range strings.Split(status, "\n") {
		// The format is "<state><commit> <path> ...". A leading '-' means
		// uninitialized, which deinit will not discard.
		if len(line) < 43 || line[0] == '-' {
			continue
		}
		parts := strings.Fields(line[1:])
		if len(parts) < 2 {
			continue
		}
		path := parts[1]
		if prefix != "" {
			path = prefix + "/" + path
		}
		paths = append(paths, path)
		if paths, err = m.collectSubmodulePaths(ctx, root, path, paths); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// runPatch preserves meaningful leading spaces on context lines. It also
// accepts the exit code git diff --no-index uses when differences are found.
func (g GitRunner) runPatch(ctx context.Context, cwd string, args ...string) (string, error) {
	bin := g.Path
	if bin == "" {
		bin = "git"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cwd
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
		err = nil
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("git %s (cwd=%s) failed: %s", strings.Join(args, " "), cwd, detail)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

func (m *Manager) targetRef(ctx context.Context, ws Workspace) (string, error) {
	if ws.Integration != nil && ws.Integration.Ref != "" {
		return ws.Integration.Ref, nil
	}
	if ws.Source != nil && ws.Source.Ref != "" {
		return ws.Source.Ref, nil
	}
	ref, err := m.git.Run(ctx, ws.Repo, "symbolic-ref", "-q", "HEAD")
	if err == nil {
		return ref, nil
	}
	if ws.BaseRef != "" {
		return ws.BaseRef, nil
	}
	return "HEAD", nil
}

// Rollback removes a provisioned checkout and, only when newly created, its branch.
func (m *Manager) Rollback(ctx context.Context, ws Workspace, cwd string, createdBranch bool) {
	if ws.Kind == KindSandbox {
		if err := m.removeSandbox(cwd); err != nil {
			slog.Warn("sandbox rollback failed", "cwd", cwd, "error", err)
		}
		return
	}
	if ws.Kind != KindWorktree {
		return
	}
	if _, err := os.Stat(cwd); err == nil {
		_, _ = m.git.Run(ctx, ws.Repo, "worktree", "remove", "--force", cwd)
	}
	_, _ = m.git.Run(ctx, ws.Repo, "worktree", "prune")
	if createdBranch && ws.Branch != "" {
		_, _ = m.git.Run(ctx, ws.Repo, "branch", "-D", ws.Branch)
	}
}

func (m *Manager) Teardown(ctx context.Context, ws Workspace, cwd string, force, deinitSubmodules bool) error {
	if ws.Kind == KindExisting {
		return nil
	}
	if ws.Kind == KindSandbox {
		return m.removeSandbox(cwd)
	}
	if _, err := os.Stat(cwd); os.IsNotExist(err) {
		_, _ = m.git.Run(ctx, ws.Repo, "worktree", "prune")
		return nil
	}
	// A child worktree can outlive the worktree from which it was spawned, so
	// its recorded repository may be gone. Its .git link still names the
	// common repository, which can unregister it normally. Only when that is
	// unresolvable too may a forced close fall back to removing the directory
	// of a path under Tandem's managed worktree root (never an arbitrary one).
	repo := ws.Repo
	if _, err := os.Stat(repo); os.IsNotExist(err) {
		common, ok := m.worktreeCommonDir(ctx, cwd)
		if !ok {
			if !force {
				return &Error{"orphaned_worktree", fmt.Sprintf("repository for %s no longer exists; close with force:true to remove the orphaned worktree", cwd)}
			}
			return m.removeOrphanedWorktree(cwd)
		}
		slog.Info("recorded worktree repository is gone; removing through the common repository", "worktree", cwd, "recorded_repo", ws.Repo, "common_dir", common)
		repo = common
	}
	if !force {
		dirty, err := m.IsDirty(ctx, cwd)
		if err != nil {
			return err
		}
		if dirty {
			return &Error{"dirty_worktree", fmt.Sprintf(`%s has uncommitted changes — close with force:true to override (branch %q is kept either way)`, cwd, ws.Branch)}
		}
	}
	if !deinitSubmodules {
		paths, err := m.initializedSubmodulePaths(ctx, cwd)
		if err != nil {
			return err
		}
		if len(paths) > 0 {
			return &Error{"submodules_block_worktree_removal", "this worktree contains initialized submodules; review their changes, then confirm deinitializing them before retrying removal"}
		}
	}
	args := []string{"worktree", "remove", cwd}
	if force {
		args = append(args, "--force")
	}
	// This is deliberately an opt-in operation: -f removes submodule working
	// directories even when they have changes. Do it before the retry because
	// --force can otherwise make Git remove the containing worktree directly.
	if deinitSubmodules {
		if !force {
			return &Error{"submodules_block_worktree_removal", "deinitializing submodules requires a forced close because it can discard uncommitted submodule changes"}
		}
		if _, err := m.git.Run(ctx, cwd, "submodule", "deinit", "-f", "--all"); err != nil {
			return fmt.Errorf("deinitialize submodules before removing worktree: %w", err)
		}
	}
	m.saveTip(ctx, repo, ws.Branch, cwd)
	_, err := m.git.Run(ctx, repo, args...)
	if err == nil || !strings.Contains(err.Error(), "working trees containing submodules cannot be moved or removed") {
		return err
	}
	if deinitSubmodules {
		return &Error{"submodules_block_worktree_removal", "submodule cleanup was requested but Git still could not remove this worktree"}
	}
	// Not forced (forcing skips Git's submodule check) and no submodule is
	// initialized (checked above): Git refuses only because the worktree's
	// gitdir still holds module repositories of deinitialized submodules.
	// The checkout was verified clean; force past the leftovers only when
	// none holds commits on no remote or stashes, as those would be deleted.
	leftovers, err := m.leftoverModules(ctx, cwd)
	if err != nil {
		return err
	}
	if len(leftovers) > 0 {
		names := make([]string, len(leftovers))
		for i, l := range leftovers {
			names[i] = l.Name
		}
		slog.Warn("refusing worktree removal that would delete work in deinitialized submodule repositories", "repo", repo, "worktree", cwd, "modules", names)
		return &Error{"submodules_block_worktree_removal", "deinitialized submodule repositories hold commits on no remote or stashes, which removal would delete: " + strings.Join(names, ", ") + "; review them, then close with force:true"}
	}
	slog.Info("forcing removal of clean worktree with only deinitialized submodule repositories", "repo", repo, "worktree", cwd)
	_, err = m.git.Run(ctx, repo, "worktree", "remove", "--force", cwd)
	return err
}

// worktreeCommonDir resolves the common Git directory of the checkout rooted
// at cwd, or reports false when cwd is not the top of a working Git checkout.
func (m *Manager) worktreeCommonDir(ctx context.Context, cwd string) (string, bool) {
	out, err := m.git.Run(ctx, cwd, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	if err != nil {
		return "", false
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		return "", false
	}
	top, err := filepath.EvalSymlinks(cwd)
	if err != nil || filepath.Clean(lines[0]) != top {
		return "", false
	}
	if _, err := os.Stat(lines[1]); err != nil {
		return "", false
	}
	return lines[1], true
}

func (m *Manager) removeOrphanedWorktree(cwd string) error {
	root, err := filepath.Abs(m.worktreesDir)
	if err != nil {
		return err
	}
	target, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &Error{"unmanaged_worktree", fmt.Sprintf("refusing to remove orphaned worktree outside managed root: %s", target)}
	}
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("remove orphaned worktree %s: %w", target, err)
	}
	return nil
}

// tipRefPrefix holds, per branch, the commit a Tandem worktree had checked
// out when Teardown removed it. Branch deletion (git branch -d/-D) leaves
// these refs alone, so a session whose branch was deleted after its close
// can still be resumed at its last commit, and gc keeps those commits.
const tipRefPrefix = "refs/tandem/worktree-tips/"

// saveTip records the commit checked out at cwd under branch's tip ref in
// repo. It is best effort: failing to save only loses the fallback.
func (m *Manager) saveTip(ctx context.Context, repo, branch, cwd string) {
	if branch == "" {
		return
	}
	head, err := m.git.Run(ctx, cwd, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		_, err = m.git.Run(ctx, repo, "update-ref", tipRefPrefix+branch, head)
	}
	if err != nil {
		slog.Warn("could not save worktree tip before removal", "repo", repo, "worktree", cwd, "branch", branch, "error", err)
		return
	}
	slog.Info("saved worktree tip before removal", "repo", repo, "worktree", cwd, "branch", branch, "commit", head)
}

// Reattached reports how Reattach brought a workspace back.
type Reattached struct {
	CWD string
	// Rebuilt is set when the worktree's branch no longer existed and
	// Reattach recreated it.
	Rebuilt *RebuiltBranch
}

// RebuiltBranch describes a branch Reattach had to recreate.
type RebuiltBranch struct {
	Branch string `json:"branch"`
	// From says what the branch was recreated at: "saved-tip" (the commit
	// the worktree had when it was removed, so nothing was lost),
	// "integration" (the branch it merges into) or "source" (the commit the
	// session started from).
	From string `json:"from" ts:"'saved-tip' | 'integration' | 'source'"`
	// Ref is the ref the commit was resolved from.
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

func (m *Manager) Reattach(ctx context.Context, ws Workspace, cwd string) (Reattached, error) {
	if ws.Kind == KindExisting || ws.Kind == KindSandbox {
		info, err := os.Stat(cwd)
		if err != nil || !info.IsDir() {
			return Reattached{}, &Error{"no_such_dir", "directory no longer exists: " + cwd}
		}
		return Reattached{CWD: cwd}, nil
	}
	if _, err := os.Stat(cwd); err == nil {
		return Reattached{CWD: cwd}, nil
	}
	if ws.Branch == "" {
		return Reattached{}, &Error{"branch_missing", "persisted worktree has no branch"}
	}
	if err := os.MkdirAll(filepath.Dir(cwd), 0o755); err != nil {
		return Reattached{}, err
	}
	_, _ = m.git.Run(ctx, ws.Repo, "worktree", "prune")
	tip := tipRefPrefix + ws.Branch
	if _, err := m.git.Run(ctx, ws.Repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+ws.Branch); err == nil {
		if _, err := m.git.Run(ctx, ws.Repo, "worktree", "add", cwd, ws.Branch); err != nil {
			return Reattached{}, err
		}
		m.dropTip(ctx, ws.Repo, tip)
		return Reattached{CWD: cwd}, nil
	}
	rebuilt, err := m.rebuildPoint(ctx, ws, tip)
	if err != nil {
		slog.Warn("cannot rebuild missing worktree branch", "repo", ws.Repo, "branch", ws.Branch, "worktree", cwd, "error", err)
		return Reattached{}, err
	}
	if _, err := m.git.Run(ctx, ws.Repo, "worktree", "add", "-b", ws.Branch, cwd, rebuilt.Commit); err != nil {
		return Reattached{}, err
	}
	m.dropTip(ctx, ws.Repo, tip)
	slog.Warn("worktree branch was missing; recreated it", "repo", ws.Repo, "worktree", cwd, "branch", ws.Branch, "from", rebuilt.From, "ref", rebuilt.Ref, "commit", rebuilt.Commit)
	return Reattached{CWD: cwd, Rebuilt: &rebuilt}, nil
}

// rebuildPoint picks the commit to recreate ws's missing branch at: its
// saved tip, else its integration target, else the commit it started from.
func (m *Manager) rebuildPoint(ctx context.Context, ws Workspace, tip string) (RebuiltBranch, error) {
	candidates := []struct{ from, ref string }{{"saved-tip", tip}}
	if ws.Integration != nil {
		candidates = append(candidates, struct{ from, ref string }{"integration", ws.Integration.Ref})
	}
	if ws.Source != nil {
		candidates = append(candidates, struct{ from, ref string }{"source", ws.Source.Commit})
	}
	candidates = append(candidates, struct{ from, ref string }{"source", ws.BaseRef})
	for _, c := range candidates {
		if c.ref == "" {
			continue
		}
		commit, err := m.git.Run(ctx, ws.Repo, "rev-parse", "--verify", "--quiet", c.ref+"^{commit}")
		if err != nil || commit == "" {
			continue
		}
		return RebuiltBranch{Branch: ws.Branch, From: c.from, Ref: c.ref, Commit: commit}, nil
	}
	return RebuiltBranch{}, &Error{"branch_missing", fmt.Sprintf("branch %s no longer exists and neither its saved tip, its integration target nor its starting commit resolves in %s", ws.Branch, ws.Repo)}
}

// dropTip forgets a saved tip once a branch carries the work again.
func (m *Manager) dropTip(ctx context.Context, repo, tip string) {
	if _, err := m.git.Run(ctx, repo, "update-ref", "-d", tip); err != nil {
		slog.Warn("could not delete saved worktree tip", "repo", repo, "ref", tip, "error", err)
	}
}

type resolvedRef struct {
	Ref, Commit string
	Kind        RefKind
}

func resolveRef(ctx context.Context, git GitRunner, repo, requested string) (resolvedRef, error) {
	commit, err := git.Run(ctx, repo, "rev-parse", "--verify", requested+"^{commit}")
	if err != nil {
		return resolvedRef{}, &Error{"ref_not_found", "Git ref does not resolve to a commit: " + requested}
	}
	ref, _ := git.Run(ctx, repo, "rev-parse", "--symbolic-full-name", requested)
	if ref == "" && requested == "HEAD" {
		ref, _ = git.Run(ctx, repo, "symbolic-ref", "-q", "HEAD")
	}
	if ref == "" {
		ref = commit
	}
	return resolvedRef{ref, commit, refKind(ref)}, nil
}
func refKind(ref string) RefKind {
	if strings.HasPrefix(ref, "refs/heads/") {
		return RefLocalBranch
	}
	if strings.HasPrefix(ref, "refs/remotes/") {
		return RefRemoteBranch
	}
	if strings.HasPrefix(ref, "refs/tags/") {
		return RefTag
	}
	return RefDetached
}
func integrationKind(kind RefKind) RefKind {
	if kind == RefLocalBranch || kind == RefRemoteBranch {
		return kind
	}
	return RefDetached
}
func displayRef(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/remotes/", "refs/tags/"} {
		if strings.HasPrefix(ref, p) {
			return strings.TrimPrefix(ref, p)
		}
	}
	return ref
}
func normalizeLocalBranch(branch string) string { return strings.TrimPrefix(branch, "refs/heads/") }

var invalidContext = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)
var invalidAgent = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func defaultAgentBranch(integrationRef, sessionName string) string {
	contextName := displayRef(integrationRef)
	if strings.HasPrefix(contextName, "origin/") {
		contextName = strings.TrimPrefix(contextName, "origin/")
	}
	contextName = strings.TrimPrefix(contextName, "feature/")
	contextName = invalidContext.ReplaceAllString(contextName, "-")
	contextName = strings.ReplaceAll(contextName, "/", "-")
	contextName = strings.TrimRight(contextName, ".")
	contextName = strings.Trim(contextName, "-./")
	if len(contextName) > 64 {
		contextName = contextName[:64]
	}
	if contextName == "" {
		contextName = "detached"
	}
	agent := strings.Trim(invalidAgent.ReplaceAllString(sessionName, "-"), "-.")
	if agent == "" {
		agent = "agent"
	}
	return "tandem/" + contextName + "/" + agent
}
func worktreeBranches(ctx context.Context, git GitRunner, repo string) (map[string]string, error) {
	out, err := git.Run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	var wt string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			wt = strings.TrimPrefix(line, "worktree ")
		} else if strings.HasPrefix(line, "branch ") && wt != "" {
			result[strings.TrimPrefix(line, "branch ")] = wt
		} else if line == "" {
			wt = ""
		}
	}
	return result, nil
}
func checkedOutPath(ctx context.Context, git GitRunner, repo, ref string) (string, error) {
	m, e := worktreeBranches(ctx, git, repo)
	return m[ref], e
}
func aheadBehind(ctx context.Context, git GitRunner, cwd, target, branch string) (int, int, error) {
	raw, e := git.Run(ctx, cwd, "rev-list", "--left-right", "--count", target+"..."+branch)
	if e != nil {
		return 0, 0, e
	}
	f := strings.Fields(raw)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list count %q", raw)
	}
	behind, e := strconv.Atoi(f[0])
	if e != nil {
		return 0, 0, e
	}
	ahead, e := strconv.Atoi(f[1])
	return ahead, behind, e
}

// GitRefInfo is a read-only spawn-picker view of a ref.
type GitRefInfo struct {
	Ref          string        `json:"ref"`
	DisplayName  string        `json:"displayName"`
	Kind         RefKind       `json:"kind"`
	Commit       string        `json:"commit"`
	Subject      string        `json:"subject,omitempty"`
	UpdatedAt    string        `json:"updatedAt,omitempty"`
	Upstream     string        `json:"upstream,omitempty"`
	Ahead        *int          `json:"ahead,omitempty"`
	Behind       *int          `json:"behind,omitempty"`
	CheckedOutAt string        `json:"checkedOutAt,omitempty"`
	IsCurrent    bool          `json:"isCurrent"`
	IsDefault    bool          `json:"isDefault"`
	Tandem       *GitRefTandem `json:"tandem,omitempty"`
}

type GitRefTandem struct {
	SessionID       string  `json:"agentId"`
	SessionName     string  `json:"sessionName"`
	IntegrationRef  string  `json:"integrationRef,omitempty"`
	IntegrationKind RefKind `json:"integrationKind,omitempty"`
	Live            bool    `json:"live"`
	Closed          bool    `json:"closed"`
}

func ListGitRefs(ctx context.Context, repo string) ([]GitRefInfo, error) {
	return ListGitRefsWith(ctx, GitRunner{}, repo)
}
func ListGitRefsWith(ctx context.Context, git GitRunner, repo string) ([]GitRefInfo, error) {
	root, e := git.Run(ctx, repo, "rev-parse", "--show-toplevel")
	if e != nil {
		return nil, e
	}
	raw, e := git.Run(ctx, root, "for-each-ref", "--format=%(refname)%1f%(objectname)%1f%(subject)%1f%(committerdate:iso-strict)%1f%(upstream:short)%00", "refs/heads", "refs/remotes", "refs/tags")
	if e != nil {
		return nil, e
	}
	current, _ := git.Run(ctx, root, "symbolic-ref", "-q", "HEAD")
	def, _ := git.Run(ctx, root, "symbolic-ref", "-q", "refs/remotes/origin/HEAD")
	checked, e := worktreeBranches(ctx, git, root)
	if e != nil {
		return nil, e
	}
	var refs []GitRefInfo
	for _, record := range strings.Split(raw, "\x00") {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		f := strings.Split(record, "\x1f")
		if len(f) < 5 {
			continue
		}
		symbolic, _ := git.Run(ctx, root, "symbolic-ref", "-q", f[0])
		if symbolic != "" {
			continue
		}
		item := GitRefInfo{Ref: f[0], DisplayName: displayRef(f[0]), Kind: refKind(f[0]), Commit: f[1], Subject: f[2], UpdatedAt: f[3], Upstream: f[4], CheckedOutAt: checked[f[0]], IsCurrent: f[0] == current, IsDefault: f[0] == def || (def == "" && f[0] == current)}
		if item.Kind == RefLocalBranch && item.Upstream != "" {
			a, b, err := aheadBehind(ctx, git, root, item.Upstream, item.Ref)
			if err == nil {
				item.Ahead = &a
				item.Behind = &b
			}
		}
		refs = append(refs, item)
	}
	rank := func(r GitRefInfo) int {
		if r.IsCurrent {
			return 0
		}
		if r.IsDefault {
			return 1
		}
		if r.Kind == RefLocalBranch {
			return 2
		}
		if r.Kind == RefRemoteBranch {
			return 3
		}
		return 4
	}
	sort.Slice(refs, func(i, j int) bool {
		ri, rj := rank(refs[i]), rank(refs[j])
		if ri != rj {
			return ri < rj
		}
		return refs[i].DisplayName < refs[j].DisplayName
	})
	return refs, nil
}

type RepoInfo struct {
	Path          string `json:"path"`
	Name          string `json:"name"`
	CurrentBranch string `json:"currentBranch"`
	Dirty         bool   `json:"dirty"`
	HasLiveAgent  bool   `json:"hasLiveAgent"`
}

var skipDirs = map[string]bool{"node_modules": true, "dist": true, "build": true, ".next": true, "target": true, "vendor": true, ".venv": true, "__pycache__": true}

func ListRepos(ctx context.Context, roots []string, depth int, live func(string) bool) ([]RepoInfo, error) {
	return ListReposWith(ctx, GitRunner{}, roots, depth, live)
}

// repoInspectWorkers bounds concurrent git calls while inspecting found
// repositories; serially, a few dozen repos cost seconds after a restart.
const repoInspectWorkers = 8

func ListReposWith(ctx context.Context, git GitRunner, roots []string, depth int, live func(string) bool) ([]RepoInfo, error) {
	var paths []string
	seen := map[string]bool{}
	for _, root := range roots {
		for _, dir := range findGitRepos(ctx, root, depth) {
			real, e := filepath.Abs(dir)
			if e != nil || seen[real] {
				continue
			}
			seen[real] = true
			paths = append(paths, real)
		}
	}
	out := make([]RepoInfo, len(paths))
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(repoInspectWorkers, len(paths)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				real := paths[i]
				branch, _ := git.Run(ctx, real, "rev-parse", "--abbrev-ref", "HEAD")
				status, _ := git.Run(ctx, real, "status", "--porcelain")
				occupied := false
				if live != nil {
					occupied = live(real)
				}
				out[i] = RepoInfo{real, filepath.Base(real), branch, status != "", occupied}
			}
		}()
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
func findGitRepos(ctx context.Context, root string, maxDepth int) []string {
	var found []string
	var walk func(string, int)
	walk = func(dir string, left int) {
		if ctx.Err() != nil {
			return
		}
		entries, e := os.ReadDir(dir)
		if e != nil {
			return
		}
		for _, x := range entries {
			if x.Name() == ".git" {
				found = append(found, dir)
				return
			}
		}
		if left <= 0 {
			return
		}
		for _, x := range entries {
			if !x.IsDir() || strings.HasPrefix(x.Name(), ".") || skipDirs[x.Name()] {
				continue
			}
			walk(filepath.Join(dir, x.Name()), left-1)
		}
	}
	walk(root, maxDepth)
	return found
}

// RepoOrigin names the source repository a working directory belongs to. It is
// what groups sessions in the Resume palette, so it has to answer for
// directories Tandem never provisioned — imported vendor transcripts record a
// bare CWD, and that CWD may since have been deleted.
type RepoOrigin struct {
	// Path is the repository root; it falls back to the directory itself when
	// no enclosing repository can be identified.
	Path string
	// Name is the human label for the repository (the root's base name).
	Name string
}

// RepoForDir resolves the repository a directory belongs to without shelling
// out to git, so a whole catalog can be attributed cheaply. A linked worktree
// (including Tandem's own) records a `gitdir:` pointer back to the repository
// it was cut from, which is followed in preference to the enclosing directory;
// anything else walks up for a `.git` entry.
func RepoForDir(dir string) RepoOrigin {
	if dir == "" {
		return RepoOrigin{}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	if repo := sourceRepoOfWorktree(abs); repo != "" {
		return RepoOrigin{Path: repo, Name: filepath.Base(repo)}
	}
	for cur := abs; ; {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return RepoOrigin{Path: cur, Name: filepath.Base(cur)}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// An unresolvable directory still groups under itself rather than
	// collapsing every orphaned transcript into one nameless bucket.
	return RepoOrigin{Path: abs, Name: filepath.Base(abs)}
}

// sourceRepoOfWorktree reads a linked worktree's `.git` file and strips the
// `.git/worktrees/<name>` suffix to recover the repository it was cut from.
// Any other `gitdir:` shape (a submodule, say) is left to the directory walk.
func sourceRepoOfWorktree(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return ""
	}
	pointer, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return ""
	}
	gitDir := strings.TrimSpace(pointer)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	worktrees := filepath.Dir(filepath.Clean(gitDir))
	if filepath.Base(worktrees) != "worktrees" {
		return ""
	}
	repo, ok := strings.CutSuffix(filepath.Dir(worktrees), string(filepath.Separator)+".git")
	if !ok {
		return ""
	}
	return repo
}
