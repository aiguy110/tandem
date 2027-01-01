package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

func TestTriggerDebounceCoalescesAndSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	id := h.trigger(OwnerUser, TriggerSpec{Name: "turns", Match: Match{Kind: KindTurnEnded},
		Action: TriggerAction{Type: ActionWakePaddler, Slug: "visa", Prompt: "Check the portal."}})
	for _, prompt := range []string{"p1", "p2", "p3"} {
		h.publish(turnEnded("s1", prompt, ""))
		h.clock.Advance(10 * time.Second)
	}
	// The window trails the last match (at +20s) by the 30s debounce.
	h.svc.tick()
	h.claim("")
	if stats, _ := h.db.OrchestrationTriggerStats(0); stats[id].Pending != 3 {
		t.Fatalf("pending = %+v, want 3 coalesced matches", stats[id])
	}
	// Pending fires are durable: a restarted service fires the window.
	h.svc = h.newService()
	h.clock.Advance(20 * time.Second)
	h.svc.tick()
	claim := h.claim(InboxTriggerFired)
	var fired Fired
	if err := json.Unmarshal([]byte(claim.Item.Payload), &fired); err != nil {
		t.Fatal(err)
	}
	if claim.Item.Slug != "visa" || claim.Item.ID != id+":1" || fired.Total != 3 || len(fired.Summaries) != 3 || fired.Prompt != "Check the portal." || len(fired.Chain) != 1 || fired.Chain[0] != id {
		t.Fatalf("fire item = %+v payload = %+v", claim.Item, fired)
	}
	text, chain, err := inboxPrompt(claim.Item)
	if err != nil || !strings.Contains(text, `trigger "turns" matched 3 event(s)`) || !strings.HasSuffix(text, "Reply NO_REPLY if nothing needs doing.") || len(chain) != 1 {
		t.Fatalf("prompt = %q chain=%v err=%v", text, chain, err)
	}
	if row := h.triggerRow(id); row.Fires != 1 || row.LastFiredAt != h.clock.Now().UnixMilli() {
		t.Fatalf("trigger row = %+v", row)
	}
}

