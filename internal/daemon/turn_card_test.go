package daemon

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/wsserver"
)

const (
	timerMessage = `{"text":"wake up","orchestration":{"kind":"timer"}}`
	ownerMessage = `{"direction":"in","envelope":{"from":{"agent":"user:owner"},"body":"go"}}`
	peerMessage  = `{"direction":"in","envelope":{"from":{"agent":"paddler:ops"},"body":"go"}}`
)

// endTurnBy ends a turn that a message of the given kind started.
func endTurnBy(t *testing.T, a *attentionProducers, promptID, kind, message, reply string) int64 {
	t.Helper()
	appendEvent(t, a, "prompt_started", `{"promptId":"`+promptID+`"}`)
	appendEvent(t, a, kind, message)
	if reply != "" {
		appendEvent(t, a, "message_chunk", `{"text":`+string(mustJSON(t, reply))+`}`)
	}
	seq := appendEvent(t, a, "status", `{"status":"idle"}`)
	a.completeTurn("one", seq, "Turn ended", "success", unread)
	return seq
}

func setCard(t *testing.T, a *attentionProducers, req attention.TurnCardRequest) bool {
	t.Helper()
	req.SessionID = "one"
	result, err := a.setTurnCard(req, unread)
	if err != nil {
		t.Fatal(err)
	}
	return result.Updated
}

// openSeqs lists the turns with an open card, latest first.
func openSeqs(a *attentionProducers) []int64 {
	var seqs []int64
	for _, turn := range a.openTurns("one") {
		seqs = append(seqs, turn.detail.Seq)
	}
	return seqs
}

func wantOpen(t *testing.T, a *attentionProducers, what string, want ...int64) {
	t.Helper()
	got := openSeqs(a)
	if len(got) != len(want) {
		t.Fatalf("%s: open turns %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: open turns %v, want %v", what, got, want)
		}
	}
}

func TestHeldCardOutlivesTurnsTheUserDidNotStart(t *testing.T) {
	for name, by := range map[string]struct {
		kind, message string
		kept          bool
	}{
		"timer":         {"user_message", timerMessage, true},
		"auto-continue": {"user_message", `{"text":"resume","automatic":true}`, true},
		"agent":         {"agent_message", peerMessage, true},
		"user":          {"user_message", `{"text":"do it"}`, false},
		"channel":       {"agent_message", ownerMessage, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAttentionSources(t)
			held := endTurn(t, a, "p1", "Shall I?", "success")
			setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
			next := endTurnBy(t, a, "p2", by.kind, by.message, "Checked.")
			if by.kept {
				wantOpen(t, a, "after a newer turn", next, held)
			} else {
				wantOpen(t, a, "after the user's turn", next)
			}
		})
	}

	// A harness wake has no prompt: the user's one before it does not count.
	a := newAttentionSources(t)
	held := endTurn(t, a, "p1", "Shall I?", "success")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	appendEvent(t, a, "status", `{"status":"working"}`)
	appendEvent(t, a, "message_chunk", `{"text":"Background job done."}`)
	woke := appendEvent(t, a, "status", `{"status":"idle"}`)
	a.completeTurn("one", woke, "Turn complete", "success", unread)
	wantOpen(t, a, "after a wake", woke, held)
}

func TestClearingRules(t *testing.T) {
	for rule, want := range map[string]struct{ read, replied bool }{
		attention.ClearOnRead: {false, false}, attention.ClearOnReply: {true, false}, attention.ClearOnDismiss: {true, true},
	} {
		t.Run(rule, func(t *testing.T) {
			a := newAttentionSources(t)
			seq := endTurn(t, a, "p1", "Shall I?", "success")
			setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: rule})
			a.readTurn("one", seq)
			if open := len(openSeqs(a)) == 1; open != want.read {
				t.Fatalf("open after reading: %v", open)
			}
			a.userPrompted("one")
			if open := len(openSeqs(a)) == 1; open != want.replied {
				t.Fatalf("open after a reply: %v", open)
			}
		})
	}

	// One reply clears every card that waits for one; each can be dismissed alone.
	a := newAttentionSources(t)
	first := endTurn(t, a, "p1", "Shall I?", "success")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	second := endTurnBy(t, a, "p2", "user_message", timerMessage, "Or this?")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p2", ClearOn: attention.ClearOnReply})
	third := endTurnBy(t, a, "p3", "user_message", timerMessage, "Done.")
	wantOpen(t, a, "three turns", third, second, first)
	kept, _ := a.openTurnAt("one", second)
	if err := a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: kept.ID, Action: "dismiss"}, nil); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, a, "after a dismissal", third, first)
	a.userPrompted("one")
	wantOpen(t, a, "after a reply", third)
	a.readTurn("one", third)
	wantOpen(t, a, "after reading")
}

func TestHeldCardAcrossSilentAndFailedTurns(t *testing.T) {
	a := newAttentionSources(t)
	held := endTurn(t, a, "p1", "Shall I?", "success")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	endTurnBy(t, a, "flush", "agent_message", peerMessage, "")
	wantOpen(t, a, "after a silent turn", held)

	appendEvent(t, a, "prompt_started", `{"promptId":"p2"}`)
	appendEvent(t, a, "user_message", timerMessage)
	failed := appendEvent(t, a, "status", `{"status":"error"}`)
	a.completeTurn("one", failed, "Turn failed", "failure", unread)
	wantOpen(t, a, "after a failure", failed, held)
}

