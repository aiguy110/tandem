package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// AutomationEventGather is how long a new event waits in a job's queue, so
// events that arrive together reach the script in one run.
const AutomationEventGather = 2 * time.Second

// AutomationEvent is one bus event queued for a subscribed script job. The
// row is deleted once a run handles it, and kept with Failed set when the
// scheduler gives up on it.
type AutomationEvent struct {
	Seq       int64
	JobID     string
	Kind, ID  string // the bus event
	Payload   string // the event as the script receives it, JSON
	Chain     string // the event's causation chain, a JSON array or ""
	Attempts  int    // failed runs so far
	NextAt    int64  // unix ms
	CreatedAt int64
	Failed    bool
}

// AutomationSubscriptions returns the enabled jobs that subscribe to events.
func (s *Store) AutomationSubscriptions() ([]AutomationJob, error) {
	return s.automationJobs(" WHERE enabled = 1 AND events != ''")
}

// AutomationEventsDue maps each enabled job with queued events to when its
// earliest one is due (unix ms).
func (s *Store) AutomationEventsDue() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT q.jobId, MIN(q.nextAt) FROM automation_event_queue AS q
JOIN automation_jobs AS j ON j.id = q.jobId AND j.enabled = 1 WHERE q.failed = 0 GROUP BY q.jobId`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// AutomationEventBatch returns the events a job's next run should handle:
// the oldest one due at now, plus others with the same causation chain and
// number of failed attempts, up to limit. An event on its last of maxAttempts
// attempts comes alone, so one bad event cannot fail the rest with it.
func (s *Store) AutomationEventBatch(jobID string, now int64, limit, maxAttempts int) ([]AutomationEvent, error) {
	var chain string
	var attempts int
	err := s.db.QueryRow(`SELECT chain, attempts FROM automation_event_queue
WHERE jobId = ? AND failed = 0 AND nextAt <= ? ORDER BY seq LIMIT 1`, jobID, now).Scan(&chain, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if attempts+1 >= maxAttempts {
		limit = 1
	}
	rows, err := s.db.Query(`SELECT seq, jobId, eventKind, eventId, payload, chain, attempts, nextAt, createdAt, failed
FROM automation_event_queue WHERE jobId = ? AND failed = 0 AND chain = ? AND attempts = ? AND (nextAt <= ? OR attempts = 0)
ORDER BY seq LIMIT ?`, jobID, chain, attempts, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutomationEvent
	for rows.Next() {
		var e AutomationEvent
		if err := rows.Scan(&e.Seq, &e.JobID, &e.Kind, &e.ID, &e.Payload, &e.Chain, &e.Attempts, &e.NextAt, &e.CreatedAt, &e.Failed); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func eventSeqs(events []AutomationEvent) (placeholders string, args []any) {
	args = make([]any, len(events))
	for i, e := range events {
		args[i] = e.Seq
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", len(events)), ",") + ")", args
}

// CompleteAutomationEvents removes handled events from the queue.
func (s *Store) CompleteAutomationEvents(events []AutomationEvent) error {
	in, args := eventSeqs(events)
	_, err := s.db.Exec("DELETE FROM automation_event_queue WHERE seq IN "+in, args...)
	return err
}

// FailAutomationEvents counts a failed attempt at events. They are due again
// at nextAt, or, with giveUp, stay in the queue as failed.
func (s *Store) FailAutomationEvents(events []AutomationEvent, nextAt int64, giveUp bool) error {
	in, args := eventSeqs(events)
	_, err := s.db.Exec("UPDATE automation_event_queue SET attempts = attempts + 1, nextAt = ?, failed = ? WHERE seq IN "+in,
		append([]any{nextAt, boolToInt(giveUp)}, args...)...)
	return err
}

// RequeueAutomationEvents makes a job's failed events due again with fresh
// attempts, and returns how many there were.
func (s *Store) RequeueAutomationEvents(jobID string) (int64, error) {
	res, err := s.db.Exec("UPDATE automation_event_queue SET failed = 0, attempts = 0, nextAt = ? WHERE jobId = ? AND failed = 1", s.now().UnixMilli(), jobID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClearAutomationEvents empties a job's queue.
func (s *Store) ClearAutomationEvents(jobID string) error {
	_, err := s.db.Exec("DELETE FROM automation_event_queue WHERE jobId = ?", jobID)
	return err
}

// AutomationEventCounts returns how many events a job still has to handle and
// how many were given up on.
func (s *Store) AutomationEventCounts(jobID string) (pending, failed int, err error) {
	err = s.db.QueryRow(`SELECT COALESCE(SUM(failed = 0), 0), COALESCE(SUM(failed = 1), 0)
FROM automation_event_queue WHERE jobId = ?`, jobID).Scan(&pending, &failed)
	return pending, failed, err
}

// PruneAutomationEvents deletes given-up events queued before the cutoff
// (unix ms).
func (s *Store) PruneAutomationEvents(before int64) (int64, error) {
	res, err := s.db.Exec("DELETE FROM automation_event_queue WHERE failed = 1 AND createdAt < ?", before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
