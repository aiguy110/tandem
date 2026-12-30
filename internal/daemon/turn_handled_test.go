package daemon

import (
	"encoding/json"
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

var digestMark = attention.TurnHandled{By: attention.HandledBy{Kind: "script", ID: "run-1", Name: "digest"}, Reason: "Summarized", At: 5}

// endTurn ends a turn that promptID started and raises its card. An empty
// reply makes the turn silent.
func endTurn(t *testing.T, a *attentionProducers, promptID, reply, severity string) int64 {
	t.Helper()
	appendEvent(t, a, "prompt_started", `{"promptId":"`+promptID+`"}`)
	if reply != "" {
		appendEvent(t, a, "user_message", `{"text":"do it"}`)
		appendEvent(t, a, "message_chunk", `{"text":`+string(mustJSON(t, reply))+`}`)
	}
	status := "idle"
	if severity == "failure" {
		status = "error"
	}
	seq := appendEvent(t, a, "status", `{"status":"`+status+`"}`)
	a.completeTurn("one", seq, "Turn ended", severity, unread)
	return seq
}

func markOn(t *testing.T, a *attentionProducers) *attention.TurnHandled {
	t.Helper()
	item, _ := turnCard(t, a)
	var detail attention.TurnDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		t.Fatal(err)
	}
	return detail.Handled
}

func tryMark(t *testing.T, a *attentionProducers, promptID string) bool {
	t.Helper()
	result, err := a.markHandled("one", promptID, digestMark, unread)
	if err != nil {
		t.Fatal(err)
	}
	if result.Handled == (result.Why != "") {
		t.Fatalf("unclear result %+v", result)
	}
	return result.Handled
}

func menu(t *testing.T, a *attentionProducers, action string) error {
	t.Helper()
	return a.updateCard(t.Context(), wsserver.AttentionUpdate{ID: attention.TurnKind + ":one", Action: action, Until: time.Now().Add(time.Hour).UnixMilli()}, nil)
}

func TestMarkNamesOneTurn(t *testing.T) {
	a := newAttentionSources(t)
	if tryMark(t, a, "p1") {
		t.Fatal("marked a turn without a card")
	}
	endTurn(t, a, "p1", "Shall I?", "success")
	if tryMark(t, a, "p0") || markOn(t, a) != nil {
		t.Fatal("marked another turn's card")
	}
	if !tryMark(t, a, "p1") || !markOn(t, a).Active() {
		t.Fatal("the turn was not marked")
	}
	if item, _ := turnCard(t, a); item.ResolvedAt != 0 {
		t.Fatal("marking a turn dismissed it")
	}

	second := endTurn(t, a, "p2", "Done.", "success")
	if markOn(t, a) != nil {
		t.Fatal("the next turn inherited the mark")
	}
	if tryMark(t, a, "p1") {
		t.Fatal("a late mark on the old turn hid the new one")
	}
	tryMark(t, a, "p2")
	a.readTurn("one", second)
	if item, _ := turnCard(t, a); item.ResolvedAt == 0 {
		t.Fatal("reading a handled turn left its card open")
	}
	if tryMark(t, a, "p2") {
		t.Fatal("marked a turn the user had read")
	}
}

func TestTriageStillPlacesAHandledTurn(t *testing.T) {
	a := newAttentionSources(t)
	seq := endTurn(t, a, "p1", "Shall I?", "success")
	tryMark(t, a, "p1")
	a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
		return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9}, nil
	})
	if err := a.triageTurn("one", seq, unread); err != nil {
		t.Fatal(err)
	}
	if _, triage := turnCard(t, a); triage == nil || !markOn(t, a).Active() {
		t.Fatalf("verdict %+v, mark %+v", triage, markOn(t, a))
	}
}

func TestSilentTurnKeepsTheMark(t *testing.T) {
	a := newAttentionSources(t)
	endTurn(t, a, "p1", "Done.", "success")
	tryMark(t, a, "p1")
	endTurn(t, a, "flush", "", "success")
	if !markOn(t, a).Active() {
		t.Fatal("a silent turn brought the card back")
	}
	if err := menu(t, a, "unhandle"); err != nil {
		t.Fatal(err)
	}
	endTurn(t, a, "flush2", "", "success")
	if tryMark(t, a, "p1") {
		t.Fatal("a silent turn made the script forget the user's undo")
	}

	endTurn(t, a, "p2", "Done.", "success")
	endTurn(t, a, "flush3", "", "success")
	if !tryMark(t, a, "p2") {
		t.Fatal("a silent turn stopped the reply before it from being marked")
	}
	endTurn(t, a, "p3", "", "failure")
	if markOn(t, a) != nil || tryMark(t, a, "p2") {
		t.Fatal("a failure was hidden by the turn before it")
	}
	if !tryMark(t, a, "p3") {
		t.Fatal("a failed turn could not be marked")
	}
}

