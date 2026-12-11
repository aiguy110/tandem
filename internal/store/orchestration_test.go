package store

import (
	"errors"
	"testing"
	"time"
)

func TestJournalOrchestrationEventIsIdempotentAndBoundsNotes(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	registerInboxPaddler(t, s, "alpha", "active")
	if err := s.AddOrchestrationIntent(OrchIntent{ID: "int-1", Slug: "alpha", Description: "d", Match: "{}", Action: "inject", MaxFires: 20, ExpiresAt: now.Add(time.Hour).UnixMilli()}, 50); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		id := string(rune('a' + i))
		j := OrchJournal{Kind: "session_idle", ID: id, Payload: "{}", Inbox: []string{"alpha"}, Intents: []OrchIntentMatch{{IntentID: "int-1", Note: "note " + id}}, NoteLimit: 10}
		result, err := s.JournalOrchestrationEvent(j)
		if err != nil || !result.Inserted || result.Admitted != 1 || len(result.FiredIntents) != 1 {
			t.Fatalf("journal %s: %+v err=%v", id, result, err)
		}
		if again, err := s.JournalOrchestrationEvent(j); err != nil || again.Inserted {
			t.Fatalf("re-journal %s: %+v err=%v", id, again, err)
		}
	}
	notes, err := s.TakeOrchestrationNotes("alpha")
	if err != nil || len(notes) != 10 || notes[0].Text != "note c" || notes[9].Text != "note l" {
		t.Fatalf("notes = %+v err=%v", notes, err)
	}
	if again, _ := s.TakeOrchestrationNotes("alpha"); len(again) != 0 {
		t.Fatalf("notes were not consumed: %+v", again)
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Pending: 12})
}

func TestAdmitPaddlerEvent(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "paused")
	registerInboxPaddler(t, s, "gone", "archived")
	item := PaddlerInboxItem{ID: "tmr-1", Slug: "alpha", Kind: "timer_fired", Payload: "{}"}
	if ok, err := s.AdmitPaddlerEvent(item); err != nil || !ok {
		t.Fatalf("admit: %v %v", ok, err)
	}
	if ok, err := s.AdmitPaddlerEvent(item); err != nil || ok {
		t.Fatalf("duplicate admit: %v %v", ok, err)
	}
	item.Slug, item.ID = "gone", "tmr-2"
	if _, err := s.AdmitPaddlerEvent(item); !errors.Is(err, ErrPaddlerInboxGone) {
		t.Fatalf("archived admit err = %v", err)
	}
	item.Kind = "message_received"
	if _, err := s.AdmitPaddlerEvent(item); err == nil {
		t.Fatal("admitted a message without its receipt")
	}
	checkInboxSummary(t, s, "alpha", PaddlerInboxSummary{Pending: 1})
}

func TestTimerLimitAndPrune(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	registerInboxPaddler(t, s, "alpha", "active")
	for _, id := range []string{"t1", "t2"} {
		if err := s.AddOrchestrationTimer(OrchTimer{ID: id, Slug: "alpha", Note: "n", FireAt: now.UnixMilli()}, 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddOrchestrationTimer(OrchTimer{ID: "t3", Slug: "alpha", Note: "n", FireAt: now.UnixMilli()}, 2); !errors.Is(err, ErrOrchestrationLimit) {
		t.Fatalf("limit err = %v", err)
	}
	if ok, err := s.CancelOrchestrationTimer("t1", "other", now.UnixMilli()); err != nil || ok {
		t.Fatalf("another paddler cancelled a timer: %v %v", ok, err)
	}
	if ok, err := s.CancelOrchestrationTimer("t1", "alpha", now.UnixMilli()); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	if err := s.PruneAgentMsgInbound(now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	timers, err := s.OrchestrationTimers("alpha", 0)
	if err != nil || len(timers) != 1 || timers[0].ID != "t2" {
		t.Fatalf("after prune: %+v err=%v", timers, err)
	}
}
