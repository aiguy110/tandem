package store

import (
	"errors"
	"testing"
	"time"
)

func registerInboxPaddler(t *testing.T, s *Store, slug, status string) {
	t.Helper()
	if err := s.UpsertPaddler(Paddler{Slug: slug, Home: "/" + slug, Status: status}); err != nil {
		t.Fatal(err)
	}
}

func inboxMessage(id, slug string) (PaddlerInboxItem, AgentMsgInbound) {
	return PaddlerInboxItem{ID: id, Slug: slug, Kind: "message_received", Payload: `{"body":"message"}`},
		AgentMsgInbound{ID: id, ToSession: "paddler:" + slug, FromHost: "home", FromAgent: "peer", LinkID: "link", Kind: "ask", Status: "queued"}
}

func admitInboxMessage(t *testing.T, s *Store, id, slug string) {
	t.Helper()
	item, inbound := inboxMessage(id, slug)
	if inserted, err := s.AdmitPaddlerMessage(item, inbound, nil, "", 0, "", "", false); err != nil || !inserted {
		t.Fatalf("admit %s: inserted=%v err=%v", id, inserted, err)
	}
}

func claimInboxMessage(t *testing.T, s *Store, id string) *PaddlerInboxClaim {
	t.Helper()
	claim, err := s.ClaimPaddlerInbox(t.Context())
	if err != nil || (id == "" && claim != nil) || (id != "" && (claim == nil || claim.Item.ID != id)) {
		t.Fatalf("claim: got %+v, err=%v; want %q", claim, err, id)
	}
	return claim
}

func checkInboxSummary(t *testing.T, s *Store, slug string, want PaddlerInboxSummary) {
	t.Helper()
	counts, err := s.PaddlerInboxCounts()
	if err != nil || counts[slug] != want {
		t.Fatalf("inbox summary: got %v, err=%v; want %+v for %q", counts, err, want, slug)
	}
}

func finishInboxMessage(t *testing.T, s *Store, claim *PaddlerInboxClaim, deliveryErr error, retry bool, retryAt time.Time, want string) {
	t.Helper()
	outcome, err := s.FinishPaddlerInbox(t.Context(), claim, deliveryErr, retry, retryAt)
	if outcome != want || err != nil {
		t.Fatalf("finish %s: got %q, err=%v; want %q", claim.Item.ID, outcome, err, want)
	}
}