func TestUndoAndRemindersOutrankMarks(t *testing.T) {
	a := newAttentionSources(t)
	endTurn(t, a, "p1", "Done.", "success")
	if menu(t, a, "unhandle") == nil {
		t.Fatal("undid a mark that was never made")
	}
	tryMark(t, a, "p1")
	if err := menu(t, a, "unhandle"); err != nil {
		t.Fatal(err)
	}
	if markOn(t, a).Active() || tryMark(t, a, "p1") {
		t.Fatal("the script overrode the user's undo")
	}

	endTurn(t, a, "p2", "Done.", "success")
	tryMark(t, a, "p2")
	if err := menu(t, a, "remind"); err != nil {
		t.Fatal(err)
	}
	if item, _ := turnCard(t, a); item.HiddenUntil == 0 || markOn(t, a).Active() {
		t.Fatal("the reminder would come back to the Handled list")
	}

	endTurn(t, a, "p3", "Done.", "success")
	if err := menu(t, a, "remind"); err != nil {
		t.Fatal(err)
	}
	if tryMark(t, a, "p3") {
		t.Fatal("a script handled a turn the user asked to be reminded of")
	}
}

func TestOnlyATurnInAnotherSessionStopsThePush(t *testing.T) {
	for name, test := range map[string]struct {
		cover *attention.CoveredBy
		undo  bool
		want  int
	}{
		"no cover":           {nil, false, 1},
		"dashboard":          {&attention.CoveredBy{Dashboard: "ops"}, false, 1},
		"other session":      {&attention.CoveredBy{SessionID: "two", PromptID: "p"}, false, 0},
		"other session undo": {&attention.CoveredBy{SessionID: "two", PromptID: "p"}, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAttentionSources(t)
			pushed := 0
			a.pushTurn = func(attention.Item, string) { pushed++ }
			seq := endTurn(t, a, "p1", "Shall I?", "success")
			mark := digestMark
			mark.CoveredBy = test.cover
			if _, err := a.markHandled("one", "p1", mark, unread); err != nil {
				t.Fatal(err)
			}
			if test.undo {
				if err := menu(t, a, "unhandle"); err != nil {
					t.Fatal(err)
				}
			}
			a.judge = fakeJudge(func(turntriage.Turn) (turntriage.Verdict, error) {
				return turntriage.Verdict{Bin: turntriage.BinNeedsDecision, Needs: 0.9}, nil
			})
			if err := a.triageTurn("one", seq, unread); err != nil {
				t.Fatal(err)
			}
			if pushed != test.want {
				t.Fatalf("pushed %d times, want %d", pushed, test.want)
			}
		})
	}
}

func TestTurnHandler(t *testing.T) {
	a := newAttentionSources(t)
	if err := a.db.UpsertSession(store.Session{ID: "two", Name: "Lead", Spec: []byte(`{}`), Status: "idle", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"ops", "bare"} {
		if err := a.db.UpsertPaddler(store.Paddler{Slug: slug, Home: "/" + slug, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := a.db.Paddler("ops")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.SetPaddlerDashboard("ops", ops.CreatedAt, "art-1"); err != nil {
		t.Fatal(err)
	}
	endTurn(t, a, "p1", "Done.", "success")
	h := turnHandler{attentionProducers: a, token: "tok", readSeq: unread, paddlerName: strings.ToUpper,
		caller: func(id string) (attention.HandledBy, bool) { return digestMark.By, id == "run-1" }}
	post := func(token, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, attention.HandledPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	turn := `{"callerId":"run-1","sessionId":"one","promptId":"p1","reason":"Seen"`
	for _, bad := range []struct {
		token, body string
		status      int
	}{
		{"wrong", turn + `}`, http.StatusUnauthorized},
		{"tok", strings.Replace(turn, "run-1", "plain-session", 1) + `}`, http.StatusForbidden},
		{"tok", `{"callerId":"run-1","sessionId":"one","promptId":"p1","reason":" \n "}`, http.StatusBadRequest},
		{"tok", `{"callerId":"run-1","sessionId":"one","promptId":"p1","reason":"` + strings.Repeat("é", 201) + `"}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"sessionId":"two"}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"dashboard":"ops","sessionId":"two","promptId":"p"}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"sessionId":"one","promptId":"p2"}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"sessionId":"gone","promptId":"p"}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"dashboard":"bare"}}`, http.StatusBadRequest},
		{"tok", turn + `,"coveredBy":{"dashboard":"nobody"}}`, http.StatusBadRequest},
	} {
		if status, body := post(bad.token, bad.body); status != bad.status {
			t.Errorf("%s: status %d %s, want %d", bad.body, status, body, bad.status)
		}
	}
	if markOn(t, a) != nil {
		t.Fatal("a refused request marked the turn")
	}

	if status, body := post("tok", turn+`,"coveredBy":{"sessionId":"two","promptId":"p","name":"forged"}}`); status != http.StatusOK || strings.TrimSpace(body) != `{"handled":true}` {
		t.Fatalf("mark: %d %s", status, body)
	}
	if mark := markOn(t, a); mark.CoveredBy.Name != "Lead" || mark.By.Name != "digest" {
		t.Fatalf("mark %+v covered by %+v", mark, mark.CoveredBy)
	}
	// Marking again replaces the mark.
	if status, body := post("tok", turn+`,"coveredBy":{"dashboard":"ops"}}`); status != http.StatusOK {
		t.Fatalf("mark again: %d %s", status, body)
	}
	if mark := markOn(t, a); mark.CoveredBy.Name != "OPS" || mark.Reason != "Seen" {
		t.Fatalf("mark %+v covered by %+v", mark, mark.CoveredBy)
	}
	// Nothing to mark is an answer, not an error that would make a script retry.
	if status, body := post("tok", strings.Replace(turn, "p1", "p0", 1)+`}`); status != http.StatusOK || !strings.Contains(body, `"handled":false`) {
		t.Fatalf("old turn: %d %s", status, body)
	}
}
