package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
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
	wantOpen(t, a, "after a reply")
}

// changes records what a's cards publish, as "<promptId> <change>" with
// "stays" added when the card did.
func changes(a *attentionProducers) func(t *testing.T, what string, want ...string) {
	var got []string
	a.turnChanged = func(c attention.TurnChange) {
		s := c.PromptID + " " + c.Change
		if !c.Cleared {
			s += " stays"
		}
		got = append(got, s)
	}
	return func(t *testing.T, what string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s published %q, want %q", what, got, want)
		}
		got = nil
	}
}

func TestTurnCardChanges(t *testing.T) {
	for rule, want := range map[string]struct{ read, replied, dismissed []string }{
		attention.ClearOnRead:    {[]string{"p1 read"}, nil, nil},
		attention.ClearOnReply:   {[]string{"p1 read stays"}, []string{"p1 replied"}, nil},
		attention.ClearOnDismiss: {[]string{"p1 read stays"}, []string{"p1 replied stays"}, []string{"p1 dismissed"}},
	} {
		t.Run(rule, func(t *testing.T) {
			a := newAttentionSources(t)
			published := changes(a)
			seq := endTurn(t, a, "p1", "Shall I?", "success")
			setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: rule})
			published(t, "raising the card")
			card, _ := turnCard(t, a)
			a.readTurn("one", seq)
			a.readTurn("one", seq)
			published(t, "reading twice", want.read...)
			a.userPrompted("one")
			a.userPrompted("one")
			published(t, "replying twice", want.replied...)
			err := a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: card.ID, Action: "dismiss"}, nil)
			if (err == nil) != (want.dismissed != nil) {
				t.Fatalf("dismiss: %v", err)
			}
			published(t, "dismissing", want.dismissed...)
		})
	}
}

func TestTurnCardChangesWithReminder(t *testing.T) {
	a := newAttentionSources(t)
	published := changes(a)
	seq := endTurn(t, a, "p1", "Shall I?", "success")
	card, _ := turnCard(t, a)
	if err := a.Hide(card.ID, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.readTurn("one", seq)
	published(t, "reading a card with a reminder", "p1 read stays")
	if turn, ok := a.openTurnAt("one", seq); !ok || turn.HiddenUntil == 0 {
		t.Fatal("reading dropped the reminder")
	}
	a.userPrompted("one")
	published(t, "replying", "p1 replied")

	// A reply to a turn the user never marked read clears its card as well.
	endTurn(t, a, "p2", "Done.", "success")
	a.userPrompted("one")
	published(t, "replying unread", "p2 replied")
}

func TestReplacedTurnCards(t *testing.T) {
	a := newAttentionSources(t)
	published := changes(a)
	endTurn(t, a, "p1", "Shall I?", "success")
	// The card of a silent turn still shows the reply before it.
	silent := endTurnBy(t, a, "flush", "agent_message", peerMessage, "")
	published(t, "a silent turn")
	if turn, ok := a.openTurnAt("one", silent); !ok || turn.detail.PromptID != "p1" {
		t.Fatalf("card after a silent turn: %+v", turn.detail)
	}
	endTurnBy(t, a, "p2", "user_message", timerMessage, "Checked.")
	published(t, "a newer turn", "p1 replaced")

	// A held card is kept past the agent's own turns, not replaced.
	setCard(t, a, attention.TurnCardRequest{PromptID: "p2", ClearOn: attention.ClearOnDismiss})
	endTurnBy(t, a, "p3", "user_message", timerMessage, "Checked again.")
	published(t, "a turn after a held card")
	endTurn(t, a, "p4", "On it.", "success")
	published(t, "the user's turn", "p3 replaced", "p2 replaced")
	endTurn(t, a, "p5", "", "failure")
	published(t, "a failure", "p4 replaced")
}

func TestScriptClearsReadTurn(t *testing.T) {
	a := newAttentionSources(t)
	seq := endTurn(t, a, "p1", "Shall I?", "success")
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", ClearOn: attention.ClearOnReply})
	a.readTurn("one", seq)
	var got []attention.TurnChange
	a.turnChanged = func(c attention.TurnChange) { got = append(got, c) }
	if _, err := a.setTurnCard(attention.TurnCardRequest{SessionID: "one", PromptID: "p1", ClearOn: attention.ClearOnRead, Chain: []string{"job"}},
		func(string) int64 { return seq }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Change != attention.TurnRead || !got[0].Cleared || !slices.Equal(got[0].Chain, []string{"job"}) {
		t.Fatalf("published %+v", got)
	}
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
	summary, detail, score := "Pick a region", "Both have capacity.", 0.9
	setCard(t, a, attention.TurnCardRequest{PromptID: "p1", Bin: turntriage.BinBlocked, Summary: &summary, Detail: &detail, Score: &score})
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
	if p.Bin != turntriage.BinBlocked || p.Summary != summary || p.Detail != detail || *p.Score != score || p.ClearOn != attention.ClearOnReply {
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
	h := turnCardHandler{attentionProducers: a, token: "tok", readSeq: unread, runChain: func(string) []string { return nil }, runName: func(id string) string {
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
		{"tok", turn + `,"detail":"` + strings.Repeat("é", 601) + `"}`, http.StatusBadRequest},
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
	for body, want := range map[string]string{"Both\n work.": "Both work.", "": ""} {
		encoded, _ := json.Marshal(body)
		if status, reply := post("tok", turn+`,"detail":`+string(encoded)+`}`); status != http.StatusOK {
			t.Fatalf("detail: %d %s", status, reply)
		}
		if p := a.openTurns("one")[0].detail.Policy; p.Detail != want || p.Summary != "Pick a region" {
			t.Fatalf("policy %+v, want detail %q", p, want)
		}
	}
	if status, body := post("tok", strings.Replace(turn, "p1", "p0", 1)+`,"folded":true}`); status != http.StatusOK || !strings.Contains(body, `"updated":false`) {
		t.Fatalf("other turn: %d %s", status, body)
	}
}
