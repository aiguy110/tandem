package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/wsserver"
)

type fakeJudge func(turntriage.Turn) (turntriage.Verdict, error)

func (f fakeJudge) Judge(_ context.Context, turn turntriage.Turn) (turntriage.Verdict, error) {
	return f(turn)
}

func unread(string) int64 { return 0 }

func appendEvent(t *testing.T, a *attentionProducers, kind, payload string) int64 {
	t.Helper()
	seq, err := a.db.AppendEvent("one", kind, payload, 1)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func finishTurn(t *testing.T, a *attentionProducers, reply string) int64 {
	t.Helper()
	appendEvent(t, a, "user_message", `{"text":"do it"}`)
	appendEvent(t, a, "message_chunk", `{"text":`+string(mustJSON(t, reply))+`}`)
	return appendEvent(t, a, "status", `{"status":"idle"}`)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func turnCard(t *testing.T, a *attentionProducers) (attention.Item, *attention.TurnTriage) {
	t.Helper()
	item, ok := a.Get(attention.TurnKind + ":one")
	if !ok {
		t.Fatal("no turn card")
	}
	var detail attention.TurnDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		t.Fatal(err)
	}
	return item, detail.Triage
}

func TestTurnTriagePlacesOnlyTheTurnItJudged(t *testing.T) {
	a := newAttentionSources(t)
	verdict := turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9}
	a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) { return verdict, nil })
	first := finishTurn(t, a, "Shall I?")
	second := finishTurn(t, a, "Done.")
	judge := a.judge
	a.judge = nil // raise the cards without their background verdicts
	a.completeTurn("one", second, "Turn complete", "success", unread)
	a.judge = judge

	a.triageTurn("one", first, unread)
	if _, triage := turnCard(t, a); triage != nil {
		t.Fatalf("an older turn's verdict was put on the newer card: %+v", triage)
	}
	a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) { return turntriage.Verdict{}, errors.New("down") })
	a.triageTurn("one", second, unread)
	if item, triage := turnCard(t, a); triage != nil || item.ResolvedAt != 0 {
		t.Fatalf("a failed verdict changed the card: %+v", item)
	}
	a.judge = judge
	a.triageTurn("one", second, unread)
	if _, triage := turnCard(t, a); triage == nil || triage.Bin != verdict.Bin || triage.Folded {
		t.Fatalf("verdict not applied: %+v", triage)
	}
	a.readTurn("one", second)
	a.triageTurn("one", second, unread)
	if item, _ := turnCard(t, a); item.ResolvedAt == 0 {
		t.Fatal("a late verdict reopened a card the user had read")
	}
}

func TestTriageBacklogScoresCardsTheEndpointMissed(t *testing.T) {
	a := newAttentionSources(t)
	raise := func(session, reply, severity string, at int64) turnKey {
		t.Helper()
		var seq int64
		for _, event := range [][2]string{{"user_message", `{"text":"do it"}`},
			{"message_chunk", `{"text":` + string(mustJSON(t, reply)) + `}`}, {"status", `{"status":"idle"}`}} {
			var err error
			if seq, err = a.db.AppendEvent(session, event[0], event[1], 1); err != nil {
				t.Fatal(err)
			}
		}
		a.raise(attention.Item{ID: attention.TurnKind + ":" + session, Kind: attention.TurnKind, Subject: session, RaisedAt: at,
			Severity: severity, Details: mustJSON(t, attention.TurnDetails{Seq: seq})})
		return turnKey{session, seq}
	}
	scored := func(session string) bool {
		item, _ := a.Get(attention.TurnKind + ":" + session)
		_, waiting := unscoredTurn(item)
		return !waiting
	}
	raise("old", "old", "success", 1)
	raise("bad", "bad", "success", 3)
	raise("silent", "NO_REPLY", "success", 2)
	raise("failed", "failed", "failure", 4)

	var asked []string
	down := true
	a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
		asked = append(asked, turn.FinalReply)
		if down || turn.FinalReply == "bad" {
			return turntriage.Verdict{}, errors.New("down")
		}
		return turntriage.Verdict{Bin: turntriage.BinTaskDone, Needs: 0.5}, nil
	})
	b := newTriageBacklog(a, unread)
	sweep := func(want ...string) {
		t.Helper()
		asked = nil
		b.sweep(t.Context())
		if !slices.Equal(asked, want) {
			t.Fatalf("asked about %q, want %q", asked, want)
		}
	}
	sweep("bad") // newest first, and no further while the endpoint is down
	down = false
	sweep("old", "bad") // the endpoint is back; the turn that failed goes last
	if !scored("old") || scored("bad") {
		t.Fatal("wrong cards scored")
	}
	sweep("bad") // scored and silent turns are not asked about again

	key := raise("busy", "busy", "success", 5)
	a.judging.Store(key, true)
	sweep("bad") // the turn's own request is still running
}

