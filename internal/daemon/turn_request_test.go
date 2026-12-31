package daemon

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/turntriage"
)

func ask(t *testing.T, a *attentionProducers, key, title string) attention.Item {
	t.Helper()
	id, err := a.requests.Raise(attention.Request{SessionID: "one", Key: key, Title: title, Message: "Details."})
	if err != nil {
		t.Fatal(err)
	}
	item, _ := a.Get(id)
	return item
}

// endAsking ends a turn that said reply, as watchSession does.
func endAsking(t *testing.T, a *attentionProducers, reply, severity string) int64 {
	t.Helper()
	seq := finishTurn(t, a, reply)
	a.requests.TurnEnded("one", seq)
	judge := a.judge
	a.judge = nil // the test asks for the verdict itself
	a.completeTurn("one", seq, "Turn ended", severity, unread)
	a.judge = judge
	return seq
}

func coveredBy(t *testing.T, a *attentionProducers) string {
	t.Helper()
	item, _ := turnCard(t, a)
	var detail attention.TurnDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		t.Fatal(err)
	}
	return detail.CoveredByRequest
}

func TestOneCardForATurnWithARequest(t *testing.T) {
	for name, tc := range map[string]struct {
		verdict  *turntriage.Verdict // nil: no model
		err      error
		redirect bool // the turn's card replaces the request
	}{
		"no model":                          {},
		"model failed":                      {verdict: &turntriage.Verdict{}, err: errors.New("down")},
		"not redundant":                     {verdict: &turntriage.Verdict{Bin: turntriage.BinBlocked, Needs: 0.9, Redundant: 0.1}},
		"unsure":                            {verdict: &turntriage.Verdict{Bin: turntriage.BinBlocked, Needs: 0.9, Redundant: 0.79}},
		"redundant but no need of the user": {verdict: &turntriage.Verdict{Bin: turntriage.BinTaskDone, Needs: 0.6, Redundant: 0.95}},
		"redundant and needs the user":      {verdict: &turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.7, Redundant: 0.8}, redirect: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAttentionSources(t)
			if tc.verdict != nil {
				a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
					if !strings.Contains(turn.Request, "Deploy?") || !strings.Contains(turn.Request, "Details.") {
						t.Errorf("model was shown request %q", turn.Request)
					}
					return *tc.verdict, tc.err
				})
			}
			request := ask(t, a, "", "Deploy?")
			seq := endAsking(t, a, "Shall I deploy?", "success")
			if item, _ := turnCard(t, a); item.ResolvedAt != 0 || coveredBy(t, a) != request.ID {
				t.Fatalf("before a verdict the request should cover the open turn: %+v", item)
			}
			if a.judge != nil {
				_ = a.triageTurn("one", seq, unread)
			}
			got, _ := a.Get(request.ID)
			if tc.redirect {
				if got.Resolution != "redundant" || coveredBy(t, a) != "" {
					t.Fatalf("both cards kept: request %+v, covered by %q", got, coveredBy(t, a))
				}
				return
			}
			if got.ResolvedAt != 0 || coveredBy(t, a) != request.ID {
				t.Fatalf("request %+v, turn covered by %q", got, coveredBy(t, a))
			}
		})
	}
}

