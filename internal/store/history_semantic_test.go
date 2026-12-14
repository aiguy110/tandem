package store

import (
	"strings"
	"testing"
)

func TestDeleteUnusedVectorsKeepsSharedAndUsesIndexedProbe(t *testing.T) {
	s, _ := openTestStore(t)
	const model = "test-model"
	session := HistorySession{Source: "fixture", Agent: "pi", ExternalID: "s1", SourceKey: "/s1.jsonl"}
	entries := []HistoryEntry{
		{ExternalID: "a", Ordinal: 1, Role: "user", Kind: "message", Text: "alpha"},
		{ExternalID: "b", Ordinal: 2, Role: "assistant", Kind: "message", Text: "beta"},
	}
	if err := s.ReplaceHistorySession(session, entries); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingEmbeddingEntries(model, 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	vec := []float32{1, 0}
	for _, entry := range pending {
		// "shared" survives through the other entry; each entry's own hash
		// is orphaned once that entry is gone.
		chunks := []EntryChunk{{Hash: "shared", Vec: vec}, {Hash: "own-" + entry.Text, Vec: vec}}
		if ok, err := s.SaveEntryChunks(model, entry.ID, entry.Text, chunks); err != nil || !ok {
			t.Fatalf("save chunks ok=%v err=%v", ok, err)
		}
	}
	// Reimporting without "b" deletes its entry and, by cascade, its chunks.
	if err := s.ReplaceHistorySession(session, entries[:1]); err != nil {
		t.Fatal(err)
	}
	pending, err = s.PendingEmbeddingEntries(model, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending after reimport=%#v err=%v", pending, err)
	}
	if ok, err := s.SaveEntryChunks(model, pending[0].ID, "alpha", []EntryChunk{{Hash: "shared"}, {Hash: "own-alpha"}}); err != nil || !ok {
		t.Fatalf("resave chunks ok=%v err=%v", ok, err)
	}

	removed, err := s.DeleteUnusedVectors(model)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed=%d, want only own-beta", removed)
	}
	found, err := s.ExistingVectors(model, []string{"shared", "own-alpha", "own-beta"})
	if err != nil {
		t.Fatal(err)
	}
	if !found["shared"] || !found["own-alpha"] || found["own-beta"] {
		t.Fatalf("vectors after sweep=%v", found)
	}

	// The sweep probes chunks once per vector while holding the store's only
	// connection; a full scan there made it quadratic and stalled the daemon
	// for minutes on a real history.
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+deleteUnusedVectorsSQL, model)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	probed := false
	for _, detail := range plan {
		if strings.HasPrefix(detail, "SCAN c") {
			t.Fatalf("chunk probe is a full scan; plan=%q", plan)
		}
		if strings.HasPrefix(detail, "SEARCH c USING") {
			probed = true
		}
	}
	if !probed {
		t.Fatalf("no indexed chunk probe in plan=%q", plan)
	}
}
