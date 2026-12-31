package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/cron"
	"github.com/aiguy110/tandem/internal/orchestration"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

// Scheduler polls durable jobs and computes only future occurrences. It keeps
// transient next-fire and one-pending queue state in memory; durable run rows
// explain every execution or skip.
type Scheduler struct {
	Service      *Service
	PollInterval time.Duration
	Now          func() time.Time

	// ctx is Start's context; RunNow's runs live under it.
	ctx context.Context

	mu        sync.Mutex
	next      map[string]time.Time
	running   map[string]bool
	pending   map[string]bool
	alerted   map[string]bool // alert keys already published this process
	lastPrune time.Time

	eventKick chan struct{} // see EventsQueued
}

const (
	// brokenAfter consecutive occurrences whose script cannot be loaded pause
	// the job.
	brokenAfter = 3
	// suppressionAlertAfter is how long a wake agent may keep suppressing a
	// job's runs before the user hears about it.
	suppressionAlertAfter = 6 * time.Hour
	// runRetention bounds the run history kept for runs that woke no agent.
	runRetention  = 30 * 24 * time.Hour
	pruneInterval = time.Hour
)

func (s *Scheduler) Start(ctx context.Context) {
	if s.Service == nil || s.Service.Store == nil {
		return
	}
	if s.PollInterval <= 0 {
		s.PollInterval = 15 * time.Second
	}
	s.mu.Lock()
	s.ctx = ctx
	if s.next == nil {
		s.next, s.running, s.pending, s.alerted = map[string]time.Time{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		s.eventKick = make(chan struct{}, 1)
	}
	s.mu.Unlock()
	s.Service.scheduler = s
	s.reconcileInterruptedRuns()
	s.tick(ctx)
	go func() {
		ticker := time.NewTicker(s.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick(ctx)
			}
		}
	}()
}

// A script child cannot survive its owning daemon. Resolve durable in-flight
// job runs explicitly on startup so they neither look active forever nor imply
// that Tandem can resume an orphaned process.
func (s *Scheduler) reconcileInterruptedRuns() {
	jobs, err := s.Service.Store.AutomationJobs("")
	if err != nil {
		return
	}
	for _, job := range jobs {
		run, lookupErr := s.Service.Store.ActiveAutomationRun(job.ID)
		if lookupErr != nil || run == nil {
			continue
		}
		completed := s.now().UnixMilli()
		message := "automation run was interrupted by daemon restart"
		run.CompletedAt = &completed
		run.Outcome = "runner_failed"
		run.Reason = "daemon_restart"
		run.Error = &message
		_ = s.Service.Store.SaveAutomationRun(*run)
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	now := s.now()
	s.prune(now)
	jobs, err := s.Service.Store.AutomationJobs("")
	if err != nil {
		return
	}
	known := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		known[job.ID] = true
		if !job.Enabled {
			continue
		}
		s.mu.Lock()
		if job.Cron == "" { // runs only on events
			delete(s.next, job.ID)
			s.mu.Unlock()
			continue
		}
		next, exists := s.next[job.ID]
		if !exists {
			next, err = cron.Next(job.Cron, job.Timezone, now)
			if err == nil {
				s.next[job.ID] = next
			}
			s.mu.Unlock()
			continue // startup/registration never replays an already-due tick
		}
		if now.Before(next) {
			s.mu.Unlock()
			continue
		}
		scheduled := next
		s.next[job.ID], err = cron.Next(job.Cron, job.Timezone, now)
		active := s.running[job.ID]
		// Event runs come at any time, so a tick that meets one waits.
		if active && (job.Concurrency == "queue" || len(job.Events) > 0) {
			s.pending[job.ID] = true
		}
		s.mu.Unlock()
		if err != nil {
			continue
		}
		if active {
			s.recordSkip(job, triggerScheduled, scheduled, "skipped_concurrency", "previous script execution is active", "")
			continue
		}
		if hold := s.Service.WakeHold(job); hold != nil {
			run := s.recordSkip(job, triggerScheduled, scheduled, "skipped_agent_active", s.wakeSuppressionReason(job), "")
			if run.RepeatCount > 1 && now.Sub(time.UnixMilli(run.StartedAt)) >= suppressionAlertAfter {
				s.alertOnce(JobAlert{Kind: JobAlertSuppressed, Job: job, Key: run.ID,
					Detail: fmt.Sprintf("skipped %d times since %s: %s (session %s); runs resume when it closes, or at %s at the latest",
						run.RepeatCount, time.UnixMilli(run.StartedAt).Format(time.RFC3339), run.Reason, hold.SessionID, time.UnixMilli(hold.Until).Format(time.RFC3339))})
			}
			continue
		}
		s.Service.clearAlerts(job.ID, JobAlertSuppressed)
		s.startRun(ctx, job, scheduled, triggerScheduled)
	}
	s.mu.Lock()
	for id := range s.next {
		if !known[id] {
			delete(s.next, id)
			delete(s.running, id)
			delete(s.pending, id)
		}
	}
	s.mu.Unlock()
}