func TestTurnTriageSkipsTurnsWithoutAFinalReply(t *testing.T) {
	a := newAttentionSources(t)
	a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
		t.Errorf("the model was asked about %q", turn.FinalReply)
		return turntriage.Verdict{}, nil
	})
	a.triageTurn("one", finishTurn(t, a, "NO_REPLY"), unread)
	appendEvent(t, a, "message_chunk", `{"text":"Let me look."}`)
	appendEvent(t, a, "tool_call", `{}`)
	a.triageTurn("one", appendEvent(t, a, "status", `{"status":"idle"}`), unread)
}

func TestCorrectingATurnMovesItsCard(t *testing.T) {
	a := newAttentionSources(t)
	seq := finishTurn(t, a, "Done.")
	a.completeTurn("one", seq, "Turn complete", "success", unread)
	correct := func(bin, rank string) error {
		return a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: attention.TurnKind + ":one", Action: "correct", Bin: bin, Rank: rank}, nil)
	}
	if correct(turntriage.BinBlocked, "") == nil {
		t.Fatal("corrected a turn that was never judged")
	}
	a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
		return turntriage.Verdict{Bin: turntriage.BinTaskDone, Needs: 0.05}, nil
	})
	a.triageTurn("one", seq, unread)
	if _, triage := turnCard(t, a); !triage.Folded {
		t.Fatalf("a routine completion should start folded: %+v", triage)
	}
	if err := correct(turntriage.BinNeedsDecision, ""); err != nil {
		t.Fatal(err)
	}
	if _, triage := turnCard(t, a); triage.Bin != turntriage.BinNeedsDecision || triage.Folded || !triage.Corrected {
		t.Fatalf("card did not move: %+v", triage)
	}
	if err := correct("", "lower"); err != nil {
		t.Fatal(err)
	}
	if _, triage := turnCard(t, a); triage.Score != 0 || !triage.Folded {
		t.Fatalf("card did not sink: %+v", triage)
	}
	for _, bad := range [][2]string{{"", ""}, {"nonsense", ""}, {"", "sideways"}, {turntriage.BinBlocked, "higher"}} {
		if correct(bad[0], bad[1]) == nil {
			t.Fatalf("accepted correction %q", bad)
		}
	}
}

func TestReminderSurvivesReadingButNotReplying(t *testing.T) {
	a := newAttentionSources(t)
	seq := finishTurn(t, a, "Done.")
	id := attention.TurnKind + ":one"
	a.completeTurn("one", seq, "Turn complete", "success", unread)
	remind := func(until time.Time) error {
		return a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: id, Action: "remind", Until: until.UnixMilli()}, nil)
	}
	if remind(time.Now().Add(-time.Minute)) == nil {
		t.Fatal("accepted a reminder in the past")
	}
	if err := remind(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	a.readTurn("one", seq)
	if item, _ := turnCard(t, a); item.ResolvedAt != 0 || item.HiddenUntil == 0 {
		t.Fatalf("reading the turn dropped its reminder: %+v", item)
	}
	a.userPrompted("one")
	if item, _ := turnCard(t, a); item.ResolvedAt == 0 {
		t.Fatal("the reminder outlived the user's reply")
	}
}

func TestDismissHidesARequestWithoutAnsweringIt(t *testing.T) {
	a := newAttentionSources(t)
	a.request(attentionPermission, "one", "req", "Permission requested", "", nil)
	a.raise(attention.Item{ID: "system:update", Kind: "system", SourceRef: "update", Severity: "attention",
		Details: json.RawMessage(`{"actions":[{"id":"install"},{"id":"dismiss"}]}`)})
	var acted string
	act := func(_ context.Context, id, action string) (string, error) {
		acted = id + " " + action
		return "", nil
	}
	permission := sessionAttentionID(attentionPermission, "one", "req")
	for _, id := range []string{permission, "system:update"} {
		if err := a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: id, Action: "dismiss"}, act); err != nil {
			t.Fatal(err)
		}
	}
	if item, _ := a.Get(permission); item.ResolvedAt != 0 || item.HiddenUntil != attention.HiddenForGood {
		t.Fatalf("permission should stay open with its card hidden: %+v", item)
	}
	if acted != "update dismiss" {
		t.Fatalf("a card with its own dismiss action should use it, got %q", acted)
	}
}