func TestSetTurnCard(t *testing.T) {
	a := newAttentionSources(t)
	if setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply}) {
		t.Fatal("updated a turn without a card")
	}
	seq := endTurn(t, a, "p1", "Shall I?", "success")
	summary, score := "Pick a region", 0.9
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", Bin: turntriage.BinBlocked, Summary: &summary, Score: &score})
	tryMark(t, a, "p1")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	if markOn(t, a) != nil {
		t.Fatal("a card that waits for a reply stayed in the Handled list")
	}

	// The verdict, which may come later, does not undo what the script set.
	a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
		return turntriage.Verdict{Bin: turntriage.BinTaskDone, Needs: 0.1}, nil
	})
	if err := a.triageTurn("one", seq, unread); err != nil {
		t.Fatal(err)
	}
	turn, _ := a.openTurnAt("one", seq)
	p := turn.detail.Policy
	if p.Bin != turntriage.BinBlocked || p.Summary != summary || *p.Score != score || p.ClearOn != attention.ClearOnReply {
		t.Fatalf("policy %+v", p)
	}
	// The user's correction starts from what they see, and wins over the script.
	if err := a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: turn.ID, Action: "correct", Bin: turntriage.BinNextSteps}, nil); err != nil {
		t.Fatal(err)
	}
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", Bin: turntriage.BinWaiting})
	turn, _ = a.openTurnAt("one", seq)
	if placed := turn.detail.Placement(); placed.Bin != turntriage.BinNextSteps || placed.Score != score {
		t.Fatalf("placement %+v", placed)
	}

	// The default rule on a turn the user has read clears its card.
	if _, err := a.setTurnCard(attention.TurnCardRequest{SessionID: "one", PromptID: "p1", ClearOn: attention.ClearOnRead},
		func(string) int64 { return seq }); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, a, "read turn back on the default rule")
}

func TestHeldCardStaysReachable(t *testing.T) {
	a := newAttentionSources(t)
	endTurn(t, a, "p1", "Shall I?", "success")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	current, _ := turnCard(t, a)
	if err := a.Hide(current.ID, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	card := store.TelegramCard{CardID: current.ID, RaisedAt: current.RaisedAt, Paddler: "ops", ChatID: 1}
	row, _, err := a.db.AddTelegramCard(card)
	if err != nil {
		t.Fatal(err)
	}
	endTurnBy(t, a, "p2", "user_message", timerMessage, "Checked.")

	held := a.openTurns("one")[1]
	if held.HiddenUntil == 0 || held.RaisedAt != current.RaisedAt {
		t.Fatalf("the reminder or raise time was lost: %+v", held.Item)
	}
	if shown, err := a.db.TelegramCard(row); err != nil || shown.CardID != held.ID {
		t.Fatalf("telegram card %+v, %v, want %s", shown, err, held.ID)
	}
	// The script can still change it, and it survives a daemon restart.
	summary := "Still open"
	if !setCard(t, a, attention.TurnCardRequest{PromptID: "p1", Summary: &summary}) {
		t.Fatal("a kept card could not be updated")
	}
	feed, err := attention.NewFeed(a.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if items := feed.Open(attention.TurnKind, "one"); len(items) != 2 {
		t.Fatalf("%d cards restored, want 2", len(items))
	}
}

func TestTurnCardHandler(t *testing.T) {
	a := newAttentionSources(t)
	endTurn(t, a, "p1", "Shall I?", "success")
	h := turnCardHandler{attentionProducers: a, token: "tok", readSeq: unread, runName: func(id string) string {
		if id == "run-1" {
			return "policy"
		}
		return ""
	}}
	post := func(token, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, attention.TurnCardPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	turn := `{"runId":"run-1","sessionId":"one","promptId":"p1"`
	for _, bad := range []struct {
		token, body string
		status      int
	}{
		{"wrong", turn + `,"bin":"blocked"}`, http.StatusUnauthorized},
		{"tok", strings.Replace(turn, "run-1", "session", 1) + `,"bin":"blocked"}`, http.StatusForbidden},
		{"tok", turn + `}`, http.StatusBadRequest},
		{"tok", turn + `,"bin":"urgent"}`, http.StatusBadRequest},
		{"tok", turn + `,"clearOn":"never"}`, http.StatusBadRequest},
		{"tok", turn + `,"score":1.1}`, http.StatusBadRequest},
		{"tok", turn + `,"summary":"` + strings.Repeat("é", 241) + `"}`, http.StatusBadRequest},
		{"tok", turn + `,"hidden":true}`, http.StatusBadRequest},
	} {
		if status, body := post(bad.token, bad.body); status != bad.status {
			t.Errorf("%s: %d %s, want %d", bad.body, status, body, bad.status)
		}
	}
	if status, body := post("tok", turn+`,"summary":"Pick\n a region","clearOn":"reply"}`); status != http.StatusOK || body != `{"updated":true}` {
		t.Fatalf("set: %d %s", status, body)
	}
	if p := a.openTurns("one")[0].detail.Policy; p.Summary != "Pick a region" {
		t.Fatalf("policy %+v", p)
	}
	if status, body := post("tok", strings.Replace(turn, "p1", "p0", 1)+`,"folded":true}`); status != http.StatusOK || !strings.Contains(body, `"updated":false`) {
		t.Fatalf("other turn: %d %s", status, body)
	}
}
