package store

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestAttentionItemsPersistLifetimes(t *testing.T) {
	s, path := openTestStore(t)
	first := AttentionItem{
		ID: "permission:s1:call", Kind: "permission", Subject: "s1", SourceRef: "call",
		Title: "Approval", Message: "Run tool?", Severity: "warning", HostID: "host-a", HostName: "laptop",
		Blocking: true, Transient: true, RaisedAt: 100, ExpiresAt: 900,
		Details: json.RawMessage(`{"requestId":"call"}`), Chain: []string{"origin"},
	}
	if err := s.PutAttentionItem(first); err != nil {
		t.Fatal(err)
	}
	updated := first
	updated.Title, updated.RaisedAt = "Updated approval", 150
	if err := s.PutAttentionItem(updated); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveAttentionItem(first.ID, 200, "approved"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveAttentionItem(first.ID, 300, "dismissed"); err != nil {
		t.Fatal(err)
	}
	// Reopening the ID does not replace history, even if the producer's
	// original timestamp is the same.
	second := first
	second.Title, second.Blocking, second.Transient = "Follow-up", false, false
	if err := s.PutAttentionItem(second); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	got, err := s.AttentionItems()
	if err != nil {
		t.Fatal(err)
	}
	updated.RaisedAt, updated.ResolvedAt, updated.Resolution = first.RaisedAt, 200, "approved"
	updated.Chain, second.Chain = nil, nil
	if want := []AttentionItem{updated, second}; !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted attention = %+v, want %+v", got, want)
	}
}

func TestAttentionItemsSweep(t *testing.T) {
	s, _ := openTestStore(t)
	for _, item := range []AttentionItem{
		{ID: "due", RaisedAt: 1, ExpiresAt: 200},
		{ID: "transient", RaisedAt: 1, ExpiresAt: 250, Transient: true},
		{ID: "durable", RaisedAt: 1},
		{ID: "old", RaisedAt: 1},
		{ID: "boundary", RaisedAt: 1},
	} {
		if err := s.PutAttentionItem(item); err != nil {
			t.Fatal(err)
		}
	}
	for id, at := range map[string]int64{"old": 99, "boundary": 100} {
		if err := s.ResolveAttentionItem(id, at, "completed"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SweepAttentionItems(200, 100, false)
	if err != nil || !slices.Equal(got, []string{"due"}) {
		t.Fatalf("runtime expiry = %v, %v", got, err)
	}
	got, err = s.SweepAttentionItems(210, 100, true)
	if err != nil || !slices.Equal(got, []string{"transient"}) {
		t.Fatalf("restart expiry = %v, %v", got, err)
	}
	items, err := s.AttentionItems()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"due": 200, "transient": 210, "durable": 0, "boundary": 100}
	for _, item := range items {
		if at, ok := want[item.ID]; !ok || item.ResolvedAt != at {
			t.Errorf("unexpected lifetime after sweep: %+v", item)
		}
		delete(want, item.ID)
	}
	if len(want) != 0 {
		t.Errorf("missing lifetimes: %v", want)
	}
}

func TestAttentionItemWireFields(t *testing.T) {
	item := AttentionItem{HostID: "host-a", SourceRef: "ref", Transient: true, Chain: []string{"origin"}}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["hostId"]) != `"host-a"` || string(wire["sourceRef"]) != `"ref"` {
		t.Fatalf("incorrect attention wire fields: %s", encoded)
	}
	for _, key := range []string{"transient", "chain", "details"} {
		if _, ok := wire[key]; ok {
			t.Errorf("%s should be absent: %s", key, encoded)
		}
	}
}
