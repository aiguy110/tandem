package orchestration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

func parseWake(t *testing.T, slug, raw string, now time.Time) Wake {
	t.Helper()
	w, err := ParseWake(slug, []byte(raw), now)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func declared(t *testing.T, h *harness, owner string) map[string]store.OrchTrigger {
	t.Helper()
	rows, err := h.db.OrchestrationTriggers()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.OrchTrigger{}
	for _, row := range rows {
		if row.Owner == owner && row.Declared {
			out[row.Name] = row
		}
	}
	return out
}

func TestDeclaredWakeReconcileKeepsStateAndRemovesDropped(t *testing.T) {
	h := newHarness(t)
	h.identity("nac", "active")
	now := h.clock.Now()
	proposed := h.trigger("nac", TriggerSpec{Name: "own proposal", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionWakeIdentity, Slug: "nac"}})

	first := parseWake(t, "nac", `{"schedules":[{"name":"sweep","cron":"0 9 * * *","timezone":"UTC","note":"sweep tickets"}],
		"triggers":[{"name":"keep","match":{"kind":"script_reported"}},{"name":"drop","match":{"kind":"turn_ended"}}]}`, now)
	if err := h.svc.ApplyWake("nac", first); err != nil {
		t.Fatal(err)
	}
	rows := declared(t, h, "nac")
	if len(rows) != 2 || rows["keep"].Status != TriggerActive || rows["drop"].Status != TriggerActive {
		t.Fatalf("declared triggers after first apply = %+v", rows)
	}
	keepID := rows["keep"].ID
	if err := h.svc.TriggerAction(context.Background(), keepID, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.TriggerAction(context.Background(), keepID, "delete"); !errors.Is(err, errDeclared) {
		t.Fatalf("deleting a declared trigger: err=%v, want errDeclared", err)
	}
	schedules, err := h.db.OrchestrationSchedules("nac")
	if err != nil || len(schedules) != 1 {
		t.Fatalf("schedules = %+v err=%v", schedules, err)
	}
	firstNext := schedules[0].NextAt

	// Re-saving: "keep" changes its match, "drop" goes away, the schedule
	// keeps its cron but gets a new note.
	h.clock.Advance(90 * time.Minute)
	second := parseWake(t, "nac", `{"schedules":[{"name":"sweep","cron":"0 9 * * *","timezone":"UTC","note":"sweep NAC tickets"}],
		"triggers":[{"name":"keep","match":{"kind":"script_reported","fields":{"outcome":"failure"}}}]}`, h.clock.Now())
	if err := h.svc.ApplyWake("nac", second); err != nil {
		t.Fatal(err)
	}
	rows = declared(t, h, "nac")
	if len(rows) != 1 || rows["keep"].ID != keepID || rows["keep"].Status != TriggerPaused || !strings.Contains(rows["keep"].Spec, "failure") {
		t.Fatalf("declared triggers after re-save = %+v", rows)
	}
	if h.triggerRow(proposed).Status != TriggerActive {
		t.Fatal("reconciling the declared wake touched a trigger the identity proposed")
	}
	schedules, _ = h.db.OrchestrationSchedules("nac")
	if len(schedules) != 1 || schedules[0].NextAt != firstNext || schedules[0].Note != "sweep NAC tickets" {
		t.Fatalf("schedule after re-save = %+v (first next %d)", schedules, firstNext)
	}

	// Archive clears everything declared.
	if err := h.svc.ApplyWake("nac", Wake{}); err != nil {
		t.Fatal(err)
	}
	if rows := declared(t, h, "nac"); len(rows) != 0 {
		t.Fatalf("declared triggers after clearing = %+v", rows)
	}
	if schedules, _ := h.db.OrchestrationSchedules("nac"); len(schedules) != 0 {
		t.Fatalf("schedules after clearing = %+v", schedules)
	}
}

func TestScheduleCollapsesMissedRunsAndHoldsWhilePaused(t *testing.T) {
	h := newHarness(t)
	h.identity("nac", "active")
	h.identity("taxes", "paused")
	for _, slug := range []string{"nac", "taxes"} {
		w := parseWake(t, slug, `{"schedules":[{"name":"sweep","cron":"every 1h","note":"sweep tickets"}]}`, h.clock.Now())
		if err := h.svc.ApplyWake(slug, w); err != nil {
			t.Fatal(err)
		}
	}
	// Three occurrences pass while the daemon is down.
	h.clock.Advance(3*time.Hour + time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); h.svc.Wait() }()
	if err := h.svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the overdue schedule to fire", func() bool {
		rows, err := h.db.OrchestrationSchedules("nac")
		return err == nil && len(rows) == 1 && rows[0].LastAt != 0
	})
	rows, _ := h.db.OrchestrationSchedules("nac")
	if want := h.clock.Now().Add(time.Hour).UnixMilli(); rows[0].NextAt != want {
		t.Fatalf("next fire = %d, want one hour after the late fire (%d)", rows[0].NextAt, want)
	}
	claim := h.claim(KindTimerFired)
	if claim.Item.Slug != "nac" {
		t.Fatalf("schedule item = %+v", claim.Item)
	}
	if text, _, err := inboxPrompt(claim.Item); err != nil || !strings.Contains(text, `wake schedule "sweep"`) || !strings.Contains(text, "sweep tickets") {
		t.Fatalf("schedule prompt = %q err=%v", text, err)
	}
	h.finish(claim)
	h.claim("")
	if rows, _ := h.db.OrchestrationSchedules("taxes"); len(rows) != 1 || rows[0].LastAt != 0 {
		t.Fatalf("a paused identity's schedule fired: %+v", rows)
	}
}
