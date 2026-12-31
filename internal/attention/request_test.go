package attention

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func raised(t *testing.T, s *Service, req Request) string {
	t.Helper()
	id, err := s.Raise(req)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func requestDetails(t *testing.T, s *Service, id string) RequestDetails {
	t.Helper()
	var d RequestDetails
	if err := json.Unmarshal(feedItem(t, s, id).Details, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWithdrawClosesOnlyTheNamedCard(t *testing.T) {
	s, center := newService(t)
	var cleared []Item
	s.opts.OnCleared = func(item Item) { cleared = append(cleared, item) }
	keyed := raised(t, s, Request{SessionID: "s1", Key: "sso", Title: "Log in"})
	plain := raised(t, s, Request{SessionID: "s1", Title: "Look"})
	raised(t, s, Request{SessionID: "s2", Key: "other", Title: "Theirs"})

	rec := post(s, "Bearer tok", `{"sessionId":"s1","key":"other","withdraw":true}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `sso`) || !strings.Contains(rec.Body.String(), `no key`) {
		t.Fatalf("withdrawing another session's key: %d %s", rec.Code, rec.Body)
	}
	if rec = post(s, "Bearer tok", `{"sessionId":"s1","key":"sso","withdraw":true}`); rec.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", rec.Code, rec.Body)
	}
	expectResolution(t, s, keyed, "withdrawn")
	if feedItem(t, s, plain).ResolvedAt != 0 || len(center.List()) != 2 {
		t.Fatal("withdrawing one card closed another")
	}
	if len(cleared) != 1 || cleared[0].ID != keyed || cleared[0].Resolution != "withdrawn" {
		t.Fatalf("cleared = %+v", cleared)
	}
	if rec = post(s, "Bearer tok", `{"sessionId":"s1","key":"sso","withdraw":true}`); rec.Code != http.StatusNotFound {
		t.Fatalf("withdrew a closed card: %d", rec.Code)
	}
	post(s, "Bearer tok", `{"sessionId":"s1","withdraw":true}`)
	expectResolution(t, s, plain, "withdrawn")
}

func TestRequestTurnsStaleWhenALaterTurnEnds(t *testing.T) {
	s, _ := newService(t)
	id := raised(t, s, Request{SessionID: "s1", Title: "Look", Message: "Here."})
	shown := feedItem(t, s, id)

	s.TurnEnded("s1", 5)
	if d := requestDetails(t, s, id); d.TurnSeq != 5 || d.Stale {
		t.Fatalf("after its own turn: %+v", d)
	}
	if items := s.RaisedIn("s1", 5); len(items) != 1 || len(s.RaisedIn("s1", 4)) != 0 {
		t.Fatalf("raised in turn 5: %+v", items)
	}
	s.TurnEnded("s2", 7)
	if requestDetails(t, s, id).Stale {
		t.Fatal("another session's turn made the request stale")
	}
	s.TurnEnded("s1", 9)
	if d := requestDetails(t, s, id); d.TurnSeq != 5 || !d.Stale || d.Body != "Here." {
		t.Fatalf("after a later turn: %+v", d)
	}
	// The same text again is a new request of the running turn.
	raised(t, s, Request{SessionID: "s1", Title: "Look", Message: "Here."})
	if d := requestDetails(t, s, id); d.TurnSeq != 0 || d.Stale {
		t.Fatalf("raised again: %+v", d)
	}
	// A reply to the version shown before any turn ended still answers it.
	s.TurnEnded("s1", 12)
	if err := s.Replied(shown); err != nil {
		t.Fatal(err)
	}
	expectResolution(t, s, id, "answered")
}

func TestChannelReplyResolvesOnlyTheCardShown(t *testing.T) {
	s, _ := newService(t)
	raise := func(req Request) Item {
		t.Helper()
		req.SessionID = "s1"
		id, err := s.Raise(req)
		if err != nil {
			t.Fatal(err)
		}
		item, _ := s.opts.Feed.Get(id)
		return item
	}
	open := func(item Item) bool {
		current, ok := s.opts.Feed.Get(item.ID)
		return ok && current.ResolvedAt == 0
	}
	stale := raise(Request{Key: "a", Title: "Old text"})
	replaced := raise(Request{Key: "a", Title: "New text"})
	other := raise(Request{Key: "b", Title: "Other"})
	if err := s.Replied(stale); err != nil {
		t.Fatal(err)
	}
	if !open(replaced) {
		t.Fatal("a reply to an old version resolved the new one")
	}
	if err := s.Replied(replaced); err != nil {
		t.Fatal(err)
	}
	if open(replaced) || !open(other) {
		t.Fatal("the reply must resolve its own card only")
	}
}

func TestOpenNoteListsWaitingRequests(t *testing.T) {
	s, _ := newService(t)
	if note := s.OpenNote("s1"); note != "" {
		t.Fatalf("note without requests: %q", note)
	}
	id := raised(t, s, Request{SessionID: "s1", Key: "sso", Title: "Log in"})
	raised(t, s, Request{SessionID: "s1", Title: "Look"})
	raised(t, s, Request{SessionID: "s2", Title: "Theirs"})
	note := s.OpenNote("s1")
	for _, want := range []string{`"Log in" (key "sso")`, `"Look" (no key)`, "withdraw"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note lacks %s: %q", want, note)
		}
	}
	if strings.Contains(note, "Theirs") {
		t.Fatalf("note names another session's request: %q", note)
	}
	done := s.Replying(feedItem(t, s, id))
	if note := s.OpenNote("s1"); strings.Contains(note, "Log in") {
		t.Fatalf("note names a request being answered: %q", note)
	}
	done()
	if note := s.OpenNote("s1"); !strings.Contains(note, "Log in") {
		t.Fatalf("a failed reply dropped the request: %q", note)
	}
}

func TestClearRedundantOnlyClearsTheRequestJudged(t *testing.T) {
	s, _ := newService(t)
	id := raised(t, s, Request{SessionID: "s1", Title: "Shall I?"})
	judged := feedItem(t, s, id)
	raised(t, s, Request{SessionID: "s1", Title: "Something else"})
	if s.ClearRedundant(judged) {
		t.Fatal("cleared a request that was replaced meanwhile")
	}
	if !s.ClearRedundant(feedItem(t, s, id)) {
		t.Fatal("kept the request judged")
	}
	expectResolution(t, s, id, "redundant")
}
