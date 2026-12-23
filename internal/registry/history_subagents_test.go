package registry

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

func addHistoryChild(t *testing.T, db *store.Store, agent, id, parent, title, meta string, entries ...store.HistoryEntry) {
	t.Helper()
	if err := db.ReplaceHistorySession(store.HistorySession{
		Source: "history", Agent: agent, ExternalID: id, ParentExternalID: parent, Title: title,
		SourceKey: agent + "/" + id, SourceMeta: json.RawMessage(meta),
	}, entries); err != nil {
		t.Fatal(err)
	}
}

func historyChildSummary(t *testing.T, r *Registry, externalID string) Summary {
	t.Helper()
	for _, s := range r.Summaries(context.Background()) {
		if s.Subagent != nil && s.Subagent.ExternalID == externalID {
			return s
		}
	}
	t.Fatalf("no subagent session for %s", externalID)
	return Summary{}
}

func TestSearchMapsSubagentTranscriptHitsToTheirRootSession(t *testing.T) {
	r, db := historyRegistry(t, &phaseFactory{}, map[string]config.Agent{"fake": historyAgent("acp")})
	addImportedHistory(t, db, "fake", "root-sess", t.TempDir(), "Root", true)
	addHistoryChild(t, db, "fake", "root-sess/Alpha", "root-sess", "Alpha", `{}`,
		store.HistoryEntry{ExternalID: "1", Ordinal: 1, Role: "assistant", Text: "zirconium survey"})
	addHistoryChild(t, db, "fake", "root-sess/Alpha.Deep", "root-sess/Alpha", "Alpha.Deep", `{}`,
		store.HistoryEntry{ExternalID: "1", Ordinal: 1, Role: "assistant", Text: "zirconium deeper"})
	addHistoryChild(t, db, "fake", "gone/Beta", "gone", "Beta", `{}`,
		store.HistoryEntry{ExternalID: "1", Ordinal: 1, Role: "assistant", Text: "zirconium orphan"})

	catalog, err := r.ResumeCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range catalog.Sessions {
		if strings.Contains(s.ExternalSessionID, "/") {
			t.Fatalf("catalog lists a subagent transcript: %#v", s)
		}
	}
	found, err := r.SearchSessions(context.Background(), SessionSearchQuery{Query: "zirconium", Limit: 10, MaxHitsPerSession: 5})
	if err != nil {
		t.Fatal(err)
	}
	results := found.Results
	if len(results) != 1 || results[0].Session.ExternalSessionID != "root-sess" || len(results[0].Hits) != 2 {
		t.Fatalf("results=%#v", results)
	}
	labels := map[string]bool{}
	for _, hit := range results[0].Hits {
		labels[hit.Subagent] = true
	}
	if !labels["Alpha"] || !labels["Alpha.Deep"] {
		t.Fatalf("hits not labelled by subagent: %#v", results[0].Hits)
	}
}

func TestHistoryResumeMaterialisesTheIndexedSubagentTree(t *testing.T) {
	f := &phaseFactory{}
	r, db := historyRegistry(t, f, map[string]config.Agent{"fake": historyAgent("acp"), "other": historyAgent("acp")})
	cwd := t.TempDir()
	addImportedHistory(t, db, "fake", "root-sess", cwd, "Root", true)
	addHistoryChild(t, db, "fake", "root-sess/Alpha", "root-sess", "Alpha", `{"description":"Map the parser"}`,
		store.HistoryEntry{ExternalID: "u", Ordinal: 1, Role: "user", Text: "map it"},
		store.HistoryEntry{ExternalID: "m", Ordinal: 2, Role: "", Kind: "model_change", Text: "model"},
		store.HistoryEntry{ExternalID: "a1", Ordinal: 3, Role: "assistant", Text: "first"},
		store.HistoryEntry{ExternalID: "a2", Ordinal: 4, Role: "assistant", Text: "second"},
		store.HistoryEntry{ExternalID: "t", Ordinal: 5, Role: "toolResult", Text: "tool output"})
	addHistoryChild(t, db, "fake", "root-sess/Alpha.Deep", "root-sess/Alpha", "Alpha.Deep", `{}`,
		store.HistoryEntry{ExternalID: "u", Ordinal: 1, Role: "user", Text: "go deeper"})
	// Same parent ID under another agent: a different session tree.
	addHistoryChild(t, db, "other", "root-sess/Alpha", "root-sess", "Foreign", `{}`)

	// Resuming a subagent transcript resumes its root.
	parent, err := r.Resume(context.Background(), "root-sess/Alpha", "fake", cwd, "history")
	if err != nil {
		t.Fatal(err)
	}
	if parent.ExternalSessionID() != "root-sess" || parent.Spec.Subagent != nil {
		t.Fatalf("resumed %q (subagent=%v), want the root", parent.ExternalSessionID(), parent.Spec.Subagent)
	}
	if ids := r.SubagentIDs(parent.ID); len(ids) != 2 {
		t.Fatalf("subagent sessions = %v", ids)
	}
	alpha := historyChildSummary(t, r, "root-sess/Alpha")
	if alpha.ParentID != parent.ID || alpha.Subagent.Title != "Alpha" || alpha.Subagent.Description != "Map the parser" ||
		alpha.Subagent.State != "idle" || alpha.Subagent.CanPrompt {
		t.Fatalf("alpha = %+v %+v", alpha, alpha.Subagent)
	}
	if deep := historyChildSummary(t, r, "root-sess/Alpha.Deep"); deep.ParentID != alpha.ID {
		t.Fatalf("grandchild parent = %q, want %q", deep.ParentID, alpha.ID)
	}

	child := r.Get(alpha.ID)
	waitUntil(t, "replayed transcript", func() bool { return hasKind(logKinds(t, child), "tool_call") })
	history, err := child.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	var kinds, texts []string
	for _, e := range history {
		var payload struct{ Text string }
		_ = json.Unmarshal(e.Event.Payload, &payload)
		kinds, texts = append(kinds, e.Event.Kind), append(texts, payload.Text)
	}
	if strings.Join(kinds, ",") != "user_message,message_chunk,tool_call" || texts[1] != "first\n\nsecond" {
		t.Fatalf("transcript kinds=%v texts=%q", kinds, texts)
	}

	// A live announce of the same omp child reuses the materialised session.
	f.mu.Lock()
	var router agentadapter.SubagentRouter
	for _, req := range f.requests {
		if req.SessionID == parent.ID {
			router = req.Subagents
		}
	}
	f.mu.Unlock()
	if router == nil || !router.SubagentUpdate(agentadapter.SubagentUpdate{ExternalID: "root-sess/Alpha", State: "running"}) {
		t.Fatal("live re-announce was not hosted")
	}
	if ids := r.SubagentIDs(parent.ID); len(ids) != 2 || summaryOf(t, r, alpha.ID).Subagent.State != "running" {
		t.Fatalf("re-announce duplicated the child: %v", ids)
	}

	// Resuming the root again focuses it without materialising twice.
	again, err := r.Resume(context.Background(), "root-sess", "fake", cwd, "history")
	if err != nil || again.ID != parent.ID || len(r.SubagentIDs(parent.ID)) != 2 {
		t.Fatalf("second resume = %v, %v; subagents %v", again, err, r.SubagentIDs(parent.ID))
	}
}
