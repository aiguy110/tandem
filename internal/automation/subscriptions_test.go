package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

// subscribedScript appends what it is given to a file, and fails while an
// event ID contains "bad".
const subscribedScript = `/**
 * @tandem
 * name: watcher
 * events:
 *   - kind: turn_ended
 *     scope: any
 * wake:
 *   agentProfile: paddler:builder
 */
import { events } from "tandem:runtime";
import { appendFileSync } from "node:fs";
appendFileSync("deliveries.log", events.map((e) => e.id + "#" + e.attempt + "@" + e.fields.sessionId).join(" ") + "\n");
if (events.some((e) => e.id.includes("bad"))) { console.error("cannot handle it"); process.exit(3); }
`

type subscription struct {
	t         *testing.T
	service   *Service
	scheduler *Scheduler
	repo      repository
	job       storepkg.AutomationJob
	clock     atomic.Int64
	alerts    []JobAlert
	woken     int
}

func newSubscription(t *testing.T, source string) *subscription {
	t.Helper()
	service, repo := testAutomationService(t)
	s := &subscription{t: t, service: service, repo: repo}
	s.clock.Store(time.Now().UnixMilli())
	service.Now = func() time.Time { return time.UnixMilli(s.clock.Load()) }
	service.Alerted = func(a JobAlert) { s.alerts = append(s.alerts, a) }
	service.Reported = func(_ context.Context, r ScriptReport) error {
		if r.Wake != "" {
			s.woken++
		}
		return nil
	}
	s.write(source)
	script, err := LoadScript(repo.Root, ".tandem/scripts/watcher.ts")
	if err != nil {
		t.Fatal(err)
	}
	if s.job, err = service.registerJob(repo, script); err != nil {
		t.Fatal(err)
	}
	s.scheduler = &Scheduler{Service: service, Now: service.Now, PollInterval: time.Hour}
	s.scheduler.Start(t.Context())
	return s
}

func (s *subscription) write(source string) {
	s.t.Helper()
	path := filepath.Join(s.repo.Root, ".tandem", "scripts", "watcher.ts")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *subscription) queue(chain string, ids ...string) {
	s.t.Helper()
	for _, id := range ids {
		payload, _ := json.Marshal(orchestration.ScriptEvent{Kind: "turn_ended", ID: id, At: time.Now(), Fields: map[string]string{"sessionId": "s1"}})
		if _, err := s.service.Store.JournalOrchestrationEvent(storepkg.OrchJournal{Kind: "turn_ended", ID: id, Payload: "{}",
			Jobs: []storepkg.OrchJobMatch{{JobID: s.job.ID, Payload: string(payload), Chain: chain}}}); err != nil {
			s.t.Fatal(err)
		}
	}
	// The store stamps rows with the real clock, which has moved on a little.
	s.advance(storepkg.AutomationEventGather + time.Second)
}

func (s *subscription) advance(d time.Duration) { s.clock.Add(d.Milliseconds()) }

// deliver runs every due batch and returns how many there were.
func (s *subscription) deliver(ctx context.Context) int {
	s.t.Helper()
	for n := 0; ; n++ {
		job, batch, err := s.scheduler.nextBatch(s.job.ID, s.service.Now())
		if err != nil {
			s.t.Fatal(err)
		}
		if len(batch) == 0 || ctx.Err() != nil {
			return n
		}
		s.scheduler.deliver(ctx, *job, batch)
	}
}

func (s *subscription) log() []string {
	s.t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.repo.Root, "deliveries.log"))
	if err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func (s *subscription) wantCounts(pending, failed int) {
	s.t.Helper()
	p, f, err := s.service.EventCounts(s.job.ID)
	if err != nil || p != pending || f != failed {
		s.t.Fatalf("pending=%d failed=%d err=%v, want %d and %d", p, f, err, pending, failed)
	}
}

func TestEventsReachTheScriptInOneRunPerChain(t *testing.T) {
	s := newSubscription(t, subscribedScript)
	s.queue("", "s1:p1", "s1:p2")
	s.queue(`["trg-1"]`, "s1:p3")
	s.queue("", "s1:p1") // the same event published again
	if n := s.deliver(t.Context()); n != 2 {
		t.Fatalf("runs = %d, want 2", n)
	}
	if got, want := s.log(), []string{"s1:p1#1@s1 s1:p2#1@s1", "s1:p3#1@s1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deliveries = %q, want %q", got, want)
	}
	s.wantCounts(0, 0)
}

