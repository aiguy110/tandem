package registry

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// fakeTitler returns titles in order, repeating the last.
type fakeTitler struct {
	mu      sync.Mutex
	titles  []string
	prompts []string
}

func (f *fakeTitler) Title(_ context.Context, _, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, prompt)
	title := f.titles[0]
	if len(f.titles) > 1 {
		f.titles = f.titles[1:]
	}
	return title, nil
}

func (f *fakeTitler) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

// titled wires titler into a fresh registry and returns a channel signalled
// on every name or suggestion change.
func titled(t *testing.T, refreshAfter int, titles ...string) (*Registry, *store.Store, *fakeFactory, *fakeTitler, chan struct{}) {
	t.Helper()
	f := &fakeFactory{}
	r, db, _ := setup(t, f)
	titler := &fakeTitler{titles: titles}
	changed := make(chan struct{}, 8)
	r.SetTitler(titler, refreshAfter, func() { changed <- struct{}{} })
	return r, db, f, titler, changed
}

func promptAndWait(t *testing.T, f *fakeFactory, s *session.Session, text string) {
	t.Helper()
	f.mu.Lock()
	a := f.adapters[s.ID]
	f.mu.Unlock()
	go func() { a.gate <- struct{}{} }()
	if _, err := s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); s.ActiveTurn(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("turn did not finish")
		}
	}
}

func waitChanged(t *testing.T, changed chan struct{}) {
	t.Helper()
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("no title change")
	}
}