func TestPaddlerInboxAdmission(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	registerInboxPaddler(t, s, "alpha", "paused")
	item, inbound := inboxMessage("event", "alpha")
	for id, agent := range map[string]string{"explicit": inbound.FromAgent, "implicit": inbound.FromAgent, "unrelated": "other"} {
		r := AgentMsgRequest{RequestID: id, Session: inbound.ToSession, ToHost: inbound.FromHost, ToAgent: agent, CreatedAt: now.UnixMilli(), Deadline: now.Add(time.Hour).UnixMilli()}
		if err := s.AddAgentMsgRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	ob := AgentMsgObligation{RequestID: "ask", MessageID: item.ID, Session: inbound.ToSession, ArmedPrompt: "not-yet", CreatedAt: now.UnixMilli()}
	if inserted, err := s.AdmitPaddlerMessage(item, inbound, &ob, "thread", 2, "explicit", "declined", true); err != nil || !inserted {
		t.Fatalf("admit: inserted=%v err=%v", inserted, err)
	}
	changed := item
	changed.Payload = `{"body":"different"}`
	if inserted, err := s.AdmitPaddlerMessage(changed, inbound, &ob, "thread", 99, "unrelated", "gone", true); err != nil || inserted {
		t.Fatalf("duplicate: inserted=%v err=%v", inserted, err)
	}
	// A conflicting ask ID rolls back the inbound budget charge, journal and queue.
	other, secondInbound := inboxMessage("event2", "alpha")
	if inserted, err := s.AdmitPaddlerMessage(other, secondInbound, &ob, "thread", 99, "unrelated", "gone", false); err == nil || inserted {
		t.Fatalf("conflicting obligation: inserted=%v err=%v", inserted, err)
	}
	if prior, err := s.AgentMsgInbound(other.ID); err != nil || prior != nil {
		t.Fatalf("failed admission left inbound receipt: %+v, %v", prior, err)
	}
	if got, err := s.AgentMsgInboundSince(inbound.LinkID, now.Add(-time.Hour).UnixMilli()); err != nil || got != 1 {
		t.Fatalf("budget record count=%d, err=%v; want 1", got, err)
	}
	if hop, found, err := s.AgentMsgThreadHop(inbound.ToSession, "thread"); err != nil || !found || hop != 2 {
		t.Fatalf("thread hop=%d, found=%v, err=%v; want 2", hop, found, err)
	}
	for id, want := range map[string]string{"explicit": "declined", "implicit": "replied", "unrelated": "open"} {
		if req, err := s.AgentMsgRequest(id); err != nil || req == nil || req.Status != want {
			t.Fatalf("request %s: %+v, err=%v; want %s", id, req, err, want)
		}
	}
	if got, err := s.AgentMsgObligation(ob.RequestID); err != nil || got == nil || got.Status != "pending" || got.ArmedPrompt != "" {
		t.Fatalf("pending ask=%+v, err=%v", got, err)
	}
	if open, err := s.OpenAgentMsgObligations(inbound.ToSession); err != nil || len(open) != 0 {
		t.Fatalf("pending ask leaked into open: %+v, %v", open, err)
	}
	checkInboxSummary(t, s, item.Slug, PaddlerInboxSummary{Pending: 1})
	claimInboxMessage(t, s, "")
	if err := s.SetPaddlerStatus(item.Slug, "active"); err != nil {
		t.Fatal(err)
	}
	if got := claimInboxMessage(t, s, item.ID).Item; got.Payload != item.Payload {
		t.Fatalf("replayed payload: got %q; want %q", got.Payload, item.Payload)
	}
	if err := s.ArmPaddlerInboxAsk(ob.RequestID, item.ID, "prompt"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AgentMsgObligation(ob.RequestID); err != nil || got == nil || got.Status != "open" || got.ArmedPrompt != "prompt" {
		t.Fatalf("armed ask=%+v, err=%v", got, err)
	}
	admitInboxMessage(t, s, other.ID, other.Slug) // no ghost journal entry from the failed transaction
}

func TestPaddlerInboxRecoveryAndRetention(t *testing.T) {
	s, path := openTestStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	registerInboxPaddler(t, s, "alpha", "active")
	admitInboxMessage(t, s, "first", "alpha")
	first := claimInboxMessage(t, s, "first")
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Delivering: 1})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now = now.Add(8 * 24 * time.Hour)
	s.now = func() time.Time { return now }
	if err := s.PruneAgentMsgInbound(now.Add(-7 * 24 * time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	item, inbound := inboxMessage("first", "alpha")
	if inserted, err := s.AdmitPaddlerMessage(item, inbound, nil, "", 0, "", "", false); err != nil || inserted {
		t.Fatalf("pruning forgot old pending event: inserted=%v err=%v", inserted, err)
	}
	if n, err := s.RecoverPaddlerInbox(t.Context()); err != nil || n != 1 {
		t.Fatalf("recover: claims=%d err=%v; want 1", n, err)
	}
	replay := claimInboxMessage(t, s, "first")
	if replay.Item != first.Item {
		t.Fatalf("interrupted attempt changed replay: got %+v; want %+v", replay.Item, first.Item)
	}
	finishInboxMessage(t, s, replay, errors.New("denied"), false, time.Time{}, "failed")
	if err := s.PruneAgentMsgInbound(now.Add(-7 * 24 * time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if prior, err := s.AgentMsgInbound(item.ID); err != nil || prior == nil || prior.Status != "queued" {
		t.Fatalf("recently finished dedupe receipt=%+v, err=%v", prior, err)
	}
	now = now.Add(8 * 24 * time.Hour)
	if err := s.PruneAgentMsgInbound(now.Add(-7 * 24 * time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if prior, err := s.AgentMsgInbound(item.ID); err != nil || prior != nil {
		t.Fatalf("expired receipt kept: %+v, err=%v", prior, err)
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{}) // a failure expires with its item
	admitInboxMessage(t, s, item.ID, item.Slug)
	claimInboxMessage(t, s, item.ID)
}

func TestPaddlerInboxRetryPauseAndArchive(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	registerInboxPaddler(t, s, "alpha", "active")
	registerInboxPaddler(t, s, "beta", "active")
	admitInboxMessage(t, s, "head", "alpha")
	admitInboxMessage(t, s, "tail", "alpha")
	admitInboxMessage(t, s, "other", "beta")
	head := claimInboxMessage(t, s, "head")
	denied := errors.New("denied")
	retryAt := now.Add(time.Second)
	finishInboxMessage(t, s, head, denied, true, retryAt, "retry")
	other := claimInboxMessage(t, s, "other")
	finishInboxMessage(t, s, other, nil, false, time.Time{}, "done")
	claimInboxMessage(t, s, "")
	if got, err := s.NextPaddlerInboxReadyAt(t.Context()); err != nil || !got.Equal(retryAt) {
		t.Fatalf("next retry=%s err=%v; want %s", got, err, retryAt)
	}
	now = retryAt
	head = claimInboxMessage(t, s, "head")
	if head.Item.Attempts != 2 {
		t.Fatalf("retry was attempt %d; want 2", head.Item.Attempts)
	}
	if err := s.SetPaddlerStatus("alpha", "paused"); err != nil {
		t.Fatal(err)
	}
	if live, err := s.PaddlerInboxClaimed(head.Item); err != nil || live {
		t.Fatalf("paused claim valid=%v, err=%v", live, err)
	}
	finishInboxMessage(t, s, head, denied, true, time.Time{}, "paused")
	claimInboxMessage(t, s, "")
	if err := s.SetPaddlerStatus("alpha", "active"); err != nil {
		t.Fatal(err)
	}
	head = claimInboxMessage(t, s, "head")
	if head.Item.Attempts != 2 {
		t.Fatalf("pause spent a retry: attempt=%d want 2", head.Item.Attempts)
	}
	finishInboxMessage(t, s, head, denied, false, time.Time{}, "failed")
	tail := claimInboxMessage(t, s, "tail")
	item, inbound := inboxMessage("ask", "alpha")
	ob := AgentMsgObligation{RequestID: "ask", MessageID: item.ID, Session: inbound.ToSession}
	if inserted, err := s.AdmitPaddlerMessage(item, inbound, &ob, "", 0, "", "", false); err != nil || !inserted {
		t.Fatalf("admit queued ask: inserted=%v err=%v", inserted, err)
	}
	if err := s.SetPaddlerStatus("alpha", "archived"); err != nil {
		t.Fatal(err)
	}
	blocked, inbound := inboxMessage("blocked", "alpha")
	if inserted, err := s.AdmitPaddlerMessage(blocked, inbound, nil, "", 0, "", "", false); !errors.Is(err, ErrPaddlerInboxGone) || inserted {
		t.Fatalf("archived admission: inserted=%v err=%v", inserted, err)
	}
	if got, err := s.AgentMsgObligation(ob.RequestID); err != nil || got == nil || got.Status != "closed" {
		t.Fatalf("discarded ask obligation=%+v, err=%v", got, err)
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Failed: 1})
	registerInboxPaddler(t, s, "alpha", "active")
	if live, err := s.PaddlerInboxClaimed(tail.Item); err != nil || live {
		t.Fatalf("archived claim survived re-registration: valid=%v err=%v", live, err)
	}
	admitInboxMessage(t, s, "replacement", "alpha")
	claimInboxMessage(t, s, "") // previous worker still owns the paddler's slot
	finishInboxMessage(t, s, tail, denied, true, now, "discarded")
	finishInboxMessage(t, s, claimInboxMessage(t, s, "replacement"), nil, false, time.Time{}, "done")
	claimInboxMessage(t, s, "")
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Failed: 1})
}

func TestPaddlerInboxFailureAcknowledgement(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "active")
	denied := errors.New("denied")
	fire := func(id, timerID string) {
		t.Helper()
		item := PaddlerInboxItem{ID: id, Slug: "alpha", Kind: "timer_fired", Payload: `{"kind":"timer_fired","fields":{"paddler":"alpha","timerId":"` + timerID + `"}}`}
		if inserted, err := s.AdmitPaddlerEvent(item); err != nil || !inserted {
			t.Fatalf("admit %s: inserted=%v err=%v", id, inserted, err)
		}
	}
	fire("morning-1", "schedule:morning")
	finishInboxMessage(t, s, claimInboxMessage(t, s, "morning-1"), denied, false, time.Time{}, "failed")
	fire("evening-1", "schedule:evening")
	finishInboxMessage(t, s, claimInboxMessage(t, s, "evening-1"), denied, false, time.Time{}, "failed")
	admitInboxMessage(t, s, "msg-1", "alpha")
	finishInboxMessage(t, s, claimInboxMessage(t, s, "msg-1"), denied, false, time.Time{}, "failed")
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Failed: 3})

	// A later run of the same schedule supersedes only that schedule's failures.
	fire("morning-2", "schedule:morning")
	finishInboxMessage(t, s, claimInboxMessage(t, s, "morning-2"), nil, false, time.Time{}, "done")
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Failed: 2})

	if n, err := s.AcknowledgePaddlerInboxFailures(t.Context(), "alpha", "message_received", "msg-1"); err != nil || n != 1 {
		t.Fatalf("dismiss one: n=%d err=%v", n, err)
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Failed: 1})
	if n, err := s.AcknowledgePaddlerInboxFailures(t.Context(), "alpha", "", ""); err != nil || n != 1 {
		t.Fatalf("dismiss all: n=%d err=%v", n, err)
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{})
	entries, err := s.PaddlerInboxEntries(t.Context(), "alpha", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if (e.State == "failed") != (e.AcknowledgedAt != 0) {
			t.Fatalf("entry %s state=%s acknowledgedAt=%d", e.ID, e.State, e.AcknowledgedAt)
		}
	}
}

