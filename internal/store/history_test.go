package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func historyTime(value int64) *int64 { return &value }

func TestReplaceAndSearchHistoryWithMatchExcerpt(t *testing.T) {
	s, _ := openTestStore(t)
	session := HistorySession{
		Source: "fixture", Agent: "pi", ExternalID: "session-1", CWD: "/work/repo",
		Title: "Search fixture", CreatedAt: historyTime(10), UpdatedAt: historyTime(20),
		Resumable: true, SourceKey: "/history/session-1.jsonl", SourceMeta: json.RawMessage(`{"version":3}`),
	}
	entries := []HistoryEntry{
		{ExternalID: "one", Ordinal: 1, Role: "user", Kind: "message", Text: "Please inspect the deployment logs."},
		{ExternalID: "two", Ordinal: 2, Role: "assistant", Kind: "message", Text: "The frobnicator failed during startup.", Timestamp: historyTime(15)},
		{ExternalID: "three", Ordinal: 3, Role: "user", Kind: "message", Text: "Repair it and verify the service."},
	}
	if err := s.ReplaceHistorySession(session, entries); err != nil {
		t.Fatal(err)
	}

	hits, err := s.SearchHistory(context.Background(), `frobn"`, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits=%#v", hits)
	}
	hit := hits[0]
	if hit.Session.Agent != "pi" || hit.ExternalID != "two" || hit.Role != "assistant" {
		t.Fatalf("unexpected hit: %#v", hit)
	}
	if hit.Match.Text != "The frobnicator failed during startup." || len(hit.Match.Highlights) != 1 {
		t.Fatalf("match=%#v", hit.Match)
	}
	if got := hit.Match.Text[hit.Match.Highlights[0].Start:hit.Match.Highlights[0].End]; got != "frobnicator" {
		t.Fatalf("highlight=%q", got)
	}
	if hit.Before != nil || hit.After != nil {
		t.Fatalf("search leaked adjacent transcript entries: before=%#v after=%#v", hit.Before, hit.After)
	}
	if hits, err := s.SearchHistory(context.Background(), `" OR * : NEAR(`, 10); err != nil || len(hits) != 0 {
		t.Fatalf("syntax-like input hits=%#v err=%v", hits, err)
	}

	entries[1].Text = "The replacement transcript no longer contains that term."
	if err := s.ReplaceHistorySession(session, entries); err != nil {
		t.Fatal(err)
	}
	if hits, err := s.SearchHistory(context.Background(), "frobnicator", 10); err != nil || len(hits) != 0 {
		t.Fatalf("stale FTS hit=%#v err=%v", hits, err)
	}
}

func historySearchIDs(t *testing.T, s *Store, query string) []string {
	t.Helper()
	hits, err := s.SearchHistory(context.Background(), query, 50)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.ExternalID)
	}
	sort.Strings(ids)
	return ids
}

