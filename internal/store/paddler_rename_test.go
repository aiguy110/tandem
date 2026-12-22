package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestRenamePaddlerMovesRowsAndKeepsFormerSlugs(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "active")
	registerInboxPaddler(t, s, "taken", "active")
	admitInboxMessage(t, s, "m1", "alpha")
	if err := s.RenamePaddler(PaddlerRename{From: "alpha", To: "taken", Home: "/taken"}); !errors.Is(err, ErrPaddlerSlugTaken) {
		t.Fatalf("rename onto taken slug: %v", err)
	}
	for _, r := range []PaddlerRename{{From: "alpha", To: "beta", Home: "/beta"}, {From: "beta", To: "gamma", Home: "/gamma"}} {
		if err := s.RenamePaddler(r); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.PaddlerInboxCounts()
	if err != nil || counts["gamma"].Pending != 1 || counts["alpha"].Pending != 0 {
		t.Fatalf("inbox counts = %+v, %v", counts, err)
	}
	if former, err := s.FormerPaddlerSlugs("gamma"); err != nil || !reflect.DeepEqual(former, []string{"alpha", "beta"}) {
		t.Fatalf("former = %v, %v", former, err)
	}
	for _, ref := range []string{"alpha", "beta", "gamma"} {
		if row, err := s.PaddlerByRef(ref); err != nil || row == nil || row.Slug != "gamma" || row.Home != "/gamma" {
			t.Fatalf("PaddlerByRef(%q) = %+v, %v", ref, row, err)
		}
	}
	// Declared triggers keep their pending window and fire log (both hold
	// foreign keys to the renamed trigger ID).
	if err := s.AddOrchestrationTrigger(OrchTrigger{ID: "decl-gamma-abc", Owner: "gamma", Name: "t", Spec: "{}", DebounceSec: 1, MaxPerHour: 1, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO orchestration_trigger_fires (triggerId, at, events) VALUES ('decl-gamma-abc', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO orchestration_trigger_pending (triggerId, eventKind, eventId, summary, at) VALUES ('decl-gamma-abc', 'k', 'e', 's', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := s.RenamePaddler(PaddlerRename{From: "gamma", To: "delta", Home: "/delta"}); err != nil {
		t.Fatal(err)
	}
	var fires, pending int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM orchestration_trigger_fires WHERE triggerId = 'decl-delta-abc'), (SELECT COUNT(*) FROM orchestration_trigger_pending WHERE triggerId = 'decl-delta-abc')`).Scan(&fires, &pending); err != nil || fires != 1 || pending != 1 {
		t.Fatalf("renamed trigger fires=%d pending=%d, %v", fires, pending, err)
	}
	// A new registration of a former slug wins over the alias.
	registerInboxPaddler(t, s, "alpha", "active")
	if row, err := s.PaddlerByRef("alpha"); err != nil || row == nil || row.Home != "/alpha" {
		t.Fatalf("re-registered alpha = %+v, %v", row, err)
	}
	if current, err := s.CurrentPaddlerSlug("alpha"); err != nil || current != "" {
		t.Fatalf("CurrentPaddlerSlug(alpha) = %q, %v", current, err)
	}
}
