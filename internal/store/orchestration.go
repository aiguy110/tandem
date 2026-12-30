package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// Orchestration state (docs/orchestration.md, "Step 3 design"): triggers with
// their durable debounce windows and fire log, paddler timers, standing
// intents and the notes they inject. Like the inbox these tables are created
// by Open's additive migrations rather than the schema contract.
const orchestrationSchema = `
CREATE TABLE IF NOT EXISTS orchestration_triggers (
        id              TEXT PRIMARY KEY,
        owner           TEXT NOT NULL,
        name            TEXT NOT NULL,
        spec            TEXT NOT NULL,
        debounceSec     INTEGER NOT NULL,
        maxPerHour      INTEGER NOT NULL,
        status          TEXT NOT NULL CHECK (status IN ('proposed', 'active', 'paused', 'escalated')),
        reason          TEXT NOT NULL DEFAULT '',
        proposerSession TEXT NOT NULL DEFAULT '',
        createdAt       INTEGER NOT NULL,
        lastFiredAt     INTEGER,
        fires           INTEGER NOT NULL DEFAULT 0
      );
CREATE TABLE IF NOT EXISTS orchestration_trigger_pending (
        triggerId TEXT NOT NULL REFERENCES orchestration_triggers(id) ON DELETE CASCADE,
        eventKind TEXT NOT NULL,
        eventId   TEXT NOT NULL,
        summary   TEXT NOT NULL,
        chain     TEXT NOT NULL DEFAULT '',
        sessionId TEXT NOT NULL DEFAULT '',
        at        INTEGER NOT NULL,
        PRIMARY KEY (triggerId, eventKind, eventId)
      );
CREATE TABLE IF NOT EXISTS orchestration_trigger_fires (
        triggerId TEXT NOT NULL REFERENCES orchestration_triggers(id) ON DELETE CASCADE,
        at        INTEGER NOT NULL,
        events    INTEGER NOT NULL
      );
CREATE INDEX IF NOT EXISTS orchestration_trigger_fires_at ON orchestration_trigger_fires(triggerId, at);
CREATE TABLE IF NOT EXISTS orchestration_timers (
        id         TEXT PRIMARY KEY,
        slug       TEXT NOT NULL,
        note       TEXT NOT NULL,
        fireAt     INTEGER NOT NULL,
        status     TEXT NOT NULL CHECK (status IN ('armed', 'fired', 'cancelled')),
        createdAt  INTEGER NOT NULL,
        finishedAt INTEGER,
        thread     TEXT NOT NULL DEFAULT '',
        setBy      TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS orchestration_timers_armed ON orchestration_timers(fireAt) WHERE status = 'armed';
CREATE INDEX IF NOT EXISTS orchestration_timers_slug ON orchestration_timers(slug, status);
CREATE TABLE IF NOT EXISTS orchestration_intents (
        id          TEXT PRIMARY KEY,
        slug        TEXT NOT NULL,
        description TEXT NOT NULL,
        match       TEXT NOT NULL,
        action      TEXT NOT NULL CHECK (action IN ('inject', 'wake')),
        status      TEXT NOT NULL CHECK (status IN ('armed', 'fired', 'done', 'expired', 'cancelled')),
        fires       INTEGER NOT NULL DEFAULT 0,
        maxFires    INTEGER NOT NULL,
        cooldownSec INTEGER NOT NULL,
        lastFiredAt INTEGER,
        expiresAt   INTEGER NOT NULL,
        createdAt   INTEGER NOT NULL,
        finishedAt  INTEGER,
        thread      TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS orchestration_intents_live ON orchestration_intents(slug) WHERE status IN ('armed', 'fired');
CREATE TABLE IF NOT EXISTS orchestration_intent_notes (
        seq       INTEGER PRIMARY KEY,
        slug      TEXT NOT NULL,
        intentId  TEXT NOT NULL,
        text      TEXT NOT NULL,
        createdAt INTEGER NOT NULL
      );
CREATE INDEX IF NOT EXISTS orchestration_intent_notes_slug ON orchestration_intent_notes(slug, seq);
CREATE TABLE IF NOT EXISTS orchestration_schedules (
        slug     TEXT NOT NULL,
        name     TEXT NOT NULL,
        cron     TEXT NOT NULL,
        timezone TEXT NOT NULL DEFAULT '',
        note     TEXT NOT NULL,
        nextAt   INTEGER NOT NULL,
        lastAt   INTEGER,
        PRIMARY KEY (slug, name)
      );
CREATE TABLE IF NOT EXISTS automation_event_queue (
        seq       INTEGER PRIMARY KEY,
        jobId     TEXT NOT NULL REFERENCES automation_jobs(id) ON DELETE CASCADE,
        eventKind TEXT NOT NULL,
        eventId   TEXT NOT NULL,
        payload   TEXT NOT NULL,
        chain     TEXT NOT NULL DEFAULT '',
        attempts  INTEGER NOT NULL DEFAULT 0,
        nextAt    INTEGER NOT NULL,
        createdAt INTEGER NOT NULL,
        failed    INTEGER NOT NULL DEFAULT 0,
        UNIQUE (jobId, eventKind, eventId)
      );
`