func TestHistorySearchIndexesOnlyProseClasses(t *testing.T) {
	s, _ := openTestStore(t)
	session := HistorySession{Source: "fixture", Agent: "claude", ExternalID: "s", SourceKey: "k", Resumable: true}
	var entries []HistoryEntry
	for i, class := range []string{"", "user", "assistant", "summary", "reasoning", "tool_call", "tool_result", "system", "meta"} {
		entries = append(entries, HistoryEntry{ExternalID: "e-" + class, Ordinal: int64(i), Class: class, Text: "zirconium " + class})
	}
	if err := s.ReplaceHistorySession(session, entries); err != nil {
		t.Fatal(err)
	}
	if got, want := historySearchIDs(t, s, "zirconium"), []string{"e-", "e-assistant", "e-summary", "e-user"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("hits=%v want %v", got, want)
	}
	// Replacing the transcript removes the indexed rows without disturbing
	// the index for the unindexed ones.
	if err := s.ReplaceHistorySession(session, []HistoryEntry{
		{ExternalID: "tool", Ordinal: 1, Class: "tool_result", Text: "hafnium output"},
		{ExternalID: "prose", Ordinal: 2, Class: "user", Text: "hafnium question"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := historySearchIDs(t, s, "zirconium"); len(got) != 0 {
		t.Fatalf("stale hits=%v", got)
	}
	if got := historySearchIDs(t, s, "hafnium"); !reflect.DeepEqual(got, []string{"prose"}) {
		t.Fatalf("hits=%v", got)
	}
	stored, err := s.HistoryEntries("fixture", "claude", "s")
	if err != nil || len(stored) != 2 || stored[0].Class != "tool_result" {
		t.Fatalf("tool output must stay stored for replay: %#v err=%v", stored, err)
	}
}

func TestHistoryEntryClassMigratesExistingIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE history_sessions (
        id          INTEGER PRIMARY KEY,
        source      TEXT NOT NULL,
        agent       TEXT NOT NULL,
        externalId  TEXT NOT NULL,
        sessionId     TEXT NOT NULL DEFAULT '',
        cwd         TEXT NOT NULL DEFAULT '',
        title       TEXT NOT NULL DEFAULT '',
        createdAt   INTEGER,
        updatedAt   INTEGER,
        indexedAt   INTEGER NOT NULL,
        resumable   INTEGER NOT NULL DEFAULT 1,
        sourceKey   TEXT NOT NULL,
        sourceMeta  TEXT NOT NULL DEFAULT '{}',
        UNIQUE (source, agent, externalId)
      );
CREATE TABLE history_entries (
        id          INTEGER PRIMARY KEY,
        historySessionId INTEGER NOT NULL,
        externalId  TEXT NOT NULL,
        ordinal     INTEGER NOT NULL,
        role        TEXT NOT NULL DEFAULT '',
        kind        TEXT NOT NULL DEFAULT '',
        ts          INTEGER,
        text        TEXT NOT NULL,
        truncated   INTEGER NOT NULL DEFAULT 0,
        UNIQUE (historySessionId, externalId),
        FOREIGN KEY (historySessionId) REFERENCES history_sessions(id) ON DELETE CASCADE
      );
CREATE VIRTUAL TABLE history_entries_fts USING fts5(text, content='history_entries', content_rowid='id', tokenize='unicode61');
CREATE TRIGGER history_entries_ai AFTER INSERT ON history_entries BEGIN
        INSERT INTO history_entries_fts(rowid, text) VALUES (new.id, new.text);
      END;
CREATE TRIGGER history_entries_ad AFTER DELETE ON history_entries BEGIN
        INSERT INTO history_entries_fts(history_entries_fts, rowid, text) VALUES ('delete', old.id, old.text);
      END;
CREATE TRIGGER history_entries_au AFTER UPDATE ON history_entries BEGIN
        INSERT INTO history_entries_fts(history_entries_fts, rowid, text) VALUES ('delete', old.id, old.text);
        INSERT INTO history_entries_fts(rowid, text) VALUES (new.id, new.text);
      END;
INSERT INTO history_sessions (source, agent, externalId, indexedAt, sourceKey) VALUES ('fixture', 'omp', 's', 1, 'k');
INSERT INTO history_entries (historySessionId, externalId, ordinal, role, text) VALUES (1, 'old', 1, 'toolResult', 'legacy osmium output');`); err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Unclassified rows stay searchable until their importer re-indexes them.
	if got := historySearchIDs(t, s, "osmium"); !reflect.DeepEqual(got, []string{"old"}) {
		t.Fatalf("legacy hits=%v", got)
	}
	var legacyTriggers int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'
AND name IN ('history_entries_ai', 'history_entries_ad', 'history_entries_au')`).Scan(&legacyTriggers); err != nil || legacyTriggers != 0 {
		t.Fatalf("legacy triggers=%d err=%v", legacyTriggers, err)
	}
	if err := s.ReplaceHistorySession(HistorySession{Source: "fixture", Agent: "omp", ExternalID: "s", SourceKey: "k", Resumable: true}, []HistoryEntry{
		{ExternalID: "old", Ordinal: 1, Role: "toolResult", Class: "tool_result", Text: "legacy osmium output"},
		{ExternalID: "ask", Ordinal: 2, Role: "user", Class: "user", Text: "find the osmium"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := historySearchIDs(t, s, "osmium"); !reflect.DeepEqual(got, []string{"ask"}) {
		t.Fatalf("re-indexed hits=%v", got)
	}
}

func TestReplaceHistorySessionRollsBackOnDuplicateEntry(t *testing.T) {
	s, _ := openTestStore(t)
	session := HistorySession{Source: "fixture", Agent: "claude", ExternalID: "s1", SourceKey: "s1", Resumable: true}
	if err := s.ReplaceHistorySession(session, []HistoryEntry{{ExternalID: "old", Ordinal: 1, Text: "durable sentinel"}}); err != nil {
		t.Fatal(err)
	}
	err := s.ReplaceHistorySession(session, []HistoryEntry{
		{ExternalID: "duplicate", Ordinal: 1, Text: "new material"},
		{ExternalID: "duplicate", Ordinal: 2, Text: "conflicting material"},
	})
	if err == nil {
		t.Fatal("duplicate entry replacement unexpectedly succeeded")
	}
	hits, err := s.SearchHistory(context.Background(), "sentinel", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("previous transcript was not preserved: hits=%#v err=%v", hits, err)
	}
}

func TestTandemEventsAreIndexedLiveAndOnMigration(t *testing.T) {
	s, path := openTestStore(t)
	agent := Session{
		ID: "api-42", Name: "local transcript", Spec: json.RawMessage(`{"adapter":"acp","agent":"codex"}`),
		CWD: "/repo", Status: "idle", CreatedAt: 100,
	}
	if err := s.UpsertSession(agent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(agent.ID, "user_message", `{"kind":"user_message","text":"locate the ultraviolet semaphore"}`, 110); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(agent.ID, "tool_call", `{"kind":"tool_call","title":"ultraviolet should not be indexed twice"}`, 120); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(agent.ID, "message_chunk", `{"kind":"message_chunk","text":"The semaphore is in registry.go."}`, 130); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(agent.ID, "message_chunk", `{"kind":"message_chunk","text":" Cross-chunk frob"}`, 140); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(agent.ID, "message_chunk", `{"kind":"message_chunk","text":"nicator search works."}`, 150); err != nil {
		t.Fatal(err)
	}
	hits, err := s.SearchHistory(context.Background(), "ultraviolet", 10)
	if err != nil || len(hits) != 1 || hits[0].Session.Source != tandemHistorySource || hits[0].Session.Agent != "codex" {
		t.Fatalf("live indexed hits=%#v err=%v", hits, err)
	}
	if hits, err := s.SearchHistory(context.Background(), "frobnicator", 10); err != nil || len(hits) != 1 {
		t.Fatalf("cross-chunk hits=%#v err=%v", hits, err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	hits, err = s.SearchHistory(context.Background(), "semaphore", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("backfilled/reopened hits=%#v err=%v", hits, err)
	}
}

func TestSearchHistoryUnicodeAndLimits(t *testing.T) {
	s, _ := openTestStore(t)
	session := HistorySession{Source: "fixture", Agent: "opencode", ExternalID: "unicode", SourceKey: "unicode", Resumable: true}
	if err := s.ReplaceHistorySession(session, []HistoryEntry{{ExternalID: "1", Ordinal: 1, Text: "Résumé diagnostics 東京"}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"résu", "東京"} {
		hits, err := s.SearchHistory(context.Background(), query, 1)
		if err != nil || len(hits) != 1 {
			t.Fatalf("query %q hits=%#v err=%v", query, hits, err)
		}
	}
}

func TestSearchHistoryRanksVerbatimTextFirst(t *testing.T) {
	s, _ := openTestStore(t)
	const sentence = "This is the same problem as the first PC, reached a different way."
	texts := map[string]string{
		"verbatim": "Findings. **" + sentence + "** The rest follows.",
		"words":    "A different PC reached the first problem this way; as is the same.",
		"half":     "Unrelated opening. The same problem as the first PC, reached a different street.",
		"session":  "session about tandem",
	}
	var entries []HistoryEntry
	for id, text := range texts {
		entries = append(entries, HistoryEntry{ExternalID: id, Ordinal: int64(len(entries)), Class: "assistant", Text: text})
	}
	if err := s.ReplaceHistorySession(HistorySession{Source: "fixture", Agent: "a", ExternalID: "s", SourceKey: "s", Resumable: true}, entries); err != nil {
		t.Fatal(err)
	}
	search := func(query string) string {
		t.Helper()
		hits, err := s.SearchHistory(context.Background(), query, 10)
		if err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		var got []string
		for _, hit := range hits {
			label := hit.ExternalID
			if hit.Phrase != "" {
				label += ":" + string(hit.Phrase)
			}
			got = append(got, label)
		}
		return strings.Join(got, " ")
	}
	long := strings.Repeat("filler ", 1200)
	for _, tc := range []struct{ name, query, want string }{
		{"whole sentence", sentence, "verbatim:exact words"},
		{"case, punctuation, and line breaks ignored", "this is the same PROBLEM\nas the first PC reached a different way", "verbatim:exact words"},
		{"last word still being typed", "reached a diffe", "half:exact verbatim:exact words"},
		{"quoted", `"first PC, reached a different way"`, "verbatim:exact"},
		{"smart quotes", "“reached a different street”", "half:exact"},
		{"quoted words out of order", `"different PC way"`, ""},
		{"quoted last word is complete", `"reached a diffe"`, ""},
		{"paste reaching past the entry", sentence + " Then text from another message entirely", "verbatim:passage half:passage"},
		{"huge paste", long + sentence, ""}, // beyond the words considered
		{"huge paste, passage within reach", sentence + " " + long, "verbatim:passage"},
		{"prefix of an earlier word", "sess tand", "session"},
		{"short earlier word is not a prefix", "se tandem", ""},
		{"short last word is a prefix", "tandem se", "session"},
		{"only underscores", "___", ""},
		{"underscores among words", "session ___ about", "session:exact"},
	} {
		if got := search(tc.query); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.SearchHistory(ctx, sentence, 10); err == nil {
		t.Error("canceled search succeeded")
	}
}

func TestHistoryImporterVersionInvalidationAndMissingGrace(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.UnixMilli(1_000_000)
	s.now = func() time.Time { return now }
	add := func(id, source string, version int) {
		t.Helper()
		err := s.ImportHistorySession(
			HistorySession{Source: "history", Agent: "pi", ExternalID: id, SourceKey: source, Resumable: true},
			[]HistoryEntry{{ExternalID: "entry", Ordinal: 1, Text: "retention " + id}},
			"pi", version, json.RawMessage(`{"size":1}`),
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	add("kept", "kept.jsonl", 1)
	add("removed", "removed.jsonl", 1)

	// A successful version bump marks the old generation missing but retains it
	// during the grace period; the freshly imported source is current.
	add("kept", "kept.jsonl", 2)
	if purged, err := s.FinishHistoryImporterScan("pi", "pi", 2, []string{"kept.jsonl"}, time.Hour); err != nil || purged != 0 {
		t.Fatalf("grace scan purged=%d err=%v", purged, err)
	}
	sessions, err := s.HistorySessions("history")
	if err != nil || len(sessions) != 2 {
		t.Fatalf("grace retention sessions=%#v err=%v", sessions, err)
	}
	var removedMissing bool
	for _, session := range sessions {
		if session.ExternalID == "removed" {
			removedMissing = session.MissingSince != nil
		}
	}
	if !removedMissing {
		t.Fatal("missing source was not marked")
	}
	checkpoints, err := s.HistoryImportCheckpoints("pi")
	if err != nil || len(checkpoints) != 1 || checkpoints[0].ImporterVersion != 2 {
		t.Fatalf("version checkpoints=%#v err=%v", checkpoints, err)
	}

	now = now.Add(2 * time.Hour)
	if purged, err := s.FinishHistoryImporterScan("pi", "pi", 2, []string{"kept.jsonl"}, time.Hour); err != nil || purged != 1 {
		t.Fatalf("expiry scan purged=%d err=%v", purged, err)
	}
	sessions, _ = s.HistorySessions("history")
	if len(sessions) != 1 || sessions[0].ExternalID != "kept" {
		t.Fatalf("expired missing session not purged: %#v", sessions)
	}
}

func BenchmarkSearchHistoryGenerated(b *testing.B) {
	s, _ := openTestStore(b)
	const sessionCount = 100
	const entriesPerSession = 100
	for sessionIndex := 0; sessionIndex < sessionCount; sessionIndex++ {
		entries := make([]HistoryEntry, entriesPerSession)
		for entryIndex := range entries {
			entries[entryIndex] = HistoryEntry{
				ExternalID: fmt.Sprintf("%d", entryIndex), Ordinal: int64(entryIndex),
				Role: "assistant", Kind: "message",
				Text: fmt.Sprintf("generated transcript %d entry %d ordinary searchable content needle-%d", sessionIndex, entryIndex, entryIndex%17),
			}
		}
		session := HistorySession{
			Source: "benchmark", Agent: "codex", ExternalID: fmt.Sprintf("session-%d", sessionIndex),
			SourceKey: fmt.Sprintf("source-%d", sessionIndex), Resumable: true,
		}
		if err := s.ReplaceHistorySession(session, entries); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.SearchHistory(context.Background(), "ordinary searchable needle", 30); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHistorySubagentLinkAndOrderedEntries(t *testing.T) {
	s, _ := openTestStore(t)
	child := HistorySession{
		Source: "history", Agent: "omp", ExternalID: "root/Alpha", ParentExternalID: "root",
		Title: "Alpha", SourceKey: "/sessions/root/Alpha.jsonl",
	}
	if err := s.ReplaceHistorySession(child, []HistoryEntry{
		{ExternalID: "b", Ordinal: 7, Role: "assistant", Text: "second cobalt reply"},
		{ExternalID: "a", Ordinal: 2, Role: "user", Text: "first"},
	}); err != nil {
		t.Fatal(err)
	}
	sessions, err := s.HistorySessions("history")
	if err != nil || len(sessions) != 1 || sessions[0].ParentExternalID != "root" {
		t.Fatalf("sessions=%#v err=%v", sessions, err)
	}
	hits, err := s.SearchHistory(context.Background(), "cobalt", 10)
	if err != nil || len(hits) != 1 || hits[0].Session.ParentExternalID != "root" {
		t.Fatalf("hits=%#v err=%v", hits, err)
	}
	entries, err := s.HistoryEntries("history", "omp", "root/Alpha")
	if err != nil || len(entries) != 2 || entries[0].ExternalID != "a" || entries[1].ExternalID != "b" {
		t.Fatalf("entries=%#v err=%v", entries, err)
	}
	if entries, err := s.HistoryEntries("history", "other", "root/Alpha"); err != nil || len(entries) != 0 {
		t.Fatalf("other agent's entries=%#v err=%v", entries, err)
	}
}

func TestHistoryParentColumnMigratesExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE history_sessions (
        id          INTEGER PRIMARY KEY,
        source      TEXT NOT NULL,
        agent       TEXT NOT NULL,
        externalId  TEXT NOT NULL,
        sessionId     TEXT NOT NULL DEFAULT '',
        cwd         TEXT NOT NULL DEFAULT '',
        title       TEXT NOT NULL DEFAULT '',
        createdAt   INTEGER,
        updatedAt   INTEGER,
        indexedAt   INTEGER NOT NULL,
        resumable   INTEGER NOT NULL DEFAULT 1,
        sourceKey   TEXT NOT NULL,
        sourceMeta  TEXT NOT NULL DEFAULT '{}',
        importerId  TEXT NOT NULL DEFAULT '',
        importerVersion INTEGER NOT NULL DEFAULT 0,
        missingSince INTEGER,
        UNIQUE (source, agent, externalId)
      );
INSERT INTO history_sessions (source, agent, externalId, indexedAt, sourceKey) VALUES ('history', 'omp', 'old', 1, 'k');`); err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sessions, err := s.HistorySessions("history")
	if err != nil || len(sessions) != 1 || sessions[0].ExternalID != "old" || sessions[0].ParentExternalID != "" {
		t.Fatalf("sessions=%#v err=%v", sessions, err)
	}
}
