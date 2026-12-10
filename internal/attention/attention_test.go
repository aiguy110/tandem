package attention

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/notifications"
)

func newService() (*Service, *notifications.Center) {
	center := notifications.New()
	return New(Options{Token: "tok", Center: center, SessionExists: func(id string) bool { return id == "s1" || id == "s2" }}), center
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
	s, center := newService()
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
	s, center := newService()
	if _, err := s.Raise(Request{SessionID: "s1", Title: strings.Repeat("t", 120), Message: strings.Repeat("m", 400)}); err != nil {
		t.Fatal(err)
	}
	n := center.List()[0]
	if utf8.RuneCountInString(n.Title) != TitleLimit || utf8.RuneCountInString(n.Message) != MessageLimit || !strings.HasSuffix(n.Title, "…") {
		t.Fatalf("title %d runes, message %d runes", utf8.RuneCountInString(n.Title), utf8.RuneCountInString(n.Message))
	}
}

func TestSecondRequestReplacesCard(t *testing.T) {
	s, center := newService()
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
	s, center := newService()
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
	s, center := newService()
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
	s, center := newService()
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