// ErrOrchestrationLimit reports that a paddler already has the maximum
// number of armed timers or intents.
var ErrOrchestrationLimit = errors.New("orchestration limit reached")

// OrchTrigger is one stored trigger. Spec is the JSON trigger spec; Name,
// DebounceSec and MaxPerHour duplicate its effective values for queries.
type OrchTrigger struct {
	ID              string
	Owner           string
	Name            string
	Spec            string
	DebounceSec     int
	MaxPerHour      int
	Status          string
	Reason          string
	ProposerSession string
	CreatedAt       int64
	LastFiredAt     int64
	Fires           int
	// Declared marks a trigger written in its paddler's paddler.md; the
	// paddler's wake reconciliation owns it.
	Declared bool
	// Replaces is, on a proposal, the trigger it updates in place once
	// approved; "" for a new trigger.
	Replaces string
}

const orchTriggerColumns = `id, owner, name, spec, debounceSec, maxPerHour, status, reason, proposerSession, createdAt, COALESCE(lastFiredAt, 0), fires, declared, replaces`

func scanOrchTrigger(row scanner) (*OrchTrigger, error) {
	var t OrchTrigger
	if err := row.Scan(&t.ID, &t.Owner, &t.Name, &t.Spec, &t.DebounceSec, &t.MaxPerHour, &t.Status, &t.Reason, &t.ProposerSession, &t.CreatedAt, &t.LastFiredAt, &t.Fires, &t.Declared, &t.Replaces); err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) AddOrchestrationTrigger(t OrchTrigger) error {
	if t.CreatedAt == 0 {
		t.CreatedAt = s.now().UnixMilli()
	}
	_, err := s.db.Exec(`INSERT INTO orchestration_triggers (id, owner, name, spec, debounceSec, maxPerHour, status, reason, proposerSession, createdAt, replaces)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.ID, t.Owner, t.Name, t.Spec, t.DebounceSec, t.MaxPerHour, t.Status, t.Reason, t.ProposerSession, t.CreatedAt, t.Replaces)
	return err
}

// ProposeOrchestrationTriggerReplacement records a proposal that replaces
// another trigger and deletes older pending proposals for the same target,
// returning their IDs. A target may have one pending replacement.
func (s *Store) ProposeOrchestrationTriggerReplacement(t OrchTrigger) ([]string, error) {
	if t.CreatedAt == 0 {
		t.CreatedAt = s.now().UnixMilli()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM orchestration_triggers WHERE replaces = ? AND status = 'proposed'`, t.Replaces)
	if err != nil {
		return nil, err
	}
	var superseded []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		superseded = append(superseded, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM orchestration_triggers WHERE replaces = ? AND status = 'proposed'`, t.Replaces); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO orchestration_triggers (id, owner, name, spec, debounceSec, maxPerHour, status, reason, proposerSession, createdAt, replaces)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.ID, t.Owner, t.Name, t.Spec, t.DebounceSec, t.MaxPerHour, t.Status, t.Reason, t.ProposerSession, t.CreatedAt, t.Replaces); err != nil {
		return nil, err
	}
	return superseded, tx.Commit()
}

// ReplaceOrchestrationTrigger approves a replacement proposal: the target
// takes the final spec and keeps its ID, status, fire history and pending
// window, and the proposal row is deleted. It reports false when the
// proposal is no longer pending or the target is gone or declared.
func (s *Store) ReplaceOrchestrationTrigger(proposalID, targetID, name, spec string, debounceSec, maxPerHour int) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM orchestration_triggers WHERE id = ? AND status = 'proposed' AND replaces = ?`, proposalID, targetID)
	if ok, err := affected(res, err); err != nil || !ok {
		return false, err
	}
	res, err = tx.Exec(`UPDATE orchestration_triggers SET name = ?, spec = ?, debounceSec = ?, maxPerHour = ?
WHERE id = ? AND status != 'proposed' AND declared = 0`, name, spec, debounceSec, maxPerHour, targetID)
	if ok, err := affected(res, err); err != nil || !ok {
		return false, err
	}
	return true, tx.Commit()
}