func TestFailedEventsAreRetriedThenGivenUpOnAndRequeued(t *testing.T) {
	s := newSubscription(t, subscribedScript)
	s.queue("", "s1:bad", "s1:good")
	for i, wait := range eventBackoff {
		if n := s.deliver(t.Context()); n != 1 {
			t.Fatalf("attempt %d: runs = %d, want 1 for both events", i+1, n)
		}
		s.advance(wait - time.Second)
		if n := s.deliver(t.Context()); n != 0 {
			t.Fatalf("attempt %d was retried before its backoff of %s", i+1, wait)
		}
		s.advance(time.Second)
	}
	s.wantCounts(2, 0)
	if s.woken != 0 || len(s.alerts) != 0 {
		t.Fatalf("woken=%d alerts=%+v before the last attempt", s.woken, s.alerts)
	}
	// The last attempt is made one event at a time, so the good one gets through.
	if n := s.deliver(t.Context()); n != 2 {
		t.Fatalf("last attempt: runs = %d, want 2", n)
	}
	log := s.log()
	if got, want := log[len(log)-2:], []string{"s1:bad#5@s1", "s1:good#5@s1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("last deliveries = %q, want %q", got, want)
	}
	s.wantCounts(0, 1)
	if s.woken != 1 {
		t.Fatalf("woken = %d, want the final failure alone to wake the paddler", s.woken)
	}
	if len(s.alerts) != 1 || s.alerts[0].Kind != JobAlertEventsFailed || !strings.Contains(s.alerts[0].Detail, "exit code 3: cannot handle it") {
		t.Fatalf("alerts = %+v", s.alerts)
	}

	// Run now delivers it again, once the script is fixed.
	s.write(strings.Replace(subscribedScript, `includes("bad")`, `includes("worse")`, 1))
	if err := s.scheduler.RunNow(s.job.ID); err != nil {
		t.Fatal(err)
	}
	s.wantCounts(1, 0)
	s.advance(time.Minute)
	if n := s.deliver(t.Context()); n != 1 {
		t.Fatalf("runs after Run now = %d, want 1", n)
	}
	if log := s.log(); log[len(log)-1] != "s1:bad#1@s1" {
		t.Fatalf("requeued delivery = %q", log[len(log)-1])
	}
	s.wantCounts(0, 0)
}

func TestMissingScriptKeepsItsEventsAndJob(t *testing.T) {
	s := newSubscription(t, subscribedScript)
	s.queue("", "s1:p1")
	path := filepath.Join(s.repo.Root, ".tandem", "scripts", "watcher.ts")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, wait := range eventBackoff {
		s.deliver(t.Context())
		s.advance(wait)
	}
	s.wantCounts(1, 0)
	s.write(subscribedScript)
	s.deliver(t.Context())
	s.wantCounts(0, 0)
	if job, err := s.service.Store.AutomationJob(s.job.ID); err != nil || !job.Enabled {
		t.Fatalf("job=%+v err=%v, want it still enabled", job, err)
	}
}

func TestShutdownDuringDeliveryKeepsEventsDue(t *testing.T) {
	s := newSubscription(t, subscribedScript+"await Bun.sleep(60_000);\n")
	s.queue("", "s1:p1")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.deliver(ctx) }()
	for deadline := time.Now().Add(20 * time.Second); s.log()[0] == ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the script never started")
		}
	}
	cancel()
	<-done
	s.write(subscribedScript)
	s.deliver(t.Context())
	if got, want := s.log(), []string{"s1:p1#1@s1", "s1:p1#1@s1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deliveries = %q, want the first attempt repeated", got)
	}
	s.wantCounts(0, 0)
}

func TestEventRunTimesOut(t *testing.T) {
	service, repo := testAutomationService(t)
	started := time.Now()
	_, err := service.execute(t.Context(), repo, "<evaluate>", []byte("await Bun.sleep(60_000);"), Manifest{Name: "slow"},
		invocation{trigger: triggerEvent, timeout: 300 * time.Millisecond})
	if err == nil || time.Since(started) > 20*time.Second {
		t.Fatalf("err=%v after %s, want a timeout", err, time.Since(started))
	}
}