func TestCoveredTurnFollowsItsRequest(t *testing.T) {
	start := func(t *testing.T) (*attentionProducers, attention.Item) {
		a := newAttentionSources(t)
		request := ask(t, a, "", "Deploy?")
		endAsking(t, a, "Shall I deploy?", "success")
		return a, request
	}
	open := func(t *testing.T, a *attentionProducers) {
		t.Helper()
		if item, _ := turnCard(t, a); item.ResolvedAt != 0 || coveredBy(t, a) != "" {
			t.Fatalf("turn card did not come back: %+v", item)
		}
	}
	t.Run("dismissed", func(t *testing.T) {
		a, request := start(t)
		if _, err := a.requests.HandleAction(t.Context(), request.ID, "dismiss"); err != nil {
			t.Fatal(err)
		}
		open(t, a)
	})
	t.Run("withdrawn", func(t *testing.T) {
		a, _ := start(t)
		if _, err := a.requests.Withdraw("one", ""); err != nil {
			t.Fatal(err)
		}
		open(t, a)
	})
	t.Run("dismissed after reading", func(t *testing.T) {
		a, request := start(t)
		item, _ := turnCard(t, a)
		var detail attention.TurnDetails
		_ = json.Unmarshal(item.Details, &detail)
		a.readTurn("one", detail.Seq)
		_, _ = a.requests.HandleAction(t.Context(), request.ID, "dismiss")
		if item, _ := turnCard(t, a); item.ResolvedAt == 0 {
			t.Fatal("a turn the user read came back")
		}
	})
	t.Run("answered", func(t *testing.T) {
		a, _ := start(t)
		a.requests.UserPrompted("one")
		if item, _ := turnCard(t, a); item.Resolution != "answered" {
			t.Fatalf("turn card outlived the user's answer: %+v", item)
		}
	})
	t.Run("one of two dismissed", func(t *testing.T) {
		a := newAttentionSources(t)
		a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
			if turn.Request != "" {
				t.Errorf("asked which of two requests is redundant: %q", turn.Request)
			}
			return turntriage.Verdict{Bin: turntriage.BinBlocked, Needs: 0.9, Redundant: 1}, nil
		})
		first, second := ask(t, a, "a", "First"), ask(t, a, "b", "Second")
		seq := endAsking(t, a, "Both, please.", "success")
		if err := a.triageTurn("one", seq, unread); err != nil {
			t.Fatal(err)
		}
		covering, other := first.ID, second.ID
		if coveredBy(t, a) == second.ID {
			covering, other = other, covering
		}
		_, _ = a.requests.HandleAction(t.Context(), covering, "dismiss")
		if coveredBy(t, a) != other {
			t.Fatalf("covered by %q, want %q", coveredBy(t, a), other)
		}
		_, _ = a.requests.HandleAction(t.Context(), other, "dismiss")
		open(t, a)
	})
	t.Run("silent turn", func(t *testing.T) {
		a, request := start(t)
		appendEvent(t, a, "tool_call", `{}`)
		flush := appendEvent(t, a, "status", `{"status":"idle"}`)
		a.requests.TurnEnded("one", flush)
		a.completeTurn("one", flush, "Turn complete", "success", unread)
		if coveredBy(t, a) != request.ID {
			t.Fatal("a silent turn uncovered the reply it stands for")
		}
		a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
			return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9, Redundant: 0.9}, nil
		})
		if err := a.triageTurn("one", flush, unread); err != nil {
			t.Fatal(err)
		}
		if got, _ := a.Get(request.ID); got.Resolution != "redundant" {
			t.Fatalf("request = %+v", got)
		}
	})
	t.Run("later turn", func(t *testing.T) {
		a, request := start(t)
		endAsking(t, a, "Meanwhile I fixed the tests.", "success")
		if coveredBy(t, a) != "" {
			t.Fatal("an old request covers a later turn")
		}
		var detail attention.RequestDetails
		got, _ := a.Get(request.ID)
		if _ = json.Unmarshal(got.Details, &detail); !detail.Stale || got.ResolvedAt != 0 {
			t.Fatalf("request = %+v", got)
		}
	})
}

func TestFailedTurnIsNotCovered(t *testing.T) {
	a := newAttentionSources(t)
	ask(t, a, "", "Deploy?")
	endAsking(t, a, "Shall I deploy?", "failure")
	if coveredBy(t, a) != "" {
		t.Fatal("a request hides a failed turn")
	}
}

func TestClearedRequestOnTelegramStopsThePush(t *testing.T) {
	for _, onTelegram := range []bool{true, false} {
		a := newAttentionSources(t)
		a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
			return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9, Redundant: 0.9}, nil
		})
		var pushed []string
		a.pushTurn = func(_ attention.Item, reply string) { pushed = append(pushed, reply) }
		request := ask(t, a, "", "Deploy?")
		if onTelegram {
			if _, _, err := a.db.AddTelegramCard(store.TelegramCard{CardID: request.ID, RaisedAt: request.RaisedAt, Paddler: "p", ThreadID: "t"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.triageTurn("one", endAsking(t, a, "Shall I deploy?", "success"), unread); err != nil {
			t.Fatal(err)
		}
		if want := !onTelegram; slices.Equal(pushed, []string{"Shall I deploy?"}) != want {
			t.Fatalf("request on Telegram %v: pushed %q", onTelegram, pushed)
		}
	}
}

func TestWatchedTurnEndsMarkRequests(t *testing.T) {
	a := newAttentionSources(t)
	s, _ := requestStatusSession(t)
	a.watchSession(s, unread)
	id, err := a.requests.Raise(attention.Request{SessionID: s.ID, Title: "Look"})
	if err != nil {
		t.Fatal(err)
	}
	details := func() (d attention.RequestDetails) {
		item, _ := a.Get(id)
		_ = json.Unmarshal(item.Details, &d)
		return d
	}
	turn := func() {
		s.PushEvent(statusEvent(session.Working))
		s.PushEvent(statusEvent(session.Idle))
	}
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, details())
			}
		}
	}
	turn()
	wait("the turn's request does not cover it", func() bool {
		item, ok := a.Get(attention.TurnKind + ":" + s.ID)
		var d attention.TurnDetails
		return ok && json.Unmarshal(item.Details, &d) == nil && d.CoveredByRequest == id && d.Seq == details().TurnSeq
	})
	turn()
	wait("the request did not turn stale", func() bool { return details().Stale })
}
