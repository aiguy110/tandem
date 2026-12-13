package attention

import (
	"context"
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
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newServiceOn(t *testing.T, db *store.Store, sessions ...string) (*Service, *notifications.Center) {
	t.Helper()
	center := notifications.New()
	s, err := New(Options{Token: "tok", Center: center, Store: db, SessionExists: func(id string) bool {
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
	rec := post(s, "Bearer tok", `{"sessionId":"s1","title":"  AWS SSO   expired ","message":"Run aws sso login. Then tell me. Extra sentence."}`)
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
	if _, err := s.HandleAction(context.Background(), "attention:s1", "resume"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

func TestUserPromptAndCloseClearOnlyTheirSession(t *testing.T) {
	s, center := newService(t)
	_, _ = s.Raise(Request{SessionID: "s1", Title: "one"})
	_, _ = s.Raise(Request{SessionID: "s2", Title: "two"})
	s.UserPrompted("s1")
	if items := center.List(); len(items) != 1 || items[0].ID != "attention:s2" {
		t.Fatalf("after prompt: %+v", items)
	}
	s.SessionClosed("s2")
	if items := center.List(); len(items) != 0 {
		t.Fatalf("after close: %+v", items)
	}
	// A later raise for a cleared session shows a card again.
	_, _ = s.Raise(Request{SessionID: "s1", Title: "again"})
	if len(center.List()) != 1 {
		t.Fatal("re-raise after clear did not show a card")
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
	if len(saved) != 1 || saved[0].SessionID != "s2" || saved[0].Key != "deploy" {
		t.Fatalf("saved cards = %+v", saved)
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
	saved, err := db.AttentionCards()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 {
		t.Fatalf("missing session's card not deleted: %+v", saved)
	}
	// Restored cards are tracked: dismiss and prompts clear them.
	if _, err := after.HandleAction(context.Background(), "attention:s1:deploy", "dismiss"); err != nil {
		t.Fatal(err)
	}
	after.UserPrompted("s1")
	if len(center.List()) != 0 {
		t.Fatalf("restored cards not cleared: %+v", center.List())
	}
	if saved, _ := db.AttentionCards(); len(saved) != 0 {
		t.Fatalf("saved after clear: %+v", saved)
	}
}
