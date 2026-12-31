package orchestration

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/store"
)

// subscribe registers a script job for matches, waking profile.
func (h *harness) subscribe(id, profile string, matches ...Match) {
	h.t.Helper()
	normalized, err := NormalizeSubscription(matches, profile)
	if err != nil {
		h.t.Fatal(err)
	}
	raw, _ := json.Marshal(normalized)
	if err := h.db.UpsertAutomationJob(store.AutomationJob{ID: id, RepositoryID: "/repo/.git", ScriptPath: id + ".ts",
		Events: raw, DefaultAgentProfile: profile, Enabled: true}); err != nil {
		h.t.Fatal(err)
	}
}

// received returns the next batch queued for a job, removing it.
func (h *harness) received(id string) []ScriptEvent {
	h.t.Helper()
	batch, err := h.db.AutomationEventBatch(id, time.Now().Add(time.Hour).UnixMilli(), 50, 5)
	if err != nil {
		h.t.Fatal(err)
	}
	out := make([]ScriptEvent, len(batch))
	for i, queued := range batch {
		if err := json.Unmarshal([]byte(queued.Payload), &out[i]); err != nil {
			h.t.Fatal(err)
		}
	}
	if len(batch) > 0 {
		if err := h.db.CompleteAutomationEvents(batch); err != nil {
			h.t.Fatal(err)
		}
	}
	return out
}

func TestTurnCardChangesReachSubscribers(t *testing.T) {
	h := newHarness(t)
	h.session("s1", "dev")
	h.subscribe("cleared", "paddler:dev", Match{Kind: KindTurnCardChanged, Fields: map[string]string{"cleared": "true"}})
	h.subscribe("other", "paddler:ops", Match{Kind: KindTurnCardChanged})
	h.svc.PublishTurnChange(attention.TurnChange{SessionID: "s1", PromptID: "p1", Change: attention.TurnRead})
	h.svc.PublishTurnChange(attention.TurnChange{SessionID: "s1", PromptID: "p1", Change: attention.TurnReplied, Cleared: true})
	h.svc.PublishTurnChange(attention.TurnChange{SessionID: "gone", PromptID: "p1", Change: attention.TurnRead, Cleared: true})
	h.svc.drain()
	got := h.received("cleared")
	if len(got) != 1 {
		t.Fatalf("got %+v, want the reply only", got)
	}
	want := map[string]string{"sessionId": "s1", "sessionName": "s1-name", "repo": "/repos/s1", "paddler": "dev",
		"promptId": "p1", "change": "replied", "cleared": "true"}
	if !maps.Equal(got[0].Fields, want) || got[0].Text != "s1-name" || got[0].Scope.SessionID != "s1" {
		t.Fatalf("event %+v", got[0])
	}
	if got := h.received("other"); len(got) != 0 {
		t.Fatalf("another paddler's script got %+v", got)
	}
}

func TestSubscribedScriptsReceiveMatchingEvents(t *testing.T) {
	h := newHarness(t)
	kicks := 0
	h.svc.opts.ScriptEventsQueued = func() { kicks++ }
	turn := Match{Kind: KindTurnEnded}
	h.subscribe("own", "paddler:dev", turn, turn)
	h.subscribe("all", "omp", turn)
	h.subscribe("idle", "", Match{Kind: KindSessionIdle})

	h.publish(turnEnded("s1", "p1", "dev"))
	h.publish(turnEnded("s2", "p1", ""))
	if got := h.received("own"); len(got) != 1 || got[0].ID != "s1:p1" || got[0].Kind != KindTurnEnded ||
		got[0].Fields["stopReason"] != "end_turn" || got[0].Scope.Paddler != "dev" || got[0].Text == "" || !got[0].At.Equal(h.clock.Now()) {
		t.Fatalf("a paddler's script got %+v, want its own turn once", got)
	}
	if got := h.received("all"); len(got) != 2 {
		t.Fatalf("a user's script got %+v, want both turns", got)
	}
	if got := h.received("idle"); len(got) != 0 {
		t.Fatalf("a script got %+v of a kind it does not name", got)
	}
	if kicks != 2 {
		t.Fatalf("scheduler told %d times, want 2", kicks)
	}

	// An event the script's own work caused does not come back to it.
	caused := turnEnded("s1", "p2", "dev")
	caused.Chain = []string{"own"}
	h.publish(caused)
	if own, all := h.received("own"), h.received("all"); len(own) != 0 || len(all) != 1 {
		t.Fatalf("own=%+v all=%+v, want the causing script skipped", own, all)
	}

	// A paused script misses events, and drops the ones it has not handled.
	h.publish(turnEnded("s1", "p3", "dev"))
	if err := h.db.SetAutomationJobEnabled("own", false, "user", ""); err != nil {
		t.Fatal(err)
	}
	h.publish(turnEnded("s1", "p4", "dev"))
	if err := h.db.SetAutomationJobEnabled("own", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := h.received("own"); len(got) != 0 {
		t.Fatalf("a resumed script got %+v from before it resumed", got)
	}
}

func TestScriptDoesNotReceiveMessageBodiesOfOthers(t *testing.T) {
	h := newHarness(t)
	h.subscribe("dev", "paddler:dev", Match{Kind: KindMessageReceived, Scope: ScopeAny})
	for _, to := range []string{"dev", "taxes"} {
		h.publish(Event{Kind: KindMessageReceived, ID: "msg-" + to, Fields: map[string]string{"to": "paddler:" + to},
			Text: "the secret", PrivateText: true, Scope: Scope{Paddler: to}})
	}
	got := h.received("dev")
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Text != "the secret" || got[1].Text != "" {
		t.Fatalf("texts = %q and %q, want only its own paddler's body", got[0].Text, got[1].Text)
	}
}

func TestScriptRunsPassOnTheirChain(t *testing.T) {
	h := newHarness(t)
	h.paddler("dev", "active")
	h.subscribe("job-1", "paddler:dev", Match{Kind: KindCollectionChanged}, Match{Kind: KindTurnEnded})
	h.svc.opts.RunPaddler = func(string) string { return "dev" }
	h.svc.opts.RunChain = func(id string) []string {
		if id == "run-1" {
			return []string{"job-1"}
		}
		return nil
	}
	for _, run := range []string{"run-1", "run-2"} {
		if _, err := h.svc.tool("collection_put", toolRequest{SessionID: run, Collection: "q", ID: run, Data: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	h.svc.drain()
	if got := h.received("job-1"); len(got) != 1 || got[0].Fields["docId"] != "run-2" {
		t.Fatalf("the script got %+v, want only the write it did not make", got)
	}

	// The first turn of a session a run started belongs to the run; the
	// user's next one does not.
	sess, _ := h.session("s1", "")
	h.svc.ChainSession("s1", []string{"job-1"})
	h.subscribe("job-1", "", Match{Kind: KindTurnEnded})
	h.svc.Watch(sess)
	for _, text := range []string{"from the script", "from the user"} {
		n := len(h.svc.endedTurns["s1"])
		if _, err := sess.EnqueuePrompt(t.Context(), []agentadapter.PromptBlock{{Type: "text", Text: text}}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the turn to end", func() bool { h.svc.drain(); return len(h.svc.endedTurns["s1"]) == n+1 })
		h.clock.Advance(sessionChainGrace + time.Second)
	}
	if got := h.received("job-1"); len(got) != 1 || got[0].Fields["promptId"] != h.svc.endedTurns["s1"][1].Fields["promptId"] || got[0].Fields["promptId"] == "" {
		t.Fatalf("the script got %+v, want only the user's turn", got)
	}
}
