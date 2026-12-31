package daemon

import (
	"path/filepath"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
)

func newAttentionSources(t *testing.T) *attentionProducers {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f, err := attention.NewFeed(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &attentionProducers{Feed: f, db: db}
	a.requests, err = attention.New(attention.Options{Feed: f, Store: db, OnCleared: a.requestCleared,
		SessionExists: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAttentionTurnReadDoesNotClearNewerCompletion(t *testing.T) {
	a := newAttentionSources(t)
	read := func(string) int64 { return 5 }
	a.completeTurn("one", 5, "already seen", "success", read)
	a.completeTurn("one", 6, "completed", "success", read)
	a.completeTurn("one", 9, "failed", "failure", read)
	a.readTurn("one", 6)
	open := a.List("open", 0, nil)
	if len(open) != 1 || open[0].Severity != "failure" {
		t.Fatalf("stale acknowledgement cleared the newer completion: %+v", open)
	}
	a.readTurn("one", 9)
	resolved := a.List("resolved", 0, nil)
	if len(resolved) != 2 || len(a.List("open", 0, nil)) != 0 {
		t.Fatalf("already seen turn raised or acknowledgement did not clear the current turn: %+v", resolved)
	}
	outcomes := make(map[string]string)
	for _, item := range resolved {
		outcomes[item.Title] = item.Resolution
	}
	if outcomes["completed"] != "superseded" || outcomes["failed"] != "answered" {
		t.Fatalf("turn outcomes: %v", outcomes)
	}
}

func TestAttentionBrowserKeepControlSuppressesCurrentWait(t *testing.T) {
	a := newAttentionSources(t)
	b := browser.NewBroker(nil, browser.BrokerConfig{OnState: a.browserState})
	key := browser.InstanceKey("one", "browser2")
	id := sessionAttentionID(attentionWait, "one", "browser2")
	b.Grab(key)
	b.NoteAgentWaiting(key)
	if items := a.List("open", 0, nil); len(items) != 1 || items[0].ID != id {
		t.Fatalf("waiting browser not surfaced: %+v", items)
	}
	b.KeepControl(key)
	b.NoteAgentWaiting(key)
	if state := b.State(key); state.ControlOwner != browser.ControlUser || state.AgentWaiting {
		t.Fatalf("keep control released the browser or exposed the dismissed wait: %+v", state)
	}
	if item, ok := a.Get(id); !ok || item.Resolution != "dismissed" {
		t.Fatalf("keep control did not dismiss the card: %+v", item)
	}
	if err := b.Release(key); err != nil {
		t.Fatal(err)
	}
	b.Grab(key)
	b.NoteAgentWaiting(key)
	if items := a.List("open", 0, nil); len(items) != 1 || items[0].ID != id {
		t.Fatalf("a new wait after release should be surfaced: %+v", items)
	}
	if err := b.Release(key); err != nil {
		t.Fatal(err)
	}
	if item, ok := a.Get(id); !ok || item.Resolution != "answered" {
		t.Fatalf("release did not answer the new wait: %+v", item)
	}
}

func TestAttentionTelegramStrangerDismiss(t *testing.T) {
	a := newAttentionSources(t)
	id := telegram.StrangerKind + ":research"
	a.raise(attention.Item{ID: id, Kind: telegram.StrangerKind, Title: "Unknown Telegram user", Severity: "attention"})
	if err := a.strangerAction(id, "install"); err == nil {
		t.Fatal("unknown action accepted")
	}
	if item, _ := a.Get(id); item.ResolvedAt != 0 {
		t.Fatalf("unknown action cleared the card: %+v", item)
	}
	for range 2 { // two browsers may both dismiss it
		if err := a.strangerAction(id, "dismiss"); err != nil {
			t.Fatal(err)
		}
	}
	if item, _ := a.Get(id); item.ResolvedAt == 0 || item.Resolution != "dismissed" {
		t.Fatalf("card not dismissed: %+v", item)
	}
}

func TestAttentionMCPSignInClosesBlockingLifetime(t *testing.T) {
	a := newAttentionSources(t)
	c := notifications.NewObserved(a.centerChanged)
	c.Upsert(notifications.Notification{ID: "mcp-auth:docs", Title: "Sign in", Severity: "attention"})
	c.Upsert(notifications.Notification{ID: "mcp-auth:docs", Title: "Authorized", Severity: "success"})
	open, resolved := a.List("open", 0, nil), a.List("resolved", 0, nil)
	if len(open) != 1 || open[0].Blocking || open[0].Title != "Authorized" || len(resolved) != 1 || !resolved[0].Blocking || resolved[0].Resolution != "answered" {
		t.Fatalf("open=%+v resolved=%+v", open, resolved)
	}
}
