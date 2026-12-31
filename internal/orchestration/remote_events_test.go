package orchestration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// subscribeTo makes h read the event logs of the given hosts, by node ID.
func (h *harness) subscribeTo(hosts map[string]*harness) {
	h.svc.opts.MatchHost = func(selector string) (string, bool, error) {
		if selector == "me" {
			return "me", true, nil
		}
		if hosts[selector] == nil {
			return "", false, errors.New("unknown host")
		}
		return selector, false, nil
	}
	h.svc.opts.RemoteHosts = func() []RemoteHost {
		var out []RemoteHost
		for id := range hosts {
			out = append(out, RemoteHost{ID: id, Name: strings.ToUpper(id)})
		}
		return out
	}
	h.svc.opts.ReadRemoteEvents = func(_ context.Context, id string, after *store.EventCursor, kinds []string) (EventPage, error) {
		return hosts[id].svc.ReadEvents(after, kinds)
	}
}

func (h *harness) catchUp(id string) {
	h.t.Helper()
	if err := h.svc.catchUp(context.Background(), RemoteHost{ID: id, Name: strings.ToUpper(id)}); err != nil {
		h.t.Fatal(err)
	}
}

func TestScriptsReceiveEventsOfOtherHosts(t *testing.T) {
	h, work := newHarness(t), newHarness(t)
	h.subscribeTo(map[string]*harness{"work": work})
	h.subscribe("every", "paddler:dev", Match{Kind: KindTurnEnded, Host: "ANY"})
	h.subscribe("work-only", "", Match{Kind: KindTurnEnded, Host: "work", Scope: "paddler:ops"})
	h.subscribe("here", "", Match{Kind: KindTurnEnded})
	h.subscribe("me", "", Match{Kind: KindTurnEnded, Host: "me"})

	// Reading starts at the end of the log.
	work.publish(turnEnded("s0", "p0", ""))
	h.catchUp("work")
	if got := h.received("every"); len(got) != 0 {
		t.Fatalf("got %+v from before the subscription", got)
	}

	// Both hosts can have a turn with the same IDs.
	work.publish(turnEnded("s1", "p1", "ops"))
	h.publish(turnEnded("s1", "p1", "ops"))
	caused := turnEnded("s1", "p2", "ops")
	caused.Chain = []string{"every"}
	work.publish(caused)
	work.publish(Event{Kind: KindSessionIdle, ID: "idle", Scope: Scope{SessionID: "s1"}})
	h.catchUp("work")
	h.catchUp("work")
	every := h.received("every")
	if len(every) != 2 || every[0].Host != "" || every[1].Host != "work" || every[1].HostName != "WORK" || every[1].ID != "s1:p1" {
		t.Fatalf("every host's script got %+v, want one turn of each host and none it caused", every)
	}
	got := h.received("work-only")
	got = append(got, h.received("work-only")...) // the caused turn is a batch of its own
	if len(got) != 2 || got[0].Host != "work" || got[1].Host != "work" {
		t.Fatalf("the work host's script got %+v, want its two turns", got)
	}
	for _, id := range []string{"here", "me"} {
		if got := h.received(id); len(got) != 1 || got[0].Host != "" {
			t.Fatalf("%s got %+v, want this host's turn", id, got)
		}
	}
}