func TestPaddlerInboxLanes(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "active")
	admit := func(id, thread string) {
		t.Helper()
		item, inbound := inboxMessage(id, "alpha")
		if inserted, err := s.AdmitPaddlerMessage(item, inbound, nil, thread, 1, "", "", false); err != nil || !inserted {
			t.Fatalf("admit %s: inserted=%v err=%v", id, inserted, err)
		}
	}
	admit("a1", "thread-a")
	admit("a2", "thread-a")
	admit("b1", "thread-b")
	admit("c1", "")

	// One lane: the paddler works its whole inbox in order.
	a1 := claimInboxMessage(t, s, "a1")
	if a1.Item.Lane != "thread-a" {
		t.Fatalf("lane = %q, want thread-a", a1.Item.Lane)
	}
	claimInboxMessage(t, s, "")
	finishInboxMessage(t, s, a1, nil, false, time.Time{}, "done")

	// Two lanes: other threads run alongside, a thread stays serial, and
	// threadless work gets a lane of its own once one is free.
	if err := s.SetPaddlerLanes("alpha", 2); err != nil {
		t.Fatal(err)
	}
	a2 := claimInboxMessage(t, s, "a2")
	b1 := claimInboxMessage(t, s, "b1")
	claimInboxMessage(t, s, "")
	finishInboxMessage(t, s, b1, nil, false, time.Time{}, "done")
	if c1 := claimInboxMessage(t, s, "c1"); c1.Item.Lane != "event:c1" {
		t.Fatalf("threadless lane = %q, want event:c1", c1.Item.Lane)
	}
	finishInboxMessage(t, s, a2, nil, false, time.Time{}, "done")
	claimInboxMessage(t, s, "")
}

func TestTimerContinuesItsThread(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "active")
	for id, thread := range map[string]string{"tmr-thread": "thread-a", "tmr-fresh": ""} {
		if err := s.AddOrchestrationTimer(OrchTimer{ID: id, Slug: "alpha", Note: "n", FireAt: 1, CreatedAt: 1, Status: "armed", Thread: thread}, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := s.JournalOrchestrationEvent(OrchJournal{Kind: "timer_fired", ID: id, Payload: `{}`, Inbox: []string{"alpha"}, FireTimer: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetPaddlerLanes("alpha", 3); err != nil {
		t.Fatal(err)
	}
	lanes := map[string]string{}
	for range 2 {
		c, err := s.ClaimPaddlerInbox(t.Context())
		if err != nil || c == nil {
			t.Fatalf("claim: %+v err=%v", c, err)
		}
		lanes[c.Item.ID] = c.Item.Lane
	}
	if lanes["tmr-thread"] != "thread-a" || lanes["tmr-fresh"] != "event:tmr-fresh" {
		t.Fatalf("lanes = %v", lanes)
	}
}
