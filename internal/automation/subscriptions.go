package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/orchestration"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

const (
	// maxEventBatch bounds the events one run receives.
	maxEventBatch = 50
	// eventRunTimeout ends a run that handles events: until it finishes, the
	// job's later events wait.
	eventRunTimeout = 10 * time.Minute
	// eventStoreRetry is how long to wait after a database error.
	eventStoreRetry = 30 * time.Second
)

// eventBackoff is the wait before each redelivery of an event whose run
// failed. After the last one the event is given up on.
var eventBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}

// StartEvents begins delivering queued events to subscribed scripts. Call it
// once scripts can reach the daemon: a run that fails for lack of it would
// cost its events an attempt.
func (s *Scheduler) StartEvents(ctx context.Context) {
	go func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.eventKick:
			case <-timer.C:
			}
			timer.Stop()
			if next := s.deliverDue(ctx); !next.IsZero() {
				timer.Reset(max(next.Sub(s.now()), 0))
			}
		}
	}()
}

// EventsQueued tells the scheduler that a job's event queue changed.
func (s *Scheduler) EventsQueued() {
	select {
	case s.eventKick <- struct{}{}:
	default:
	}
}

// deliverDue starts a run for every idle job with a due event and returns
// when the next event is due, zero for none. A job that is running is looked
// at again when its run ends.
func (s *Scheduler) deliverDue(ctx context.Context) time.Time {
	now := s.now()
	due, err := s.Service.Store.AutomationEventsDue()
	if err != nil {
		slog.Error("automation event queue scan failed", "error", err)
		return now.Add(eventStoreRetry)
	}
	var next time.Time
	soonest := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	for jobID, ms := range due {
		if at := time.UnixMilli(ms); at.After(now) {
			soonest(at)
			continue
		}
		if !s.claim(jobID) {
			continue
		}
		job, batch, err := s.nextBatch(jobID, now)
		if err != nil {
			slog.Error("automation event batch load failed", "job_id", jobID, "error", err)
			soonest(now.Add(eventStoreRetry))
		}
		if err != nil || len(batch) == 0 {
			s.release(jobID)
			continue
		}
		s.launch(ctx, *job, func() { s.deliver(ctx, *job, batch) })
	}
	return next
}

func (s *Scheduler) nextBatch(jobID string, now time.Time) (*storepkg.AutomationJob, []storepkg.AutomationEvent, error) {
	job, err := s.Service.Store.AutomationJob(jobID)
	if err != nil || job == nil || !job.Enabled {
		return nil, nil, err
	}
	batch, err := s.Service.Store.AutomationEventBatch(jobID, now.UnixMilli(), maxEventBatch, len(eventBackoff)+1)
	return job, batch, err
}

// deliver runs a job once for batch, whose events share a causation chain and
// a number of failed attempts, and settles them by the run's outcome.
func (s *Scheduler) deliver(ctx context.Context, job storepkg.AutomationJob, batch []storepkg.AutomationEvent) {
	attempt := batch[0].Attempts + 1
	last := attempt > len(eventBackoff)
	log := slog.With("job_id", job.ID, "script", job.ScriptPath, "repository", job.RepositoryID, "events", len(batch), "attempt", attempt)
	inv := invocation{trigger: triggerEvent, retrying: !last, timeout: eventRunTimeout}
	for _, queued := range batch {
		var ev orchestration.ScriptEvent
		if err := json.Unmarshal([]byte(queued.Payload), &ev); err != nil {
			log.Error("queued automation event unreadable", "event_kind", queued.Kind, "event_id", queued.ID, "error", err)
			continue
		}
		ev.Attempt = attempt
		inv.events = append(inv.events, ev)
	}
	if batch[0].Chain != "" {
		if err := json.Unmarshal([]byte(batch[0].Chain), &inv.chain); err != nil {
			log.Error("queued automation event chain unreadable", "error", err)
		}
	}
	inv.chain = append(inv.chain, job.ID)
	log.Info("delivering events to a subscribed script", "first_event_kind", batch[0].Kind, "first_event_id", batch[0].ID)
	result, err := s.runJob(ctx, job, s.now(), inv)
	if ctx.Err() != nil {
		// Cut off by daemon shutdown: the events stay due for the next start.
		return
	}
	log = log.With("run_id", result.RunID)
	failure := eventFailure(result, err)
	switch {
	case failure == "":
		err = s.Service.Store.CompleteAutomationEvents(batch)
		log.Info("subscribed script handled its events", "status", result.Status)
	case last:
		err = s.Service.Store.FailAutomationEvents(batch, 0, true)
		log.Error("giving up on events a subscribed script keeps failing on", "failure", failure)
		s.alertEventsFailed(job, batch, attempt, failure)
	default:
		wait := eventBackoff[attempt-1]
		err = s.Service.Store.FailAutomationEvents(batch, s.now().Add(wait).UnixMilli(), false)
		log.Warn("subscribed script failed; its events will be delivered again", "failure", failure, "retry_in", wait.String())
	}
	if err != nil {
		log.Error("automation events not settled; they will be delivered again", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(eventStoreRetry):
		}
	}
}