func TestStartEventsDeliversQueuedAndLaterEvents(t *testing.T) {
	s := newSubscription(t, subscribedScript)
	base, started := s.clock.Load(), time.Now()
	s.scheduler.Now = func() time.Time { return time.UnixMilli(base).Add(time.Since(started)) }
	s.queue("", "s1:p1")
	s.scheduler.StartEvents(t.Context())
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if log := s.log(); len(log) == n && log[0] != "" {
				if pending, _, _ := s.service.EventCounts(s.job.ID); pending == 0 {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("deliveries = %q, want %d", s.log(), n)
			}
		}
	}
	waitFor(1)
	s.queue("", "s1:p2")
	s.scheduler.EventsQueued()
	waitFor(2)
}

type fakeApprover struct {
	choice string
	texts  []string
}

func (f *fakeApprover) RequestPermission(_ context.Context, request agentadapter.Approval) (string, error) {
	f.texts = append(f.texts, request.Title)
	return f.choice, nil
}

func TestEventsNeedApprovalWhenNewOrChanged(t *testing.T) {
	s := newSubscription(t, subscribedScript)
	unapproved := func(source string) []orchestration.Match {
		t.Helper()
		s.write(source)
		script, err := LoadScript(s.repo.Root, ".tandem/scripts/watcher.ts")
		if err != nil {
			t.Fatal(err)
		}
		matches, err := s.service.unapprovedEvents(s.repo, script)
		if err != nil {
			t.Fatal(err)
		}
		return matches
	}
	if got := unapproved(subscribedScript); len(got) != 0 {
		t.Fatalf("registered events need approval again: %+v", got)
	}
	if got := unapproved(strings.Replace(subscribedScript, "paddler:builder", "paddler:heimdall", 1)); len(got) != 1 {
		t.Fatal("events matched for another paddler need no approval")
	}
	if got := unapproved(strings.Replace(subscribedScript, "\n * wake:\n *   agentProfile: paddler:builder", "", 1)); len(got) != 1 {
		t.Fatal("events matched for the user need no approval")
	}
	changed := unapproved(strings.Replace(subscribedScript, "scope: any", "scope: own", 1))
	if len(changed) != 1 {
		t.Fatal("a changed scope needs no approval")
	}

	script, err := LoadScript(s.repo.Root, ".tandem/scripts/watcher.ts")
	if err != nil {
		t.Fatal(err)
	}
	user := &fakeApprover{choice: "deny"}
	request := preapproval{repo: s.repo, sess: user, script: script, subscribe: changed}
	if err := s.service.askGrants(t.Context(), "a", request); err == nil {
		t.Fatal("a denied subscription was granted")
	}
	user.choice = "allow"
	if err := s.service.askGrants(t.Context(), "b", request); err != nil {
		t.Fatal(err)
	}
	if len(user.texts) != 2 || !strings.Contains(user.texts[0], "turn_ended, about builder") {
		t.Fatalf("approval texts = %q", user.texts)
	}
}

func TestManifestEvents(t *testing.T) {
	parse := func(events string) (Manifest, error) {
		return ParseManifest([]byte(fmt.Sprintf("/**\n * @tandem\nname: x\nevents:\n%s\n */", events)))
	}
	m, err := parse("  - kind: turn_ended\n    fields: {needsUser: true}\n    keywords: [[visa, embassy]]")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Events) != 1 || m.Events[0].Fields["needsUser"] != "true" || !reflect.DeepEqual(m.Events[0].Keywords, [][]string{{"visa", "embassy"}}) {
		t.Fatalf("events = %+v", m.Events)
	}
	for name, events := range map[string]string{
		"unknown kind":  "  - kind: moon_landed",
		"unknown field": "  - kind: turn_ended\n    prompt: hi",
		"bad scope":     "  - kind: turn_ended\n    scope: everyone",
		"too many":      strings.Repeat("  - kind: turn_ended\n", 11),
	} {
		if _, err := parse(events); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
