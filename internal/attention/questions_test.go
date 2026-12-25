package attention

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type delivered struct {
	mu   sync.Mutex
	msgs map[string][]string
}

func (d *delivered) deliver(_ context.Context, sessionID, text string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.msgs[sessionID] = append(d.msgs[sessionID], text)
	return nil
}

func (d *delivered) get(sessionID string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.msgs[sessionID]...)
}

func newFormService(t *testing.T, wait time.Duration) (*Service, *delivered) {
	t.Helper()
	s, _ := newService(t)
	d := &delivered{msgs: map[string][]string{}}
	s.opts.AnswerWait = func(string) time.Duration { return wait }
	s.opts.Deliver = d.deliver
	return s, d
}

const formBody = `{"sessionId":"s1","key":"deploy","title":"Deploy target?","questions":[` +
	`{"prompt":"Which environment?","options":["staging","prod"]},` +
	`{"id":"regions","prompt":"Regions","options":["us","eu","ap"],"multiple":true},` +
	`{"prompt":"Anything else?"}]}`

// raiseAsync posts formBody and returns the eventual outcome once the card is up.
func raiseAsync(t *testing.T, s *Service) <-chan Outcome {
	t.Helper()
	out := make(chan Outcome, 1)
	go func() {
		rec := post(s, "Bearer tok", formBody)
		var o Outcome
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &o) != nil {
			t.Errorf("status %d: %s", rec.Code, rec.Body)
		}
		out <- o
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		form := s.forms["attention:s1:deploy"]
		up := form != nil && form.waiter != nil
		s.mu.Unlock()
		if up {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatal("form never raised")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestQuestionsBlockUntilAnswered(t *testing.T) {
	s, d := newFormService(t, time.Minute)
	out := raiseAsync(t, s)

	item := feedItem(t, s, "attention:s1:deploy")
	if qs := questionsOf(item); len(qs) != 3 || qs[0].ID != "q1" || qs[0].Type != QuestionChoice || qs[1].ID != "regions" || qs[2].Type != QuestionText {
		t.Fatalf("saved questions = %+v", qs)
	}
	// A user prompt does not clear a form.
	s.UserPrompted("s1")
	if feedItem(t, s, "attention:s1:deploy").ResolvedAt != 0 {
		t.Fatal("user prompt cleared the form")
	}
	if err := s.Submit(context.Background(), "attention:s1:deploy", []Answer{{ID: "q1", Choices: []string{"prod", "staging"}}}); err == nil {
		t.Fatal("two choices accepted for a single-choice question")
	}
	if err := s.Submit(context.Background(), "attention:s1:deploy", []Answer{{ID: "regions", Choices: []string{"mars"}}}); err == nil {
		t.Fatal("unknown option accepted")
	}
	err := s.Submit(context.Background(), "attention:s1:deploy", []Answer{
		{ID: "regions", Choices: []string{"eu", "us"}}, {ID: "q1", Choices: []string{"prod"}}, {ID: "q3", Text: " ship it\nsoon "},
	})
	if err != nil {
		t.Fatal(err)
	}
	o := <-out
	if o.Status != "answered" || len(o.Answers) != 3 || o.Answers[1].Choices[0] != "us" || o.Answers[2].Text != "ship it\nsoon" {
		t.Fatalf("outcome = %+v", o)
	}
	for _, want := range []string{"Q: Which environment?", "A: prod", "A: us, eu", "A: ship it\n   soon"} {
		if !strings.Contains(o.Text, want) {
			t.Fatalf("result text lacks %q:\n%s", want, o.Text)
		}
	}
	expectResolution(t, s, "attention:s1:deploy", "answered")
	if got := d.get("s1"); len(got) != 0 {
		t.Fatalf("answered call also sent a user message: %q", got)
	}
}

func TestLateAnswerBecomesUserMessage(t *testing.T) {
	s, d := newFormService(t, 10*time.Millisecond)
	o := <-raiseAsync(t, s)
	if o.Status != "unanswered" || o.Text != UnansweredText {
		t.Fatalf("outcome = %+v", o)
	}
	if feedItem(t, s, "attention:s1:deploy").ResolvedAt != 0 {
		t.Fatal("timeout resolved the card")
	}
	if err := s.Submit(context.Background(), "attention:s1:deploy", []Answer{{ID: "q1", Choices: []string{"staging"}}}); err != nil {
		t.Fatal(err)
	}
	got := d.get("s1")
	if len(got) != 1 || !strings.Contains(got[0], `"Deploy target?"`) || !strings.Contains(got[0], "Q: Which environment?\n   Options: staging | prod\nA: staging") ||
		!strings.Contains(got[0], "Q: Anything else?\nA: (no answer)") {
		t.Fatalf("late message = %q", got)
	}
	expectResolution(t, s, "attention:s1:deploy", "answered")
	if err := s.Submit(context.Background(), "attention:s1:deploy", nil); err == nil {
		t.Fatal("second submit accepted")
	}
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
	form := raise(Request{Key: "c", Title: "Form", Questions: []Question{{Prompt: "Which?"}}})
	for _, item := range []Item{stale, form} {
		if err := s.Replied(item); err != nil {
			t.Fatal(err)
		}
	}
	if !open(replaced) || !open(form) {
		t.Fatal("a reply to an old version or to a form resolved it")
	}
	if err := s.Replied(replaced); err != nil {
		t.Fatal(err)
	}
	if open(replaced) || !open(other) {
		t.Fatal("the reply must resolve its own card only")
	}
}

func TestDismissAndReplaceEndTheWait(t *testing.T) {
	s, _ := newFormService(t, time.Minute)
	out := raiseAsync(t, s)
	if _, err := s.HandleAction(context.Background(), "attention:s1:deploy", "dismiss"); err != nil {
		t.Fatal(err)
	}
	if o := <-out; o.Status != "dismissed" || o.Text != DismissedText {
		t.Fatalf("outcome = %+v", o)
	}

	out = raiseAsync(t, s)
	if _, err := s.Raise(Request{SessionID: "s1", Key: "deploy", Title: "Plain now"}); err != nil {
		t.Fatal(err)
	}
	if o := <-out; o.Status != "replaced" {
		t.Fatalf("outcome = %+v", o)
	}
	if err := s.Submit(context.Background(), "attention:s1:deploy", nil); err == nil {
		t.Fatal("submit accepted on a card without questions")
	}
}

func TestFormsSurviveRestartAsUserMessages(t *testing.T) {
	db := openStore(t)
	feed := newTestFeed(t, db, nil)
	exists := func(id string) bool { return id == "s1" }
	before, err := New(Options{Feed: feed, Store: db, SessionExists: exists})
	if err != nil {
		t.Fatal(err)
	}
	var req Request
	if err := json.Unmarshal([]byte(formBody), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := before.Raise(req); err != nil {
		t.Fatal(err)
	}
	d := &delivered{msgs: map[string][]string{}}
	after, err := New(Options{Feed: feed, Store: db, SessionExists: exists, Deliver: d.deliver})
	if err != nil {
		t.Fatal(err)
	}
	after.UserPrompted("s1")
	if err := after.Submit(context.Background(), "attention:s1:deploy", []Answer{{ID: "q3", Text: "later"}}); err != nil {
		t.Fatal(err)
	}
	if got := d.get("s1"); len(got) != 1 || !strings.Contains(got[0], "A: later") {
		t.Fatalf("messages = %q", got)
	}
}

func TestInvalidQuestionsRejected(t *testing.T) {
	s, _ := newFormService(t, time.Minute)
	for _, body := range []string{
		`{"sessionId":"s1","title":"t","questions":[{"prompt":""}]}`,
		`{"sessionId":"s1","title":"t","questions":[{"prompt":"p","options":["only"]}]}`,
		`{"sessionId":"s1","title":"t","questions":[{"prompt":"p","type":"text","options":["a","b"]}]}`,
		`{"sessionId":"s1","title":"t","questions":[{"prompt":"p","options":["a","a"]}]}`,
		`{"sessionId":"s1","title":"t","questions":[{"id":"x","prompt":"p"},{"id":"x","prompt":"q"}]}`,
	} {
		if rec := post(s, "Bearer tok", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", body, rec.Code)
		}
	}
}
