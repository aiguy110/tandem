package store

import (
	"slices"
	"testing"
)

func paddlerOrder(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.Paddlers()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, row := range rows {
		if row.Status != "archived" {
			out = append(out, row.Slug)
		}
	}
	return out
}

func TestReorderPaddlerKeepsUserOrder(t *testing.T) {
	s, _ := openTestStore(t)
	for _, slug := range []string{"charlie", "alpha", "bravo"} {
		registerInboxPaddler(t, s, slug, "active")
	}
	if got := paddlerOrder(t, s); !slices.Equal(got, []string{"charlie", "alpha", "bravo"}) {
		t.Fatalf("new registrations should append: %v", got)
	}
	if err := s.ReorderPaddler("bravo", "charlie", false); err != nil {
		t.Fatal(err)
	}
	if err := s.ReorderPaddler("charlie", "alpha", true); err != nil {
		t.Fatal(err)
	}
	if got := paddlerOrder(t, s); !slices.Equal(got, []string{"bravo", "alpha", "charlie"}) {
		t.Fatalf("after reorder: %v", got)
	}
	// Archiving and re-registering keeps the place; a newcomer goes last.
	registerInboxPaddler(t, s, "alpha", "archived")
	if err := s.ReorderPaddler("alpha", "bravo", false); err == nil {
		t.Fatal("archived paddler should not move")
	}
	registerInboxPaddler(t, s, "alpha", "active")
	registerInboxPaddler(t, s, "delta", "active")
	if got := paddlerOrder(t, s); !slices.Equal(got, []string{"bravo", "alpha", "charlie", "delta"}) {
		t.Fatalf("after re-register: %v", got)
	}
	if err := s.ReorderPaddler("delta", "missing", true); err == nil {
		t.Fatal("unknown target should fail")
	}
}