func TestTriggerBudgetEscalatesAndResumeResets(t *testing.T) {
	h := newHarness(t)
	zero, one := 0, 1
	id := h.trigger(OwnerUser, TriggerSpec{Name: "noisy", Match: Match{Kind: KindTurnEnded}, DebounceSec: &zero, MaxPerHour: &one,
		Action: TriggerAction{Type: ActionNotify, Title: "A turn ended"}})
	h.publish(turnEnded("s1", "p1", ""))
	h.svc.tick()
	card, ok := h.notification(NotifyPrefix + id + ":1")
	if !ok || card.Title != "A turn ended" || len(card.Actions) == 0 || card.Actions[0].ID != "ui:focus-session:s1" {
		t.Fatalf("notify card = %+v ok=%v", card, ok)
	}
	h.publish(turnEnded("s1", "p2", ""))
	h.svc.tick()
	if row := h.triggerRow(id); row.Status != TriggerEscalated || row.Fires != 1 {
		t.Fatalf("trigger after budget = %+v", row)
	}
	if _, ok := h.notification(NotifyPrefix + id + ":2"); ok {
		t.Fatal("a fire past the budget was sent")
	}
	escalation, ok := h.notification(EscalatedPrefix + id)
	if !ok || len([]rune(escalation.Title)) > cardTitleLimit {
		t.Fatalf("escalation card = %+v ok=%v", escalation, ok)
	}
	// An escalated trigger collects nothing.
	h.publish(turnEnded("s1", "p3", ""))
	if stats, _ := h.db.OrchestrationTriggerStats(0); stats[id].Pending != 0 {
		t.Fatalf("escalated trigger collected %+v", stats[id])
	}
	// The escalation is re-raised after a restart.
	h.center.Remove(EscalatedPrefix + id)
	h.svc = h.newService()
	ctx, cancel := context.WithCancel(context.Background())
	if err := h.svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	h.svc.Wait()
	if _, ok := h.notification(EscalatedPrefix + id); !ok {
		t.Fatal("escalation card not re-raised at startup")
	}
	if _, err := h.svc.HandleNotificationAction(context.Background(), EscalatedPrefix+id, "resume"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.notification(EscalatedPrefix + id); ok || h.triggerRow(id).Status != TriggerActive {
		t.Fatalf("resume left card=%v status=%s", ok, h.triggerRow(id).Status)
	}
	h.publish(turnEnded("s1", "p4", ""))
	h.svc.tick()
	if _, ok := h.notification(NotifyPrefix + id + ":2"); !ok {
		t.Fatal("resumed trigger did not fire with a fresh budget")
	}
}

func TestCausationGuard(t *testing.T) {
	h := newHarness(t)
	zero := 0
	id := h.trigger(OwnerUser, TriggerSpec{Name: "loop", Match: Match{Kind: KindTurnEnded}, DebounceSec: &zero, Action: TriggerAction{Type: ActionNotify, Title: "loop"}})
	own := turnEnded("s1", "p1", "")
	own.Chain = []string{id}
	if r := h.publish(own); r.Inserted {
		t.Fatal("a trigger matched an event its own fire caused")
	}
	long := turnEnded("s1", "p2", "")
	long.Chain = []string{"a", "b", "c", "d"}
	if r := h.publish(long); r.Inserted {
		t.Fatal("an event with a chain longer than 3 was journaled")
	}
	other := turnEnded("s1", "p3", "")
	other.Chain = []string{"trg-other"}
	if r := h.publish(other); !r.Inserted {
		t.Fatal("an event caused by another trigger did not match")
	}
	fire, err := h.db.FireOrchestrationTrigger(id, h.clock.Now().UnixMilli(), 20, 0, nil)
	if err != nil || fire == nil {
		t.Fatalf("fire = %+v err=%v", fire, err)
	}
	if chain := fireChain(fire); len(chain) != 2 || chain[0] != "trg-other" || chain[1] != id {
		t.Fatalf("fire chain = %v", chain)
	}

	// A chained prompt's turn end and trailing idle inherit its chain.
	h.svc.startChain("s1", "p9", []string{id})
	if chain := h.svc.turnChain("s1", "p9"); len(chain) != 1 || chain[0] != id {
		t.Fatalf("turn chain = %v", chain)
	}
	if chain := h.svc.currentChain("s1"); len(chain) != 1 {
		t.Fatalf("idle within grace lost its chain: %v", chain)
	}
	h.clock.Advance(sessionChainGrace + time.Second)
	if chain := h.svc.currentChain("s1"); chain != nil {
		t.Fatalf("chain outlived its grace: %v", chain)
	}
}

func TestTimersFireOverdueAtStartupAndHoldWhilePaused(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("taxes", "paused")
	past := h.clock.Now().Add(-time.Hour).UnixMilli()
	for _, timer := range []store.OrchTimer{{ID: "tmr-visa", Slug: "visa", Note: "check the embassy portal", FireAt: past}, {ID: "tmr-taxes", Slug: "taxes", Note: "file", FireAt: past}} {
		if err := h.db.AddOrchestrationTimer(timer, maxArmedTimers); err != nil {
			t.Fatal(err)
		}
	}
	intent := h.intent("visa", IntentInject, Match{Kind: KindTimerFired}, 3, time.Hour, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); h.svc.Wait() }()
	if err := h.svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the overdue timer to fire", func() bool {
		timers, err := h.db.OrchestrationTimers("visa", 0)
		return err == nil && len(timers) == 1 && timers[0].Status == "fired"
	})
	claim := h.claim(KindTimerFired)
	if claim.Item.ID != "tmr-visa" || claim.Item.Slug != "visa" {
		t.Fatalf("timer item = %+v", claim.Item)
	}
	if text, _, err := inboxPrompt(claim.Item); err != nil || !strings.Contains(text, "check the embassy portal") {
		t.Fatalf("timer prompt = %q err=%v", text, err)
	}
	if h.intentRow(intent).Fires != 1 {
		t.Fatal("the timer_fired event was not published to intents")
	}
	if timers, _ := h.db.OrchestrationTimers("taxes", 0); len(timers) != 1 || timers[0].Status != "armed" {
		t.Fatalf("a paused paddler's timer fired: %+v", timers)
	}
}