// eventFailure says why a run did not handle its events, "" if it did. A run
// that worked but could not wake its agent has handled them (see noteWake).
func eventFailure(result InvocationResult, err error) string {
	if result.Status == "failed" {
		lines := strings.Split(strings.TrimSpace(result.Stderr), "\n")
		return clipText(fmt.Sprintf("exit code %d: %s", result.ExitCode, strings.TrimSpace(lines[len(lines)-1])), 300)
	}
	var wake *wakeFailure
	if err != nil && !errors.As(err, &wake) {
		return clipText(err.Error(), 300)
	}
	return ""
}

func clipText(s string, n int) string {
	if runes := []rune(s); len(runes) > n {
		return string(runes[:n-1]) + "…"
	}
	return s
}

func (s *Scheduler) alertEventsFailed(job storepkg.AutomationJob, batch []storepkg.AutomationEvent, attempts int, failure string) {
	_, failed, err := s.Service.Store.AutomationEventCounts(job.ID)
	if err != nil || failed == 0 {
		failed = len(batch)
	}
	s.Service.alert(JobAlert{Kind: JobAlertEventsFailed, Job: job, Key: fmt.Sprintf("%d:%d", batch[0].Seq, s.now().UnixMilli()),
		Detail: fmt.Sprintf("gave up on %d event(s) after %d attempts each. Last error: %s. \"Run now\" delivers them again.", failed, attempts, failure)})
}

// EventCounts returns how many events a job still has to handle and how many
// were given up on.
func (s *Service) EventCounts(jobID string) (pending, failed int, err error) {
	return s.Store.AutomationEventCounts(jobID)
}

func (m Manifest) wakeProfile() string {
	if m.Wake == nil {
		return ""
	}
	return m.Wake.AgentProfile
}

// registeredEvents is the JSON a job stores for the events its script
// declares, nil for none.
func registeredEvents(m Manifest) (json.RawMessage, []orchestration.Match, error) {
	if len(m.Events) == 0 {
		return nil, nil, nil
	}
	matches, err := orchestration.NormalizeSubscription(m.Events, m.wakeProfile())
	if err != nil {
		return nil, nil, fmt.Errorf("@tandem events: %w", err)
	}
	raw, err := json.Marshal(matches)
	return raw, matches, err
}

// unapprovedEvents returns the events script declares if the user has not
// approved them yet: they, or the paddler they are matched for, differ from
// the registered ones.
func (s *Service) unapprovedEvents(repo repository, script Script) ([]orchestration.Match, error) {
	raw, matches, err := registeredEvents(script.Manifest)
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	job, err := s.jobForScript(repo.ID, script.Path)
	if err != nil {
		return nil, err
	}
	if job != nil && bytes.Equal(job.Events, raw) &&
		orchestration.SubscriptionOwner(job.DefaultAgentProfile) == orchestration.SubscriptionOwner(script.Manifest.wakeProfile()) {
		return nil, nil
	}
	return matches, nil
}

func (s *Service) jobForScript(repositoryID, path string) (*storepkg.AutomationJob, error) {
	jobs, err := s.Store.AutomationJobs(repositoryID)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		if jobs[i].ScriptPath == path {
			return &jobs[i], nil
		}
	}
	return nil, nil
}
