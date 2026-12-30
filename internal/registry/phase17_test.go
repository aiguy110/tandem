package registry

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

type phaseFactory struct {
	mu            sync.Mutex
	requests      []agentadapter.StartRequest
	adapters      map[string]*phaseAdapter
	failPTY       bool
	failACPReload bool
}

func (f *phaseFactory) Start(_ context.Context, req agentadapter.StartRequest) (agentadapter.Adapter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if req.Spec.Adapter == "pty" && f.failPTY {
		return nil, errors.New("CLI failed")
	}
	if req.Spec.Adapter == "acp" && req.ResumeSessionID != "" && f.failACPReload {
		return nil, errors.New("reload failed")
	}
	sid := req.ResumeSessionID
	if sid == "" && req.Spec.Adapter == "acp" {
		sid = "sess_mock"
	}
	a := &phaseAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{}), sid: sid, prompt: make(chan struct{})}
	if f.adapters == nil {
		f.adapters = map[string]*phaseAdapter{}
	}
	f.adapters[req.SessionID] = a
	return a, nil
}

type phaseAdapter struct {
	mu     sync.Mutex
	events chan eventlog.Event
	done   chan struct{}
	sid    string
	prompt chan struct{}
	once   sync.Once
}

func (a *phaseAdapter) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Structured: a.sid != "", LoadSession: a.sid != ""}
}
func (a *phaseAdapter) Events() <-chan eventlog.Event { return a.events }
func (a *phaseAdapter) Done() <-chan struct{}         { return a.done }
func (a *phaseAdapter) Prompt(ctx context.Context, _ []agentadapter.PromptBlock) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-a.prompt:
		return "cancelled", nil
	}
}
func (a *phaseAdapter) SendInput(b []byte) error {
	if strings.Contains(string(b), "exit") {
		a.stop()
	}
	return nil
}
func (a *phaseAdapter) Resize(uint16, uint16) error                       { return nil }
func (*phaseAdapter) RespondElicitation(string, elicitation.Answer) error { return nil }
func (a *phaseAdapter) RespondPermission(string, string) error            { return nil }
func (a *phaseAdapter) Interrupt() error {
	select {
	case <-a.prompt:
	default:
		close(a.prompt)
	}
	return nil
}
func (a *phaseAdapter) Close(context.Context) error { a.stop(); return nil }
func (a *phaseAdapter) stop()                       { a.once.Do(func() { close(a.events); close(a.done) }) }
func (a *phaseAdapter) ExternalSessionID() string   { return a.sid }
func (a *phaseAdapter) PID() int                    { return 1 }

func phaseSetup(t *testing.T, factory *phaseFactory, launch config.Launch) (*Registry, *store.Store, config.Config) {
	t.Helper()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "db"))
	if err != nil {
		t.Fatal(err)
	}
	terminal := &config.ResumeLaunch{Cmd: "/absolute/mock-resume", Args: []string{"{sessionId}"}}
	cfg := config.Config{Home: home, WorktreesDir: filepath.Join(home, "worktrees"), ACP: config.ACPConfig{Default: "fake", Agents: map[string]config.Launch{"fake": launch}}, Agents: map[string]config.Agent{"fake": {ACP: &launch, Terminal: terminal}}, Harnesses: map[string]config.Harness{}}
	r, err := New(Options{Store: db, Config: cfg, Factory: factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.DisposeAll(context.Background()); _ = db.Close() })
	return r, db, cfg
}

