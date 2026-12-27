package attention

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

func newTestFeed(t *testing.T, db *store.Store, event func(Item)) *Feed {
	t.Helper()
	f, err := NewFeed(db, event)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func raiseFeed(t *testing.T, f *Feed, item Item) {
	t.Helper()
	if err := f.Raise(item); err != nil {
		t.Fatal(err)
	}
}

func resolveFeed(t *testing.T, f *Feed, id, resolution string) {
	t.Helper()
	if err := f.Resolve(id, resolution); err != nil {
		t.Fatal(err)
	}
}

func TestFeedDeduplicatesUpdatesAndReopens(t *testing.T) {
	db := openStore(t)
	var events []Item
	f := newTestFeed(t, db, func(event Item) { events = append(events, event) })
	updates := 0
	unsubscribe := f.Subscribe(func() { updates++ })
	raiseFeed(t, f, Item{ID: "card", Subject: "s1", Kind: "request_attention", Title: "First", RaisedAt: 100, Chain: []string{"origin"}})
	raiseFeed(t, f, Item{ID: "card", Subject: "s1", Kind: "request_attention", Title: "First", RaisedAt: 101})
	if len(events) != 1 || !slices.Equal(events[0].Chain, []string{"origin"}) || updates != 1 {
		t.Fatalf("duplicate raise notified observers: events=%+v updates=%d", events, updates)
	}
	raiseFeed(t, f, Item{ID: "card", Subject: "s1", Kind: "request_attention", Title: "Changed", RaisedAt: 150})
	if got, ok := f.Get("card"); !ok || got.Title != "Changed" || got.RaisedAt != 100 || len(events) != 1 || updates != 2 {
		t.Fatalf("changed upsert = %+v, %v, lifecycle events=%d subscriber changes=%d", got, ok, len(events), updates)
	}
	resolveFeed(t, f, "card", "dismissed")
	resolveFeed(t, f, "card", "ignored")
	if got, ok := f.Get("card"); !ok || got.ResolvedAt == 0 || got.Resolution != "dismissed" || len(events) != 2 || updates != 3 {
		t.Fatalf("resolved card = %+v, %v, lifecycle events=%d subscriber changes=%d", got, ok, len(events), updates)
	}
	unsubscribe()
	raiseFeed(t, f, Item{ID: "card", Subject: "s1", Kind: "request_attention", Title: "Later"})
	if got, ok := f.Get("card"); !ok || got.Title != "Later" || got.RaisedAt <= 100 || got.ResolvedAt != 0 || len(events) != 3 || updates != 3 {
		t.Fatalf("reopened card = %+v, %v, lifecycle events=%d subscriber changes=%d", got, ok, len(events), updates)
	}
	if history := f.List("resolved", 0, nil); len(history) != 1 || history[0].Title != "Changed" {
		t.Fatalf("old lifetime was lost: %+v", history)
	}
	restored := newTestFeed(t, db, func(item Item) { t.Errorf("unexpected restore event: %+v", item) })
	if got := restored.List("all", 0, nil); len(got) != 2 || got[0].ID != "card" || got[1].ID != "card" {
		t.Fatalf("reopened history did not survive restore: %+v", got)
	}
}

func TestFeedRestoresOnlyDurableCurrentItems(t *testing.T) {
	db := openStore(t)
	now := time.Now()
	for _, item := range []Item{
		{ID: "durable", RaisedAt: now.Add(-time.Hour).UnixMilli()},
		{ID: "due", RaisedAt: now.Add(-time.Hour).UnixMilli(), ExpiresAt: now.Add(-time.Minute).UnixMilli()},
		{ID: "transient", RaisedAt: now.Add(-time.Hour).UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli(), Transient: true},
		{ID: "old", RaisedAt: now.Add(-8 * 24 * time.Hour).UnixMilli()},
	} {
		if err := db.PutAttentionItem(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ResolveAttentionItem("old", now.Add(-8*24*time.Hour).UnixMilli(), "completed"); err != nil {
		t.Fatal(err)
	}
	var expired []string
	f := newTestFeed(t, db, func(event Item) {
		if event.ResolvedAt == 0 || event.Resolution != "expired" {
			t.Errorf("unexpected restore event: %+v", event)
		}
		expired = append(expired, event.ID)
	})
	if !slices.Equal(expired, []string{"due", "transient"}) {
		t.Fatalf("startup expiry events = %v", expired)
	}
	if got := f.List("open", 0, nil); len(got) != 1 || got[0].ID != "durable" {
		t.Fatalf("restored open = %+v", got)
	}
	if got := f.List("resolved", 0, nil); len(got) != 2 || got[0].ID != "due" || got[1].ID != "transient" {
		t.Fatalf("restored history = %+v", got)
	}
	newTestFeed(t, db, func(event Item) { t.Errorf("startup emitted an already-persisted expiry again: %+v", event) })
}

func TestFeedListFiltersOnStateTimeAndBlocking(t *testing.T) {
	f := newTestFeed(t, openStore(t), nil)
	raiseFeed(t, f, Item{ID: "old-open", RaisedAt: 10})
	raiseFeed(t, f, Item{ID: "open", RaisedAt: 20, Blocking: true})
	raiseFeed(t, f, Item{ID: "resolved", RaisedAt: 5, Blocking: true})
	resolveFeed(t, f, "resolved", "answered")
	resolved, _ := f.Get("resolved")
	blocking := true
	if got := f.List("all", 20, &blocking); len(got) != 2 || got[0].ID != "resolved" || got[1].ID != "open" {
		t.Fatalf("filtered all = %+v, want resolved and open", got)
	}
	if got := f.List("resolved", resolved.ResolvedAt, nil); len(got) != 1 || got[0].ID != "resolved" {
		t.Fatalf("resolution time should be included: %+v", got)
	}
	if got := f.List("resolved", resolved.ResolvedAt+1, nil); len(got) != 0 {
		t.Fatalf("resolution older than since should be absent: %+v", got)
	}
	blocking = false
	if got := f.List("", 0, &blocking); len(got) != 1 || got[0].ID != "old-open" {
		t.Fatalf("default state, non-blocking = %+v, want old-open", got)
	}
}

func TestFeedSweepExpiresAndPrunes(t *testing.T) {
	var events []Item
	f := newTestFeed(t, openStore(t), func(item Item) { events = append(events, item) })
	at := time.UnixMilli(1700000000000)
	raiseFeed(t, f, Item{ID: "timed", RaisedAt: at.Add(-time.Hour).UnixMilli(), ExpiresAt: at.UnixMilli()})
	raiseFeed(t, f, Item{ID: "live-transient", Transient: true})
	updates := 0
	f.Subscribe(func() { updates++ })
	for _, now := range []time.Time{at.Add(-time.Millisecond), at, at, at.Add(feedRetention + time.Millisecond)} {
		if err := f.sweep(now); err != nil {
			t.Fatal(err)
		}
	}
	if len(events) != 3 || events[2].ID != "timed" || events[2].Resolution != "expired" || events[2].ResolvedAt != at.UnixMilli() {
		t.Fatalf("timed expiry transitions = %+v", events)
	}
	if updates != 2 {
		t.Fatalf("expiry and pruning should notify once each, got %d changes", updates)
	}
	if _, ok := f.Get("timed"); ok {
		t.Fatal("expired lifetime still present after retention")
	}
	if got := f.List("open", 0, nil); len(got) != 1 || got[0].ID != "live-transient" {
		t.Fatalf("unexpected open items after sweep: %+v", got)
	}
}

func TestFeedCallbacksCanReadAndResolveInOrder(t *testing.T) {
	var order []string
	f := newTestFeed(t, openStore(t), func(event Item) {
		if event.ResolvedAt == 0 {
			order = append(order, "raised")
		} else {
			order = append(order, "resolved")
		}
	})
	f.Subscribe(func() {
		if got := f.List("open", 0, nil); len(got) == 1 {
			order = append(order, "open snapshot")
			if err := f.Resolve(got[0].ID, "answered"); err != nil {
				t.Error(err)
			}
			return
		}
		if got, ok := f.Get("card"); ok && got.ResolvedAt != 0 {
			order = append(order, "resolved snapshot")
		}
	})
	done := make(chan error, 1)
	go func() { done <- f.Raise(Item{ID: "card"}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("feed callback deadlocked while reading or resolving")
	}
	if want := []string{"raised", "open snapshot", "resolved", "resolved snapshot"}; !slices.Equal(order, want) {
		t.Fatalf("callback order = %v, want %v", order, want)
	}
}

func TestFeedDetailsAreIsolatedFromConsumers(t *testing.T) {
	f := newTestFeed(t, openStore(t), func(event Item) { event.Details[0] = '!' })
	item := Item{ID: "permission", Details: json.RawMessage(`{"action":"approve"}`)}
	raiseFeed(t, f, item)
	item.Details[0] = '!'
	listed := f.List("open", 0, nil)
	listed[0].Details[0] = '!'
	got, ok := f.Get("permission")
	if !ok || string(got.Details) != `{"action":"approve"}` {
		t.Fatalf("feed details mutated through a caller: %s", got.Details)
	}
}

func TestHiddenCardReturnsWhenDueOrWhenItsStateChanges(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f, err := NewFeed(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := Item{ID: "a", Kind: "k", Title: "one", Severity: "attention"}
	if err := f.Raise(item); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := f.Hide("a", now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	item.Title = "two"
	if err := f.Raise(item); err != nil {
		t.Fatal(err)
	}
	hidden := func(f *Feed) bool {
		got, ok := f.Get("a")
		if !ok || got.ResolvedAt != 0 {
			t.Fatalf("item not open: %+v", got)
		}
		return got.HiddenUntil != 0
	}
	if f, err = NewFeed(db, nil); err != nil {
		t.Fatal(err)
	}
	if !hidden(f) {
		t.Fatal("an edit or a restart brought a hidden card back")
	}
	changes := 0
	defer f.Subscribe(func() { changes++ })()
	if err := f.sweep(now.Add(30 * time.Minute)); err != nil || !hidden(f) || changes != 0 {
		t.Fatalf("early sweep: err %v, hidden %v, changes %d", err, hidden(f), changes)
	}
	if err := f.sweep(now.Add(2 * time.Hour)); err != nil || hidden(f) || changes != 1 {
		t.Fatalf("due sweep: err %v, hidden %v, changes %d", err, hidden(f), changes)
	}
	if err := f.Hide("a", HiddenForGood); err != nil {
		t.Fatal(err)
	}
	if err := f.sweep(now.Add(24 * time.Hour)); err != nil || !hidden(f) {
		t.Fatalf("a dismissed card came back: %v", err)
	}
	item.Severity = "failure"
	if err := f.Raise(item); err != nil || hidden(f) {
		t.Fatalf("a dismissed card must come back when it turns into a failure: %v", err)
	}
	if f.Hide("missing", 1) == nil {
		t.Fatal("hid an item that is not open")
	}
}