// startRun runs a due occurrence, or queues it when another run of the job
// has just started.
func (s *Scheduler) startRun(ctx context.Context, job storepkg.AutomationJob, scheduled time.Time, trigger string) {
	if !s.claim(job.ID) {
		s.mu.Lock()
		s.pending[job.ID] = true
		s.mu.Unlock()
		return
	}
	s.launch(ctx, job, func() { _, _ = s.runJob(ctx, job, scheduled, invocation{trigger: trigger}) })
}

// claim marks a job as running, or reports that it already is.
func (s *Scheduler) claim(jobID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[jobID] {
		return false
	}
	s.running[jobID] = true
	return true
}

func (s *Scheduler) release(jobID string) {
	s.mu.Lock()
	delete(s.running, jobID)
	s.mu.Unlock()
}

// launch calls run for a claimed job, releases the job, and then starts the
// one queued occurrence, if any, or the next event delivery.
func (s *Scheduler) launch(ctx context.Context, job storepkg.AutomationJob, run func()) {
	go func() {
		defer func() {
			s.mu.Lock()
			queued := s.pending[job.ID]
			delete(s.pending, job.ID)
			delete(s.running, job.ID)
			s.mu.Unlock()
			if queued && ctx.Err() == nil && !s.activeWakeup(job) {
				s.startRun(ctx, job, s.now(), triggerScheduled)
			}
			s.EventsQueued()
		}()
		run()
	}()
}

// RunNow runs a registered job at once, outside its schedule: paused or not,
// and regardless of an open wake session. It fails, recording nothing, when
// the job is already running or its script cannot run; the run itself
// continues in the background. An enabled job with events that were given up
// on gets those again instead.
func (s *Scheduler) RunNow(id string) error {
	job, err := s.Service.Store.AutomationJob(id)
	if err != nil {
		return err
	}
	if job == nil {
		return fmt.Errorf("no such automation job: %s", id)
	}
	_, script, err := s.Service.loadJobScript(*job)
	if err != nil {
		return err
	}
	if reason, err := s.missingGrant(*job, script); err != nil || reason != "" {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s; run the script once from a session to approve it", reason)
	}
	if job.Enabled {
		if requeued, err := s.Service.requeueEvents(*job); err != nil || requeued {
			return err
		}
	}
	if !s.claim(job.ID) {
		return fmt.Errorf("%s is already running", job.ScriptPath)
	}
	s.mu.Lock()
	ctx := s.ctx
	s.mu.Unlock()
	slog.Info("automation job run requested", "job_id", job.ID, "script", job.ScriptPath, "repository", job.RepositoryID, "enabled", job.Enabled)
	s.launch(ctx, *job, func() { _, _ = s.runJob(ctx, *job, s.now(), invocation{trigger: triggerManual}) })
	return nil
}

// loadJobScript loads the version of a registered job's script that runs.
func (s *Service) loadJobScript(job storepkg.AutomationJob) (string, Script, error) {
	repoRoot, err := repositoryRootFromID(job.RepositoryID)
	if err != nil {
		return "", Script{}, err
	}
	script, err := s.runnableScript(repository{ID: job.RepositoryID, Root: repoRoot}, job.ScriptPath)
	return repoRoot, script, err
}

