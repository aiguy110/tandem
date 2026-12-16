package automation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

func TestSchedulerReconcilesInterruptedRuns(t *testing.T) {
	service, repo := testAutomationService(t)
	now := time.Date(2026, time.August, 2, 12, 0, 0, 0, time.UTC)
	service.Now = func() time.Time { return now }
	job := storepkg.AutomationJob{ID: "job-1", RepositoryID: repo.ID, ScriptPath: ".tandem/scripts/check.ts", Name: "check", Cron: "every 5m", Enabled: true}
	if err := service.Store.UpsertAutomationJob(job); err != nil {
		t.Fatal(err)
	}
	jobID := job.ID
	if err := service.Store.SaveAutomationRun(storepkg.AutomationRun{ID: "run-1", JobID: &jobID, RepositoryID: repo.ID, ScriptPath: job.ScriptPath, Trigger: "scheduled", StartedAt: now.Add(-time.Minute).UnixMilli(), Outcome: "running"}); err != nil {
		t.Fatal(err)
	}
	scheduler := &Scheduler{Service: service, Now: service.Now}
	scheduler.reconcileInterruptedRuns()
	run, err := service.Store.AutomationRun("run-1")
	if err != nil || run == nil {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	if run.Outcome != "runner_failed" || run.Reason != "daemon_restart" || run.CompletedAt == nil || run.Error == nil {
		t.Fatalf("run=%+v", run)
	}
}

func TestSchedulerWakeSuppressionUntilClosed(t *testing.T) {
	service, repo := testAutomationService(t)
	now := time.Date(2026, time.August, 2, 12, 0, 0, 0, time.UTC)
	service.Now = func() time.Time { return now }
	woke := now.Add(-time.Hour).UnixMilli()
	job := storepkg.AutomationJob{ID: "job-1", RepositoryID: repo.ID, ScriptPath: ".tandem/scripts/check.ts", Cron: "every 5m", Enabled: true}
	if err := service.Store.UpsertAutomationJob(job); err != nil {
		t.Fatal(err)
	}
	if err := service.Store.UpsertSession(storepkg.Session{ID: "agent-1", Name: "wake", Spec: json.RawMessage(`{}`), Status: "idle", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	jobID, sessionID := job.ID, "agent-1"
	if err := service.Store.SaveAutomationRun(storepkg.AutomationRun{ID: "run-1", JobID: &jobID, RepositoryID: repo.ID, ScriptPath: job.ScriptPath, Trigger: "scheduled", StartedAt: 1, Outcome: "succeeded_wake_requested"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Store.SaveAutomationWakeup(storepkg.AutomationWakeup{RunID: "run-1", JobID: &jobID, SessionID: &sessionID, Status: "working", CreatedAt: woke}); err != nil {
		t.Fatal(err)
	}
	scheduler := &Scheduler{Service: service}
	hold := service.WakeHold(job)
	if hold == nil || hold.SessionID != sessionID || hold.Since != woke || hold.Until != woke+wakeHoldCap.Milliseconds() {
		t.Fatalf("hold=%+v, want agent-1 holding the job for wakeHoldCap", hold)
	}
	// The hold lapses wakeHoldCap after the wake even if the session stays open.
	now = time.UnixMilli(hold.Until).Add(time.Minute)
	if scheduler.activeWakeup(job) {
		t.Fatal("a wake session open past wakeHoldCap must no longer suppress ticks")
	}
	now = time.UnixMilli(woke).Add(time.Hour)
	if !scheduler.activeWakeup(job) {
		t.Fatal("an idle but open wake agent must suppress later ticks")
	}
	if err := service.Store.CloseSession(sessionID); err != nil {
		t.Fatal(err)
	}
	if scheduler.activeWakeup(job) {
		t.Fatal("a closed wake agent must no longer suppress later ticks")
	}
}

func TestSchedulerWakeSuppressionWhileActiveAllowsIdleAgent(t *testing.T) {
	service, repo := testAutomationService(t)
	job := storepkg.AutomationJob{ID: "job-1", RepositoryID: repo.ID, ScriptPath: ".tandem/scripts/check.ts", Cron: "every 5m", WakeSuppression: WakeSuppressionWhileActive, Enabled: true}
	if err := service.Store.UpsertAutomationJob(job); err != nil {
		t.Fatal(err)
	}
	if err := service.Store.UpsertSession(storepkg.Session{ID: "agent-1", Name: "wake", Spec: json.RawMessage(`{}`), Status: "idle", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	jobID, sessionID := job.ID, "agent-1"
	if err := service.Store.SaveAutomationRun(storepkg.AutomationRun{ID: "run-1", JobID: &jobID, RepositoryID: repo.ID, ScriptPath: job.ScriptPath, Trigger: "scheduled", StartedAt: 1, Outcome: "succeeded_wake_requested"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Store.SaveAutomationWakeup(storepkg.AutomationWakeup{RunID: "run-1", JobID: &jobID, SessionID: &sessionID, Status: "working", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if (&Scheduler{Service: service}).activeWakeup(job) {
		t.Fatal("while_active must not suppress an idle wake agent")
	}
}

func TestSchedulerPausesJobWhoseScriptKeepsFailingToLoad(t *testing.T) {
	service, repo := testAutomationService(t)
	var alerts []JobAlert
	var cleared []string
	service.Alerted = func(a JobAlert) { alerts = append(alerts, a) }
	service.AlertsCleared = func(_ string, kinds []string) { cleared = append(cleared, kinds...) }
	job := storepkg.AutomationJob{ID: "job-1", RepositoryID: repo.ID, ScriptPath: ".tandem/scripts/gone.ts", Cron: "every 5m", Enabled: true}
	if err := service.Store.UpsertAutomationJob(job); err != nil {
		t.Fatal(err)
	}
	if got := service.JobHealth(job).State; got != JobStateMissing {
		t.Fatalf("health=%q, want missing", got)
	}
	scheduler := &Scheduler{Service: service}
	start := time.Date(2026, time.August, 2, 12, 0, 0, 0, time.UTC)
	for i := 0; i < brokenAfter; i++ {
		if err := scheduler.runJob(context.Background(), job, start.Add(time.Duration(i)*5*time.Minute), "scheduled"); err == nil {
			t.Fatal("runJob of a missing script succeeded")
		}
		if i < brokenAfter-1 && len(alerts) != 0 {
			t.Fatalf("alerted after %d failures: %+v", i+1, alerts)
		}
	}
	runs, err := service.Store.AutomationRuns(job.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].RepeatCount != brokenAfter || runs[0].Reason != "script_unavailable" {
		t.Fatalf("runs=%+v, want one coalesced script_unavailable row", runs)
	}
	stored, err := service.Store.AutomationJob(job.ID)
	if err != nil || stored == nil {
		t.Fatalf("job=%+v err=%v", stored, err)
	}
	if stored.Enabled || stored.PausedBy != PausedByScheduler || stored.PausedAt == 0 || stored.PausedReason == "" {
		t.Fatalf("job=%+v, want paused by the scheduler", stored)
	}
	if len(alerts) != 1 || alerts[0].Kind != JobAlertBroken {
		t.Fatalf("alerts=%+v, want one broken alert", alerts)
	}
	if got := service.JobHealth(*stored).State; got != JobStateBroken {
		t.Fatalf("health=%q, want broken", got)
	}
	if err := service.SetAutomationJobEnabled(job.ID, true); err != nil {
		t.Fatal(err)
	}
	stored, _ = service.Store.AutomationJob(job.ID)
	if !stored.Enabled || stored.PausedBy != "" || stored.PausedReason != "" {
		t.Fatalf("resumed job=%+v", stored)
	}
	if len(cleared) != 1 || cleared[0] != JobAlertBroken {
		t.Fatalf("cleared=%v, want the broken alert", cleared)
	}
}

func TestRunNowRefusesWithoutRecording(t *testing.T) {
	service, repo := testAutomationService(t)
	job := storepkg.AutomationJob{ID: "job-1", RepositoryID: repo.ID, ScriptPath: ".tandem/scripts/gone.ts", Cron: "every 5m", Enabled: true}
	if err := service.Store.UpsertAutomationJob(job); err != nil {
		t.Fatal(err)
	}
	if err := service.RunJobNow(job.ID); err == nil {
		t.Fatal("RunJobNow without a running scheduler succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scheduler := &Scheduler{Service: service, PollInterval: time.Hour}
	scheduler.Start(ctx)
	if err := service.RunJobNow("job-unknown"); err == nil {
		t.Fatal("RunJobNow of an unknown job succeeded")
	}
	if err := service.RunJobNow(job.ID); err == nil {
		t.Fatal("RunJobNow of a missing script succeeded")
	}
	runs, err := service.Store.AutomationRuns(job.ID, 0)
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs=%+v err=%v, want a refused manual run to record nothing", runs, err)
	}
}
