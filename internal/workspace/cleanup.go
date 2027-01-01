package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// maxListedCommits caps each commit list in an inspection; the counts stay
// exact so the UI can say "and N more".
const maxListedCommits = 50

// Inspection is the cleanup view of one checkout: everything a user needs to
// decide whether removing it loses work. AtRisk and Uncommitted (plus the
// submodule fields) are the work a removal would lose; LossDigest fingerprints
// exactly that set so a confirmation cannot approve work that appeared after
// the user looked.
//
//ts:name CleanupInspection
type Inspection struct {
	Branch    string `json:"branch,omitempty"`
	TargetRef string `json:"targetRef,omitempty"`
	// TargetMissing is set when the integration ref no longer resolves, in
	// which case Merged is unknown and every unpushed commit is at risk.
	TargetMissing bool `json:"targetMissing,omitempty"`
	Ahead         *int `json:"ahead,omitempty"`
	Behind        *int `json:"behind,omitempty"`
	// Merged: HEAD has no commits beyond the integration ref.
	Merged bool `json:"merged"`
	// Unpushed lists HEAD commits on no remote-tracking ref ("<hash> <subject>").
	Unpushed      []string `json:"unpushed,omitempty"`
	UnpushedCount int      `json:"unpushedCount"`
	// AtRisk lists commits that are neither merged nor pushed. The branch is
	// kept on removal, but they then live only in this repository's refs.
	AtRisk      []string                `json:"atRisk,omitempty"`
	AtRiskCount int                     `json:"atRiskCount"`
	Uncommitted []string                `json:"uncommitted,omitempty"`
	Submodules  []SubmoduleClosePreview `json:"submodules,omitempty"`
	// LeftoverModules is work in deinitialized submodules' repositories,
	// which removing the worktree deletes.
	LeftoverModules []LeftoverModule `json:"leftoverModules,omitempty"`
	HeadTime        int64            `json:"headTime,omitempty"`
	// LossDigest is set when deleting would lose work; a delete must send it
	// back as acceptLoss.
	LossDigest string `json:"lossDigest,omitempty"`
}

// HasLoss reports whether removing the checkout would discard work.
func (i *Inspection) HasLoss() bool { return i.LossDigest != "" }