func TestEventCatchUpAcrossPagesPruningAndReset(t *testing.T) {
	h, work := newHarness(t), newHarness(t)
	hosts := map[string]*harness{"work": work}
	h.subscribeTo(hosts)
	h.subscribe("job", "", Match{Kind: KindTurnEnded, Host: HostAny})
	h.catchUp("work")
	all := func() (events []ScriptEvent) {
		for {
			batch := h.received("job")
			if len(batch) == 0 {
				return events
			}
			events = append(events, batch...)
		}
	}
	for i := range eventPageLimit + 20 {
		work.publish(turnEnded("s1", string(rune('a'+i)), ""))
	}
	h.catchUp("work")
	if got := all(); len(got) != eventPageLimit+20 {
		t.Fatalf("got %d events, want every one across two pages", len(got))
	}

	// The log no longer reaches back to the last read, but still has one.
	for _, id := range []string{"x1", "x2", "x3"} {
		work.publish(turnEnded("s2", id, ""))
	}
	if n, err := work.db.PruneEventLog(0, 1); err != nil || n != eventPageLimit+22 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	h.catchUp("work")
	got := all()
	if len(got) != 2 || got[0].Kind != KindEventsMissed || got[0].Host != "work" || got[1].ID != "s2:x3" {
		t.Fatalf("after a gap got %+v, want events_missed and the turn still logged", got)
	}
	// Even an emptied log keeps its position.
	if _, err := work.db.PruneEventLog(time.Now().Add(time.Hour).UnixMilli(), 10); err != nil {
		t.Fatal(err)
	}
	h.catchUp("work")
	if got := all(); len(got) != 0 {
		t.Fatalf("got %+v, want nothing: all of it was read before", got)
	}

	// A host whose database was replaced has another log.
	hosts["work"] = newHarness(t)
	h.catchUp("work")
	if got := all(); len(got) != 1 || got[0].Kind != KindEventsMissed {
		t.Fatalf("after a reset got %+v, want events_missed", got)
	}
	hosts["work"].publish(turnEnded("s3", "p", ""))
	h.catchUp("work")
	if got := all(); len(got) != 1 || got[0].Scope.SessionID != "s3" {
		t.Fatalf("got %+v, want the new log's turn", got)
	}
}

func TestEventLogKeepsPaddlerBusinessLocal(t *testing.T) {
	h := newHarness(t)
	start, err := h.svc.ReadEvents(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.publish(Event{Kind: KindCollectionChanged, ID: "c1", Scope: Scope{Paddler: "dev"}})
	h.publish(Event{Kind: KindMessageReceived, ID: "m1", Text: "secret", PrivateText: true})
	h.publish(turnEnded("s1", "p1", ""))
	page, err := h.svc.ReadEvents(&start.Next, []string{KindCollectionChanged, KindMessageReceived, KindTurnEnded})
	if err != nil || len(page.Events) != 1 || page.Events[0].Kind != KindTurnEnded || page.Missed {
		t.Fatalf("page = %+v, %v; want only the turn", page, err)
	}
	if page.Next.Seq != 1 {
		t.Fatalf("log position %d, want the private events not logged at all", page.Next.Seq)
	}
}

func TestRemoteReaderFollowsHostsAndSubscriptions(t *testing.T) {
	h, work := newHarness(t), newHarness(t)
	h.subscribeTo(map[string]*harness{"work": work})
	h.subscribe("job", "", Match{Kind: KindTurnEnded, Host: "work"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.svc.runRemote(ctx) }()
	defer func() { cancel(); <-done }()
	cursor := func() *store.EventCursor {
		c, err := h.db.RemoteEventCursor("work")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
	wait("the first read", func() bool { return cursor() != nil })
	work.publish(turnEnded("s1", "p1", ""))
	h.svc.RemoteEventsLogged("work")
	wait("the event", func() bool { return len(h.received("job")) == 1 })
	if err := h.db.DeleteAutomationJob("job"); err != nil {
		t.Fatal(err)
	}
	h.svc.SubscriptionsChanged()
	wait("the position to be forgotten", func() bool { return cursor() == nil })
}

func TestHostSubscriptionRules(t *testing.T) {
	for _, tc := range []struct {
		profile string
		match   Match
		want    string
	}{
		{"paddler:dev", Match{Kind: KindTurnEnded, Host: "work", Scope: ScopeOwn}, "scope own"},
		{"", Match{Kind: KindMessageReceived, Host: HostAny}, "stay on their own host"},
		{"", Match{Kind: KindEventsMissed, Host: HostAny}, "stay on their own host"},
	} {
		if _, err := NormalizeSubscription([]Match{tc.match}, tc.profile); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: error %v, want %q", tc.match, err, tc.want)
		}
	}
	got, err := NormalizeSubscription([]Match{{Kind: KindTurnEnded, Host: "work"}}, "paddler:dev")
	if err != nil || got[0].Scope != ScopeAny || !strings.Contains(got[0].Describe("dev"), `on host "work"`) {
		t.Fatalf("normalized %+v, %v", got, err)
	}
	spec := TriggerSpec{Name: "t", Match: Match{Kind: KindTurnEnded, Host: "work"}, Action: TriggerAction{Type: ActionNotify, Title: "x"}}
	if _, err := spec.normalize("dev", true); !errors.Is(err, errLocalMatch) {
		t.Fatalf("a trigger naming a host: %v", err)
	}
}