// OrchestrationTrigger returns the trigger, or nil when there is none.
func (s *Store) OrchestrationTrigger(id string) (*OrchTrigger, error) {
	t, err := scanOrchTrigger(s.db.QueryRow(`SELECT `+orchTriggerColumns+` FROM orchestration_triggers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

// OrchestrationTriggers lists triggers, oldest first. With statuses it
// returns only triggers in one of them.
func (s *Store) OrchestrationTriggers(statuses ...string) ([]OrchTrigger, error) {
	query := `SELECT ` + orchTriggerColumns + ` FROM orchestration_triggers`
	args := make([]any, 0, len(statuses))
	if len(statuses) > 0 {
		query += ` WHERE status IN (?` + strings.Repeat(", ?", len(statuses)-1) + `)`
		for _, status := range statuses {
			args = append(args, status)
		}
	}
	rows, err := s.db.Query(query+` ORDER BY createdAt, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchTrigger
	for rows.Next() {
		t, err := scanOrchTrigger(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ApproveOrchestrationTrigger activates a proposed trigger with its final
// (possibly human-edited) spec.
func (s *Store) ApproveOrchestrationTrigger(id, name, spec string, debounceSec, maxPerHour int) (bool, error) {
	res, err := s.db.Exec(`UPDATE orchestration_triggers SET status = 'active', name = ?, spec = ?, debounceSec = ?, maxPerHour = ?
WHERE id = ? AND status = 'proposed'`, name, spec, debounceSec, maxPerHour, id)
	return affected(res, err)
}

// SetOrchestrationTriggerStatus moves a trigger whose status is one of from.
// resetBudget forgets its fire history, so a resumed trigger starts with a
// full hourly budget.
func (s *Store) SetOrchestrationTriggerStatus(id, status string, from []string, resetBudget bool) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	args := []any{status, id}
	for _, f := range from {
		args = append(args, f)
	}
	res, err := tx.Exec(`UPDATE orchestration_triggers SET status = ? WHERE id = ? AND status IN (?`+strings.Repeat(", ?", len(from)-1)+`)`, args...)
	if ok, err := affected(res, err); err != nil || !ok {
		return false, err
	}
	if status != "active" {
		// Paused and escalated triggers drop what they had collected.
		if _, err := tx.Exec(`DELETE FROM orchestration_trigger_pending WHERE triggerId = ?`, id); err != nil {
			return false, err
		}
	}
	if resetBudget {
		if _, err := tx.Exec(`DELETE FROM orchestration_trigger_fires WHERE triggerId = ?`, id); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// DeleteOrchestrationTrigger removes a trigger with its pending window and
// fire log. onlyProposed restricts it to a pending proposal (a denial).
func (s *Store) DeleteOrchestrationTrigger(id string, onlyProposed bool) (bool, error) {
	query := `DELETE FROM orchestration_triggers WHERE id = ?`
	if onlyProposed {
		query += ` AND status = 'proposed'`
	}
	res, err := s.db.Exec(query, id)
	return affected(res, err)
}

// OrchTriggerStats is a trigger's fire count since a cutoff and the matches
// waiting in its debounce window.
type OrchTriggerStats struct {
	Fires, Pending int
}

func (s *Store) OrchestrationTriggerStats(since int64) (map[string]OrchTriggerStats, error) {
	rows, err := s.db.Query(`SELECT triggerId, COUNT(*), 0 FROM orchestration_trigger_fires WHERE at > ? GROUP BY triggerId
UNION ALL
SELECT triggerId, 0, COUNT(*) FROM orchestration_trigger_pending GROUP BY triggerId`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]OrchTriggerStats{}
	for rows.Next() {
		var id string
		var fires, pending int
		if err := rows.Scan(&id, &fires, &pending); err != nil {
			return nil, err
		}
		stats := out[id]
		stats.Fires += fires
		stats.Pending += pending
		out[id] = stats
	}
	return out, rows.Err()
}

// OrchPendingWindow is an active trigger's open debounce window.
type OrchPendingWindow struct {
	TriggerID   string
	DebounceSec int
	First, Last int64
}

func (s *Store) OrchestrationPendingWindows() ([]OrchPendingWindow, error) {
	rows, err := s.db.Query(`SELECT p.triggerId, t.debounceSec, MIN(p.at), MAX(p.at)
FROM orchestration_trigger_pending AS p JOIN orchestration_triggers AS t ON t.id = p.triggerId
WHERE t.status = 'active' GROUP BY p.triggerId`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchPendingWindow
	for rows.Next() {
		var w OrchPendingWindow
		if err := rows.Scan(&w.TriggerID, &w.DebounceSec, &w.First, &w.Last); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// OrchTriggerFire is the outcome of closing a trigger's debounce window.
type OrchTriggerFire struct {
	Trigger OrchTrigger
	// N numbers this trigger's fires; it is part of derived event IDs.
	N int
	// Summaries are the most recent coalesced matches, oldest first.
	Summaries []string
	Total     int
	// Chains holds each coalesced event's causation chain (as stored).
	Chains []string
	// SessionIDs are the distinct sessions the matches concerned, most
	// recent first.
	SessionIDs []string
	// Escalated means the hourly budget was spent: nothing was sent and the
	// trigger is now escalated.
	Escalated bool
	// InboxGone means the wake target paddler is missing or archived.
	InboxGone bool
}

// FireOrchestrationTrigger closes an active trigger's debounce window at now
// in one transaction: it checks the budget (fires after budgetSince), records
// the fire, and admits the inbox item inbox builds, if any. It returns nil
// when the trigger is not active or has nothing pending.
func (s *Store) FireOrchestrationTrigger(id string, now int64, maxSummaries int, budgetSince int64, inbox func(*OrchTriggerFire) *PaddlerInboxItem) (*OrchTriggerFire, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := scanOrchTrigger(tx.QueryRow(`SELECT `+orchTriggerColumns+` FROM orchestration_triggers WHERE id = ? AND status = 'active'`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT summary, chain, sessionId FROM orchestration_trigger_pending WHERE triggerId = ? ORDER BY at, rowid`, id)
	if err != nil {
		return nil, err
	}
	fire := &OrchTriggerFire{Trigger: *t}
	var sessions []string
	for rows.Next() {
		var summary, chain, sessionID string
		if err := rows.Scan(&summary, &chain, &sessionID); err != nil {
			rows.Close()
			return nil, err
		}
		fire.Total++
		fire.Summaries = append(fire.Summaries, summary)
		if chain != "" {
			fire.Chains = append(fire.Chains, chain)
		}
		if sessionID != "" {
			sessions = append(sessions, sessionID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if fire.Total == 0 {
		return nil, nil
	}
	if len(fire.Summaries) > maxSummaries {
		fire.Summaries = fire.Summaries[len(fire.Summaries)-maxSummaries:]
	}
	seen := map[string]bool{}
	for i := len(sessions) - 1; i >= 0; i-- {
		if !seen[sessions[i]] {
			seen[sessions[i]] = true
			fire.SessionIDs = append(fire.SessionIDs, sessions[i])
		}
	}
	if _, err := tx.Exec(`DELETE FROM orchestration_trigger_pending WHERE triggerId = ?`, id); err != nil {
		return nil, err
	}
	var recent int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM orchestration_trigger_fires WHERE triggerId = ? AND at > ?`, id, budgetSince).Scan(&recent); err != nil {
		return nil, err
	}
	if recent >= t.MaxPerHour {
		if _, err := tx.Exec(`UPDATE orchestration_triggers SET status = 'escalated' WHERE id = ?`, id); err != nil {
			return nil, err
		}
		fire.Escalated = true
		fire.Trigger.Status = "escalated"
		return fire, tx.Commit()
	}
	fire.N = t.Fires + 1
	fire.Trigger.Fires, fire.Trigger.LastFiredAt = fire.N, now
	if _, err := tx.Exec(`UPDATE orchestration_triggers SET fires = ?, lastFiredAt = ? WHERE id = ?`, fire.N, now, id); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO orchestration_trigger_fires (triggerId, at, events) VALUES (?, ?, ?)`, id, now, fire.Total); err != nil {
		return nil, err
	}
	if inbox != nil {
		if item := inbox(fire); item != nil {
			switch err := paddlerInboxOpen(tx, item.Slug); {
			case errors.Is(err, ErrPaddlerInboxGone):
				fire.InboxGone = true
			case err != nil:
				return nil, err
			default:
				admitted := s.now().UnixMilli()
				if inserted, err := insertOrchestrationEvent(tx, item.Kind, item.ID, item.Payload, admitted); err != nil {
					return nil, err
				} else if inserted {
					if err := insertPaddlerInboxRow(tx, item.Kind, item.ID, item.Slug, laneOr("", item.ID), admitted); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return fire, tx.Commit()
}

// OrchTriggerMatch adds an event to a trigger's debounce window.
type OrchTriggerMatch struct {
	TriggerID string
	Summary   string
	Chain     string
	SessionID string
}

// OrchIntentMatch fires an intent: inject queues Note for the intent's
// paddler; wake admits Inbox, whose ID the journal suffixes with
// ":<fire number>".
type OrchIntentMatch struct {
	IntentID string
	Note     string
	Inbox    *PaddlerInboxItem
}

// OrchJobMatch queues an event for a subscribed script job. Payload is the
// event as the script receives it.
type OrchJobMatch struct {
	JobID   string
	Payload string
	Chain   string
}

// OrchJournal is one published event and everything it is delivered to.
type OrchJournal struct {
	Kind, ID, Payload string
	Triggers          []OrchTriggerMatch
	Intents           []OrchIntentMatch
	Jobs              []OrchJobMatch
	// Inbox lists paddlers that receive the event itself as an inbox item.
	Inbox []string
	// Thread is the conversation those inbox items continue; "" gives each
	// item a lane of its own.
	Thread string
	// FireTimer, when set, is the armed timer this event fires; the event is
	// dropped if the timer is no longer armed.
	FireTimer string
	// NoteLimit caps the injected notes kept per paddler (oldest dropped).
	NoteLimit int
	// At is when the event happened (Unix ms): it opens debounce windows and
	// drives intent cooldowns and expiry. Zero means now.
	At int64
}

// OrchJournalResult reports what a journal commit delivered.
type OrchJournalResult struct {
	Inserted bool
	// FiredIntents are the intents that fired (a cooling-down or expired
	// intent is skipped inside the transaction).
	FiredIntents []string
	// Admitted counts inbox items written.
	Admitted int
}

// JournalOrchestrationEvent records an event and its deliveries in one
// transaction. An event already journaled is a no-op.
func (s *Store) JournalOrchestrationEvent(j OrchJournal) (OrchJournalResult, error) {
	var result OrchJournalResult
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	at := j.At
	if at == 0 {
		at = now
	}
	if inserted, err := insertOrchestrationEvent(tx, j.Kind, j.ID, j.Payload, now); err != nil || !inserted {
		return result, err
	}
	// A timer's event continues the thread that set it.
	thread := j.Thread
	if j.FireTimer != "" {
		err := tx.QueryRow(`UPDATE orchestration_timers SET status = 'fired', finishedAt = ? WHERE id = ? AND status = 'armed' RETURNING thread`, at, j.FireTimer).Scan(&thread)
		if errors.Is(err, sql.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return result, err
		}
	}
	for _, slug := range j.Inbox {
		switch err := paddlerInboxOpen(tx, slug); {
		case errors.Is(err, ErrPaddlerInboxGone):
			continue
		case err != nil:
			return result, err
		}
		if err := insertPaddlerInboxRow(tx, j.Kind, j.ID, slug, laneOr(thread, j.ID), now); err != nil {
			return result, err
		}
		result.Admitted++
	}
	for _, m := range j.Triggers {
		if _, err := tx.Exec(`INSERT INTO orchestration_trigger_pending (triggerId, eventKind, eventId, summary, chain, sessionId, at)
SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM orchestration_triggers WHERE id = ? AND status = 'active')
ON CONFLICT DO NOTHING`, m.TriggerID, j.Kind, j.ID, m.Summary, m.Chain, m.SessionID, at, m.TriggerID); err != nil {
			return result, err
		}
	}
	for _, m := range j.Jobs {
		if _, err := tx.Exec(`INSERT INTO automation_event_queue (jobId, eventKind, eventId, payload, chain, nextAt, createdAt)
SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM automation_jobs WHERE id = ? AND enabled = 1)
ON CONFLICT DO NOTHING`, m.JobID, j.Kind, j.ID, m.Payload, m.Chain, now+AutomationEventGather.Milliseconds(), now, m.JobID); err != nil {
			return result, err
		}
	}
	for _, m := range j.Intents {
		var slug, intentThread string
		var fires int
		err := tx.QueryRow(`UPDATE orchestration_intents SET fires = fires + 1, lastFiredAt = ?,
	status = CASE WHEN fires + 1 >= maxFires THEN 'done' ELSE 'fired' END,
	finishedAt = CASE WHEN fires + 1 >= maxFires THEN ? ELSE finishedAt END
WHERE id = ? AND expiresAt > ? AND (status = 'armed' OR (status = 'fired' AND lastFiredAt + cooldownSec * 1000 <= ?))
	AND EXISTS (SELECT 1 FROM paddlers WHERE slug = orchestration_intents.slug AND status != 'archived')
RETURNING slug, fires, thread`, at, at, m.IntentID, at, at).Scan(&slug, &fires, &intentThread)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return result, err
		}
		result.FiredIntents = append(result.FiredIntents, m.IntentID)
		if m.Note != "" {
			if _, err := tx.Exec(`INSERT INTO orchestration_intent_notes (slug, intentId, text, createdAt) VALUES (?, ?, ?, ?)`, slug, m.IntentID, m.Note, at); err != nil {
				return result, err
			}
			if j.NoteLimit > 0 {
				if _, err := tx.Exec(`DELETE FROM orchestration_intent_notes WHERE slug = ? AND seq NOT IN (
	SELECT seq FROM orchestration_intent_notes WHERE slug = ? ORDER BY seq DESC LIMIT ?
)`, slug, slug, j.NoteLimit); err != nil {
					return result, err
				}
			}
		}
		if m.Inbox != nil {
			item := *m.Inbox
			item.ID += ":" + strconv.Itoa(fires)
			item.Slug = slug
			if inserted, err := insertOrchestrationEvent(tx, item.Kind, item.ID, item.Payload, now); err != nil {
				return result, err
			} else if inserted {
				if err := insertPaddlerInboxRow(tx, item.Kind, item.ID, item.Slug, laneOr(intentThread, item.ID), now); err != nil {
					return result, err
				}
				result.Admitted++
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	result.Inserted = true
	return result, nil
}

// OrchTimer is a follow-up a paddler set for itself.
type OrchTimer struct {
	ID         string
	Slug       string
	Note       string
	FireAt     int64
	Status     string
	CreatedAt  int64
	FinishedAt int64
	// Thread is the conversation thread the timer's firing continues; ""
	// gives it a lane of its own.
	Thread string
	// SetBy is the session that set a timer which fires in a fresh session
	// ("" for any other timer).
	SetBy string
}

const orchTimerColumns = `id, slug, note, fireAt, status, createdAt, COALESCE(finishedAt, 0), thread, setBy`

func scanOrchTimers(rows *sql.Rows, err error) ([]OrchTimer, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchTimer
	for rows.Next() {
		var t OrchTimer
		if err := rows.Scan(&t.ID, &t.Slug, &t.Note, &t.FireAt, &t.Status, &t.CreatedAt, &t.FinishedAt, &t.Thread, &t.SetBy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddOrchestrationTimer arms a timer unless its paddler already has
// maxArmed armed timers.
func (s *Store) AddOrchestrationTimer(t OrchTimer, maxArmed int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var armed int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM orchestration_timers WHERE slug = ? AND status = 'armed'`, t.Slug).Scan(&armed); err != nil {
		return err
	}
	if armed >= maxArmed {
		return ErrOrchestrationLimit
	}
	if t.CreatedAt == 0 {
		t.CreatedAt = s.now().UnixMilli()
	}
	if _, err := tx.Exec(`INSERT INTO orchestration_timers (id, slug, note, fireAt, status, createdAt, thread, setBy) VALUES (?, ?, ?, ?, 'armed', ?, ?, ?)`,
		t.ID, t.Slug, t.Note, t.FireAt, t.CreatedAt, t.Thread, t.SetBy); err != nil {
		return err
	}
	return tx.Commit()
}

// OrchestrationTimers lists armed timers and those that finished after
// since, soonest first. slug "" lists every paddler's.
func (s *Store) OrchestrationTimers(slug string, since int64) ([]OrchTimer, error) {
	return scanOrchTimers(s.db.Query(`SELECT `+orchTimerColumns+` FROM orchestration_timers
WHERE (? = '' OR slug = ?) AND (status = 'armed' OR finishedAt > ?) ORDER BY fireAt, id`, slug, slug, since))
}

// CancelOrchestrationTimer cancels an armed timer at now; slug, when set,
// must own it.
func (s *Store) CancelOrchestrationTimer(id, slug string, now int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE orchestration_timers SET status = 'cancelled', finishedAt = ?
WHERE id = ? AND status = 'armed' AND (? = '' OR slug = ?)`, now, id, slug, slug)
	return affected(res, err)
}

// DueOrchestrationTimers returns armed timers due at now whose paddler is
// active; a paused paddler's timers hold. Timers of archived or removed
// paddlers are cancelled.
func (s *Store) DueOrchestrationTimers(now int64) ([]OrchTimer, error) {
	if _, err := s.db.Exec(`UPDATE orchestration_timers SET status = 'cancelled', finishedAt = ?
WHERE status = 'armed' AND NOT EXISTS (SELECT 1 FROM paddlers WHERE slug = orchestration_timers.slug AND status != 'archived')`, now); err != nil {
		return nil, err
	}
	return scanOrchTimers(s.db.Query(`SELECT `+orchTimerColumns+` FROM orchestration_timers AS t
WHERE status = 'armed' AND fireAt <= ? AND EXISTS (SELECT 1 FROM paddlers WHERE slug = t.slug AND status = 'active')
ORDER BY fireAt, id`, now))
}

// NextOrchestrationTimerAt is when the next armed timer of an active paddler
// is due, or 0.
func (s *Store) NextOrchestrationTimerAt() (int64, error) {
	var at sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(fireAt) FROM orchestration_timers AS t
WHERE status = 'armed' AND EXISTS (SELECT 1 FROM paddlers WHERE slug = t.slug AND status = 'active')`).Scan(&at)
	return at.Int64, err
}

// OrchIntent is a standing intent. Match is its JSON matcher.
type OrchIntent struct {
	ID          string
	Slug        string
	Description string
	Match       string
	Action      string
	Status      string
	Fires       int
	MaxFires    int
	CooldownSec int
	LastFiredAt int64
	ExpiresAt   int64
	CreatedAt   int64
	FinishedAt  int64
	// Thread is the conversation thread of the paddler session that created
	// the intent ("" when none); a wake continues that thread.
	Thread string
}

const orchIntentColumns = `id, slug, description, match, action, status, fires, maxFires, cooldownSec, COALESCE(lastFiredAt, 0), expiresAt, createdAt, COALESCE(finishedAt, 0), thread`

func scanOrchIntents(rows *sql.Rows, err error) ([]OrchIntent, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchIntent
	for rows.Next() {
		var i OrchIntent
		if err := rows.Scan(&i.ID, &i.Slug, &i.Description, &i.Match, &i.Action, &i.Status, &i.Fires, &i.MaxFires, &i.CooldownSec, &i.LastFiredAt, &i.ExpiresAt, &i.CreatedAt, &i.FinishedAt, &i.Thread); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// AddOrchestrationIntent arms an intent unless its paddler already has
// maxLive armed or cooling-down intents.
func (s *Store) AddOrchestrationIntent(i OrchIntent, maxLive int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var live int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM orchestration_intents WHERE slug = ? AND status IN ('armed', 'fired')`, i.Slug).Scan(&live); err != nil {
		return err
	}
	if live >= maxLive {
		return ErrOrchestrationLimit
	}
	if i.CreatedAt == 0 {
		i.CreatedAt = s.now().UnixMilli()
	}
	if _, err := tx.Exec(`INSERT INTO orchestration_intents (id, slug, description, match, action, status, maxFires, cooldownSec, expiresAt, createdAt, thread)
VALUES (?, ?, ?, ?, ?, 'armed', ?, ?, ?, ?, ?)`, i.ID, i.Slug, i.Description, i.Match, i.Action, i.MaxFires, i.CooldownSec, i.ExpiresAt, i.CreatedAt, i.Thread); err != nil {
		return err
	}
	return tx.Commit()
}

// OrchestrationIntents lists armed and cooling-down intents plus those that
// finished after since. slug "" lists every paddler's.
func (s *Store) OrchestrationIntents(slug string, since int64) ([]OrchIntent, error) {
	return scanOrchIntents(s.db.Query(`SELECT `+orchIntentColumns+` FROM orchestration_intents
WHERE (? = '' OR slug = ?) AND (status IN ('armed', 'fired') OR finishedAt > ?) ORDER BY createdAt, id`, slug, slug, since))
}

// LiveOrchestrationIntents returns intents that may fire at now: armed, or
// fired with the cooldown over, unexpired, of a paddler not archived.
func (s *Store) LiveOrchestrationIntents(now int64) ([]OrchIntent, error) {
	return scanOrchIntents(s.db.Query(`SELECT `+orchIntentColumns+` FROM orchestration_intents AS i
WHERE expiresAt > ? AND (status = 'armed' OR (status = 'fired' AND lastFiredAt + cooldownSec * 1000 <= ?))
	AND EXISTS (SELECT 1 FROM paddlers WHERE slug = i.slug AND status != 'archived')
ORDER BY createdAt, id`, now, now))
}

// CancelOrchestrationIntent cancels a live intent at now; slug, when set,
// must own it.
func (s *Store) CancelOrchestrationIntent(id, slug string, now int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE orchestration_intents SET status = 'cancelled', finishedAt = ?
WHERE id = ? AND status IN ('armed', 'fired') AND (? = '' OR slug = ?)`, now, id, slug, slug)
	return affected(res, err)
}

// SweepOrchestrationIntents applies time-driven transitions at now: expiry,
// re-arming after a cooldown, and cancellation for archived or removed
// paddlers. It returns how many intents changed.
func (s *Store) SweepOrchestrationIntents(now int64) (int64, error) {
	var total int64
	for _, statement := range []string{
		`UPDATE orchestration_intents SET status = 'cancelled', finishedAt = ?1
WHERE status IN ('armed', 'fired') AND NOT EXISTS (SELECT 1 FROM paddlers WHERE slug = orchestration_intents.slug AND status != 'archived')`,
		`UPDATE orchestration_intents SET status = 'expired', finishedAt = ?1 WHERE status IN ('armed', 'fired') AND expiresAt <= ?1`,
		`UPDATE orchestration_intents SET status = 'armed' WHERE status = 'fired' AND lastFiredAt + cooldownSec * 1000 <= ?1`,
	} {
		res, err := s.db.Exec(statement, now)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// NextOrchestrationIntentChange is the next time SweepOrchestrationIntents
// would change something, or 0.
func (s *Store) NextOrchestrationIntentChange() (int64, error) {
	var at sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(at) FROM (
	SELECT expiresAt AS at FROM orchestration_intents WHERE status IN ('armed', 'fired')
	UNION ALL
	SELECT lastFiredAt + cooldownSec * 1000 FROM orchestration_intents WHERE status = 'fired'
)`).Scan(&at)
	return at.Int64, err
}

// OrchNote is a pending intent note for a paddler's next prompt.
type OrchNote struct {
	IntentID  string
	Text      string
	CreatedAt int64
}

// TakeOrchestrationNotes removes and returns a paddler's pending notes,
// oldest first.
func (s *Store) TakeOrchestrationNotes(slug string) ([]OrchNote, error) {
	rows, err := s.db.Query(`DELETE FROM orchestration_intent_notes WHERE slug = ? RETURNING seq, intentId, text, createdAt`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type numbered struct {
		seq  int64
		note OrchNote
	}
	var taken []numbered
	for rows.Next() {
		var n numbered
		if err := rows.Scan(&n.seq, &n.note.IntentID, &n.note.Text, &n.note.CreatedAt); err != nil {
			return nil, err
		}
		taken = append(taken, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// RETURNING does not promise an order.
	for i := 1; i < len(taken); i++ {
		for j := i; j > 0 && taken[j].seq < taken[j-1].seq; j-- {
			taken[j], taken[j-1] = taken[j-1], taken[j]
		}
	}
	out := make([]OrchNote, len(taken))
	for i, n := range taken {
		out[i] = n.note
	}
	return out, nil
}

// OrchSchedule is a recurring wake declared in a paddler's paddler.md.
// NextAt is the next due time (Unix ms); LastAt the last fire, or 0.
type OrchSchedule struct {
	Slug     string
	Name     string
	Cron     string
	Timezone string
	Note     string
	NextAt   int64
	LastAt   int64
}

const orchScheduleColumns = `slug, name, cron, timezone, note, nextAt, COALESCE(lastAt, 0)`

func scanOrchSchedules(rows *sql.Rows, err error) ([]OrchSchedule, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchSchedule
	for rows.Next() {
		var sc OrchSchedule
		if err := rows.Scan(&sc.Slug, &sc.Name, &sc.Cron, &sc.Timezone, &sc.Note, &sc.NextAt, &sc.LastAt); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// ReplaceDeclaredWake makes a paddler's declared triggers and schedules
// exactly the given ones, in one transaction. Triggers are keyed by ID: an
// existing one keeps its status and fire history and takes the new spec; a
// new one starts active. Schedules are keyed by name: one whose cron and
// timezone are unchanged keeps its NextAt. Declared triggers and schedules
// not listed are removed. Triggers the paddler proposed are left alone.
func (s *Store) ReplaceDeclaredWake(slug string, triggers []OrchTrigger, schedules []OrchSchedule) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	keepTriggers := make([]any, 0, len(triggers)+1)
	keepTriggers = append(keepTriggers, slug)
	for _, t := range triggers {
		if _, err := tx.Exec(`INSERT INTO orchestration_triggers (id, owner, name, spec, debounceSec, maxPerHour, status, reason, proposerSession, createdAt, declared)
VALUES (?, ?, ?, ?, ?, ?, 'active', ?, '', ?, 1)
ON CONFLICT(id) DO UPDATE SET name = excluded.name, spec = excluded.spec, debounceSec = excluded.debounceSec, maxPerHour = excluded.maxPerHour, reason = excluded.reason`,
			t.ID, slug, t.Name, t.Spec, t.DebounceSec, t.MaxPerHour, t.Reason, now); err != nil {
			return err
		}
		keepTriggers = append(keepTriggers, t.ID)
	}
	query := `DELETE FROM orchestration_triggers WHERE owner = ? AND declared = 1`
	if len(triggers) > 0 {
		query += ` AND id NOT IN (?` + strings.Repeat(", ?", len(triggers)-1) + `)`
	}
	if _, err := tx.Exec(query, keepTriggers...); err != nil {
		return err
	}
	keepSchedules := make([]any, 0, len(schedules)+1)
	keepSchedules = append(keepSchedules, slug)
	for _, sc := range schedules {
		if _, err := tx.Exec(`INSERT INTO orchestration_schedules (slug, name, cron, timezone, note, nextAt) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(slug, name) DO UPDATE SET note = excluded.note,
	nextAt = CASE WHEN cron = excluded.cron AND timezone = excluded.timezone THEN nextAt ELSE excluded.nextAt END,
	cron = excluded.cron, timezone = excluded.timezone`, slug, sc.Name, sc.Cron, sc.Timezone, sc.Note, sc.NextAt); err != nil {
			return err
		}
		keepSchedules = append(keepSchedules, sc.Name)
	}
	query = `DELETE FROM orchestration_schedules WHERE slug = ?`
	if len(schedules) > 0 {
		query += ` AND name NOT IN (?` + strings.Repeat(", ?", len(schedules)-1) + `)`
	}
	if _, err := tx.Exec(query, keepSchedules...); err != nil {
		return err
	}
	return tx.Commit()
}

// OrchestrationSchedules lists declared schedules soonest first; slug ""
// lists every paddler's.
func (s *Store) OrchestrationSchedules(slug string) ([]OrchSchedule, error) {
	return scanOrchSchedules(s.db.Query(`SELECT `+orchScheduleColumns+` FROM orchestration_schedules
WHERE ? = '' OR slug = ? ORDER BY nextAt, slug, name`, slug, slug))
}

// DueOrchestrationSchedules returns schedules due at now whose paddler is
// active; a paused paddler's schedules hold.
func (s *Store) DueOrchestrationSchedules(now int64) ([]OrchSchedule, error) {
	return scanOrchSchedules(s.db.Query(`SELECT `+orchScheduleColumns+` FROM orchestration_schedules AS sc
WHERE nextAt <= ? AND EXISTS (SELECT 1 FROM paddlers WHERE slug = sc.slug AND status = 'active')
ORDER BY nextAt, slug, name`, now))
}

// NextOrchestrationScheduleAt is when the next schedule of an active
// paddler is due, or 0.
func (s *Store) NextOrchestrationScheduleAt() (int64, error) {
	var at sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(nextAt) FROM orchestration_schedules AS sc
WHERE EXISTS (SELECT 1 FROM paddlers WHERE slug = sc.slug AND status = 'active')`).Scan(&at)
	return at.Int64, err
}

// AdvanceOrchestrationSchedule records a fire of the schedule that was due
// at due and moves it to next. It reports false when the schedule changed or
// was removed meanwhile.
func (s *Store) AdvanceOrchestrationSchedule(slug, name string, due, firedAt, next int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE orchestration_schedules SET nextAt = ?, lastAt = ? WHERE slug = ? AND name = ? AND nextAt = ?`, next, firedAt, slug, name, due)
	return affected(res, err)
}

// pruneOrchestration drops fire history, finished timers and intents older
// than before, and notes no live paddler can receive.
func pruneOrchestration(tx *sql.Tx, before int64) error {
	for _, statement := range []string{
		`DELETE FROM orchestration_trigger_fires WHERE at < ?1`,
		`DELETE FROM orchestration_timers WHERE status != 'armed' AND finishedAt < ?1`,
		`DELETE FROM orchestration_intents WHERE status NOT IN ('armed', 'fired') AND finishedAt < ?1`,
		// A thread quiet past retention that nothing will continue is
		// forgotten; a later message on it starts a fresh session.
		`DELETE FROM paddler_threads WHERE (lastActiveAt < ?1
	AND NOT EXISTS (SELECT 1 FROM orchestration_timers AS t WHERE t.slug = paddler_threads.slug AND t.thread = paddler_threads.thread AND t.status = 'armed')
	AND NOT EXISTS (SELECT 1 FROM orchestration_intents AS i WHERE i.slug = paddler_threads.slug AND i.thread = paddler_threads.thread AND i.status IN ('armed', 'fired'))
	AND NOT EXISTS (SELECT 1 FROM orchestration_paddler_inbox AS q WHERE q.slug = paddler_threads.slug AND q.lane = paddler_threads.thread AND q.state = 'pending'))
	OR NOT EXISTS (SELECT 1 FROM paddlers WHERE slug = paddler_threads.slug AND status != 'archived')`,
	} {
		if _, err := tx.Exec(statement, before); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`DELETE FROM orchestration_intent_notes WHERE NOT EXISTS (SELECT 1 FROM paddlers WHERE slug = orchestration_intent_notes.slug AND status != 'archived')`)
	return err
}

func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