// missingGrant names the first tool the script requests that its repository
// has no grant for, or "" when every tool is granted.
func (s *Scheduler) missingGrant(job storepkg.AutomationJob, script Script) (string, error) {
	for _, tool := range script.Manifest.Tools {
		granted, err := s.Service.Store.RepositoryHasToolGrant(job.RepositoryID, tool.Name)
		if err != nil {
			return "", err
		}
		if !granted {
			return "repository MCP grant is required for " + tool.Name, nil
		}
	}
	return "", nil
}

// runJob runs a job once. A cron tick records skips and counts load failures,
// an event delivery records skips, and a manual run (RunNow) checked the
// script and grants before starting.
func (s *Scheduler) runJob(ctx context.Context, job storepkg.AutomationJob, scheduled time.Time, inv invocation) (InvocationResult, error) {
	repoRoot, script, err := s.Service.loadJobScript(job)
	if err != nil {
		switch {
		case inv.trigger == triggerManual:
		case errors.Is(err, errSourceUnapproved):
			s.recordSkip(job, inv.trigger, scheduled, "awaiting_approval", errSourceUnapproved.Error(), "")
		case inv.trigger == triggerScheduled:
			s.scriptUnavailable(job, scheduled, err)
		case inv.trigger == triggerEvent:
			s.recordSkip(job, inv.trigger, scheduled, "runner_failed", "script_unavailable", err.Error())
		}
		return InvocationResult{}, err
	}
	if hash := registeredSpecHash(script.Manifest); hash != job.ManifestHash {
		s.alertOnce(JobAlert{Kind: JobAlertDrifted, Job: job, Key: hash,
			Detail: "the schedule, events, browser or wake frontmatter changed since registration and is not applied; register the script again"})
	}
	if reason, grantErr := s.missingGrant(job, script); grantErr != nil || reason != "" {
		if grantErr != nil {
			reason = grantErr.Error()
		}
		if inv.trigger != triggerManual {
			s.recordSkip(job, inv.trigger, scheduled, "awaiting_approval", reason, "")
		}
		return InvocationResult{}, errors.New(reason)
	}
	effective := script.Manifest
	if job.BrowserSnapshotID != "" {
		effective.Browser = &BrowserSpec{Snapshot: job.BrowserSnapshotID}
	} else {
		effective.Browser = nil
	}
	if job.DefaultAgentProfile != "" || job.WakePrompt != "" {
		effective.Wake = &WakeSpec{AgentProfile: job.DefaultAgentProfile, Prompt: job.WakePrompt}
	} else {
		effective.Wake = nil
	}
	inv.jobID = &job.ID
	if inv.trigger == triggerScheduled {
		at := scheduled.UnixMilli()
		inv.scheduledAt = &at
	}
	inv.pinned = script.Approved
	result, err := s.Service.execute(ctx, repository{ID: job.RepositoryID, Root: repoRoot}, script.Path, script.Source, effective, inv)
	if ctx.Err() == nil {
		// A wake cut off by daemon shutdown says nothing about its target.
		s.Service.noteWake(job, result, err)
	}
	return result, err
}

// scriptUnavailable records an occurrence whose repository or script cannot
// be loaded, and pauses the job once that has happened brokenAfter times in a
// row: a deleted or broken script must not fail silently forever.
func (s *Scheduler) scriptUnavailable(job storepkg.AutomationJob, scheduled time.Time, loadErr error) {
	run := s.recordSkip(job, triggerScheduled, scheduled, "runner_failed", "script_unavailable", loadErr.Error())
	if run.RepeatCount < brokenAfter {
		return
	}
	detail := fmt.Sprintf("paused after %d consecutive failures to load the script: %v", run.RepeatCount, loadErr)
	if err := s.Service.Store.SetAutomationJobEnabled(job.ID, false, PausedByScheduler, detail); err != nil {
		slog.Error("automation job auto-pause failed", "job_id", job.ID, "error", err)
		return
	}
	slog.Warn("automation job paused by scheduler", "job_id", job.ID, "script", job.ScriptPath, "repository", job.RepositoryID, "failures", run.RepeatCount, "error", loadErr)
	s.alertOnce(JobAlert{Kind: JobAlertBroken, Job: job, Key: run.ID, Detail: detail})
}