func TestIntentLifecycle(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	idle := func(n string) Event {
		return Event{Kind: KindSessionIdle, ID: "s1:" + n, Fields: map[string]string{"sessionId": "s1", "paddler": "visa"}, Text: "worker", Scope: Scope{SessionID: "s1", Paddler: "visa"}}
	}
	id := h.intent("visa", IntentInject, Match{Kind: KindSessionIdle}, 2, time.Hour, 90*24*time.Hour)
	h.publish(idle("1"))
	if in := h.intentRow(id); in.Status != "fired" || in.Fires != 1 {
		t.Fatalf("after first match: %+v", in)
	}
	h.publish(idle("2"))
	if in := h.intentRow(id); in.Fires != 1 {
		t.Fatalf("fired during its cooldown: %+v", in)
	}
	h.clock.Advance(time.Hour)
	h.svc.tick()
	if in := h.intentRow(id); in.Status != "armed" {
		t.Fatalf("not re-armed after the cooldown: %+v", in)
	}
	h.publish(idle("3"))
	if in := h.intentRow(id); in.Status != "done" || in.Fires != 2 {
		t.Fatalf("after maxFires: %+v", in)
	}
	h.clock.Advance(2 * time.Hour)
	h.publish(idle("4"))
	if in := h.intentRow(id); in.Fires != 2 {
		t.Fatalf("a done intent fired: %+v", in)
	}
	notes, err := h.db.TakeOrchestrationNotes("visa")
	if err != nil || len(notes) != 2 || notes[0].IntentID != id || !strings.Contains(notes[0].Text, "matched: session") {
		t.Fatalf("notes = %+v err=%v", notes, err)
	}

	expiring := h.intent("visa", IntentInject, Match{Kind: KindSessionIdle}, 3, time.Hour, time.Minute)
	h.clock.Advance(2 * time.Minute)
	h.svc.tick()
	if in := h.intentRow(expiring); in.Status != "expired" {
		t.Fatalf("not expired: %+v", in)
	}

	cancelled := h.intent("visa", IntentInject, Match{Kind: KindSessionIdle}, 3, time.Hour, time.Hour)
	if err := h.svc.CancelIntent(context.Background(), cancelled); err != nil {
		t.Fatal(err)
	}
	h.publish(idle("5"))
	if in := h.intentRow(cancelled); in.Status != "cancelled" || in.Fires != 0 {
		t.Fatalf("cancelled intent: %+v", in)
	}

	wake := h.intent("visa", IntentWake, Match{Kind: KindSessionIdle}, 3, time.Hour, time.Hour)
	h.publish(idle("6"))
	claim := h.claim(InboxIntentFired)
	if claim.Item.ID != wake+":1" || claim.Item.Slug != "visa" {
		t.Fatalf("wake item = %+v", claim.Item)
	}
}

func TestInjectedNotesRideTheNextPromptOnce(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	h.intent("visa", IntentInject, Match{Kind: KindMessageReceived, Keywords: [][]string{{"embassy"}}}, 3, time.Hour, time.Hour)
	h.publish(Event{Kind: KindMessageReceived, ID: "env-1", Fields: map[string]string{"messageKind": "send", "from": "@session:home/w", "to": "@paddler:home/visa"},
		Text: "The embassy wrote back.", PrivateText: true, Scope: Scope{Paddler: "visa"}})
	for _, text := range []string{"first", "second"} {
		if _, err := sess.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	prompts := adapter.promptTexts()
	if len(prompts) != 2 || !strings.Contains(prompts[0], "The embassy wrote back.") || !strings.HasSuffix(prompts[0], "first") || strings.Contains(prompts[1], "Standing intent") {
		t.Fatalf("adapter prompts = %q", prompts)
	}
	history, err := sess.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	notesEvents := 0
	for _, ev := range history {
		if ev.Event.Kind == "user_message" && strings.Contains(string(ev.Event.Payload), "Standing intent") {
			t.Fatalf("note leaked into the transcript: %s", ev.Event.Payload)
		}
		if ev.Event.Kind == "intent_notes" {
			notesEvents++
		}
	}
	if notesEvents != 1 {
		t.Fatalf("intent_notes events = %d", notesEvents)
	}
}

func TestInboxItemPromptsPrimaryAndNoReplyIsQuiet(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	run := func(id, reply string) {
		t.Helper()
		adapter.setReply(reply)
		payload, _ := json.Marshal(Event{Kind: KindTimerFired, ID: id, Text: "check the portal", Scope: Scope{Paddler: "visa"}})
		if ok, err := h.db.AdmitPaddlerEvent(store.PaddlerInboxItem{Kind: KindTimerFired, ID: id, Slug: "visa", Payload: string(payload)}); err != nil || !ok {
			t.Fatalf("admit: %v %v", ok, err)
		}
		claim := h.claim(KindTimerFired)
		if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
			t.Fatalf("consume: retry=%v err=%v", retry, err)
		}
		h.finish(claim)
	}
	quietIdle := func() (quiet, total int) {
		history, err := sess.Log.FullHistory()
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range history {
			var p struct {
				Kind, Status string
				Quiet        bool
			}
			if json.Unmarshal(ev.Event.Payload, &p) == nil && p.Kind == "status" && p.Status == "idle" {
				total++
				if p.Quiet {
					quiet++
				}
			}
		}
		return quiet, total
	}
	run("tmr-1", "NO_REPLY")
	eventually(t, "the quiet idle status", func() bool { q, _ := quietIdle(); return q == 1 })
	if prompts := adapter.promptTexts(); len(prompts) != 1 || !strings.Contains(prompts[0], "timer_fired") || !strings.Contains(prompts[0], "check the portal") {
		t.Fatalf("prompt = %q", prompts)
	}
	run("tmr-2", "Renewed the appointment.")
	eventually(t, "the second idle status", func() bool { _, n := quietIdle(); return n == 2 })
	if q, _ := quietIdle(); q != 1 {
		t.Fatal("a turn with a real reply was marked quiet")
	}
	history, _ := sess.Log.FullHistory()
	marked := false
	for _, ev := range history {
		if ev.Event.Kind == "user_message" && strings.Contains(string(ev.Event.Payload), `"orchestration":{"source":"timer_fired","eventId":"tmr-1","lineage":{"kind":"timer","messageId":"tmr-1"}}`) {
			marked = true
		}
	}
	if !marked {
		t.Fatal("the inbox prompt's transcript entry lacks its orchestration marker")
	}
	// The turn's events reach the bus: a turn_ended for each prompt.
	h.svc.drain()
	zero := 0
	id := h.trigger(OwnerUser, TriggerSpec{Name: "after", Match: Match{Kind: KindTurnEnded, Scope: "paddler:visa"}, DebounceSec: &zero, Action: TriggerAction{Type: ActionNotify, Title: "done"}})
	run("tmr-3", "NO_REPLY")
	eventually(t, "turn_ended to match", func() bool {
		h.svc.drain()
		stats, _ := h.db.OrchestrationTriggerStats(0)
		return stats[id].Pending == 1
	})
}