func TestOnlyTurnsThatNeedTheUserArePushedOnce(t *testing.T) {
	var pushed []string
	verdicts := map[string]bool{}
	start := func(t *testing.T) *attentionProducers {
		a := newAttentionSources(t)
		pushed, verdicts = nil, map[string]bool{}
		a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
			if turn.FinalReply == "Done." {
				return turntriage.Verdict{Bin: turntriage.BinTaskDone, Needs: 0.6}, nil
			}
			return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.7}, nil
		})
		a.pushTurn = func(_ attention.Item, reply string) { pushed = append(pushed, reply) }
		a.turnJudged = func(_, promptID string, needsUser bool) { verdicts[promptID] = needsUser }
		return a
	}
	finish := func(t *testing.T, a *attentionProducers, prompt, reply string, raisedAt int64, during ...string) {
		t.Helper()
		appendEvent(t, a, "prompt_started", `{"promptId":"`+prompt+`"}`)
		appendEvent(t, a, "user_message", `{"text":"do it"}`)
		for _, message := range during {
			appendEvent(t, a, "agent_message", message)
		}
		if reply != "" {
			appendEvent(t, a, "message_chunk", `{"text":`+string(mustJSON(t, reply))+`}`)
		} else {
			appendEvent(t, a, "tool_call", `{}`)
		}
		seq := appendEvent(t, a, "status", `{"status":"idle"}`)
		a.resolve(attention.TurnKind+":one", "superseded")
		a.raise(attention.Item{ID: attention.TurnKind + ":one", Kind: attention.TurnKind, Subject: "one", RaisedAt: raisedAt,
			Severity: "success", Details: mustJSON(t, attention.TurnDetails{Seq: seq})})
		if err := a.triageTurn("one", seq, unread); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	want := func(t *testing.T, replies ...string) {
		t.Helper()
		if !slices.Equal(pushed, replies) {
			t.Fatalf("pushed %q, want %q", pushed, replies)
		}
	}

	t.Run("needs the user", func(t *testing.T) {
		a := start(t)
		finish(t, a, "p1", "Done.", now)
		finish(t, a, "p2", "Shall I?", now)
		want(t, "Shall I?")
		if len(verdicts) != 2 || verdicts["p1"] || !verdicts["p2"] {
			t.Fatalf("published verdicts %v", verdicts)
		}
		item, _ := a.Get(attention.TurnKind + ":one")
		a.turnAnswered(item)
		if item, _ := a.Get(attention.TurnKind + ":one"); item.Resolution != "answered" {
			t.Fatalf("a reply from the phone left the card open: %+v", item)
		}
	})
	t.Run("silent turn after it", func(t *testing.T) {
		a := start(t)
		finish(t, a, "p1", "Shall I?", now)
		appendEvent(t, a, "tool_call", `{}`)
		flush := appendEvent(t, a, "status", `{"status":"idle"}`)
		a.completeTurn("one", flush, "Turn complete", "failure", unread) // raised without its own background verdict
		if err := a.triageTurn("one", flush, unread); err != nil {
			t.Fatal(err)
		}
		want(t, "Shall I?")
	})
	t.Run("old card from the backlog", func(t *testing.T) {
		finish(t, start(t), "p1", "Shall I?", now-2*time.Hour.Milliseconds())
		want(t)
	})
	t.Run("agent messaged the user", func(t *testing.T) {
		finish(t, start(t), "p1", "Shall I?", now, `{"direction":"out","status":"started","envelope":{"to":{"agent":"user:owner"}}}`)
		want(t)
	})
	t.Run("other or failed messages", func(t *testing.T) {
		finish(t, start(t), "p1", "Shall I?", now, `{"direction":"out","status":"rejected","envelope":{"to":{"agent":"user:owner"}}}`,
			`{"direction":"out","status":"started","envelope":{"to":{"agent":"paddler:x"}}}`)
		want(t, "Shall I?")
	})
	t.Run("open request", func(t *testing.T) {
		a := start(t)
		a.raise(attention.Item{ID: "ask", Kind: "request_attention", Subject: "one", Title: "Pick"})
		finish(t, a, "p1", "Shall I?", now)
		want(t)
	})
}

func TestSilentTurnKeepsTheUnreadReplyItReplaced(t *testing.T) {
	a := newAttentionSources(t)
	asked := finishTurn(t, a, "Shall I?")
	appendEvent(t, a, "tool_call", `{}`)
	flush := appendEvent(t, a, "status", `{"status":"idle"}`)
	a.completeTurn("one", flush, "Turn complete", "success", unread)
	a.judge = fakeJudge(func(turn turntriage.Turn) (turntriage.Verdict, error) {
		if turn.FinalReply != "Shall I?" {
			t.Errorf("judged %q", turn.FinalReply)
		}
		return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9}, nil
	})
	a.triageTurn("one", flush, func(string) int64 { return asked })
	if _, triage := turnCard(t, a); triage != nil {
		t.Fatal("judged a reply the user had already read")
	}
	a.triageTurn("one", flush, unread)
	if _, triage := turnCard(t, a); triage == nil || triage.Bin != turntriage.BinNeedsDecision {
		t.Fatalf("the unread question was lost: %+v", triage)
	}
}