func TestPhase17CatalogAndResumePaths(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	mock, err := filepath.Abs(filepath.Join("..", "acpadapter", "testdata", "mock-acp-agent.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	launch := config.Launch{Cmd: node, Args: []string{mock}}
	f := &phaseFactory{}
	r, db, _ := phaseSetup(t, f, launch)
	cwd := t.TempDir()
	live, err := r.Spawn(context.Background(), agentadapter.Spec{Adapter: "acp", Agent: "fake", Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
	if err != nil {
		t.Fatal(err)
	}
	addImportedHistory(t, db, "fake", "sess_external", t.TempDir(), "Imported external title", true)
	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var mockCount int
	var external bool
	var supports bool
	for _, s := range catalog.Sessions {
		if s.ExternalSessionID == "sess_mock" {
			mockCount++
			if s.Source != "tandem" {
				t.Fatalf("dedupe winner = %s", s.Source)
			}
		}
		if s.ExternalSessionID == "sess_external" {
			external = s.Source == "acp" && s.Title == "Imported external title"
		}
	}
	for _, a := range catalog.Adapters {
		if a.Agent == "fake" {
			supports = a.SupportsList
		}
	}
	if mockCount != 1 || !external || !supports {
		t.Fatalf("catalog %#v adapters %#v", catalog.Sessions, catalog.Adapters)
	}
	focused, err := r.Resume(context.Background(), "sess_mock", "", "", "tandem")
	if err != nil || focused != live {
		t.Fatalf("live resume: %v %#v", err, focused)
	}
	if ok, err := r.Close(context.Background(), live.ID, false, false, false); err != nil || !ok {
		t.Fatal(err)
	}
	restored, err := r.Resume(context.Background(), "sess_mock", "", "", "tandem")
	if err != nil || restored.ID != live.ID {
		t.Fatalf("closed resume: %v %#v", err, restored)
	}
	imported, err := r.Resume(context.Background(), "sess_external", "fake", t.TempDir(), "acp")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := db.Session(imported.ID)
	if imported.ID == live.ID || rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID != "sess_external" {
		t.Fatalf("bad import %#v", rec)
	}
}

// A managed launch names the legacy shared node_modules entry point, which a
// lockfile-managed install never populates; the catalog must probe the
// installed distribution sessions actually run.
func TestCatalogProbesTheInstalledManagedDistribution(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	mock, err := os.ReadFile(filepath.Join("..", "acpadapter", "testdata", "mock-acp-agent.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	runtimeRoot := t.TempDir()
	rel := filepath.Join("node_modules", "@agentclientprotocol", "codex-acp", "dist")
	installed := filepath.Join(runtimeRoot, "agents", "codex", "2.15.0")
	if err := os.MkdirAll(filepath.Join(installed, rel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, rel, "package.json"), []byte(`{"type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, rel, "index.js"), mock, 0o644); err != nil {
		t.Fatal(err)
	}
	lock, _ := json.Marshal(runtimeinstall.Lockfile{Version: 1, Agents: map[string]runtimeinstall.LockedAgent{
		"codex": {Package: "@agentclientprotocol/codex-acp", Version: "2.15.0", Path: installed},
	}})
	if err := os.WriteFile(filepath.Join(runtimeRoot, "agents.lock.json"), lock, 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "db"))
	if err != nil {
		t.Fatal(err)
	}
	launch := config.Launch{Cmd: node, Args: []string{filepath.Join(runtimeRoot, rel, "index.js")}}
	cfg := config.Config{Home: home, RuntimeRoot: runtimeRoot, WorktreesDir: filepath.Join(home, "worktrees"), ACP: config.ACPConfig{Default: "codex", Agents: map[string]config.Launch{"codex": launch}}, Agents: map[string]config.Agent{"codex": {ACP: &launch}}, Harnesses: map[string]config.Harness{}}
	r, err := New(Options{Store: db, Config: cfg, Factory: &phaseFactory{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.DisposeAll(context.Background()); _ = db.Close() })
	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Adapters) != 1 || !catalog.Adapters[0].SupportsList {
		t.Fatalf("adapters %#v", catalog.Adapters)
	}
	listed := false
	for _, s := range catalog.Sessions {
		listed = listed || (s.Source == "acp" && s.ExternalSessionID == "sess_mock")
	}
	if !listed {
		t.Fatalf("installed distribution's sessions missing: %#v", catalog.Sessions)
	}
	if launch.Args[0] != filepath.Join(runtimeRoot, rel, "index.js") {
		t.Fatal("probe rewrote the configured launch")
	}
}

func TestPhase17UnsupportedEnumerationDoesNotFailCatalog(t *testing.T) {
	r, _, _ := phaseSetup(t, &phaseFactory{}, config.Launch{Cmd: filepath.Join(t.TempDir(), "missing")})
	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Adapters) != 1 || catalog.Adapters[0].Agent != "fake" || catalog.Adapters[0].SupportsList {
		t.Fatalf("adapters %#v", catalog.Adapters)
	}
}

func TestPhase17HandoffBusyInterruptFailureAndReload(t *testing.T) {
	f := &phaseFactory{}
	r, _, _ := phaseSetup(t, f, config.Launch{Cmd: "fake"})
	s, err := r.Spawn(context.Background(), agentadapter.Spec{Adapter: "acp", Agent: "fake", Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	go s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "wait"}})
	deadline := time.Now().Add(time.Second)
	for !s.ActiveTurn() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := r.EnterTerminal(context.Background(), s.ID, false); err == nil || !strings.HasPrefix(err.Error(), "agent_busy:") {
		t.Fatalf("busy error %v", err)
	}
	if err := r.EnterTerminal(context.Background(), s.ID, true); err != nil {
		t.Fatal(err)
	}
	if s.ControlMode() != "terminal" {
		t.Fatalf("mode %s", s.ControlMode())
	}
	if s.ActiveTurn() || s.Status() != session.Idle {
		t.Fatalf("terminal handoff retained turn state: active=%v status=%s", s.ActiveTurn(), s.Status())
	}
	resumed, err := r.Resume(context.Background(), "sess_mock", "", "", "tandem")
	if err != nil || resumed != s {
		t.Fatalf("terminal live resume %v", err)
	}
	f.mu.Lock()
	terminal := f.adapters[s.ID]
	f.mu.Unlock()
	if err := terminal.SendInput([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for s.ControlMode() != "transcript" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s.ControlMode() != "transcript" || s.ExternalSessionID() != "sess_mock" {
		t.Fatalf("reload mode=%s sid=%s", s.ControlMode(), s.ExternalSessionID())
	}
	f.mu.Lock()
	if len(f.requests) == 0 || !f.requests[len(f.requests)-1].CaptureReplay {
		f.mu.Unlock()
		t.Fatalf("ACP reload did not capture session/load replay: %#v", f.requests)
	}
	f.mu.Unlock()
	cmd, _ := r.ResumeCLICommand(s.ID)
	if !filepath.IsAbs(cmd) {
		t.Fatalf("resume command %q", cmd)
	}

	f.failPTY = true
	if err := r.EnterTerminal(context.Background(), s.ID, false); err == nil || !strings.Contains(err.Error(), "CLI failed") {
		t.Fatalf("CLI failure %v", err)
	}
	if s.ControlMode() != "transcript" {
		t.Fatalf("CLI failure recovery mode %s", s.ControlMode())
	}
	f.failPTY, f.failACPReload = false, true
	if err := r.EnterTerminal(context.Background(), s.ID, false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	terminal = f.adapters[s.ID]
	f.mu.Unlock()
	terminal.SendInput([]byte("exit"))
	// The reload runs asynchronously through "switching", so wait for the
	// settled state rather than for the terminal mode to merely be left.
	deadline = time.Now().Add(time.Second)
	for (s.ControlMode() != "transcript" || s.Status() != session.Error) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s.ControlMode() != "transcript" {
		t.Fatalf("reload failure mode %s", s.ControlMode())
	}
	if s.Status() != session.Error {
		t.Fatalf("reload failure status %s", s.Status())
	}
	var history []eventlog.LoggedEvent
	found := false
	deadline = time.Now().Add(time.Second)
	for !found && time.Now().Before(deadline) {
		history, _ = s.Log.FullHistory()
		for _, le := range history {
			if le.Event.Kind == "error" {
				found = true
			}
		}
		time.Sleep(time.Millisecond)
	}
	if !found {
		b, _ := json.Marshal(history)
		t.Fatalf("missing reload error: %s", b)
	}
}

func TestRestartHarnessReplacesAdapterAndResumesSession(t *testing.T) {
	f := &phaseFactory{}
	r, _, _ := phaseSetup(t, f, config.Launch{Cmd: "fake"})
	s, err := r.Spawn(context.Background(), agentadapter.Spec{Adapter: "acp", Agent: "fake", Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.RestartHarness(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 2 {
		t.Fatalf("starts = %d, want 2", len(f.requests))
	}
	if got := f.requests[1].ResumeSessionID; got != "sess_mock" {
		t.Fatalf("restart resume id = %q, want sess_mock", got)
	}
	if f.requests[1].CaptureReplay {
		t.Fatal("harness restart should not replay an unchanged transcript")
	}
}