func titleSummary(t *testing.T, r *Registry, id string) Summary {
	t.Helper()
	for _, s := range r.Summaries(context.Background()) {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no summary for %s", id)
	return Summary{}
}

func TestFirstPromptRetitlesGeneratedNameOnce(t *testing.T) {
	r, db, f, titler, changed := titled(t, 0, "dark-mode-toggle", "other-topic")
	s, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	promptAndWait(t, f, s, "add a dark mode toggle")
	waitChanged(t, changed)
	if got := s.DisplayName(); got != "dark-mode-toggle" {
		t.Fatalf("display name = %q", got)
	}
	if sum := titleSummary(t, r, s.ID); sum.Name != "dark-mode-toggle" || sum.NameSource != store.NameModel {
		t.Fatalf("summary name=%q source=%q", sum.Name, sum.NameSource)
	}
	if rec, err := db.Session(s.ID); err != nil || rec.Name != "dark-mode-toggle" || rec.NameSource != store.NameModel {
		t.Fatalf("persisted %+v err=%v", rec, err)
	}
	promptAndWait(t, f, s, "now something else")
	time.Sleep(50 * time.Millisecond)
	if titler.calls() != 1 || s.DisplayName() != "dark-mode-toggle" {
		t.Fatalf("retitled after the first prompt: calls=%d name=%q", titler.calls(), s.DisplayName())
	}
}

func TestInboundAgentMessageTitlesGeneratedName(t *testing.T) {
	r, _, _, titler, changed := titled(t, 0, "acl-duplicate-check")
	s, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	s.PushEvent(eventlog.Event{Kind: "agent_message", Payload: json.RawMessage(`{"kind":"agent_message","direction":"out","envelope":{"body":"sent elsewhere"}}`)})
	s.PushEvent(eventlog.Event{Kind: "agent_message", Payload: json.RawMessage(`{"kind":"agent_message","direction":"in","envelope":{"body":"check how IOS handles duplicate ACEs"}}`)})
	waitChanged(t, changed)
	if got := s.DisplayName(); got != "acl-duplicate-check" {
		t.Fatalf("display name = %q", got)
	}
	titler.mu.Lock()
	defer titler.mu.Unlock()
	if len(titler.prompts) != 1 || titler.prompts[0] != "check how IOS handles duplicate ACEs" {
		t.Fatalf("prompts = %q", titler.prompts)
	}
}

func TestPaddlerSessionSlugNameIsAutoTitled(t *testing.T) {
	r, _, f, _, changed := titled(t, 0, "quick-send-titles")
	repo := gitRepo(t)
	paddler := agentadapter.PaddlerSpec{Slug: "tandem-dev", Primary: true}
	s, err := r.SpawnPaddler(context.Background(), PaddlerSpawn{Repo: repo, Paddler: paddler})
	if err != nil {
		t.Fatal(err)
	}
	named, err := r.SpawnPaddler(context.Background(), PaddlerSpawn{Repo: repo, Paddler: paddler, Name: "chosen"})
	if err != nil {
		t.Fatal(err)
	}
	promptAndWait(t, f, s, "titles are missing on quick send")
	waitChanged(t, changed)
	if got := s.DisplayName(); got != "quick-send-titles" {
		t.Fatalf("display name = %q", got)
	}
	promptAndWait(t, f, named, "titles are missing on quick send")
	time.Sleep(50 * time.Millisecond)
	if got := named.DisplayName(); got != "chosen" {
		t.Fatalf("explicitly named paddler session renamed to %q", got)
	}
}

func TestConfiguredPaddlerLaunchUsesItsOwnWorkspace(t *testing.T) {
	r, _, _, _, _ := titled(t, 0, "unused")
	dir := t.TempDir()
	launch := existing(dir)
	launch.Name = "chosen"
	s, err := r.SpawnPaddler(context.Background(), PaddlerSpawn{Repo: "/charter/default", Profile: "missing", Launch: &launch,
		Paddler: agentadapter.PaddlerSpec{Slug: "tandem-dev", Primary: true, Context: "charter"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Spec.Workspace.CWD != dir || s.DisplayName() != "chosen" || s.Spec.Paddler == nil || s.Spec.Paddler.Context != "charter" {
		t.Fatalf("spec = %+v paddler=%+v", s.Spec, s.Spec.Paddler)
	}
}

func TestAutoTitleLeavesChosenNamesAlone(t *testing.T) {
	r, _, f, titler, _ := titled(t, 1, "dark-mode-toggle")
	spec := existing(t.TempDir())
	spec.Name = "named"
	named, err := r.Spawn(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Rename(renamed.ID, "mine"); err != nil {
		t.Fatal(err)
	}
	promptAndWait(t, f, named, "add a dark mode toggle")
	promptAndWait(t, f, renamed, "add a dark mode toggle")
	time.Sleep(50 * time.Millisecond)
	if titler.calls() != 0 || named.DisplayName() != "named" || renamed.DisplayName() != "mine" {
		t.Fatalf("calls=%d names %q %q", titler.calls(), named.DisplayName(), renamed.DisplayName())
	}
}

func TestRefreshSuggestionAcceptAndDismiss(t *testing.T) {
	for _, accept := range []bool{true, false} {
		r, db, f, _, changed := titled(t, 2, "dark-mode-toggle", "billing-export")
		s, err := r.Spawn(context.Background(), existing(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		promptAndWait(t, f, s, "add a dark mode toggle")
		waitChanged(t, changed)
		promptAndWait(t, f, s, "export billing data as csv")
		waitChanged(t, changed)
		if sum := titleSummary(t, r, s.ID); sum.Name != "dark-mode-toggle" || sum.NameSuggestion != "billing-export" {
			t.Fatalf("summary name=%q suggestion=%q", sum.Name, sum.NameSuggestion)
		}
		if err := r.ResolveNameSuggestion(s.ID, accept); err != nil {
			t.Fatal(err)
		}
		want := "dark-mode-toggle"
		if accept {
			want = "billing-export"
		}
		sum := titleSummary(t, r, s.ID)
		if sum.Name != want || sum.NameSource != store.NameUser || sum.NameSuggestion != "" {
			t.Fatalf("accept=%v summary %+v", accept, sum)
		}
		if rec, err := db.Session(s.ID); err != nil || rec.Name != want || rec.NameSource != store.NameUser {
			t.Fatalf("persisted %+v err=%v", rec, err)
		}
		if err := r.ResolveNameSuggestion(s.ID, accept); err == nil {
			t.Fatal("resolved a suggestion twice")
		}
	}
}

func TestGenerateNameUsesLatestPrompt(t *testing.T) {
	r, db, f, titler, _ := titled(t, 0, "dark-mode-toggle")
	s, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.GenerateName(context.Background(), s.ID); err == nil {
		t.Fatal("generated a name without a prompt")
	}
	if err := r.Rename(s.ID, "mine"); err != nil {
		t.Fatal(err)
	}
	promptAndWait(t, f, s, "first topic")
	promptAndWait(t, f, s, "add a dark mode toggle")
	name, err := r.GenerateName(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if name != "dark-mode-toggle" || s.DisplayName() != name {
		t.Fatalf("name=%q display=%q", name, s.DisplayName())
	}
	if got := titler.prompts[len(titler.prompts)-1]; got != "add a dark mode toggle" {
		t.Fatalf("titled from %q", got)
	}
	if rec, err := db.Session(s.ID); err != nil || rec.Name != name || rec.NameSource != store.NameModel {
		t.Fatalf("persisted %+v err=%v", rec, err)
	}
}

func TestGenerateNameSkipsTextlessPrompts(t *testing.T) {
	r, _, f, titler, _ := titled(t, 0, "dark-mode-toggle")
	s, err := r.Spawn(context.Background(), existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Rename(s.ID, "mine"); err != nil {
		t.Fatal(err)
	}
	promptAndWait(t, f, s, "add a dark mode toggle")
	f.mu.Lock()
	a := f.adapters[s.ID]
	f.mu.Unlock()
	go func() { a.gate <- struct{}{} }()
	quote := []agentadapter.PromptBlock{{Type: "quote", RefSeq: 1, Role: "assistant", Quote: "I can build it.", Comment: "please"}}
	if _, err := s.Prompt(context.Background(), quote); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); s.ActiveTurn(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("turn did not finish")
		}
	}
	name, err := r.GenerateName(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if name != "dark-mode-toggle" || titler.prompts[len(titler.prompts)-1] != "add a dark mode toggle" {
		t.Fatalf("name=%q titled from %q", name, titler.prompts[len(titler.prompts)-1])
	}
}

func TestHandoffName(t *testing.T) {
	tests := []struct {
		name, source, agent, want, wantSource string
	}{
		{"bohr-827", store.NameGenerated, "claude", "", store.NameGenerated},
		{"auth-fix-claude", store.NameModel, "claude", "auth-fix-codex", store.NameModel},
		{"auth-fix", store.NameUser, "claude", "auth-fix-codex", store.NameFixed},
	}
	for _, tt := range tests {
		got, source := handoffName(handoffSnapshot{SourceName: tt.name, SourceNameSource: tt.source, SourceAgent: tt.agent}, "codex")
		if got != tt.want || source != tt.wantSource {
			t.Errorf("handoffName(%q, %q) = %q, %q; want %q, %q", tt.name, tt.source, got, source, tt.want, tt.wantSource)
		}
	}
}
