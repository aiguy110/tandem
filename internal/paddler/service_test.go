package paddler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

func TestManifestRoundTrip(t *testing.T) {
	raw := "---\nname: Release lead\ncard: Ships safely\nprofile: release\npermissionMode: ask\nworkspaces: [~/src/x, /external/y]\ndefaultRepo: ~/src/x\nsession: daily\nquietHours: '22:00-06:00'\n" +
		"wake:\n  schedules:\n    - {name: morning, cron: '0 9 * * 1-5', timezone: UTC, note: Check the release board}\n  triggers:\n    - {name: CI failed, match: {kind: script_reported, fields: {outcome: failure}}}\n" +
		"---\n\n# Charter\n\nUse the release checklist.\n"
	m, err := Parse("release", raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.QuietHours != "22:00-06:00" || m.PermissionMode != "ask" || m.Charter != "\n# Charter\n\nUse the release checklist.\n" {
		t.Fatalf("manifest = %#v", m)
	}
	if len(m.WakeSpec.Schedules) != 1 || m.WakeSpec.Schedules[0].Cron != "0 9 * * 1-5" || len(m.WakeSpec.Triggers) != 1 {
		t.Fatalf("wake = %#v", m.WakeSpec)
	}
	if a := m.WakeSpec.Triggers[0].Action; a.Type != "wake_paddler" || a.Slug != "release" {
		t.Fatalf("declared trigger without an action should wake its paddler, got %#v", a)
	}
	text, err := Render(m)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse("release", text)
	if err != nil || !reflect.DeepEqual(m, again) {
		t.Fatalf("round trip = %#v, %v", again, err)
	}
	for _, bad := range []string{"---\nunknownField: typo\n---\n", "---\nsession: weekly\n---\n", "name: no frontmatter\n",
		"---\nwake: {messages: true}\n---\n",
		"---\nwake: {schedules: [{name: spam, cron: '* * * * *', note: x}]}\n---\n",
		"---\nwake: {schedules: [{name: a, cron: 'every 1h', note: x}, {name: a, cron: 'every 2h', note: y}]}\n---\n",
		"---\nwake: {triggers: [{name: t, match: {kind: nonsense}}]}\n---\n"} {
		if _, err := Parse("release", bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	defaults, err := Parse("release", "---\n---\nCharter")
	if err != nil || defaults.Name != "release" || defaults.Session != persistent {
		t.Fatalf("defaults = %#v %v", defaults, err)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(out, "\n")
}

func tempRepo(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, path, "init", "--quiet")
	runGit(t, path, "config", "core.hooksPath", filepath.Join(path, ".git", "hooks"))
	runGit(t, path, "config", "commit.gpgsign", "false")
	write(t, filepath.Join(path, "README.md"), "outside\n")
	runGit(t, path, "add", "README.md")
	runGit(t, path, "-c", "user.name=Test", "-c", "user.email=test@localhost", "commit", "-qm", "initial")
	canon, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return canon
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

type fakeSessions struct {
	mu              sync.Mutex
	live            map[string]*session.Session
	db              *store.Store
	count           int
	hook            func(string)
	spawn           func(context.Context, registry.PaddlerSpawn) error
	get             func(string)
	adapter         func() *testAdapter
	deletedWorktree bool
}

func (f *fakeSessions) OnSessionClosed(cb func(string)) { f.hook = cb }

func (f *fakeSessions) Get(id string) *session.Session {
	f.mu.Lock()
	s, seen := f.live[id], f.get
	f.mu.Unlock()
	if seen != nil {
		seen(id)
	}
	return s
}

func (f *fakeSessions) List() []*session.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*session.Session, 0, len(f.live))
	for _, s := range f.live {
		out = append(out, s)
	}
	return out
}

func (f *fakeSessions) SessionPaddler(id string) *agentadapter.PaddlerSpec {
	row, err := f.db.Session(id)
	if row == nil || err != nil {
		return nil
	}
	var spec agentadapter.Spec
	if json.Unmarshal(row.Spec, &spec) != nil {
		return nil
	}
	return spec.Paddler
}

func (f *fakeSessions) SpawnPaddler(ctx context.Context, req registry.PaddlerSpawn) (*session.Session, error) {
	if f.spawn != nil {
		if err := f.spawn(ctx, req); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	f.count++
	id := fmt.Sprintf("%s-%d", req.Paddler.Slug, f.count)
	f.mu.Unlock()
	return f.open(id, agentadapter.Spec{Agent: "claude", Name: req.Name, Paddler: &req.Paddler, Workspace: workspace.Workspace{Sandbox: req.Sandbox}}, f.adapter())
}

func (f *fakeSessions) EnsureProfile(agent, _ string, settings agentadapter.ProfileSpec) (string, error) {
	if agent == "gone" {
		return "", errors.New("unknown agent: gone")
	}
	return "prof-" + agent + "-" + settings.Model, nil
}

func (f *fakeSessions) open(id string, spec agentadapter.Spec, a *testAdapter) (*session.Session, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	name := spec.Name
	if name == "" {
		name = id
	}
	if err := f.db.UpsertSession(store.Session{ID: id, Name: name, Spec: raw, Status: "idle", CreatedAt: time.Now().UnixMilli()}); err != nil {
		return nil, err
	}
	log, err := eventlog.New(id, f.db, 8)
	if err != nil {
		return nil, err
	}
	s, err := session.New(id, name, spec, a, log)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.live[id] = s
	f.mu.Unlock()
	return s, nil
}

// Resume reopens a closed session under its own ID, as a harness that
// can load the session does.
func (f *fakeSessions) Resume(_ context.Context, id, _, _, _ string) (*session.Session, error) {
	row, err := f.db.Session(id)
	if err != nil || row == nil {
		return nil, fmt.Errorf("no session %s: %v", id, err)
	}
	var spec agentadapter.Spec
	if err := json.Unmarshal(row.Spec, &spec); err != nil {
		return nil, err
	}
	return f.open(id, spec, f.adapter())
}

func (f *fakeSessions) Close(ctx context.Context, id string, _ bool, deleteWorktree bool, _ bool) (bool, error) {
	f.mu.Lock()
	s := f.live[id]
	delete(f.live, id)
	f.deletedWorktree = f.deletedWorktree || deleteWorktree
	f.mu.Unlock()
	if s == nil {
		return false, nil
	}
	if err := s.Dispose(ctx); err != nil {
		return false, err
	}
	if err := f.db.CloseSession(id); err != nil {
		return false, err
	}
	f.hook(id)
	return true, nil
}

type testAdapter struct {
	events chan eventlog.Event
	done   chan struct{}
	prompt func(context.Context, string) (string, error)
}

func newAdapter() *testAdapter {
	return &testAdapter{events: make(chan eventlog.Event), done: make(chan struct{})}
}
func (a *testAdapter) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Structured: true}
}
func (a *testAdapter) Events() <-chan eventlog.Event { return a.events }
func (a *testAdapter) Done() <-chan struct{}         { return a.done }
func (a *testAdapter) Prompt(ctx context.Context, b []agentadapter.PromptBlock) (string, error) {
	if a.prompt != nil {
		return a.prompt(ctx, b[len(b)-1].Text)
	}
	return "end_turn", nil
}
func (*testAdapter) RespondElicitation(string, elicitation.Answer) error { return nil }
func (a *testAdapter) RespondPermission(string, string) error            { return nil }
func (a *testAdapter) Interrupt() error                                  { return nil }
func (a *testAdapter) SendInput([]byte) error                            { return nil }
func (a *testAdapter) Resize(uint16, uint16) error                       { return nil }
func (a *testAdapter) ExternalSessionID() string                         { return "fake" }
func (a *testAdapter) PID() int                                          { return 0 }
func (a *testAdapter) Close(context.Context) error                       { close(a.done); return nil }

func testService(t *testing.T) (*Service, *fakeSessions) {
	t.Helper()
	root := t.TempDir()
	repo := tempRepo(t, filepath.Join(root, "home-base"))
	db, err := store.Open(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeSessions{db: db, live: make(map[string]*session.Session), adapter: newAdapter}
	t.Cleanup(func() {
		for _, agent := range fs.List() {
			_ = agent.Dispose(context.Background())
		}
		_ = db.Close()
	})
	return New(Options{Store: db, Sessions: fs, HomeBaseDir: repo, UserHome: root, ProjectRoots: []string{root}, DirScanDepth: 2}), fs
}

func createRelease(t *testing.T, s *Service, policy, memory string) {
	t.Helper()
	if err := s.Create(t.Context(), CreateRequest{Slug: "release", Name: "Release lead", Charter: "Ship safely.", Memory: memory, SessionPolicy: policy}); err != nil {
		t.Fatal(err)
	}
}

func TestRosterShowsStablePaddlerLinksWithoutLiveSessions(t *testing.T) {
	svc, _ := testService(t)
	createRelease(t, svc, persistent, "")
	ep := messaging.PaddlerEndpointID("release")
	for _, link := range []store.AgentMsgLink{
		{ID: "in", FromHost: "worker", FromAgent: "paddler:triage", ToSession: ep, Paused: true},
		{ID: "out", FromHost: "local", FromAgent: ep, ToSession: "paddler:deploy"},
		{ID: "unrelated", FromHost: "worker", FromAgent: "triage-session", ToSession: "deploy-session"},
	} {
		if _, err := svc.opts.Store.UpsertAgentMsgLink(link); err != nil {
			t.Fatal(err)
		}
	}
	roster, err := svc.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(roster.Paddlers) != 1 {
		t.Fatalf("paddlers = %+v", roster.Paddlers)
	}
	view := roster.Paddlers[0]
	want := []MessagingLink{
		{Peer: messaging.Address{Host: "worker", Agent: "paddler:triage"}, Paused: true},
		{Peer: messaging.Address{Host: "local", Agent: "paddler:deploy"}, Outgoing: true},
	}
	if view.LinkCount != 2 || !reflect.DeepEqual(view.Links, want) {
		t.Fatalf("paddler links = %+v (count %d), want %+v", view.Links, view.LinkCount, want)
	}
}

func TestPaddlerMemoryCommitsOnlyItsOwnFilesAndReverts(t *testing.T) {
	svc, _ := testService(t)
	repo := svc.opts.HomeBaseDir
	unrelated := filepath.Join(repo, "README.md")
	write(t, unrelated, "staged outside change\n")
	runGit(t, repo, "add", "README.md")
	write(t, unrelated, "unstaged outside change\n")
	createRelease(t, svc, persistent, "original fact\n")
	agent, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(agent.Spec.Paddler.Context, "original fact") {
		t.Fatalf("missing original snapshot: %s", agent.Spec.Paddler.Context)
	}
	change := func(op, text, replacement string) {
		t.Helper()
		if _, err := svc.memory(t.Context(), agent.ID, op, text, replacement, "durable reason"); err != nil {
			t.Fatal(err)
		}
	}
	change("memory_add", "second fact", "")
	change("memory_patch", "second fact", "revised fact")
	change("memory_remove", "original fact\n\n", "")
	before, err := svc.Files(t.Context(), "release")
	if err != nil || before.MemoryMd != "revised fact\n" {
		t.Fatalf("memory = %q, %v", before.MemoryMd, err)
	}
	if strings.Contains(agent.Spec.Paddler.Context, "revised fact") {
		t.Fatal("live session's snapshot changed")
	}
	if _, err := svc.memory(t.Context(), agent.ID, "memory_add", strings.Repeat("z", MemoryLimit), "", "oversize"); err == nil || !strings.Contains(err.Error(), before.MemoryMd) || !strings.Contains(err.Error(), "note_write") {
		t.Fatalf("cap error = %v", err)
	}
	if subj := runGit(t, repo, "log", "-1", "--format=%s%n%b"); !strings.Contains(subj, "Session: "+agent.ID+"\nReason: durable reason") {
		t.Fatalf("commit message = %q", subj)
	}
	history, err := svc.History(t.Context(), "release")
	if err != nil || len(history) != 4 {
		t.Fatalf("history = %v, %v", history, err)
	}
	if err := svc.Revert(t.Context(), "release", history[0].SHA); err != nil {
		t.Fatal(err)
	}
	files, err := svc.Files(t.Context(), "release")
	if err != nil || files.MemoryMd != "original fact\n\nrevised fact\n" {
		t.Fatalf("reverted memory = %q, %v", files.MemoryMd, err)
	}
	if staged := runGit(t, repo, "diff", "--cached", "--name-only"); staged != "README.md" {
		t.Fatalf("staged files = %q", staged)
	}
	if dirty := runGit(t, repo, "diff", "--name-only"); dirty != "README.md" {
		t.Fatalf("dirty files = %q", dirty)
	}
	if committed := runGit(t, repo, "show", "HEAD:README.md"); committed != "outside" {
		t.Fatalf("committed outside file = %q", committed)
	}
	if err := svc.Action(t.Context(), "release", "reset_memory"); err != nil {
		t.Fatal(err)
	}
	files, err = svc.Files(t.Context(), "release")
	if err != nil || files.MemoryMd != "" {
		t.Fatalf("reset = %q, %v", files.MemoryMd, err)
	}
}

func TestPaddlerNotesCommitListAndRejectEscapes(t *testing.T) {
	svc, _ := testService(t)
	repo := svc.opts.HomeBaseDir
	createRelease(t, svc, persistent, "see notes/design.md\n")
	agent, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.noteWrite(t.Context(), agent.ID, "design.md", "long design\n", ""); err == nil {
		t.Fatal("note write without a reason succeeded")
	}
	for _, name := range []string{"design.md", "notes/sub/plan.md"} {
		if _, err := svc.noteWrite(t.Context(), agent.ID, name, "body of "+name+"\n", "keep detail"); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if subj := runGit(t, repo, "log", "-1", "--format=%s%n%b", "--name-only"); !strings.Contains(subj, "paddler(release): note_write") || !strings.Contains(subj, "paddlers/release/notes/sub/plan.md") {
		t.Fatalf("commit = %q", subj)
	}
	list, err := svc.noteRead(t.Context(), agent.ID, "")
	if got := list.(NoteList).Notes; err != nil || len(got) != 2 || got[0] != "design.md" || got[1] != "sub/plan.md" {
		t.Fatalf("list = %v, %v", list, err)
	}
	read, err := svc.noteRead(t.Context(), agent.ID, "notes/design.md")
	if err != nil || *read.(NoteResult).Content != "body of design.md\n" {
		t.Fatalf("read = %+v, %v", read, err)
	}
	if _, ctx, err := svc.snapshot(makeHome(repo, "release", true)); err != nil || !strings.Contains(ctx, "\n- design.md") || !strings.Contains(ctx, "\n- sub/plan.md") || strings.Contains(ctx, "body of") {
		t.Fatalf("snapshot notes = %s, %v", ctx, err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	write(t, outside, "outside\n")
	if err := os.Symlink(outside, filepath.Join(repo, "paddlers", "release", "notes", "link.md")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../MEMORY.md", "/etc/passwd", ".hidden", "a//b", "", "link.md", "a/b/c/d/e.md"} {
		if _, err := svc.noteWrite(t.Context(), agent.ID, name, "x", "escape"); err == nil {
			t.Fatalf("write %q succeeded", name)
		}
	}
	if data, _ := os.ReadFile(outside); string(data) != "outside\n" {
		t.Fatalf("symlink target changed: %q", data)
	}
	if _, err := svc.noteWrite(t.Context(), agent.ID, "design.md", "", "obsolete"); err != nil {
		t.Fatal(err)
	}
	if subj := runGit(t, repo, "log", "-1", "--format=%s"); subj != "paddler(release): note_delete" {
		t.Fatalf("delete commit = %q", subj)
	}
	if status := runGit(t, repo, "status", "--porcelain", "--", "paddlers/release/notes/design.md"); status != "" {
		t.Fatalf("delete left changes: %q", status)
	}
	if _, err := svc.noteWrite(t.Context(), agent.ID, "design.md", "", "again"); err == nil {
		t.Fatal("deleting a missing note succeeded")
	}
}

func TestDiscoveryAndRegistrationAreSeparate(t *testing.T) {
	svc, _ := testService(t)
	project := tempRepo(t, filepath.Join(svc.opts.UserHome, "project"))
	decl := makeHome(project, "release", false)
	if err := os.MkdirAll(decl.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(decl.dir, paddlerFile), "---\nname: Release lead\ncard: Ships safely\n---\nCharter\n")
	list, err := svc.List(t.Context())
	if err != nil || len(list.Paddlers) != 0 || len(list.Available) != 1 || list.Available[0].Home != decl.dir || list.Available[0].Name != "Release lead" {
		t.Fatalf("discovery = %+v, %v", list, err)
	}
	if _, err := svc.SessionFor(t.Context(), "release", ""); !errors.Is(err, messaging.ErrPaddlerUnknown) {
		t.Fatalf("unregistered wake = %v", err)
	}
	if err := svc.Register(t.Context(), decl.dir); err != nil {
		t.Fatal(err)
	}
	list, err = svc.List(t.Context())
	if err != nil || len(list.Available) != 0 || len(list.Paddlers) != 1 || list.Paddlers[0].Card != "Ships safely" {
		t.Fatalf("registered roster = %+v, %v", list, err)
	}
	if err := svc.Action(t.Context(), "release", "pause"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SessionFor(t.Context(), "release", ""); !errors.Is(err, messaging.ErrPaddlerPaused) {
		t.Fatalf("paused wake = %v", err)
	}
	if err := svc.Action(t.Context(), "release", "archive"); err != nil {
		t.Fatal(err)
	}
	if ids := svc.ListPaddlers(); len(ids) != 0 {
		t.Fatalf("archived paddlers visible: %v", ids)
	}
	if err := svc.Register(t.Context(), decl.dir); err != nil {
		t.Fatal(err)
	}
	if ids := svc.ListPaddlers(); len(ids) != 1 || ids[0].Status != active {
		t.Fatalf("re-registered paddlers: %v", ids)
	}
}

func TestCreateAndDeleteCanRetryAfterCommitFailure(t *testing.T) {
	svc, sessions := testService(t)
	repo := svc.opts.HomeBaseDir
	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	req := CreateRequest{Slug: "release", Charter: "Release it."}
	write(t, hook, "#!/bin/sh\nexit 1\n")
	if err := svc.Create(t.Context(), req); err == nil {
		t.Fatal("hook did not reject create")
	}
	if state := runGit(t, repo, "status", "--porcelain"); state != "" {
		t.Fatalf("failed create left changes: %q", state)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := svc.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	agent, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, hook, "#!/bin/sh\nexit 1\n")
	if err := svc.Action(t.Context(), "release", "delete"); err == nil {
		t.Fatal("hook did not reject delete")
	}
	if row, err := svc.opts.Store.Paddler("release"); err != nil || row == nil || row.Status != archived {
		t.Fatalf("failed delete registration = %+v, %v", row, err)
	}
	if sessions.Get(agent.ID) != nil || sessions.deletedWorktree {
		t.Fatal("archive must close the primary, keeping its worktree")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := svc.Action(t.Context(), "release", "delete"); err != nil {
		t.Fatal(err)
	}
	if state := runGit(t, repo, "status", "--porcelain"); state != "" {
		t.Fatalf("retried delete left changes: %q", state)
	}
	if paths := runGit(t, repo, "ls-tree", "-r", "--name-only", "HEAD", "--", "paddlers/release"); paths != "" {
		t.Fatalf("files still committed: %q", paths)
	}
	if row, err := svc.opts.Store.Paddler("release"); err != nil || row != nil {
		t.Fatalf("deleted registration = %+v, %v", row, err)
	}
}

func TestApprovePromoteAttachesSessionAndUsesEditedDraft(t *testing.T) {
	svc, fs := testService(t)
	proposer, err := fs.open("proposer", agentadapter.Spec{Agent: "claude"}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	req := ProposalRequest{Slug: "release", PaddlerMd: "---\nname: Draft\n---\nDraft charter", MemoryMd: "draft memory", Promote: true}
	p, err := svc.Propose(t.Context(), proposer.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.memory(t.Context(), proposer.ID, "memory_add", "fact", "", "reason"); err == nil || err.Error() != "not a paddler session" {
		t.Fatalf("unapproved memory: %v", err)
	}
	charter := "---\nname: Release lead\n---\nApproved charter"
	memory := "Approved memory\n"
	if err := svc.Resolve(t.Context(), p.ProposalID, true, &charter, &memory); err != nil {
		t.Fatal(err)
	}
	ident := fs.SessionPaddler(proposer.ID)
	if ident == nil || !ident.Primary || ident.Context != "" || ident.Slug != "release" {
		t.Fatalf("stored promotion spec = %+v", ident)
	}
	if got, err := svc.SessionFor(t.Context(), "release", ""); err != nil || got != proposer {
		t.Fatalf("wake of promoted session = %v, %v", got, err)
	}
	if f, err := svc.Files(t.Context(), "release"); err != nil || f.PaddlerMd != charter || f.MemoryMd != memory {
		t.Fatalf("files after approve = %+v, %v", f, err)
	}
	if _, err := svc.memory(t.Context(), proposer.ID, "memory_patch", "Approved", "Updated", "reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Close(t.Context(), proposer.ID, true, false, false); err != nil {
		t.Fatal(err)
	}
	if row, err := svc.opts.Store.Paddler("release"); err != nil || row.PrimarySession != "" {
		t.Fatalf("closed primary = %+v, %v", row, err)
	}
}

func TestProposerRevisesPendingDraftAndApprovalAppliesWake(t *testing.T) {
	svc, fs := testService(t)
	applied := map[string]orchestration.Wake{}
	svc.opts.ApplyWake = func(slug string, w orchestration.Wake) error { applied[slug] = w; return nil }
	proposer, err := fs.open("proposer", agentadapter.Spec{Agent: "claude"}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	other, err := fs.open("other", agentadapter.Spec{Agent: "claude"}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{Slug: "nac", PaddlerMd: "---\nname: Draft\n---\nDraft charter"})
	if err != nil {
		t.Fatal(err)
	}
	revised := "---\nname: NAC shepherd\nwake:\n  schedules:\n    - {name: sweep, cron: '0 9 * * 1-5', note: Sweep blocker tickets}\n---\nRevised charter"
	if _, err := svc.Propose(t.Context(), other.ID, ProposalRequest{ProposalID: p.ProposalID, Slug: "nac", PaddlerMd: revised}); err == nil {
		t.Fatal("another session revised the proposal")
	}
	if _, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{ProposalID: p.ProposalID, Slug: "nac", PaddlerMd: "---\nwake: {schedules: [{name: x, cron: '* * * * *', note: y}]}\n---\n"}); err == nil {
		t.Fatal("a revision with an invalid wake was accepted")
	}
	again, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{ProposalID: p.ProposalID, Slug: "nac", PaddlerMd: revised, MemoryMd: "fact\n"})
	if err != nil || again.ProposalID != p.ProposalID {
		t.Fatalf("revision = %+v, %v", again, err)
	}
	pending, err := svc.proposals()
	if err != nil || len(pending) != 1 || pending[0].PaddlerMd != revised || pending[0].MemoryMd != "fact\n" {
		t.Fatalf("pending after revision = %+v, %v", pending, err)
	}
	if len(applied) != 0 {
		t.Fatal("a pending proposal's wake went live")
	}
	if err := svc.Resolve(t.Context(), p.ProposalID, true, nil, nil); err != nil {
		t.Fatal(err)
	}
	if w := applied["nac"]; len(w.Schedules) != 1 || w.Schedules[0].Name != "sweep" {
		t.Fatalf("approval applied wake %+v", applied)
	}
	if _, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{ProposalID: p.ProposalID, Slug: "other", PaddlerMd: revised}); err == nil {
		t.Fatal("revised a resolved proposal")
	}
	if err := svc.Action(t.Context(), "nac", "archive"); err != nil {
		t.Fatal(err)
	}
	if w := applied["nac"]; len(w.Schedules)+len(w.Triggers) != 0 {
		t.Fatalf("archive left wake %+v", w)
	}
}

func TestApprovePaddlerSelfRevisionPreservesMemoryAndRegistration(t *testing.T) {
	svc, fs := testService(t)
	ctx := t.Context()
	createRelease(t, svc, persistent, "durable memory\n")
	proposer, err := svc.SessionFor(ctx, "release", "")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := fs.open("peer", agentadapter.Spec{Agent: "claude", Paddler: &agentadapter.PaddlerSpec{Slug: "release"}}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := fs.open("outsider", agentadapter.Spec{Agent: "claude"}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	before, err := svc.Files(ctx, "release")
	if err != nil {
		t.Fatal(err)
	}
	var wake orchestration.Wake
	svc.opts.ApplyWake = func(_ string, w orchestration.Wake) error { wake = w; return nil }
	req := ProposalRequest{Slug: "release", PaddlerMd: "---\nname: Draft\n---\nDraft charter"}
	if _, err := svc.Propose(ctx, outsider.ID, req); err == nil || !strings.Contains(err.Error(), "only its own sessions") {
		t.Fatalf("unauthorized proposal error = %v", err)
	}
	withMemory := req
	withMemory.MemoryMd = "replacement memory"
	if _, err := svc.Propose(ctx, proposer.ID, withMemory); err == nil || !strings.Contains(err.Error(), "only replace paddler.md") {
		t.Fatalf("memory in self-revision error = %v", err)
	}
	p, err := svc.Propose(ctx, proposer.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	revised := "---\nname: Release lead\nwake:\n  schedules:\n    - {name: sweep, cron: '0 9 * * 1-5', note: Check releases}\n---\nRevised charter"
	revise := ProposalRequest{ProposalID: p.ProposalID, Slug: req.Slug, PaddlerMd: revised}
	if _, err := svc.Propose(ctx, peer.ID, revise); err == nil {
		t.Fatal("another session of the same paddler revised the pending draft")
	}
	retarget := revise
	retarget.Slug = "unused"
	if _, err := svc.Propose(ctx, proposer.ID, retarget); err == nil {
		t.Fatal("retargeted a self-revision into a create proposal")
	}
	if again, err := svc.Propose(ctx, proposer.ID, revise); err != nil || again != p {
		t.Fatalf("revised proposal = %+v, %v", again, err)
	}
	pending, err := svc.proposals()
	if err != nil || len(pending) != 1 || pending[0].BasePaddlerMd == nil || *pending[0].BasePaddlerMd != before.PaddlerMd || pending[0].PaddlerMd != revised {
		t.Fatalf("review after revision = %+v, %v", pending, err)
	}
	if len(wake.Schedules) != 0 {
		t.Fatal("pending self-revision applied its wake policy")
	}
	if got, err := svc.Files(ctx, req.Slug); err != nil || got != before {
		t.Fatalf("pending self-revision wrote files: %+v, %v", got, err)
	}
	if err := svc.Resolve(ctx, p.ProposalID, true, &req.PaddlerMd, nil); err == nil || !strings.Contains(err.Error(), "changed during review") {
		t.Fatalf("approval of superseded draft error = %v", err)
	}
	if err := svc.Resolve(ctx, p.ProposalID, true, &revised, &withMemory.MemoryMd); err == nil || !strings.Contains(err.Error(), "cannot change MEMORY.md") {
		t.Fatalf("approval with memory error = %v", err)
	}
	newMemory := "memory updated independently while the proposal was pending\n"
	if err := svc.Update(ctx, req.Slug, nil, &newMemory); err != nil {
		t.Fatal(err)
	}
	if err := svc.Action(ctx, req.Slug, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resolve(ctx, p.ProposalID, true, &revised, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Files(ctx, req.Slug); err != nil || got.PaddlerMd != revised || got.MemoryMd != newMemory {
		t.Fatalf("approved files = %+v, %v", got, err)
	}
	if got, err := svc.opts.Store.Paddler(req.Slug); err != nil || got == nil || got.Status != paused || got.PrimarySession != proposer.ID {
		t.Fatalf("approved revision changed registration: %+v, %v", got, err)
	}
	if len(wake.Schedules) != 1 || wake.Schedules[0].Name != "sweep" {
		t.Fatalf("approved revision wake = %+v", wake)
	}
	if got := runGit(t, svc.opts.HomeBaseDir, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); got != "paddlers/release/paddler.md" {
		t.Fatalf("approval committed paths %q", got)
	}
	if decision, err := svc.opts.Store.PaddlerProposal(p.ProposalID); err != nil || decision == nil || decision.Status != "approved" {
		t.Fatalf("persisted decision = %+v, %v", decision, err)
	}
}

func TestPaddlerSelfRevisionRejectsChangedWorkingTreeBase(t *testing.T) {
	svc, _ := testService(t)
	ctx := t.Context()
	createRelease(t, svc, persistent, "durable\n")
	proposer, err := svc.SessionFor(ctx, "release", "")
	if err != nil {
		t.Fatal(err)
	}
	req := ProposalRequest{Slug: "release", PaddlerMd: "---\nname: Proposal\n---\nProposed charter"}
	p, err := svc.Propose(ctx, proposer.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	current := "---\nname: Release lead\n---\nEdited manually while the proposal was pending"
	if err := os.WriteFile(filepath.Join(svc.opts.HomeBaseDir, "paddlers", "release", "paddler.md"), []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}
	req.ProposalID = p.ProposalID
	if _, err := svc.Propose(ctx, proposer.ID, req); !errors.Is(err, errStaleProposalBase) {
		t.Fatalf("revision with stale base error = %v", err)
	}
	if err := svc.Resolve(ctx, p.ProposalID, true, &req.PaddlerMd, nil); !errors.Is(err, errStaleProposalBase) {
		t.Fatalf("approval with stale base error = %v", err)
	}
	if got, err := svc.Files(ctx, req.Slug); err != nil || got.PaddlerMd != current {
		t.Fatalf("stale approval replaced the working tree charter: %+v, %v", got, err)
	}
	if err := svc.Resolve(ctx, p.ProposalID, false, nil, nil); err != nil {
		t.Fatalf("deny stale proposal: %v", err)
	}
}

func take[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for paddler operation")
		var zero T
		return zero
	}
}

func TestRotateWaitsForIdleThenAuditsFlushFailure(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, persistent, "durable\n")
	started := make(chan string, 2)
	endBusy := make(chan struct{})
	endFlush := make(chan struct{})
	oldAdapter := newAdapter()
	oldAdapter.prompt = func(ctx context.Context, text string) (string, error) {
		started <- text
		if text == flushPrompt {
			select {
			case <-endFlush:
				return "", errors.New("flush harness failed")
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		select {
		case <-endBusy:
			return "end_turn", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	fs.adapter = func() *testAdapter { return oldAdapter }
	old, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	fs.adapter = newAdapter
	if _, err := old.EnqueuePrompt(t.Context(), []agentadapter.PromptBlock{{Type: "text", Text: "user turn"}}); err != nil {
		t.Fatal(err)
	}
	if got := take(t, started); got != "user turn" {
		t.Fatalf("first prompt = %q", got)
	}
	reachedOld := make(chan struct{}, 1)
	fs.get = func(id string) {
		if id == old.ID {
			select {
			case reachedOld <- struct{}{}:
			default:
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- svc.Action(t.Context(), "release", "new_session") }()
	take(t, reachedOld)
	select {
	case got := <-started:
		t.Fatalf("flush started during user turn: %s", got)
	default:
	}
	close(endBusy)
	if got := take(t, started); got != flushPrompt {
		t.Fatalf("flush prompt = %q", got)
	}
	row, err := svc.opts.Store.Paddler("release")
	if err != nil || row.PrimarySession != old.ID {
		t.Fatalf("primary replaced during flush: %+v, %v", row, err)
	}
	close(endFlush)
	if err := take(t, done); err != nil {
		t.Fatal(err)
	}
	row, err = svc.opts.Store.Paddler("release")
	if err != nil || row.PrimarySession == old.ID || fs.Get(row.PrimarySession) == nil || fs.Get(old.ID) != nil {
		t.Fatalf("replacement = %+v, %v", row, err)
	}
	audit, err := svc.opts.Store.PaddlerAuditLog("release", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) < 2 || audit[0].Action != "rotate" || audit[1].Action != "flush_failed" || audit[1].Actor != old.ID || !strings.Contains(audit[1].Detail, "flush harness failed") {
		t.Fatalf("audit = %+v", audit)
	}
}

type waitObserved struct {
	context.Context
	arrived chan struct{}
}

func (w waitObserved) Done() <-chan struct{} { close(w.arrived); return w.Context.Done() }

func TestConcurrentWakesShareTheSameSpawn(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, perWake, "")
	spawning := make(chan struct{}, 2)
	release := make(chan struct{})
	fs.spawn = func(ctx context.Context, req registry.PaddlerSpawn) error {
		spawning <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	type result struct {
		s   *session.Session
		err error
	}
	wake := func(ctx context.Context, out chan<- result) {
		agent, err := svc.SessionFor(ctx, "release", "")
		out <- result{agent, err}
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go wake(t.Context(), first)
	take(t, spawning)
	arrived := make(chan struct{})
	go wake(waitObserved{t.Context(), arrived}, second)
	take(t, arrived)
	close(release)
	a, b := take(t, first), take(t, second)
	if a.err != nil || b.err != nil || a.s == nil || a.s != b.s {
		t.Fatalf("wakes = %+v, %+v", a, b)
	}
	if len(spawning) != 0 {
		t.Fatal("concurrent wake started another spawn")
	}
}

func TestMigrateLegacyHomesMovesHomeAndCommits(t *testing.T) {
	svc, _ := testService(t)
	repo := svc.opts.HomeBaseDir
	createRelease(t, svc, persistent, "a fact\n")
	runGit(t, repo, "mv", "paddlers", "identities")
	runGit(t, repo, "mv", filepath.Join("identities", "release", paddlerFile), filepath.Join("identities", "release", "identity.md"))
	runGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "pre-v0.47.0 layout")
	row, err := svc.opts.Store.Paddler("release")
	if err != nil || row == nil {
		t.Fatalf("row = %+v, %v", row, err)
	}
	row.Home = filepath.Join(repo, "identities", "release")
	if err := svc.opts.Store.UpsertPaddler(*row, store.PaddlerAudit{Slug: "release", Actor: "user", Action: "test"}); err != nil {
		t.Fatal(err)
	}

	svc.MigrateLegacyHomes(t.Context())

	want := filepath.Join(repo, "paddlers", "release")
	if row, err := svc.opts.Store.Paddler("release"); err != nil || row.Home != want {
		t.Fatalf("home = %+v, %v; want %s", row, err, want)
	}
	if state := runGit(t, repo, "status", "--porcelain"); state != "" {
		t.Fatalf("migration left changes: %q", state)
	}
	files, err := svc.Files(t.Context(), "release")
	if err != nil || !strings.Contains(files.PaddlerMd, "Ship safely.") || !strings.Contains(files.MemoryMd, "a fact") {
		t.Fatalf("files = %+v, %v", files, err)
	}
}

func TestPerThreadSessionsAndSeededReplacement(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, perThread, "")
	a, err := svc.SessionFor(t.Context(), "release", "thread-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.SessionFor(t.Context(), "release", "thread-b")
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.SessionFor(t.Context(), "release", "thread-a")
	if err != nil || again != a || b == a {
		t.Fatalf("thread sessions: a=%s again=%v b=%s err=%v", a.ID, again, b.ID, err)
	}
	if slug, ok := svc.PaddlerOfSession(b.ID); !ok || slug != "release" {
		t.Fatalf("PaddlerOfSession(b) = %q, %v", slug, ok)
	}
	if got := svc.LiveSession("release", "thread-b"); got != b {
		t.Fatalf("LiveSession(thread-b) = %v", got)
	}
	if got := svc.LiveSession("release", ""); got != a && got != b {
		t.Fatalf("LiveSession without a primary = %v, want a thread session", got)
	}
	appendEvent := func(kind string, payload map[string]string) {
		t.Helper()
		payload["kind"] = kind
		raw, _ := json.Marshal(payload)
		if _, err := a.AppendEvent(eventlog.Event{Kind: kind, Payload: raw}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("user_message", map[string]string{"text": "superseded detail"})
	appendEvent("compaction", map[string]string{"status": "done", "summary": "compacted summary"})
	appendEvent("user_message", map[string]string{"text": "latest ask"})
	appendEvent("message_chunk", map[string]string{"text": "latest "})
	appendEvent("message_chunk", map[string]string{"text": "answer"})
	if _, err := fs.Close(t.Context(), a.ID, false, false, false); err != nil {
		t.Fatal(err)
	}
	if got := svc.LiveSession("release", ""); got != b {
		t.Fatalf("LiveSession after closing a = %v, want b", got)
	}
	// The fake harness records no conversation to reload, so the thread
	// continues in a replacement seeded from what the old session knew.
	next, err := svc.SessionFor(t.Context(), "release", "thread-a")
	if err != nil {
		t.Fatal(err)
	}
	ctx := next.Spec.Paddler.Context
	if next.ID == a.ID || !strings.Contains(ctx, "compacted summary") || !strings.Contains(ctx, "User: latest ask") ||
		!strings.Contains(ctx, "You: latest answer") || strings.Contains(ctx, "superseded detail") || !strings.Contains(ctx, a.ID) {
		t.Fatalf("replacement %s context:\n%s", next.ID, ctx)
	}
}

// Adding `sandbox:` to a paddler confines it from the next wake on: neither a
// live nor a closed session outside the sandbox may take it.
func TestSandboxedPaddlerLeavesItsHostSessions(t *testing.T) {
	for _, policy := range []string{perThread, persistent} {
		t.Run(policy, func(t *testing.T) {
			svc, fs := testService(t)
			createRelease(t, svc, policy, "")
			host, err := svc.SessionFor(t.Context(), "release", "thread-a")
			if err != nil {
				t.Fatal(err)
			}
			files, err := svc.Files(t.Context(), "release")
			if err != nil {
				t.Fatal(err)
			}
			confined := strings.Replace(files.PaddlerMd, "---\n", "---\nsandbox: trial\n", 1)
			if err := svc.Update(t.Context(), "release", &confined, nil); err != nil {
				t.Fatal(err)
			}
			if policy == perThread {
				if err := fs.db.SetExternalSessionID(host.ID, "loadable"); err != nil {
					t.Fatal(err)
				}
				if _, err := fs.Close(t.Context(), host.ID, false, false, false); err != nil {
					t.Fatal(err)
				}
			}
			next, err := svc.SessionFor(t.Context(), "release", "thread-a")
			if err != nil {
				t.Fatal(err)
			}
			if next.ID == host.ID || next.Spec.Workspace.Sandbox != "trial" {
				t.Fatalf("woke %s in sandbox %q", next.ID, next.Spec.Workspace.Sandbox)
			}
			again, err := svc.SessionFor(t.Context(), "release", "thread-a")
			if err != nil || again != next {
				t.Fatalf("second wake reached %v, %v", again, err)
			}
		})
	}
}

func TestClosedThreadHolderIsReloaded(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, perThread, "")
	raiser, err := svc.SessionFor(t.Context(), "release", "event:quick-send")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.opts.Store.AddPaddlerThread("release", "card-thread", raiser.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.SessionFor(t.Context(), "release", "card-thread"); err != nil || got != raiser {
		t.Fatalf("open holder: %v, %v", got, err)
	}
	if err := fs.db.SetExternalSessionID(raiser.ID, "fake"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Close(t.Context(), raiser.ID, false, false, false); err != nil {
		t.Fatal(err)
	}
	got, err := svc.SessionFor(t.Context(), "release", "card-thread")
	if err != nil || got == raiser || got.ID != raiser.ID {
		t.Fatalf("closed holder: %v, %v; want %s reloaded", got, err, raiser.ID)
	}
}

func TestWorkspaceIsWhereNewSessionsStart(t *testing.T) {
	svc, fs := testService(t)
	var spawned string
	fs.spawn = func(_ context.Context, req registry.PaddlerSpawn) error {
		spawned = req.Repo
		return nil
	}
	createRelease(t, svc, perThread, "")
	root, err := svc.Workspace(t.Context(), "release")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SessionFor(t.Context(), "release", "thread-a"); err != nil {
		t.Fatal(err)
	}
	if root == "" || root != spawned {
		t.Fatalf("Workspace = %q, session repo %q", root, spawned)
	}
	if _, err := svc.Workspace(t.Context(), "missing"); err == nil {
		t.Fatal("Workspace(missing) succeeded")
	}
}

func TestMentionedSessionHoldsItsThreadUnderAnyPolicy(t *testing.T) {
	svc, _ := testService(t)
	createRelease(t, svc, persistent, "")
	agent, err := svc.SpawnMentioned(t.Context(), "release", "helper")
	if err != nil {
		t.Fatal(err)
	}
	if agent.DisplayName() != "helper" || agent.Spec.Paddler == nil || agent.Spec.Paddler.Slug != "release" {
		t.Fatalf("spawned %q paddler=%+v", agent.DisplayName(), agent.Spec.Paddler)
	}
	if slug, ok := svc.PaddlerOfSession(agent.ID); !ok || slug != "release" {
		t.Fatalf("PaddlerOfSession = %q, %v", slug, ok)
	}
	// A reply on a thread the mentioned session started comes back to it,
	// not to the persistent paddler's primary.
	svc.NoteThread(agent.ID, "reply-thread")
	if got, err := svc.SessionFor(t.Context(), "release", "reply-thread"); err != nil || got != agent {
		t.Fatalf("SessionFor(reply-thread) = %v, %v", got, err)
	}
	primary, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil || primary == agent {
		t.Fatalf("primary = %v, %v", primary, err)
	}
	if _, err := svc.SpawnMentioned(t.Context(), "nobody", ""); !errors.Is(err, messaging.ErrPaddlerUnknown) {
		t.Fatalf("unknown paddler: %v", err)
	}
}

func TestResolvePublishesProposalDecisionToProposerIntents(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, "", "")
	orch := orchestration.New(orchestration.Options{Store: svc.opts.Store, Sessions: fs})
	if err := orch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	var decisions []orchestration.ProposalDecision
	svc.opts.ProposalDecided = func(d orchestration.ProposalDecision) {
		decisions = append(decisions, d)
		orch.PublishProposalDecision(d)
	}
	proposer, err := fs.open("proposer", agentadapter.Spec{Agent: "claude", Paddler: &agentadapter.PaddlerSpec{Slug: "release", Primary: true}}, newAdapter())
	if err != nil {
		t.Fatal(err)
	}
	approved, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{Slug: "nac", PaddlerMd: "---\nname: NAC\n---\nCharter"})
	if err != nil {
		t.Fatal(err)
	}
	denied, err := svc.Propose(t.Context(), proposer.ID, ProposalRequest{Slug: "ops", PaddlerMd: "---\nname: Ops\n---\nCharter"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{approved.ProposalID, denied.ProposalID} {
		match := fmt.Sprintf(`{"kind":"proposal_decided","fields":{"proposalId":%q},"scope":"own"}`, id)
		if err := svc.opts.Store.AddOrchestrationIntent(store.OrchIntent{ID: "int-" + id, Slug: "release", Description: "proposal " + id, Match: match, Action: orchestration.IntentInject,
			MaxFires: 1, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}, 50); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.Resolve(t.Context(), approved.ProposalID, true, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resolve(t.Context(), denied.ProposalID, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resolve(t.Context(), denied.ProposalID, false, nil, nil); err == nil {
		t.Fatal("resolved a proposal twice")
	}
	want := []orchestration.ProposalDecision{
		{Proposal: orchestration.ProposalPaddler, ID: approved.ProposalID, Name: "nac", Approved: true, ProposerSession: "proposer", ProposerPaddler: "release"},
		{Proposal: orchestration.ProposalPaddler, ID: denied.ProposalID, Name: "ops", Approved: false, ProposerSession: "proposer", ProposerPaddler: "release"},
	}
	if !reflect.DeepEqual(decisions, want) {
		t.Fatalf("decisions = %+v, want %+v", decisions, want)
	}
	var notes []store.OrchNote
	deadline := time.Now().Add(5 * time.Second)
	for len(notes) < 2 && time.Now().Before(deadline) {
		taken, err := svc.opts.Store.TakeOrchestrationNotes("release")
		if err != nil {
			t.Fatal(err)
		}
		notes = append(notes, taken...)
		time.Sleep(10 * time.Millisecond)
	}
	got := map[string]string{}
	for _, n := range notes {
		got[n.IntentID] = n.Text
	}
	if len(notes) != 2 || !strings.Contains(got["int-"+approved.ProposalID], `"nac"`) || !strings.Contains(got["int-"+approved.ProposalID], "approved") ||
		!strings.Contains(got["int-"+denied.ProposalID], "denied") {
		t.Fatalf("intent notes = %+v", notes)
	}
}

func TestDetailsListsInboxNewestFirstWithSummariesAndThreads(t *testing.T) {
	svc, _ := testService(t)
	createRelease(t, svc, "per-thread", "")
	db := svc.opts.Store
	for _, item := range []store.PaddlerInboxItem{
		{ID: "tmr-1", Slug: "release", Kind: orchestration.KindTimerFired, Payload: `{"kind":"timer_fired","id":"tmr-1","text":"check the  release\nworkflow"}`},
		{ID: "qs-1", Slug: "release", Kind: store.QuickSendKind, Payload: `{"text":"ship it","attachments":[{"name":"a.png"}]}`},
	} {
		if ok, err := db.AdmitPaddlerEvent(item); err != nil || !ok {
			t.Fatalf("admit %s: %v %v", item.ID, ok, err)
		}
	}
	claim, err := db.ClaimPaddlerInbox(t.Context())
	if err != nil || claim == nil || claim.Item.ID != "tmr-1" {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if err := db.SetPaddlerInboxSession(claim.Item, "timer-session"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishPaddlerInbox(t.Context(), claim, nil, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPaddlerThread("release", "thread-1", "gone-session"); err != nil {
		t.Fatal(err)
	}

	d, err := svc.Details(t.Context(), "release")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Inbox) != 2 {
		t.Fatalf("inbox = %+v", d.Inbox)
	}
	if got := d.Inbox[0]; got.ID != "qs-1" || got.State != "pending" || got.Summary != "quick send: ship it (+1 file(s))" || got.FinishedAt != "" || got.SessionID != "" {
		t.Fatalf("newest item = %+v", got)
	}
	if got := d.Inbox[1]; got.ID != "tmr-1" || got.State != "done" || got.Summary != "timer: check the release workflow" || got.FinishedAt == "" || got.Attempts != 1 || got.SessionID != "timer-session" {
		t.Fatalf("finished item = %+v", got)
	}
	if len(d.Threads) != 1 || d.Threads[0].Thread != "thread-1" || d.Threads[0].SessionID != "gone-session" || d.Threads[0].Live {
		t.Fatalf("threads = %+v", d.Threads)
	}
	if _, err := svc.Details(t.Context(), "missing"); !errors.Is(err, messaging.ErrPaddlerUnknown) {
		t.Fatalf("unknown paddler err = %v", err)
	}
}