func TestPublishScriptReportWakesPaddler(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("gone", "archived")
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); h.svc.Wait() }()
	if err := h.svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.PublishScriptReport(ctx, ScriptReport{RunID: "run-1", Repo: "/repos/visa", Script: "check.ts", Outcome: "succeeded_wake_requested", Wake: "paddler:visa", Handoff: "Look at the slots.\n\nAutomation handoff: {}"}); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(KindScriptReported)
	text, _, err := inboxPrompt(claim.Item)
	// Every report of one script continues one thread, so a per-thread
	// paddler works them in one session rather than one session per run.
	if claim.Item.ID != "run-1" || claim.Item.Lane != ScriptThread("/repos/visa", "check.ts", "") || err != nil || !strings.Contains(text, "Look at the slots.") || !strings.Contains(text, "script check.ts in visa reported succeeded_wake_requested") {
		t.Fatalf("item=%+v prompt=%q err=%v", claim.Item, text, err)
	}
	// Named wakes of one run arrive on threads of their own, worked together.
	if err := h.db.SetPaddlerLanes("visa", 3); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"2.3", "3.4"} {
		if err := h.svc.PublishScriptReport(ctx, ScriptReport{RunID: "run-2", Repo: "/repos/visa", Script: "check.ts", Outcome: "succeeded_wake_requested", Wake: "paddler:visa", Handoff: "Work on " + name, Thread: name}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"2.3", "3.4"} {
		claim := h.claim(KindScriptReported)
		text, _, err := inboxPrompt(claim.Item)
		if err != nil || claim.Item.Lane != ScriptThread("/repos/visa", "check.ts", name) || !strings.Contains(text, "Work on "+name) {
			t.Fatalf("named wake %s: item=%+v prompt=%q err=%v", name, claim.Item, text, err)
		}
	}
	for _, wake := range []string{"paddler:gone", "paddler:nobody"} {
		if err := h.svc.PublishScriptReport(ctx, ScriptReport{RunID: "run-" + wake, Script: "check.ts", Wake: wake}); !errors.Is(err, ErrPaddlerUnavailable) {
			t.Fatalf("wake %s: err = %v", wake, err)
		}
	}
}

