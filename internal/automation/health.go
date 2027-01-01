package automation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

// Job health states, as list_automation reports them.
//
//ts:name AutomationJobState
const (
	JobStateOK               = "ok"
	JobStatePaused           = "paused"            // paused by the user
	JobStateOff              = "off"               // comes with Tandem; the user has not turned it on
	JobStateBroken           = "broken"            // paused by the scheduler: its script kept failing to load
	JobStateMissing          = "missing"           // the repository or script file is gone
	JobStateInvalid          = "invalid"           // the script no longer parses
	JobStateAwaitingApproval = "awaiting_approval" // a requested tool has no repository grant
	JobStateDrifted          = "drifted"           // frontmatter differs from the registered schedule/wake
	JobStateSourceChanged    = "source_changed"    // the file differs from the approved version, which runs
)

// Job alert kinds; each is also an orchestration event kind
// (automation_job_<kind>) and an attention item.
const (
	JobAlertBroken     = "broken"
	JobAlertDrifted    = "drifted"
	JobAlertSuppressed = "suppressed"
	JobAlertWakeFailed = "wake_failed"
	// JobAlertEventsFailed: the script kept failing on events it subscribes
	// to, and they were given up on.
	JobAlertEventsFailed = "events_failed"
	// JobAlertUpdate: a new version of a script that comes with Tandem waits
	// for the user, or conflicts with their changes.
	JobAlertUpdate = "update"
)

// AutomationJob.PausedBy values.
const (
	PausedByUser      = "user"
	PausedByScheduler = "scheduler"
	// PausedBySetup: it comes with Tandem and is off, because the user
	// unregistered it or changed it before it ever ran.
	PausedBySetup = "setup"
)

// JobHealth is a registered job's current state, derived from the job row
// and its script file on every read.
//
//ts:name AutomationJobHealth
type JobHealth struct {
	State  string `json:"state" ts:"AutomationJobState"`
	Detail string `json:"detail,omitempty"`
	// Review is the file's version, if the user has to approve it.
	Review *SourceReview `json:"review,omitempty"`
}

// JobAlert is a job condition the user should hear about. Key identifies the
// occurrence (the alert is published once per key).
type JobAlert struct {
	Kind   string
	Job    storepkg.AutomationJob
	Key    string
	Detail string
}

// wakeHoldCap bounds how long one wake session holds back a job's scheduled
// runs: a wake session left open must not stop a script for good.
const wakeHoldCap = 12 * time.Hour

// WakeHold is the wake session currently holding back a job's scheduled
// runs (its wake.suppression policy).
type WakeHold struct {
	SessionID string `json:"sessionId"`
	// Since is when the run woke the session; Until is when the hold lapses
	// even if the session stays open (unix ms).
	Since int64 `json:"since"`
	Until int64 `json:"until"`
}

// WakeHold reports the wake session holding back job's scheduled runs, or nil
// when the next occurrence may run. Under until_closed any open wake session
// holds the job; under while_active only a working or blocked one does. A
// session woken more than wakeHoldCap ago holds nothing.
func (s *Service) WakeHold(job storepkg.AutomationJob) *WakeHold {
	wakeups, err := s.Store.AutomationWakeups(job.ID)
	if err != nil {
		slog.Warn("automation wake hold lookup failed", "job_id", job.ID, "error", err)
		return nil
	}
	oldest := s.now().Add(-wakeHoldCap).UnixMilli()
	for _, wakeup := range wakeups { // newest first
		if wakeup.CreatedAt < oldest {
			break
		}
		if wakeup.SessionID == nil || !s.wakeSessionHolds(job, *wakeup.SessionID) {
			continue
		}
		return &WakeHold{SessionID: *wakeup.SessionID, Since: wakeup.CreatedAt, Until: wakeup.CreatedAt + wakeHoldCap.Milliseconds()}
	}
	return nil
}

func (s *Service) wakeSessionHolds(job storepkg.AutomationJob, sessionID string) bool {
	if job.WakeSuppression == WakeSuppressionWhileActive {
		if s.Agents == nil {
			return false
		}
		agent := s.Agents.Get(sessionID)
		if agent == nil {
			return false
		}
		status := string(agent.Status())
		return status == "working" || status == "blocked"
	}
	agent, err := s.Store.Session(sessionID)
	return err == nil && agent != nil && agent.ClosedAt == nil
}

// RunJobNow runs a registered job at once (Scheduler.RunNow).
func (s *Service) RunJobNow(id string) error {
	if s.scheduler == nil {
		return errors.New("the automation scheduler is not running")
	}
	return s.scheduler.RunNow(id)
}

// AutomationWakeup is the wakeup a run caused, or nil.
func (s *Service) AutomationWakeup(runID string) (*storepkg.AutomationWakeup, error) {
	return s.Store.AutomationWakeup(runID)
}

