package automation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

// Job health states, as list_automation reports them.
const (
	JobStateOK               = "ok"
	JobStatePaused           = "paused"            // paused by the user
	JobStateBroken           = "broken"            // paused by the scheduler: its script kept failing to load
	JobStateMissing          = "missing"           // the repository or script file is gone
	JobStateInvalid          = "invalid"           // the script no longer parses
	JobStateAwaitingApproval = "awaiting_approval" // a requested tool has no repository grant
	JobStateDrifted          = "drifted"           // frontmatter differs from the registered schedule/wake
)

// Job alert kinds; each is also an orchestration event kind
// (automation_job_<kind>) and an attention item.
const (
	JobAlertBroken     = "broken"
	JobAlertDrifted    = "drifted"
	JobAlertSuppressed = "suppressed"
)

// PausedByUser and PausedByScheduler are the AutomationJob.PausedBy values.
const (
	PausedByUser      = "user"
	PausedByScheduler = "scheduler"
)

// JobHealth is a registered job's current state, derived from the job row
// and its script file on every read.
type JobHealth struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// JobAlert is a job condition the user should hear about. Key identifies the
// occurrence (the alert is published once per key).
type JobAlert struct {
	Kind   string
	Job    storepkg.AutomationJob
	Key    string
	Detail string
}

func isMissingScript(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// registeredSpecHash is the ManifestHash a job records at registration.
func registeredSpecHash(manifest Manifest) string {
	sum := sha256.Sum256(MarshalRegisteredSpec(manifest))
	return hex.EncodeToString(sum[:])
}

// JobHealth reports whether a job can run as registered.
func (s *Service) JobHealth(job storepkg.AutomationJob) JobHealth {
	if !job.Enabled && job.PausedBy == PausedByScheduler {
		return JobHealth{State: JobStateBroken, Detail: job.PausedReason}
	}
	root, err := repositoryRootFromID(job.RepositoryID)
	if err != nil {
		return JobHealth{State: JobStateMissing, Detail: err.Error()}
	}
	script, err := LoadScript(root, job.ScriptPath)
	if err != nil {
		if isMissingScript(err) {
			return JobHealth{State: JobStateMissing, Detail: err.Error()}
		}
		return JobHealth{State: JobStateInvalid, Detail: err.Error()}
	}
	if !job.Enabled {
		return JobHealth{State: JobStatePaused, Detail: job.PausedReason}
	}
	for _, tool := range script.Manifest.Tools {
		granted, grantErr := s.Store.RepositoryHasToolGrant(job.RepositoryID, tool.Name)
		if grantErr != nil {
			return JobHealth{State: JobStateAwaitingApproval, Detail: grantErr.Error()}
		}
		if !granted {
			return JobHealth{State: JobStateAwaitingApproval, Detail: "repository MCP grant is required for " + tool.Name}
		}
	}
	if registeredSpecHash(script.Manifest) != job.ManifestHash {
		return JobHealth{State: JobStateDrifted, Detail: "the script's schedule, browser or wake frontmatter changed since it was registered; register it again to apply"}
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
	if err := s.Store.SetAutomationJobEnabled(id, enabled, PausedByUser, ""); err != nil {
		return err
	}
	slog.Info("automation job enabled changed", "job_id", id, "enabled", enabled, "by", PausedByUser)
	if enabled {
		s.clearAlerts(id, JobAlertBroken)
	}
	return nil
}

func (s *Service) alert(a JobAlert) {
	slog.Warn("automation job alert", "kind", a.Kind, "job_id", a.Job.ID, "script", a.Job.ScriptPath, "repository", a.Job.RepositoryID, "detail", a.Detail)
	if s.Alerted != nil {
		s.Alerted(a)
	}
}

func (s *Service) clearAlerts(jobID string, kinds ...string) {
	if s.AlertsCleared != nil {
		s.AlertsCleared(jobID, kinds)
	}
}