func TestToolsEnforceOwnership(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	h.session("plain", "")
	call := func(op string, req toolRequest) (any, error) { return h.svc.tool(op, req) }
	if _, err := call("timer_set", toolRequest{SessionID: "plain", In: "2h", Note: "x"}); err == nil || !strings.Contains(err.Error(), "only available to sessions of a standing paddler") {
		t.Fatalf("plain session set a timer: %v", err)
	}
	for _, bad := range []toolRequest{{In: "30s", Note: "x"}, {In: "400d", Note: "x"}, {In: "2h"}, {At: "tomorrow", Note: "x"}} {
		bad.SessionID = "primary"
		if _, err := call("timer_set", bad); err == nil {
			t.Fatalf("timer_set accepted %+v", bad)
		}
	}
	view, err := call("timer_set", toolRequest{SessionID: "primary", In: "2d", Note: "check the portal"})
	if err != nil || view.(TimerView).Paddler != "visa" {
		t.Fatalf("timer_set = %+v err=%v", view, err)
	}
	other := json.RawMessage(`{"type":"wake_paddler","slug":"taxes"}`)
	match := json.RawMessage(`{"kind":"turn_ended"}`)
	if _, err := call("triggers_propose", toolRequest{SessionID: "primary", Name: "x", Match: match, Action: other}); err == nil {
		t.Fatal("a paddler proposed waking another paddler")
	}
	if _, err := call("triggers_propose", toolRequest{SessionID: "plain", Name: "x", Match: match, Action: other, Reason: "help"}); err != nil {
		t.Fatal(err)
	}
	listed, err := call("triggers_list", toolRequest{SessionID: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	triggers := listed.(map[string]any)["triggers"].([]TriggerView)
	if len(triggers) != 1 || triggers[0].Owner != OwnerUser || triggers[0].Status != TriggerProposed || triggers[0].ProposerSessionID != "plain" || triggers[0].Match.Scope != ScopeAny {
		t.Fatalf("triggers = %+v", triggers)
	}
	intent, err := call("intent_create", toolRequest{SessionID: "primary", Description: "embassy news", Match: json.RawMessage(`{"kind":"message_received","keywords":[["embassy"]]}`), Action: json.RawMessage(`"wake"`), Cooldown: "2d"})
	if err != nil {
		t.Fatal(err)
	}
	if iv := intent.(IntentView); iv.Action != IntentWake || iv.CooldownSec != 2*86400 || iv.MaxFires != defaultMaxFires || iv.Match.Scope != ScopeOwn {
		t.Fatalf("intent = %+v", iv)
	}
	if _, err := call("intent_cancel", toolRequest{SessionID: "plain", ID: intent.(IntentView).ID}); err == nil {
		t.Fatal("a non-paddler session cancelled an intent")
	}
	if _, err := call("intent_cancel", toolRequest{SessionID: "primary", ID: intent.(IntentView).ID}); err != nil {
		t.Fatal(err)
	}
}

func TestTimerSessionChoice(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	h.session("worker", "visa")
	if err := h.db.SetPaddlerThread("visa", "thr-1", "worker"); err != nil {
		t.Fatal(err)
	}
	set := func(session, in, want string) (TimerView, store.OrchTimer) {
		t.Helper()
		view, err := h.svc.tool("timer_set", toolRequest{SessionID: session, In: in, Note: "n", Session: want})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := h.db.OrchestrationTimers("visa", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == view.(TimerView).ID {
				return view.(TimerView), row
			}
		}
		t.Fatal("timer not stored")
		return TimerView{}, store.OrchTimer{}
	}
	// One session at a time: the policy decides, and a session spawned with
	// its own thread keeps its timers however late they fire.
	if view, row := set("worker", "2d", ""); view.Session != "" || row.Thread != "thr-1" || row.SetBy != "" {
		t.Fatalf("persistent paddler: view=%+v row=%+v", view, row)
	}
	if err := h.db.SetPaddlerLanes("visa", 3); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ in, want, session, thread string }{
		{"60m", "", "same", "thr-1"},
		{"61m", "", "fresh", ""},
		{"2d", "same", "same", "thr-1"},
		{"5m", "fresh", "fresh", ""},
	} {
		view, row := set("worker", c.in, c.want)
		if view.Session != c.session || row.Thread != c.thread || (row.SetBy == "worker") != (c.session == "fresh") {
			t.Errorf("in %s session %q: view=%+v row=%+v", c.in, c.want, view, row)
		}
	}
	// A primary without a thread gets one, so "same" comes back to it.
	_, row := set("primary", "5m", "")
	if held, err := h.db.PaddlerThread("visa", row.Thread); err != nil || held == nil || held.Session != "primary" {
		t.Fatalf("primary's timer thread %q = %+v err=%v", row.Thread, held, err)
	}
	if _, err := h.svc.tool("timer_set", toolRequest{SessionID: "worker", In: "5m", Note: "n", Session: "new"}); err == nil {
		t.Fatal("timer_set accepted an unknown session choice")
	}
	_, row = set("worker", "2d", "")
	h.svc.fireTimer(row, h.clock.Now())
	claim := h.claim(KindTimerFired)
	text, _, err := inboxPrompt(claim.Item)
	if err != nil || claim.Item.Lane == "thr-1" || !strings.Contains(text, "Session worker set this timer") {
		t.Fatalf("lane=%q prompt=%q err=%v", claim.Item.Lane, text, err)
	}
}

func TestResolveTriggerApprovesEditedSpec(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	out, err := h.svc.tool("triggers_propose", toolRequest{SessionID: "primary", Name: "self", Match: json.RawMessage(`{"kind":"turn_ended"}`), Action: json.RawMessage(`{"type":"wake_paddler","slug":"visa"}`)})
	if err != nil {
		t.Fatal(err)
	}
	id := out.(map[string]any)["triggerId"].(string)
	edited := TriggerSpec{Name: "retargeted", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionWakePaddler, Slug: "taxes"}}
	if err := h.svc.ResolveTrigger(context.Background(), id, true, &edited); err != nil {
		t.Fatal(err)
	}
	row := h.triggerRow(id)
	if row.Status != TriggerActive || row.Name != "retargeted" || !strings.Contains(row.Spec, `"slug":"taxes"`) || row.Owner != "visa" {
		t.Fatalf("approved trigger = %+v", row)
	}
	if err := h.svc.ResolveTrigger(context.Background(), id, false, nil); err == nil {
		t.Fatal("resolved an already approved trigger")
	}
}