func isMissingScript(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// registeredSpecHash is the ManifestHash a job records at registration.
func registeredSpecHash(manifest Manifest) string {
	sum := sha256.Sum256(MarshalRegisteredSpec(manifest))
	return hex.EncodeToString(sum[:])
}

// JobHealth reports whether a job can run as registered.
func (s *Service) JobHealth(job storepkg.AutomationJob) JobHealth {
	broken := !job.Enabled && job.PausedBy == PausedByScheduler
	root, err := repositoryRootFromID(job.RepositoryID)
	if err != nil && !broken {
		return JobHealth{State: JobStateMissing, Detail: err.Error()}
	}
	var versions scriptVersions
	if err == nil {
		versions, err = s.scriptVersions(repository{ID: job.RepositoryID, Root: root}, job.ScriptPath)
	}
	if err != nil {
		if broken {
			return JobHealth{State: JobStateBroken, Detail: job.PausedReason}
		}
		if isMissingScript(err) {
			return JobHealth{State: JobStateMissing, Detail: err.Error()}
		}
		return JobHealth{State: JobStateInvalid, Detail: err.Error()}
	}
	proposal, proposalErr := versions.proposal()
	var review *SourceReview
	if proposal != nil {
		review, proposalErr = s.sourceReview(repository{ID: job.RepositoryID, Root: root}, proposal)
	}
	health := JobHealth{State: JobStateBroken, Detail: job.PausedReason}
	if !broken {
		health = s.jobHealth(job, versions, proposalErr)
	}
	health.Review = review
	return health
}

func (s *Service) jobHealth(job storepkg.AutomationJob, versions scriptVersions, proposalErr error) JobHealth {
	if !job.Enabled {
		if job.PausedBy == PausedBySetup {
			return JobHealth{State: JobStateOff, Detail: "this script comes with Tandem and does nothing until you turn it on"}
		}
		return JobHealth{State: JobStatePaused, Detail: job.PausedReason}
	}
	script, err := versions.runnable()
	if err != nil {
		return JobHealth{State: JobStateAwaitingApproval, Detail: errSourceUnapproved.Error()}
	}
	if missing, err := s.missingGrants(repository{ID: job.RepositoryID}, script); err != nil {
		return JobHealth{State: JobStateAwaitingApproval, Detail: err.Error()}
	} else if len(missing) > 0 {
		return JobHealth{State: JobStateAwaitingApproval, Detail: "repository MCP grant is required for " + missing[0].Name}
	}
	if versions.changed() {
		detail := "the script file differs from the version you approved, which keeps running"
		if proposalErr != nil {
			detail += "; the file cannot be approved as it is: " + proposalErr.Error()
		}
		return JobHealth{State: JobStateSourceChanged, Detail: detail}
	}
	if registeredSpecHash(script.Manifest) != job.ManifestHash {
		return JobHealth{State: JobStateDrifted, Detail: "the script's schedule, events, browser or wake frontmatter changed since it was registered; register it again to apply"}
	}
	return JobHealth{State: JobStateOK}
}

// AutomationJobs, AutomationRuns and SetAutomationJobEnabled serve the
// browser's automation view.
func (s *Service) AutomationJobs(repositoryID string) ([]storepkg.AutomationJob, error) {
	return s.Store.AutomationJobs(repositoryID)
}

func (s *Service) AutomationRuns(jobID string, limit int) ([]storepkg.AutomationRun, error) {
	return s.Store.AutomationRuns(jobID, limit)
}

// SetAutomationJobEnabled is the user's pause/resume. Resuming clears the
// job's broken alert.
func (s *Service) SetAutomationJobEnabled(id string, enabled bool) error {
	if enabled {
		job, err := s.Store.AutomationJob(id)
		if err != nil {
			return err
		}
		if job != nil && job.PausedBy == PausedBySetup {
			if err := s.checkApproved(*job); err != nil {
				return err
			}
		}
	}
	if err := s.Store.SetAutomationJobEnabled(id, enabled, PausedByUser, ""); err != nil {
		return err
	}
	slog.Info("automation job enabled changed", "job_id", id, "enabled", enabled, "by", PausedByUser)
	s.subscriptionsChanged()
	if enabled {
		s.clearAlerts(id, JobAlertBroken)
	}
	return nil
}

// UnregisterJob deletes a registered job. Its runs stay in history (the run's
// job reference is cleared) and its alerts are resolved.
func (s *Service) UnregisterJob(id string) error {
	job, err := s.Store.AutomationJob(id)
	if err != nil {
		return err
	}
	if job == nil {
		return fmt.Errorf("no such automation job: %s", id)
	}
	if err := s.Store.DeleteAutomationJob(id); err != nil {
		return err
	}
	slog.Info("automation job unregistered", "job_id", id, "script", job.ScriptPath, "repository", job.RepositoryID)
	s.subscriptionsChanged()
	s.clearAlerts(id, JobAlertBroken, JobAlertDrifted, JobAlertSuppressed, JobAlertWakeFailed, JobAlertEventsFailed, JobAlertUpdate)
	return nil
}

// SyncJob registers a job again from its script's current frontmatter, as
// scripts_preapprove {registerSchedule: true} would. Only the user calls it,
// which approves the events the script subscribes to. A job the user paused
// stays paused; a job the scheduler paused is resumed, since its script loads
// again, and one that came with Tandem is turned on.
//
// A script version that needs the user's approval is approved by reviewToken,
// the SourceReview.Token of the change they were shown, along with the MCP
// tools it listed; without it, or when any of that changed since, nothing
// happens. A script that needs no such review is refused while it lacks a
// tool grant.
func (s *Service) SyncJob(id, reviewToken string) (storepkg.AutomationJob, error) {
	job, err := s.Store.AutomationJob(id)
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	if job == nil {
		return storepkg.AutomationJob{}, fmt.Errorf("no such automation job: %s", id)
	}
	root, err := repositoryRootFromID(job.RepositoryID)
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	repo := repository{ID: job.RepositoryID, Root: root}
	versions, err := s.scriptVersions(repo, job.ScriptPath)
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	proposal, err := versions.proposal()
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	script := versions.file
	if proposal != nil {
		review, err := s.sourceReview(repo, proposal)
		if err != nil {
			return storepkg.AutomationJob{}, err
		}
		if review.Token != reviewToken {
			slog.Warn("automation job sync refused: its script's change was not reviewed", "job_id", id, "script", script.Path, "reviewed", reviewToken != "")
			if reviewToken == "" {
				return storepkg.AutomationJob{}, fmt.Errorf("%s has a change you have not approved; review it first", script.Path)
			}
			return storepkg.AutomationJob{}, fmt.Errorf("%s changed since the version you reviewed; review the change again", script.Path)
		}
		approvalID := "automation-review-" + randomID()
		if err := s.approveSource(repo, proposal, approvalID); err != nil {
			return storepkg.AutomationJob{}, err
		}
		if err := s.grantTools(repo, review.Tools, approvalID); err != nil {
			return storepkg.AutomationJob{}, err
		}
	} else if missing, err := s.missingGrants(repo, script); err != nil {
		return storepkg.AutomationJob{}, err
	} else if len(missing) > 0 {
		return storepkg.AutomationJob{}, fmt.Errorf("%s needs the repository MCP grant for %s; approve it from a session with scripts_preapprove", script.Path, missing[0].Name)
	}
	synced, err := s.registerJob(repo, script)
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	if !job.Enabled && job.PausedBy == PausedByUser {
		if err := s.Store.SetAutomationJobEnabled(id, false, PausedByUser, job.PausedReason); err != nil {
			return storepkg.AutomationJob{}, err
		}
		synced.Enabled = false
	}
	slog.Info("automation job synced from script", "job_id", id, "script", job.ScriptPath, "repository", job.RepositoryID, "enabled", synced.Enabled)
	return synced, nil
}

func (s *Service) subscriptionsChanged() {
	if s.SubscriptionsChanged != nil {
		s.SubscriptionsChanged()
	}
}

func (s *Service) alert(a JobAlert) {
	slog.Warn("automation job alert", "kind", a.Kind, "job_id", a.Job.ID, "script", a.Job.ScriptPath, "repository", a.Job.RepositoryID, "detail", a.Detail)
	if s.Alerted != nil {
		s.Alerted(a)
	}
}

// wakeFailure marks an execute error that means the script ran but the agent
// it should have woken was not reached.
type wakeFailure struct{ err error }

func (e *wakeFailure) Error() string { return e.err.Error() }
func (e *wakeFailure) Unwrap() error { return e.err }

// noteWake alerts when a job's wake reached no one, once per distinct error
// until a wake gets through (or the job is registered again). The agent that
// should have dealt with the run is the one missing, so only the user is left
// to tell.
func (s *Service) noteWake(job storepkg.AutomationJob, result InvocationResult, err error) {
	var failure *wakeFailure
	switch {
	case errors.As(err, &failure):
		detail := failure.Error()
		if previous, loaded := s.failedWakes.Swap(job.ID, detail); loaded && previous == detail {
			return
		}
		s.alert(JobAlert{Kind: JobAlertWakeFailed, Job: job, Key: result.RunID,
			Detail: fmt.Sprintf("a run (%s) could not wake anyone: %s", result.Status, detail)})
	case err == nil && result.AgentProfile != "":
		s.clearAlerts(job.ID, JobAlertWakeFailed)
	}
}

func (s *Service) clearAlerts(jobID string, kinds ...string) {
	if slices.Contains(kinds, JobAlertWakeFailed) {
		s.failedWakes.Delete(jobID)
	}
	if s.AlertsCleared != nil {
		s.AlertsCleared(jobID, kinds)
	}
}
