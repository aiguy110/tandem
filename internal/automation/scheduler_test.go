package automation

import (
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
	if err := service.Store.SaveAutomationWakeup(storepkg.AutomationWakeup{RunID: "run-1", JobID: &jobID, SessionID: &sessionID, Status: "working", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	scheduler := &Scheduler{Service: service}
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
