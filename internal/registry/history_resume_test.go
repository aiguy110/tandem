package registry

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

func addImportedHistory(t *testing.T, db *store.Store, agent, id, cwd, title string, resumable bool) {
	t.Helper()
	updated := time.Now().UnixMilli()
	err := db.ReplaceHistorySession(store.HistorySession{
		Source: "history", Agent: agent, ExternalID: id, CWD: cwd, Title: title,
		UpdatedAt: &updated, Resumable: resumable, SourceKey: agent + "/" + id,
		SourceMeta: json.RawMessage(`{}`),
	}, []store.HistoryEntry{{ExternalID: "1", Ordinal: 1, Role: "user", Kind: "message", Text: "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
}

func historyRegistry(t *testing.T, factory *phaseFactory, agents map[string]config.Agent) (*Registry, *store.Store) {
	t.Helper()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Home: home, WorktreesDir: filepath.Join(home, "worktrees"),
		ACP:       config.ACPConfig{Default: "fake", Agents: map[string]config.Launch{}},
		Agents:    agents,
		Harnesses: map[string]config.Harness{},
	}
	for id, agent := range agents {
		if agent.ACP != nil {
			cfg.ACP.Agents[id] = *agent.ACP
		}
	}
	r, err := New(Options{Store: db, Config: cfg, Factory: factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.DisposeAll(context.Background()); _ = db.Close() })
	return r, db
}

func historyAgent(mode string) config.Agent {
	acp := &config.Launch{Cmd: "fake"}
	terminal := &config.ResumeLaunch{Cmd: "/absolute/mock-resume", Args: []string{"--resume", "{sessionId}", "--cwd", "{cwd}"}}
	return config.Agent{
		ACP: acp, Terminal: terminal,
		History: &config.History{Parser: "/absolute/parser.ts", Resume: mode, Enabled: true},
	}
}

func TestHistoryCatalogIdentityPrecedenceAndEnrichment(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{
		"fake":  historyAgent("auto"),
		"other": historyAgent("auto"),
	})
	cwd := t.TempDir()
	live, err := r.Spawn(context.Background(), agentadapter.Spec{
		Adapter: "acp", Agent: "fake",
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Rename(live.ID, "Named in Agents rail"); err != nil {
		t.Fatal(err)
	}
	addImportedHistory(t, db, "fake", "sess_mock", cwd, "Imported title", true)
	addImportedHistory(t, db, "other", "sess_mock", cwd, "Other vendor title", true)

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var fake, other *ResumableSession
	for i := range catalog.Sessions {
		s := &catalog.Sessions[i]
		if s.Agent == "fake" && s.ExternalSessionID == "sess_mock" {
			fake = s
		}
		if s.Agent == "other" && s.ExternalSessionID == "sess_mock" {
			other = s
		}
	}
	if fake == nil || fake.Source != "tandem" || fake.SessionID != live.ID ||
		fake.Title != "Named in Agents rail" || !fake.Resumable {
		t.Fatalf("Tandem precedence failed: %#v", fake)
	}
	if other == nil || other.Source != "history" || other.Title != "Other vendor title" {
		t.Fatalf("cross-agent identity collapsed: %#v", other)
	}

	if ok, err := r.Close(context.Background(), live.ID, false, false, false); err != nil || !ok {
		t.Fatal(err)
	}
	catalog, err = r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range catalog.Sessions {
		if s.Agent == "fake" && s.ExternalSessionID == "sess_mock" &&
			(s.Source != "tandem" || s.SessionID != live.ID || s.Closed == nil || !*s.Closed) {
			t.Fatalf("closed Tandem precedence failed: %#v", s)
		}
	}
	newLive, err := r.Spawn(context.Background(), agentadapter.Spec{
		Adapter: "acp", Agent: "fake",
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err = r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range catalog.Sessions {
		if s.Agent == "fake" && s.ExternalSessionID == "sess_mock" && s.SessionID != newLive.ID {
			t.Fatalf("live did not outrank closed Tandem row: %#v", s)
		}
	}
}

func TestHistoryOnlyFailureExplanations(t *testing.T) {
	agent := historyAgent("terminal")
	agent.Terminal.Args = nil
	r, db := historyRegistry(t, &phaseFactory{}, map[string]config.Agent{"fake": agent})
	addImportedHistory(t, db, "fake", "history-only", t.TempDir(), "History only", true)
	addImportedHistory(t, db, "fake", "vendor-disabled", t.TempDir(), "Disabled", false)

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, s := range catalog.Sessions {
		if s.Source == "history" {
			if s.Resumable || !s.HistoryOnly {
				t.Fatalf("expected history-only session: %#v", s)
			}
			reasons[s.ExternalSessionID] = s.ResumeError
		}
	}
	if !strings.Contains(reasons["history-only"], "resumeArgs") ||
		!strings.Contains(reasons["vendor-disabled"], "importer marked") {
		t.Fatalf("failure explanations: %#v", reasons)
	}
	if _, err := r.Resume(context.Background(), "history-only", "fake", t.TempDir(), "history"); err == nil || !strings.Contains(err.Error(), "resumeArgs") {
		t.Fatalf("resume failure = %v", err)
	}
}

func TestSearchSessionsGroupsHitsAndUsesCatalogResumeState(t *testing.T) {
	agent := historyAgent("terminal")
	agent.Terminal.Args = nil
	r, db := historyRegistry(t, &phaseFactory{}, map[string]config.Agent{"fake": agent})
	cwd := t.TempDir()
	updated := time.Now().UnixMilli()
	err := db.ReplaceHistorySession(store.HistorySession{
		Source: "history", Agent: "fake", ExternalID: "grouped", CWD: cwd,
		Title: "Grouped result", UpdatedAt: &updated, Resumable: true,
		SourceKey: "fake/grouped", SourceMeta: json.RawMessage(`{}`),
	}, []store.HistoryEntry{
		{ExternalID: "one", Ordinal: 1, Role: "user", Text: "Résumé punctuation: needle!"},
		{ExternalID: "two", Ordinal: 2, Role: "user", Text: "Résumé   punctuation: needle!"},
		{ExternalID: "three", Ordinal: 3, Role: "assistant", Text: "A third needle appears."},
	})
	if err != nil {
		t.Fatal(err)
	}
	found, err := r.SearchSessions(context.Background(), SessionSearchQuery{Query: `needle:`, Limit: 10, MaxHitsPerSession: 2})
	if err != nil {
		t.Fatal(err)
	}
	results := found.Results
	if len(results) != 1 || len(results[0].Hits) != 2 {
		t.Fatalf("grouped results = %#v", results)
	}
	if results[0].Hits[0].EntryID != "one" || results[0].Hits[1].EntryID != "three" {
		t.Fatalf("duplicate excerpts were not collapsed: %#v", results[0].Hits)
	}
	if results[0].Session.ExternalSessionID != "grouped" || results[0].Session.Resumable ||
		!results[0].Session.HistoryOnly || !strings.Contains(results[0].Session.ResumeError, "resumeArgs") {
		t.Fatalf("catalog resume state was not applied: %#v", results[0].Session)
	}
	if results[0].Hits[0].Match.Text == "" || results[0].Hits[0].Before != nil || results[0].Hits[0].After != nil {
		t.Fatalf("unexpected search excerpt: %#v", results[0].Hits[0])
	}
}

func TestSearchSessionsFindsSessionsIndexedAfterTheCatalogWithoutProbing(t *testing.T) {
	r, db := historyRegistry(t, &phaseFactory{}, map[string]config.Agent{"fake": historyAgent("auto")})
	add := func(id string) {
		t.Helper()
		if err := db.ReplaceHistorySession(store.HistorySession{
			Source: "history", Agent: "fake", ExternalID: id, CWD: "/src/" + id, Title: id, Resumable: true, SourceKey: id,
		}, []store.HistoryEntry{{ExternalID: "e", Role: "user", Text: "needle in " + id}}); err != nil {
			t.Fatal(err)
		}
	}
	add("first")
	for want, id := range []string{"", "second"} {
		if id != "" {
			add(id)
		}
		found, err := r.SearchSessions(context.Background(), SessionSearchQuery{Query: "needle"})
		if err != nil || len(found.Results) != want+1 {
			t.Fatalf("results = %#v, err %v", found.Results, err)
		}
		for _, result := range found.Results {
			// Repo attribution comes from the catalog, not the search hit.
			if result.Session.Repo == "" {
				t.Fatalf("result bypassed the catalog: %#v", result.Session)
			}
		}
	}
	if r.external.current() != nil {
		t.Fatal("search launched agents to list their sessions")
	}
}

func TestSearchSessionsMapsTandemIndexIdentityToResumeSession(t *testing.T) {
	r, db := historyRegistry(t, &phaseFactory{}, map[string]config.Agent{"fake": historyAgent("auto")})
	live, err := r.Spawn(context.Background(), agentadapter.Spec{
		Adapter: "acp", Agent: "fake",
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendEvent(live.ID, "user_message", `{"kind":"user_message","text":"identity mapping sentinel"}`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	found, err := r.SearchSessions(context.Background(), SessionSearchQuery{Query: "sentinel", Limit: 10, MaxHitsPerSession: 3})
	if err != nil {
		t.Fatal(err)
	}
	results := found.Results
	if len(results) != 1 || results[0].Session.ExternalSessionID != "sess_mock" ||
		results[0].Session.SessionID != live.ID || results[0].Session.Source != "tandem" {
		t.Fatalf("search did not preserve resumable identity: %#v", results)
	}
}

func TestHistoryTerminalResumeUsesConfiguredArgs(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("terminal")})
	cwd := t.TempDir()
	addImportedHistory(t, db, "fake", "terminal-session", cwd, "Terminal", true)

	s, err := r.Resume(context.Background(), "terminal-session", "fake", t.TempDir(), "history")
	if err != nil {
		t.Fatal(err)
	}
	if s.Spec.Adapter != "pty" {
		t.Fatalf("adapter = %q", s.Spec.Adapter)
	}
	f.mu.Lock()
	requests := append([]agentadapter.StartRequest{}, f.requests...)
	f.mu.Unlock()
	if len(requests) != 1 || requests[0].Spec.Adapter != "pty" {
		t.Fatalf("requests = %#v", requests)
	}
	args := requests[0].Spec.ResolvedLaunch.Terminal.StartArgs
	if strings.Join(args, " ") != "--resume terminal-session --cwd "+cwd {
		t.Fatalf("terminal args = %#v", args)
	}
	rec, _ := db.Session(s.ID)
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID != "terminal-session" {
		t.Fatalf("durable terminal resume = %#v", rec)
	}
}

func TestHistoryAutoACPFailureCleansUpBeforeTerminalFallback(t *testing.T) {
	f := &phaseFactory{failACPReload: true}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("auto")})
	cwd := t.TempDir()
	addImportedHistory(t, db, "fake", "auto-session", cwd, "Auto", true)

	s, err := r.Resume(context.Background(), "auto-session", "fake", cwd, "history")
	if err != nil {
		t.Fatal(err)
	}
	if s.Spec.Adapter != "pty" {
		t.Fatalf("fallback adapter = %q", s.Spec.Adapter)
	}
	rows, err := db.AllSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != s.ID {
		t.Fatalf("failed ACP left persisted state: %#v", rows)
	}
	f.mu.Lock()
	requests := append([]agentadapter.StartRequest{}, f.requests...)
	f.mu.Unlock()
	if len(requests) != 2 || requests[0].Spec.Adapter != "acp" || requests[1].Spec.Adapter != "pty" {
		t.Fatalf("fallback requests = %#v", requests)
	}
}

func TestHistoryExplicitACPResume(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("acp")})
	cwd := t.TempDir()
	addImportedHistory(t, db, "fake", "acp-session", cwd, "ACP", true)
	s, err := r.Resume(context.Background(), "acp-session", "fake", cwd, "history")
	if err != nil {
		t.Fatal(err)
	}
	if s.Spec.Adapter != "acp" || s.ExternalSessionID() != "acp-session" {
		t.Fatalf("ACP resume = adapter %q session %q", s.Spec.Adapter, s.ExternalSessionID())
	}
}

// History groups by repository, so every catalog entry needs an attribution:
// Tandem sessions take it from their recorded workspace, imported vendor
// transcripts have only a CWD to resolve from.
func TestResumeCatalogAttributesSessionsToRepositories(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("auto")})
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(repo, "ui", "src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Spawn(context.Background(), agentadapter.Spec{
		Adapter: "acp", Agent: "fake",
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: repo},
	}); err != nil {
		t.Fatal(err)
	}
	// An imported transcript recorded a subdirectory of the same repository; it
	// must still land in that repository's group, not one named "src".
	addImportedHistory(t, db, "fake", "sess_nested", nested, "Nested vendor session", true)

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Sessions) == 0 {
		t.Fatal("expected catalog sessions")
	}
	for _, session := range catalog.Sessions {
		if session.RepoPath != repo || session.Repo != filepath.Base(repo) {
			t.Fatalf("session %s attributed to %q/%q, want %q/%q", session.ExternalSessionID, session.Repo, session.RepoPath, filepath.Base(repo), repo)
		}
	}
}

func TestResumeCatalogMarksTrackedRepositories(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("auto")})
	gitRepo := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	projects := t.TempDir()
	r.config.ProjectRoots = []string{projects}
	underRoot := gitRepo(filepath.Join(projects, "app"))
	tandemRepo := gitRepo(t.TempDir())
	scratch := t.TempDir()
	if _, err := r.Spawn(context.Background(), agentadapter.Spec{
		Adapter: "acp", Agent: "fake",
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: tandemRepo},
	}); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(tandemRepo, "pkg")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	addImportedHistory(t, db, "fake", "sess_project", underRoot, "Project root session", true)
	addImportedHistory(t, db, "fake", "sess_tandem_repo", nested, "Repo Tandem has used", true)
	addImportedHistory(t, db, "fake", "sess_scratch", scratch, "Scratch session", true)

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"sess_project": true, "sess_tandem_repo": true, "sess_scratch": false}
	for _, session := range catalog.Sessions {
		if expected, ok := want[session.ExternalSessionID]; ok {
			if session.Tracked != expected {
				t.Errorf("%s tracked=%v, want %v", session.ExternalSessionID, session.Tracked, expected)
			}
			delete(want, session.ExternalSessionID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("catalog missing sessions %v", want)
	}
}
