package wsserver

import (
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/cron"
	"github.com/aiguy110/tandem/internal/store"
)

var automationCommands = commands{
	"list_automation":        {run: (*connection).sendAutomation, parallelForward: true},
	"set_automation_enabled": {run: (*connection).changeAutomation},
	"delete_automation_job":  {run: (*connection).changeAutomation},
	"sync_automation_job":    {run: (*connection).changeAutomation},
	"run_automation_job":     {run: (*connection).changeAutomation},
}

type automationFields struct {
	// ReviewToken is sync_automation_job's health.review.token.
	ReviewToken  string `json:"reviewToken,omitempty"`
	RepositoryID string `json:"repositoryId"`
}

//wire:command list_automation
type listAutomationCommand struct {
	RepositoryID string `json:"repositoryId,omitempty"`
	hostCommand
}

//wire:command set_automation_enabled
type setAutomationEnabledCommand struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	hostCommand
}

//wire:command delete_automation_job sync_automation_job run_automation_job
type automationJobCommand struct {
	ID string `json:"id"`
	// ReviewToken is sync_automation_job's health.review.token.
	ReviewToken string `json:"reviewToken,omitempty"`
	hostCommand
}

type AutomationStore interface {
	AutomationJobs(string) ([]store.AutomationJob, error)
	AutomationRuns(string, int) ([]store.AutomationRun, error)
	SetAutomationJobEnabled(string, bool) error
	UnregisterJob(string) error
	SyncJob(id, reviewToken string) (store.AutomationJob, error)
	JobHealth(store.AutomationJob) automation.JobHealth
	WakeHold(store.AutomationJob) *automation.WakeHold
	EventCounts(jobID string) (pending, failed int, err error)
	AutomationWakeup(string) (*store.AutomationWakeup, error)
	RunJobNow(string) error
}

// automationJobView is a registered job plus when the scheduler next runs it.
//
//ts:name AutomationJob
type automationJobView struct {
	store.AutomationJob
	// NextAt (unix ms) is the next cron occurrence; 0 while paused, without a
	// schedule, or when the expression no longer parses.
	NextAt int64 `json:"nextAt,omitempty"`
	// PendingEvents and FailedEvents count the subscribed events waiting for
	// a run and those the scheduler gave up on.
	PendingEvents int `json:"pendingEvents,omitempty"`
	FailedEvents  int `json:"failedEvents,omitempty"`
	// Health says whether the job can run as registered.
	Health automation.JobHealth `json:"health" ts:"optional"`
	// WakeHold is the open wake session holding back scheduled runs.
	WakeHold *automation.WakeHold `json:"wakeHold,omitempty"`
}

// automationRunView is a run plus the agent or paddler it woke.
//
//ts:name AutomationRun
type automationRunView struct {
	store.AutomationRun
	Wakeup *automationRunWakeup `json:"wakeup,omitempty"`
}

type automationRunWakeup struct {
	AgentProfile string `json:"agentProfile"`
	SessionID    string `json:"sessionId,omitempty"`
	Status       string `json:"status"`
}

// automationRunsPerJob is how many recent runs list_automation returns per job.
const automationRunsPerJob = 10

func (c *connection) sendAutomation(m clientMessage) {
	if c.server.opts.Automation == nil {
		c.send(automationMessage{reply: replyTo(m), Error: "automation unavailable"})
		return
	}
	jobs, err := c.server.opts.Automation.AutomationJobs(m.RepositoryID)
	if err != nil {
		c.send(automationMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	// Recent runs per job: a job that runs (or skips) every minute must not
	// push every other job's history out of a shared window.
	runs := []automationRunView{}
	for _, job := range jobs {
		jobRuns, err := c.server.opts.Automation.AutomationRuns(job.ID, automationRunsPerJob)
		if err != nil {
			c.send(automationMessage{reply: replyTo(m), Error: err.Error()})
			return
		}
		for _, run := range jobRuns {
			view := automationRunView{AutomationRun: run}
			if run.Outcome == "succeeded_wake_requested" || run.Outcome == "failed" {
				wakeup, err := c.server.opts.Automation.AutomationWakeup(run.ID)
				if err != nil {
					slog.Warn("automation run wakeup lookup failed", "run_id", run.ID, "error", err)
				} else if wakeup != nil {
					view.Wakeup = &automationRunWakeup{AgentProfile: wakeup.AgentProfile, Status: wakeup.Status}
					if wakeup.SessionID != nil {
						view.Wakeup.SessionID = *wakeup.SessionID
					}
				}
			}
			runs = append(runs, view)
		}
	}
	now := time.Now()
	views := make([]automationJobView, 0, len(jobs))
	for _, job := range jobs {
		view := automationJobView{AutomationJob: job, Health: c.server.opts.Automation.JobHealth(job)}
		if job.Enabled {
			view.WakeHold = c.server.opts.Automation.WakeHold(job)
		}
		if job.Enabled && job.Cron != "" {
			next, err := cron.Next(job.Cron, job.Timezone, now)
			if err != nil {
				slog.Warn("automation job schedule does not parse", "job_id", job.ID, "cron", job.Cron, "timezone", job.Timezone, "error", err)
			} else {
				view.NextAt = next.UnixMilli()
			}
		}
		if len(job.Events) > 0 {
			var err error
			if view.PendingEvents, view.FailedEvents, err = c.server.opts.Automation.EventCounts(job.ID); err != nil {
				slog.Warn("automation event counts unavailable", "job_id", job.ID, "error", err)
			}
		}
		views = append(views, view)
	}
	c.send(automationMessage{reply: replyTo(m), Jobs: views, Runs: runs})
}

func (c *connection) changeAutomation(m clientMessage) {
	if c.server.opts.Automation == nil {
		c.send(automationMessage{reply: replyTo(m), Error: "automation unavailable"})
		return
	}
	if m.ID == "" {
		c.send(automationMessage{reply: replyTo(m), Error: "id is required"})
		return
	}
	var err error
	switch m.T {
	case "set_automation_enabled":
		err = c.server.opts.Automation.SetAutomationJobEnabled(m.ID, m.Enabled)
	case "delete_automation_job":
		err = c.server.opts.Automation.UnregisterJob(m.ID)
	case "run_automation_job":
		err = c.server.opts.Automation.RunJobNow(m.ID)
	default:
		_, err = c.server.opts.Automation.SyncJob(m.ID, m.ReviewToken)
	}
	if err != nil {
		slog.Warn("automation job command failed", "command", m.T, "job_id", m.ID, "err", err)
		c.send(automationMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.sendAutomation(m)
}