func TestTriggerReplacement(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("taxes", "active")
	h.session("primary", "visa")
	zero := 0
	target := h.trigger("visa", TriggerSpec{Name: "turns", Match: Match{Kind: KindTurnEnded}, DebounceSec: &zero,
		Action: TriggerAction{Type: ActionWakePaddler, Slug: "visa", Prompt: "old"}})
	h.publish(turnEnded("primary", "p1", "visa"))
	h.svc.tick()
	h.claim(InboxTriggerFired)
	if err := h.svc.TriggerAction(context.Background(), target, "pause"); err != nil {
		t.Fatal(err)
	}
	propose := func(replaces, prompt string) (string, error) {
		out, err := h.svc.tool("triggers_propose", toolRequest{SessionID: "primary", Name: "turns v2", Replaces: replaces,
			Match: json.RawMessage(`{"kind":"turn_ended"}`), Action: json.RawMessage(`{"type":"wake_paddler","slug":"visa","prompt":"` + prompt + `"}`)})
		if err != nil {
			return "", err
		}
		return out.(map[string]any)["triggerId"].(string), nil
	}

	other := h.trigger("taxes", TriggerSpec{Name: "theirs", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionWakePaddler, Slug: "taxes"}})
	pending, err := propose("", "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.ReplaceDeclaredWake("visa", []store.OrchTrigger{{ID: "trg-declared", Name: "declared", Spec: h.triggerRow(target).Spec, DebounceSec: 30, MaxPerHour: 6}}, nil); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"another owner's": other, "a missing": "trg-missing", "a proposed": pending, "a declared": "trg-declared"} {
		if _, err := propose(id, "x"); err == nil || !strings.Contains(err.Error(), "replaces:") {
			t.Fatalf("replacing %s trigger: err = %v", name, err)
		}
	}

	firstID, err := propose(target, "first")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := propose(target, "second")
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := h.db.OrchestrationTrigger(firstID); row != nil {
		t.Fatalf("a newer replacement left the older one pending: %+v", row)
	}
	if err := h.svc.ResolveTrigger(context.Background(), secondID, false, nil); err != nil {
		t.Fatal(err)
	}
	if row := h.triggerRow(target); row.Name != "turns" || !strings.Contains(row.Spec, `"prompt":"old"`) {
		t.Fatalf("denial changed the target: %+v", row)
	}

	thirdID, err := propose(target, "new")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ResolveTrigger(context.Background(), thirdID, true, nil); err != nil {
		t.Fatal(err)
	}
	row := h.triggerRow(target)
	if row.Name != "turns v2" || !strings.Contains(row.Spec, `"prompt":"new"`) || row.Status != TriggerPaused || row.Fires != 1 || row.DebounceSec != DefaultDebounceSec {
		t.Fatalf("replaced trigger = %+v", row)
	}
	if gone, _ := h.db.OrchestrationTrigger(thirdID); gone != nil {
		t.Fatalf("approved replacement left its proposal row: %+v", gone)
	}
	events := h.queued(KindProposalDecided)
	if last := events[len(events)-1]; last.Fields["replaces"] != target || last.Fields["outcome"] != "approved" {
		t.Fatalf("proposal_decided = %+v", last)
	}

	// The target is deleted while a replacement waits: approval fails and
	// the proposal stays pending for a denial.
	fourthID, err := propose(target, "newer")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.TriggerAction(context.Background(), target, "delete"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ResolveTrigger(context.Background(), fourthID, true, nil); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("approving a replacement of a deleted trigger: err = %v", err)
	}
	if row := h.triggerRow(fourthID); row.Status != TriggerProposed {
		t.Fatalf("failed approval changed the proposal: %+v", row)
	}
	if err := h.svc.ResolveTrigger(context.Background(), fourthID, false, nil); err != nil {
		t.Fatal(err)
	}
}

