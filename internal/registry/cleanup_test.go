package registry

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

func cleanupGit(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func cleanupCommit(t *testing.T, dir, file, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(msg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupGit(t, dir, "add", ".")
	cleanupGit(t, dir, "commit", "-q", "-m", msg)
}

type cleanupFixture struct {
	r    *Registry
	repo string
	ws   map[string]workspace.ProvisionResult
}

// newCleanupFixture provisions worktrees a..f of one repository:
//   - a: closed session; one commit neither merged nor pushed, plus a dirty file
//   - b: open session idle for days, clean
//   - c: open session active now
//   - d: no session; its one commit was fast-forwarded into main (merged, unpushed)
//   - e: no session; directory deleted (registered but missing)
//   - f: closed session; one commit pushed to a remote but not merged
func newCleanupFixture(t *testing.T) cleanupFixture {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	remote := filepath.Join(root, "remote.git")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupGit(t, root, "init", "-q", "--bare", remote)
	cleanupGit(t, repo, "init", "-q", "-b", "main")
	cleanupGit(t, repo, "config", "user.email", "test@example.com")
	cleanupGit(t, repo, "config", "user.name", "Test")
	cleanupGit(t, repo, "remote", "add", "origin", remote)
	cleanupCommit(t, repo, "README.md", "init")
	cleanupGit(t, repo, "push", "-q", "origin", "main")

	db, err := store.Open(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := workspace.New(workspace.Config{WorktreesDir: filepath.Join(root, "worktrees")})
	r := &Registry{store: db, workspace: m, sessions: map[string]*session.Session{}, browserInstances: map[string]*browserInstanceList{}}
	f := cleanupFixture{repo: repo, ws: map[string]workspace.ProvisionResult{}}
	ctx := context.Background()
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		res, err := m.Provision(ctx, workspace.Workspace{Kind: workspace.KindWorktree, Repo: repo}, name)
		if err != nil {
			t.Fatal(err)
		}
		f.ws[name] = res
	}
	cleanupCommit(t, f.ws["a"].CWD, "a.txt", "agent a work")
	if err := os.WriteFile(filepath.Join(f.ws["a"].CWD, "dirty.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupCommit(t, f.ws["d"].CWD, "d.txt", "agent d work")
	cleanupGit(t, repo, "merge", "-q", "--ff-only", f.ws["d"].Workspace.Branch)
	if err := os.RemoveAll(f.ws["e"].CWD); err != nil {
		t.Fatal(err)
	}
	cleanupCommit(t, f.ws["f"].CWD, "f.txt", "agent f work")
	cleanupGit(t, f.ws["f"].CWD, "push", "-q", "origin", "HEAD")

	old := time.Now().Add(-72 * time.Hour).UnixMilli()
	closedAt := time.Now().Add(-48 * time.Hour).UnixMilli()
	for _, s := range []struct {
		name    string
		created int64
		closed  *int64
	}{{"a", old, &closedAt}, {"b", old, nil}, {"c", time.Now().UnixMilli(), nil}, {"f", old, &closedAt}} {
		spec, _ := json.Marshal(agentadapter.Spec{Agent: "claude", Workspace: f.ws[s.name].Workspace})
		if err := db.UpsertSession(store.Session{ID: s.name, Name: s.name, Spec: spec, CWD: f.ws[s.name].CWD, Status: "idle", CreatedAt: s.created, ClosedAt: s.closed}); err != nil {
			t.Fatal(err)
		}
	}
	f.r = r
	return f
}

func cleanupItems(t *testing.T, r *Registry) map[string]CleanupItem {
	t.Helper()
	report, err := r.CleanupList(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	items := map[string]CleanupItem{}
	for _, it := range report.Items {
		if it.Error != "" {
			t.Fatalf("inspection error on %s: %s", it.ID, it.Error)
		}
		items[it.ID] = it
	}
	return items
}

func TestCleanupListClassifiesSessionsAndWorktrees(t *testing.T) {
	f := newCleanupFixture(t)
	items := cleanupItems(t, f.r)
	wt := func(name string) CleanupItem { return items["worktree:"+f.ws[name].CWD] }

	if _, ok := items["session:b"]; !ok {
		t.Fatalf("idle open session b not listed: %v", keys(items))
	}
	if _, ok := items["session:c"]; ok {
		t.Fatal("recently active session c listed")
	}
	if _, ok := items["worktree:"+f.ws["c"].CWD]; ok {
		t.Fatal("worktree of open session c listed as stale")
	}
	if _, ok := items["worktree:"+f.ws["b"].CWD]; ok {
		t.Fatal("worktree of open session b listed separately from its session")
	}
	if len(items) != 5 {
		t.Fatalf("want b, a, d, e, f; got %v", keys(items))
	}

	a := wt("a")
	if a.Git == nil || a.Git.AtRiskCount != 1 || len(a.Git.Uncommitted) != 1 || !a.Git.HasLoss() || a.Git.Merged {
		t.Fatalf("a: %+v", a.Git)
	}
	if len(a.Sessions) != 1 || a.Sessions[0] != "a" {
		t.Fatalf("a sessions: %v", a.Sessions)
	}
	d := wt("d")
	if d.Git == nil || !d.Git.Merged || d.Git.UnpushedCount != 1 || d.Git.AtRiskCount != 0 || d.Git.HasLoss() || len(d.Sessions) != 0 {
		t.Fatalf("merged-but-unpushed d must not be at risk: %+v sessions=%v", d.Git, d.Sessions)
	}
	ff := wt("f")
	if ff.Git == nil || ff.Git.Merged || ff.Git.UnpushedCount != 0 || ff.Git.HasLoss() {
		t.Fatalf("pushed-but-unmerged f must not be at risk: %+v", ff.Git)
	}
	if e := wt("e"); !e.Missing || e.Git != nil {
		t.Fatalf("e should be missing: %+v", e)
	}
}

func TestCleanupDeleteGuardsLossAndUse(t *testing.T) {
	f := newCleanupFixture(t)
	ctx := context.Background()
	del := func(path, accept string) error {
		return f.r.CleanupApply(ctx, CleanupAction{Action: "delete", Path: path, AcceptLoss: accept})
	}
	a := f.ws["a"]
	if err := del(a.CWD, ""); !workspace.IsCode(err, "work_at_risk") {
		t.Fatalf("unconfirmed loss: %v", err)
	}
	if err := del(a.CWD, "stale-digest"); !workspace.IsCode(err, "loss_changed") {
		t.Fatalf("mismatched digest: %v", err)
	}
	digest := cleanupItems(t, f.r)["worktree:"+a.CWD].Git.LossDigest
	if err := del(a.CWD, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.CWD); !os.IsNotExist(err) {
		t.Fatal("confirmed delete kept the worktree")
	}
	if cleanupGit(t, f.repo, "branch", "--list", a.Workspace.Branch) == "" {
		t.Fatal("delete removed the unmerged branch")
	}

	if err := del(f.ws["c"].CWD, ""); !workspace.IsCode(err, "in_use") {
		t.Fatalf("worktree of open session: %v", err)
	}
	if err := del(f.repo, ""); !workspace.IsCode(err, "unmanaged_worktree") {
		t.Fatalf("main checkout: %v", err)
	}
	if err := del(f.ws["d"].CWD, ""); err != nil {
		t.Fatalf("clean orphan: %v", err)
	}
	if err := del(f.ws["e"].CWD, ""); err != nil {
		t.Fatalf("prune missing: %v", err)
	}
	if list := cleanupGit(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(list, f.ws["e"].CWD) || strings.Contains(list, f.ws["d"].CWD) {
		t.Fatalf("worktrees still registered:\n%s", list)
	}

	if err := f.r.CleanupApply(ctx, CleanupAction{Action: "archive", SessionID: "b"}); err != nil {
		t.Fatal(err)
	}
	rec, err := f.r.store.Session("b")
	if err != nil || rec == nil || rec.ClosedAt == nil {
		t.Fatalf("archive did not close b: %+v %v", rec, err)
	}
	if _, err := os.Stat(f.ws["b"].CWD); err != nil {
		t.Fatal("archive removed the worktree")
	}
	items := cleanupItems(t, f.r)
	if _, ok := items["worktree:"+f.ws["b"].CWD]; !ok {
		t.Fatalf("archived session's worktree not listed: %v", keys(items))
	}
}

func keys(m map[string]CleanupItem) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