// Inspect reports a checkout's merge, push, and uncommitted state relative to
// ws's integration ref. ws.Repo must be the source repository.
func (m *Manager) Inspect(ctx context.Context, cwd string, ws Workspace) (*Inspection, error) {
	status, err := m.git.Run(ctx, cwd, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	in := &Inspection{Uncommitted: splitLines(status)}
	in.Branch, _ = m.git.Run(ctx, cwd, "symbolic-ref", "--short", "-q", "HEAD")
	if ts, err := m.git.Run(ctx, cwd, "log", "-1", "--format=%ct", "HEAD"); err == nil {
		if sec, err := strconv.ParseInt(ts, 10, 64); err == nil {
			in.HeadTime = sec * 1000
		}
	}
	if in.Submodules, err = m.submoduleClosePreview(ctx, cwd); err != nil {
		return nil, err
	}
	if in.LeftoverModules, err = m.leftoverModules(ctx, cwd); err != nil {
		return nil, err
	}
	in.TargetRef, err = m.targetRef(ctx, ws)
	if err != nil {
		return nil, err
	}
	notOnRemote := []string{"HEAD", "--not", "--remotes"}
	if _, err := m.git.Run(ctx, cwd, "rev-parse", "--verify", "-q", in.TargetRef+"^{commit}"); err != nil {
		in.TargetMissing = true
	} else {
		ahead, behind, err := aheadBehind(ctx, m.git, cwd, in.TargetRef, "HEAD")
		if err != nil {
			return nil, err
		}
		in.Ahead, in.Behind, in.Merged = &ahead, &behind, ahead == 0
	}
	if in.Unpushed, in.UnpushedCount, err = m.commitList(ctx, cwd, notOnRemote...); err != nil {
		return nil, err
	}
	if in.TargetMissing {
		in.AtRisk, in.AtRiskCount = in.Unpushed, in.UnpushedCount
	} else if !in.Merged && in.UnpushedCount > 0 {
		if in.AtRisk, in.AtRiskCount, err = m.commitList(ctx, cwd, append(notOnRemote, in.TargetRef)...); err != nil {
			return nil, err
		}
	}
	in.LossDigest = lossDigest(in)
	return in, nil
}

func (m *Manager) commitList(ctx context.Context, cwd string, revs ...string) ([]string, int, error) {
	countOut, err := m.git.Run(ctx, cwd, append([]string{"rev-list", "--count"}, revs...)...)
	if err != nil {
		return nil, 0, err
	}
	count, err := strconv.Atoi(countOut)
	if err != nil || count == 0 {
		return nil, 0, err
	}
	out, err := m.git.Run(ctx, cwd, append([]string{"log", "--format=%h %s", "-n", strconv.Itoa(maxListedCommits)}, revs...)...)
	return splitLines(out), count, err
}

// lossDigest is empty when nothing would be lost.
func lossDigest(in *Inspection) string {
	var b strings.Builder
	for _, line := range in.Uncommitted {
		b.WriteString("u " + line + "\n")
	}
	if in.AtRiskCount > 0 {
		b.WriteString("c " + strconv.Itoa(in.AtRiskCount) + "\n")
		for _, line := range in.AtRisk {
			b.WriteString("c " + line + "\n")
		}
	}
	for _, s := range in.Submodules {
		if !s.HasWork() {
			continue
		}
		b.WriteString("s " + s.Path + "\n" + s.Uncommitted + "\n" + s.Untracked + "\n" + s.LocalCommits + "\n" + s.Stashes + "\n")
	}
	for _, l := range in.LeftoverModules {
		b.WriteString("m " + l.Name + "\n" + l.LocalCommits + "\n" + l.Stashes + "\n")
	}
	if b.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// WorktreesDir is the managed root under which Tandem provisions worktrees.
func (m *Manager) WorktreesDir() string { return m.worktreesDir }

// Managed reports whether path lies strictly inside the managed worktree root.
func (m *Manager) Managed(path string) bool {
	root, err := filepath.Abs(m.worktreesDir)
	if err != nil {
		return false
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RegisteredWorktree is one entry of `git worktree list` for a repository.
type RegisteredWorktree struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	// Missing: Git still registers the worktree but its directory is gone;
	// `git worktree prune` unregisters it.
	Missing bool `json:"missing,omitempty"`
}

// ManagedWorktrees lists the worktrees of repo that lie under the managed
// root. Worktrees elsewhere (including the main checkout) are never returned.
func (m *Manager) ManagedWorktrees(ctx context.Context, repo string) ([]RegisteredWorktree, error) {
	out, err := m.git.Run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var result []RegisteredWorktree
	var cur *RegisteredWorktree
	flush := func() {
		if cur != nil && m.Managed(cur.Path) {
			if _, err := os.Stat(cur.Path); errors.Is(err, fs.ErrNotExist) {
				cur.Missing = true
			}
			result = append(result, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur = &RegisteredWorktree{Repo: repo, Path: strings.TrimPrefix(line, "worktree ")}
		case strings.HasPrefix(line, "branch ") && cur != nil:
			cur.Branch = normalizeLocalBranch(strings.TrimPrefix(line, "branch "))
		case line == "":
			flush()
		}
	}
	flush()
	return result, nil
}

// PruneWorktrees unregisters repo's worktrees whose directories are gone.
func (m *Manager) PruneWorktrees(ctx context.Context, repo string) error {
	_, err := m.git.Run(ctx, repo, "worktree", "prune", "--verbose")
	return err
}

// DiskUsage sums the apparent size of regular files under a managed path
// without following symlinks. It honours ctx so a huge tree can be abandoned.
func (m *Manager) DiskUsage(ctx context.Context, path string) (int64, int, error) {
	if !m.Managed(path) {
		return 0, 0, &Error{"unmanaged_worktree", "disk usage is only measured under the managed worktree root: " + path}
	}
	start := time.Now()
	var bytes int64
	files := 0
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// Unreadable entries are skipped; the total is a lower bound.
			if d != nil && d.IsDir() && p != path {
				return fs.SkipDir
			}
			if p == path {
				return err
			}
			return nil
		}
		if files%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				bytes += info.Size()
				files++
			}
		}
		return nil
	})
	slog.Info("worktree disk usage measured", "path", path, "bytes", bytes, "files", files, "elapsed_ms", time.Since(start).Milliseconds(), "error", err)
	return bytes, files, err
}