// queued builds the publications waiting for the service goroutine and
// returns the events of kind.
func (h *harness) queued(kind string) []Event {
	h.svc.mu.Lock()
	pending := append([]publication(nil), h.svc.queue...)
	h.svc.mu.Unlock()
	var out []Event
	for _, p := range pending {
		if ev, ok := p.build(); ok && ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func TestTriggerProposalDecisionsReachTheProposer(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	propose := func(name string) string {
		out, err := h.svc.tool("triggers_propose", toolRequest{SessionID: "primary", Name: name, Match: json.RawMessage(`{"kind":"turn_ended"}`), Action: json.RawMessage(`{"type":"wake_paddler","slug":"visa"}`)})
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)["triggerId"].(string)
	}
	approved, denied := propose("keep"), propose("drop")
	approvedIntent := h.intent("visa", IntentInject, Match{Kind: KindProposalDecided, Fields: map[string]string{"proposalId": approved}}, 1, 0, time.Hour)
	deniedIntent := h.intent("visa", IntentInject, Match{Kind: KindProposalDecided, Fields: map[string]string{"proposalId": denied, "outcome": "denied"}}, 1, 0, time.Hour)
	if err := h.svc.ResolveTrigger(context.Background(), approved, true, &TriggerSpec{Name: "kept", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionWakePaddler, Slug: "visa"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ResolveTrigger(context.Background(), denied, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ResolveTrigger(context.Background(), denied, false, nil); err == nil {
		t.Fatal("resolved a trigger proposal twice")
	}
	events := h.queued(KindProposalDecided)
	if len(events) != 2 {
		t.Fatalf("proposal_decided events = %+v", events)
	}
	want := []map[string]string{
		{"proposal": "trigger", "proposalId": approved, "name": "kept", "outcome": "approved", "proposerSession": "primary", "proposerPaddler": "visa"},
		{"proposal": "trigger", "proposalId": denied, "name": "drop", "outcome": "denied", "proposerSession": "primary", "proposerPaddler": "visa"},
	}
	for i, ev := range events {
		if ev.ID != "proposal:"+want[i]["proposalId"] || ev.Scope != (Scope{SessionID: "primary", Paddler: "visa"}) {
			t.Fatalf("event %d = %+v", i, ev)
		}
		for k, v := range want[i] {
			if ev.Fields[k] != v {
				t.Fatalf("event %d field %s = %q, want %q", i, k, ev.Fields[k], v)
			}
		}
	}
	h.svc.drain()
	for _, id := range []string{approvedIntent, deniedIntent} {
		if in := h.intentRow(id); in.Fires != 1 || in.Status != "done" {
			t.Fatalf("intent %s = %+v", id, in)
		}
	}
	notes, err := h.db.TakeOrchestrationNotes("visa")
	if err != nil || len(notes) != 2 || !strings.Contains(notes[0].Text, `trigger proposal "kept" (`+approved+`) approved`) {
		t.Fatalf("notes = %+v err=%v", notes, err)
	}
}

func TestTurnVerdictReachesOnlyMatchesOnIt(t *testing.T) {
	h := newHarness(t)
	h.paddler("dev", "active")
	sess, _ := h.session("s1", "")
	h.svc.Watch(sess)
	spec := func(name string, fields map[string]string) TriggerSpec {
		return TriggerSpec{Name: name, Match: Match{Kind: KindTurnEnded, Scope: ScopeAny, Fields: fields}, Action: TriggerAction{Type: ActionWakePaddler, Slug: "dev"}}
	}
	every := h.trigger("dev", spec("every", nil))
	needs := h.trigger("dev", spec("needs", map[string]string{"needsUser": "true"}))
	receipt, err := sess.EnqueuePrompt(t.Context(), []agentadapter.PromptBlock{{Type: "text", Text: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	pending := func(id string) (summaries, chain []string) {
		t.Helper()
		_, err := h.db.FireOrchestrationTrigger(id, h.clock.Now().UnixMilli(), 20, 0, func(f *store.OrchTriggerFire) *store.PaddlerInboxItem {
			summaries, chain = f.Summaries, fireChain(f)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return summaries, chain
	}
	eventually(t, "the turn to end", func() bool { h.svc.drain(); return len(h.svc.endedTurns["s1"]) == 1 })
	if got, _ := pending(every); len(got) != 1 {
		t.Fatalf("plain trigger got %q", got)
	}
	if got, _ := pending(needs); len(got) != 0 {
		t.Fatalf("needsUser trigger fired before the verdict: %q", got)
	}
	h.svc.TurnJudged("s1", "unknown", true)
	h.svc.TurnJudged("s1", receipt.ID, false)
	h.svc.drain()
	if got, _ := pending(needs); len(got) != 0 {
		t.Fatalf("needsUser trigger fired on another verdict: %q", got)
	}
	h.svc.TurnJudged("s1", receipt.ID, true)
	h.svc.TurnJudged("s1", receipt.ID, true)
	h.svc.drain()
	if got, chain := pending(needs); len(got) != 1 || !strings.Contains(got[0], "needs the user") || !slices.Contains(chain, needs) {
		t.Fatalf("needsUser trigger got %q, chain %v", got, chain)
	}
	if got, _ := pending(every); len(got) != 0 {
		t.Fatalf("the verdict fired a trigger that does not ask for it: %q", got)
	}
	// A trigger must not match the verdict on a turn it started.
	next, err := sess.EnqueuePrompt(t.Context(), []agentadapter.PromptBlock{{Type: "text", Text: "again"}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second turn to end", func() bool { h.svc.drain(); return len(h.svc.endedTurns["s1"]) == 2 })
	h.svc.endedTurns["s1"][1].Chain = []string{needs}
	h.svc.TurnJudged("s1", next.ID, true)
	h.svc.drain()
	if got, _ := pending(needs); len(got) != 0 {
		t.Fatalf("a trigger matched its own turn: %q", got)
	}
}

func TestRateLimitPublishesOncePerIncident(t *testing.T) {
	h := newHarness(t)
	log, err := eventlog.New("limited", h.db, 16)
	if err != nil {
		t.Fatal(err)
	}
	a := newFakeAdapter()
	sess, err := session.New("limited", "limited-name", agentadapter.Spec{Harness: "claude", Workspace: workspace.Workspace{Repo: "/repos/limited"}}, a, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Dispose(context.Background()) })
	h.sessions.mu.Lock()
	h.sessions.sessions[sess.ID] = sess
	h.sessions.mu.Unlock()
	h.svc.Watch(sess)
	a.events <- event(map[string]any{"kind": "message_chunk", "text": "You've hit your session limit · resets 3pm (UTC)"})
	eventually(t, "the rate limit to publish", func() bool { return len(h.queued(KindRateLimited)) == 1 })
	ev := h.queued(KindRateLimited)[0]
	logged, ok, err := log.LatestOfKind("rate_limit")
	if err != nil || !ok {
		t.Fatalf("rate_limit event: ok=%v err=%v", ok, err)
	}
	var state struct {
		ID      string
		ResetAt int64
	}
	if err := json.Unmarshal(logged.Event.Payload, &state); err != nil {
		t.Fatal(err)
	}
	reset := time.UnixMilli(state.ResetAt).UTC()
	if ev.ID != "limited:ratelimit:"+state.ID || ev.Fields["harness"] != "claude" || ev.Fields["resetAt"] != reset.Format(time.RFC3339) ||
		reset.Hour() != 15 || ev.Fields["autoContinue"] != "false" || ev.Fields["sessionId"] != "limited" || ev.Scope.SessionID != "limited" {
		t.Fatalf("rate_limited = %+v", ev)
	}

	// Later states of the same incident publish nothing, also to a watch
	// started after a restart.
	if err := sess.SetRateLimitAutoContinue(true, ""); err != nil {
		t.Fatal(err)
	}
	h.svc.Watch(sess)
	if err := sess.SetRateLimitAutoContinue(false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "go on"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the manual prompt to supersede the limit", func() bool {
		logged, _, _ := log.LatestOfKind("rate_limit")
		return strings.Contains(string(logged.Event.Payload), `"superseded"`)
	})
	if got := h.queued(KindRateLimited); len(got) != 1 {
		t.Fatalf("rate_limited events = %+v", got)
	}
}