func (s *Scheduler) alertOnce(a JobAlert) {
	key := a.Kind + ":" + a.Job.ID + ":" + a.Key
	s.mu.Lock()
	if s.alerted == nil {
		s.alerted = map[string]bool{}
	}
	seen := s.alerted[key]
	s.alerted[key] = true
	s.mu.Unlock()
	if !seen {
		s.Service.alert(a)
	}
}

func (s *Scheduler) prune(now time.Time) {
	if now.Sub(s.lastPrune) < pruneInterval {
		return
	}
	s.lastPrune = now
	removed, err := s.Service.Store.PruneAutomationRuns(now.Add(-runRetention).UnixMilli())
	if err != nil {
		slog.Warn("automation run pruning failed", "error", err)
	} else if removed > 0 {
		slog.Info("automation runs pruned", "removed", removed, "retention_days", int(runRetention.Hours()/24))
	}
	removed, err = s.Service.Store.PruneAutomationEvents(now.Add(-runRetention).UnixMilli())
	if err != nil {
		slog.Warn("automation event pruning failed", "error", err)
	} else if removed > 0 {
		slog.Info("given-up automation events pruned", "removed", removed)
	}
}

// recordSkip records an occurrence that did not execute, folded
// into the previous row when it is the same skip. detail, when set, is the
// error text; otherwise the reason is.
func (s *Scheduler) recordSkip(job storepkg.AutomationJob, trigger string, scheduled time.Time, outcome, reason, detail string) storepkg.AutomationRun {
	when := scheduled.UnixMilli()
	now := s.now().UnixMilli()
	hash := ""
	if _, script, err := s.Service.loadJobScript(job); err == nil {
		hash = sourceHash(script.Source)
	}
	message := reason
	if detail != "" {
		message = detail
	}
	run, err := s.Service.Store.RecordAutomationSkip(storepkg.AutomationRun{ID: "run-" + randomID(), JobID: &job.ID,
		RepositoryID: job.RepositoryID, ScriptPath: job.ScriptPath, Trigger: trigger, SourceHash: hash,
		BrowserSnapshotID: job.BrowserSnapshotID, ScheduledAt: &when, StartedAt: now, CompletedAt: &now,
		Outcome: outcome, Reason: reason, Error: &message})
	if err != nil {
		slog.Warn("automation skip not recorded", "job_id", job.ID, "outcome", outcome, "error", err)
	}
	return run
}

func (s *Scheduler) activeWakeup(job storepkg.AutomationJob) bool {
	return s.Service.WakeHold(job) != nil
}

func (s *Scheduler) wakeSuppressionReason(job storepkg.AutomationJob) string {
	if job.WakeSuppression == WakeSuppressionWhileActive {
		return "a linked wake agent is working or blocked"
	}
	return "a linked wake agent remains open"
}

func repositoryRootFromID(repositoryID string) (string, error) {
	clean := filepath.Clean(repositoryID)
	if filepath.Base(clean) != ".git" {
		return "", fmt.Errorf("cannot derive worktree root from repository identity %q", repositoryID)
	}
	root := filepath.Dir(clean)
	if _, err := resolveRepository(context.Background(), root); err != nil {
		return "", err
	}
	return root, nil
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// MarshalRegisteredSpec produces the stable subset used to detect frontmatter
// changes that require explicit schedule synchronization.
func MarshalRegisteredSpec(manifest Manifest) []byte {
	raw, _ := json.Marshal(struct {
		Schedule *ScheduleSpec `json:"schedule,omitempty"`
		Browser  *BrowserSpec  `json:"browser,omitempty"`
		Wake     *WakeSpec     `json:"wake,omitempty"`

		Events []orchestration.Match `json:"events,omitempty"`
	}{manifest.Schedule, manifest.Browser, manifest.Wake, manifest.Events})
	return raw
}
