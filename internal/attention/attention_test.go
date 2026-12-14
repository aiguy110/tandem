package attention

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	return openStoreAt(t, filepath.Join(t.TempDir(), "tandem.db"))
}

func openStoreAt(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newServiceOn(t *testing.T, db *store.Store, sessions ...string) (*Service, *notifications.Center) {
	t.Helper()
	center := notifications.New()
	s, err := New(Options{Token: "tok", Feed: newTestFeed(t, db, nil), Center: center, Store: db, SessionExists: func(id string) bool {
		for _, s := range sessions {
			if s == id {
				return true
			}
		}
		return false
	}})
	if err != nil {
		t.Fatal(err)
	}
	return s, center
}

func newService(t *testing.T) (*Service, *notifications.Center) {
	return newServiceOn(t, openStore(t), "s1", "s2")
}

func feedItem(t *testing.T, s *Service, id string) Item {
	t.Helper()
	item, ok := s.opts.Feed.Get(id)
	if !ok {
		t.Fatalf("missing feed item %s", id)
	}
	return item
}

func expectResolution(t *testing.T, s *Service, id, reason string) {
	t.Helper()
	item := feedItem(t, s, id)
	if item.ResolvedAt == 0 || item.Resolution != reason {
		t.Fatalf("want %q resolution, got %+v", reason, item)
	}
}

func ids(center *notifications.Center) []string {
	var out []string
	for _, n := range center.List() {
		out = append(out, n.ID)
	}
	return out
}

func post(s *Service, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestRaiseShowsCardWithFocusAndDismiss(t *testing.T) {
	s, center := newService(t)
	rec := post(s, "Bearer tok", `{"sessionId":"s1","title":"  AWS SSO   expired ","message":"Run aws sso login. Then tell me. Extra sentence.\n\n- keep\n- layout\n"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	items := center.List()
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	n := items[0]
	if n.ID != "attention:s1" || n.Severity != "attention" || n.Title != "AWS SSO expired" || n.Message != "Run aws sso login. Then tell me." {
		t.Fatalf("card = %+v", n)
	}
	if len(n.Actions) != 2 || n.Actions[0].ID != "ui:focus-session:s1" || !n.Actions[0].Primary || n.Actions[1].ID != "dismiss" {
		t.Fatalf("actions = %+v", n.Actions)
	}
	item := feedItem(t, s, "attention:s1")
	if item.Kind != "request_attention" || item.Subject != "s1" || item.SourceRef != n.ID || !item.Blocking ||
		item.Severity != n.Severity || item.Title != n.Title || item.Message != n.Message || item.RaisedAt == 0 || item.ResolvedAt != 0 {
		t.Fatalf("feed item = %+v", item)
	}
	var details struct {
		Actions []notifications.Action `json:"actions"`
		Body    string                 `json:"body"`
	}
	if err := json.Unmarshal(item.Details, &details); err != nil {
		t.Fatal(err)
	}
	if details.Body != "Run aws sso login. Then tell me. Extra sentence.\n\n- keep\n- layout" {
		t.Fatalf("feed body = %q", details.Body)
	}
	if len(details.Actions) != 2 || details.Actions[0] != n.Actions[0] || details.Actions[1] != n.Actions[1] {
		t.Fatalf("feed actions = %+v", details.Actions)
	}
}

func TestRaiseTruncatesLongText(t *testing.T) {
	s, center := newService(t)
	if _, err := s.Raise(Request{SessionID: "s1", Title: strings.Repeat("t", 120), Message: strings.Repeat("m", 400)}); err != nil {
		t.Fatal(err)
	}
	n := center.List()[0]
	if utf8.RuneCountInString(n.Title) != TitleLimit || utf8.RuneCountInString(n.Message) != MessageLimit || !strings.HasSuffix(n.Title, "…") {
		t.Fatalf("title %d runes, message %d runes", utf8.RuneCountInString(n.Title), utf8.RuneCountInString(n.Message))
	}
}

func TestSecondRequestReplacesCard(t *testing.T) {
	s, center := newService(t)
	_, _ = s.Raise(Request{SessionID: "s1", Title: "first"})
	_, _ = s.Raise(Request{SessionID: "s2", Title: "other"})
	_, _ = s.Raise(Request{SessionID: "s1", Title: "second"})
	items := center.List()
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	for _, n := range items {
		if n.ID == "attention:s1" && n.Title != "second" {
			t.Fatalf("card not replaced: %+v", n)
		}
	}
	if item := feedItem(t, s, "attention:s1"); item.Title != "second" || item.ResolvedAt != 0 {
		t.Fatalf("feed item not replaced: %+v", item)
	}
}

func TestDismissRemovesCard(t *testing.T) {
	s, center := newService(t)
	_, _ = s.Raise(Request{SessionID: "s1", Title: "decide"})
	if !IsNotification("attention:s1") {
		t.Fatal("attention id not recognised")
	}
	if _, err := s.HandleAction(context.Background(), "attention:s1", "dismiss"); err != nil {
		t.Fatal(err)
	}
	if len(center.List()) != 0 {
		t.Fatalf("card survived dismiss: %+v", center.List())
	}
	expectResolution(t, s, "attention:s1", "dismissed")
	if _, err := s.HandleAction(context.Background(), "attention:s1", "resume"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

func TestUserPromptAndCloseClearOnlyTheirSession(t *testing.T) {
	s, center := newService(t)
	_, _ = s.Raise(Request{SessionID: "s1", Title: "one"})
	_, _ = s.Raise(Request{SessionID: "s2", Title: "two"})
	s.UserPrompted("s1")
	expectResolution(t, s, "attention:s1", "answered")
	if items := center.List(); len(items) != 1 || items[0].ID != "attention:s2" {
		t.Fatalf("after prompt: %+v", items)
	}
	s.SessionClosed("s2")
	expectResolution(t, s, "attention:s2", "expired")
	if items := center.List(); len(items) != 0 {
		t.Fatalf("after close: %+v", items)
	}
	// A later raise for a cleared session shows a card again.
	_, _ = s.Raise(Request{SessionID: "s1", Title: "again"})
	if len(center.List()) != 1 {
		t.Fatal("re-raise after clear did not show a card")
	}
	if item := feedItem(t, s, "attention:s1"); item.Title != "again" || item.ResolvedAt != 0 {
		t.Fatalf("re-raise did not reopen feed item: %+v", item)
	}
}

func TestRejectsUnknownSessionBadTokenAndEmptyTitle(t *testing.T) {
	s, center := newService(t)
	if rec := post(s, "Bearer tok", `{"sessionId":"nope","title":"x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", rec.Code)
	}
	if rec := post(s, "Bearer wrong", `{"sessionId":"s1","title":"x"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", rec.Code)
	}
	if rec := post(s, "", `{"sessionId":"s1","title":"x"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := post(s, "Bearer tok", `{"sessionId":"s1","title":"   "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty title: %d", rec.Code)
	}
	if len(center.List()) != 0 {
		t.Fatalf("rejected requests raised cards: %+v", center.List())
	}
	if open := s.opts.Feed.List("open", 0, nil); len(open) != 0 {
		t.Fatalf("rejected requests wrote feed items: %+v", open)
	}
}

func TestKeyedCardsCoexistAndSameKeyReplaces(t *testing.T) {
	s, center := newService(t)
	for _, req := range []Request{
		{SessionID: "s1", Title: "unkeyed"},
		{SessionID: "s1", Key: "aws-sso", Title: "first"},
		{SessionID: "s1", Key: "deploy", Title: "decide"},
		{SessionID: "s1", Key: "aws-sso", Title: "second"},
	} {
		if _, err := s.Raise(req); err != nil {
			t.Fatal(err)
		}
	}
	items := center.List()
	if got := ids(center); strings.Join(got, ",") != "attention:s1,attention:s1:aws-sso,attention:s1:deploy" {
		t.Fatalf("ids = %v", got)
	}
	if items[1].Title != "second" || items[1].Actions[0].ID != "ui:focus-session:s1" {
		t.Fatalf("keyed card not replaced in place: %+v", items[1])
	}
	if open := s.opts.Feed.List("open", 0, nil); len(open) != 3 {
		t.Fatalf("keyed feed items = %+v", open)
	}
	if item := feedItem(t, s, "attention:s1:aws-sso"); item.Title != "second" || item.SourceRef != "attention:s1:aws-sso" {
		t.Fatalf("keyed feed item not replaced: %+v", item)
	}
	if rec := post(s, "Bearer tok", `{"sessionId":"s1","key":"Bad Key","title":"x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid key: %d", rec.Code)
	}
}

func TestSixthKeyRejectedButReplacementAllowed(t *testing.T) {
	s, center := newService(t)
	for i := 0; i < MaxCardsPerSession; i++ {
		if _, err := s.Raise(Request{SessionID: "s1", Key: string(rune('a' + i)), Title: "need"}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := post(s, "Bearer tok", `{"sessionId":"s1","key":"f","title":"one too many"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already has 5") {
		t.Fatalf("sixth key: %d %s", rec.Code, rec.Body)
	}
	if _, err := s.Raise(Request{SessionID: "s1", Key: "c", Title: "replaced"}); err != nil {
		t.Fatalf("replacing an existing key at the cap: %v", err)
	}
	// Another session has its own allowance.
	if _, err := s.Raise(Request{SessionID: "s2", Key: "f", Title: "other"}); err != nil {
		t.Fatal(err)
	}
	if n := len(center.List()); n != MaxCardsPerSession+1 {
		t.Fatalf("%d cards", n)
	}
	if n := len(s.opts.Feed.List("open", 0, nil)); n != MaxCardsPerSession+1 {
		t.Fatalf("%d open feed items", n)
	}
}

func TestDismissClearsOneCardAndPromptClearsAll(t *testing.T) {
	db := openStore(t)
	s, center := newServiceOn(t, db, "s1", "s2")
	_, _ = s.Raise(Request{SessionID: "s1", Title: "plain"})
	_, _ = s.Raise(Request{SessionID: "s1", Key: "aws-sso", Title: "login"})
	_, _ = s.Raise(Request{SessionID: "s1", Key: "deploy", Title: "decide"})
	_, _ = s.Raise(Request{SessionID: "s2", Key: "deploy", Title: "other"})
	if _, err := s.HandleAction(context.Background(), "attention:s1:aws-sso", "dismiss"); err != nil {
		t.Fatal(err)
	}
	if got := ids(center); strings.Join(got, ",") != "attention:s1,attention:s1:deploy,attention:s2:deploy" {
		t.Fatalf("after dismiss: %v", got)
	}
	s.UserPrompted("s1")
	if got := ids(center); strings.Join(got, ",") != "attention:s2:deploy" {
		t.Fatalf("after prompt: %v", got)
	}
	saved, err := db.AttentionCards()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 0 {
		t.Fatalf("new requests wrote legacy rows: %+v", saved)
	}
	expectResolution(t, s, "attention:s1:aws-sso", "dismissed")
	expectResolution(t, s, "attention:s1", "answered")
	expectResolution(t, s, "attention:s1:deploy", "answered")
	if open := s.opts.Feed.List("open", 0, nil); len(open) != 1 || open[0].Subject != "s2" || open[0].ID != "attention:s2:deploy" {
		t.Fatalf("open feed items = %+v", open)
	}
}

func TestRestoreShowsCardsOfExistingSessionsOnly(t *testing.T) {
	db := openStore(t)
	before, _ := newServiceOn(t, db, "s1", "s2", "gone")
	_, _ = before.Raise(Request{SessionID: "s1", Title: "plain", Message: "Run aws sso login."})
	_, _ = before.Raise(Request{SessionID: "s1", Key: "deploy", Title: "decide"})
	_, _ = before.Raise(Request{SessionID: "gone", Title: "lost"})
	_, _ = before.Raise(Request{SessionID: "s2", Title: "cleared"})
	before.UserPrompted("s2")

	after, center := newServiceOn(t, db, "s1", "s2")
	if len(center.List()) != 0 {
		t.Fatal("cards shown before Restore")
	}
	after.Restore()
	items := center.List()
	if got := ids(center); strings.Join(got, ",") != "attention:s1,attention:s1:deploy" {
		t.Fatalf("restored ids = %v", got)
	}
	if items[0].Title != "plain" || items[0].Message != "Run aws sso login." || len(items[0].Actions) != 2 {
		t.Fatalf("restored card = %+v", items[0])
	}
	if open := after.opts.Feed.List("open", 0, nil); len(open) != 2 || open[0].Subject != "s1" || open[1].Subject != "s1" {
		t.Fatalf("open feed items after restore = %+v", open)
	}
	expectResolution(t, after, "attention:gone", "expired")
	expectResolution(t, after, "attention:s2", "answered")
	// Restored cards are tracked: dismiss and prompts clear them.
	if _, err := after.HandleAction(context.Background(), "attention:s1:deploy", "dismiss"); err != nil {
		t.Fatal(err)
	}
	after.UserPrompted("s1")
	if len(center.List()) != 0 {
		t.Fatalf("restored cards not cleared: %+v", center.List())
	}
	if open := after.opts.Feed.List("open", 0, nil); len(open) != 0 {
		t.Fatalf("open feed items after clear: %+v", open)
	}
	expectResolution(t, after, "attention:s1", "answered")
	expectResolution(t, after, "attention:s1:deploy", "dismissed")
}

func TestLegacyMigrationRetriesCleanupWithoutReopening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tandem.db")
	db := openStoreAt(t, path)
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	const raisedAt int64 = 1_700_000_000_000
	if _, err := legacy.Exec(`INSERT INTO attention_cards (sessionId, cardKey, title, message, raisedAt)
VALUES ('s1', 'older', 'Need a decision', 'Check the plan.', ?), ('s1', 'newer', 'Authorize deploy', '', ?)`, raisedAt, raisedAt+1); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TRIGGER fail_attention_cleanup BEFORE DELETE ON attention_cards
BEGIN SELECT RAISE(ABORT, 'legacy row cleanup unavailable'); END`); err != nil {
		t.Fatal(err)
	}

	feed := newTestFeed(t, db, nil)
	opts := Options{Feed: feed, Store: db, SessionExists: func(id string) bool { return id == "s1" }}
	if _, err := New(opts); err == nil {
		t.Fatal("migration succeeded with legacy deletion blocked")
	}
	if item, ok := feed.Get("attention:s1:older"); !ok || item.RaisedAt != raisedAt ||
		item.Title != "Need a decision" || item.Message != "Check the plan." {
		t.Fatalf("legacy row was not persisted before cleanup: %+v", item)
	}
	if err := feed.Resolve("attention:s1:older", "answered"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`DROP TRIGGER fail_attention_cleanup`); err != nil {
		t.Fatal(err)
	}

	opts.Feed = newTestFeed(t, db, nil)
	opts.Center = notifications.New()
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Restore()
	expectResolution(t, s, "attention:s1:older", "answered")
	if got := ids(opts.Center); strings.Join(got, ",") != "attention:s1:newer" {
		t.Fatalf("restored ids = %v", got)
	}
	if item := feedItem(t, s, "attention:s1:newer"); item.RaisedAt != raisedAt+1 || item.Title != "Authorize deploy" {
		t.Fatalf("migrated feed item = %+v", item)
	}
	if rows, err := db.AttentionCards(); err != nil || len(rows) != 0 {
		t.Fatalf("legacy rows after retry = %+v, err = %v", rows, err)
	}
}

func TestFailedFeedWriteLeavesCardOpen(t *testing.T) {
	db := openStore(t)
	s, center := newServiceOn(t, db, "s1")
	id, err := s.Raise(Request{SessionID: "s1", Title: "Still waiting"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Raise(Request{SessionID: "s1", Title: "Not saved"}); err == nil {
		t.Fatal("replacement succeeded with DB closed")
	}
	s.UserPrompted("s1")
	s.SessionClosed("s1")
	if _, err := s.HandleAction(context.Background(), id, "dismiss"); err == nil {
		t.Fatal("dismiss did not report failed persistence")
	}
	if items := center.List(); len(items) != 1 || items[0].Title != "Still waiting" {
		t.Fatalf("failed writes changed legacy cards: %+v", items)
	}
	if item := feedItem(t, s, id); item.Title != "Still waiting" || item.ResolvedAt != 0 {
		t.Fatalf("failed writes changed feed item: %+v", item)
	}
}
