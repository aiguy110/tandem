package store

import (
	"context"
	"testing"
)

func TestQuickSendPrefs(t *testing.T) {
	s, _ := openTestStore(t)
	check := func(wantDefault string, wantRecent ...string) {
		t.Helper()
		prefs, err := s.QuickSendPrefs()
		if err != nil {
			t.Fatal(err)
		}
		if prefs.Default != wantDefault || len(prefs.Recent) != len(wantRecent) {
			t.Fatalf("prefs = %+v, want default %q recent %v", prefs, wantDefault, wantRecent)
		}
		for _, target := range wantRecent {
			if prefs.Recent[target] == 0 {
				t.Fatalf("prefs = %+v, want %q recent", prefs, target)
			}
		}
	}
	check("")
	if err := s.SetQuickSendDefault("local/visa"); err != nil {
		t.Fatal(err)
	}
	check("local/visa")
	// One default at a time, and the default needs no send history.
	if err := s.NoteQuickSendUsed("bifrost/taxes"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetQuickSendDefault("bifrost/taxes"); err != nil {
		t.Fatal(err)
	}
	check("bifrost/taxes", "bifrost/taxes")
	// Clearing the default keeps send history.
	if err := s.SetQuickSendDefault(""); err != nil {
		t.Fatal(err)
	}
	check("", "bifrost/taxes")
}

func TestQuickSendState(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "visa", "active")
	if state, err := s.QuickSendState("qs-1"); err != nil || state != "" {
		t.Fatalf("unknown state = %q, %v", state, err)
	}
	item := PaddlerInboxItem{ID: "qs-1", Slug: "visa", Kind: QuickSendKind, Payload: `{"text":"hi"}`}
	if inserted, err := s.AdmitPaddlerEvent(item); err != nil || !inserted {
		t.Fatalf("admit: %v %v", inserted, err)
	}
	if inserted, err := s.AdmitPaddlerEvent(item); err != nil || inserted {
		t.Fatalf("readmit: %v %v", inserted, err)
	}
	if state, err := s.QuickSendState("qs-1"); err != nil || state != "pending" {
		t.Fatalf("state = %q, %v", state, err)
	}
	if claim, err := s.ClaimPaddlerInbox(context.Background()); err != nil || claim == nil || claim.Item.ID != "qs-1" {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if state, err := s.QuickSendState("qs-1"); err != nil || state != "claimed" {
		t.Fatalf("claimed state = %q, %v", state, err)
	}
}
