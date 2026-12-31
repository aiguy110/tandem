package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

const orchestrationInboxSchema = `
CREATE TABLE IF NOT EXISTS orchestration_events (
        kind      TEXT NOT NULL,
        id        TEXT NOT NULL,
        payload   TEXT NOT NULL,
        createdAt INTEGER NOT NULL,
        PRIMARY KEY (kind, id)
      );
CREATE INDEX IF NOT EXISTS orchestration_events_age ON orchestration_events(createdAt);
CREATE TABLE IF NOT EXISTS orchestration_paddler_inbox (
        seq        INTEGER PRIMARY KEY,
        kind       TEXT NOT NULL,
        eventId    TEXT NOT NULL,
        slug       TEXT NOT NULL,
        state      TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'failed', 'discarded')),
        claimed    INTEGER NOT NULL DEFAULT 0,
        attempts   INTEGER NOT NULL DEFAULT 0,
        readyAt    INTEGER NOT NULL,
        finishedAt INTEGER,
        lane       TEXT NOT NULL DEFAULT '',
        acknowledgedAt INTEGER,
        session    TEXT NOT NULL DEFAULT '',
        UNIQUE (kind, eventId, slug),
        FOREIGN KEY (kind, eventId) REFERENCES orchestration_events(kind, id)
      );
CREATE INDEX IF NOT EXISTS orchestration_inbox_pending ON orchestration_paddler_inbox(slug, seq) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS orchestration_inbox_finished ON orchestration_paddler_inbox(finishedAt) WHERE claimed = 0 AND finishedAt IS NOT NULL;
CREATE INDEX IF NOT EXISTS orchestration_pending_ask ON agent_msg_obligations(messageId) WHERE status = 'pending';
`

// orchestrationInboxFailuresIndex follows the acknowledgedAt migration: a
// failed item counts against its paddler until acknowledged or pruned.
const orchestrationInboxFailuresIndex = `CREATE INDEX IF NOT EXISTS orchestration_inbox_failed ON orchestration_paddler_inbox(slug) WHERE state = 'failed' AND acknowledgedAt IS NULL;`

var ErrPaddlerInboxGone = errors.New("paddler inbox missing or archived")

// ErrPaddlerInboxRemoved is the delivery error of an item someone removed from
// the session's prompt queue: it is settled as discarded, not failed.
var ErrPaddlerInboxRemoved = errors.New("paddler inbox item removed from the prompt queue")

type PaddlerInboxItem struct {
	ID       string
	Slug     string
	Kind     string
	Payload  string
	Attempts int
	// Lane orders the item: a paddler with more than one lane (per-thread
	// session policy) works different lanes concurrently, each in order.
	Lane string
}

// PaddlerInboxSummary counts a paddler's inbox. Pending items wait for a
// turn; Delivering items are claimed and being presented to a session;
// Failed items failed and have been neither acknowledged nor pruned.
type PaddlerInboxSummary struct {
	Pending, Delivering, Failed int
}

// AdmitPaddlerMessage commits the journal event, destination, inbound receipt
// and messaging bookkeeping together. Paused paddlers can receive new work.
func (s *Store) AdmitPaddlerMessage(item PaddlerInboxItem, inbound AgentMsgInbound, obligation *AgentMsgObligation, threadID string, hop int, closeRequestID, closeStatus string, closePeer bool) (inserted bool, err error) {
	if item.Kind != "message_received" || item.ID != inbound.ID {
		return false, errors.New("inbox message event does not match its inbound receipt")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := paddlerInboxOpen(tx, item.Slug); err != nil {
		return false, err
	}
	now := s.now().UnixMilli()
	if inserted, err := addAgentMsgInbound(tx, inbound, now); err != nil || !inserted {
		return false, err
	}
	if inserted, err := insertOrchestrationEvent(tx, item.Kind, item.ID, item.Payload, now); err != nil || !inserted {
		return false, err
	}
	if err := insertPaddlerInboxRow(tx, item.Kind, item.ID, item.Slug, laneOr(threadID, item.ID), now); err != nil {
		return false, err
	}
	if obligation != nil {
		o := *obligation
		o.Status, o.ArmedPrompt = "pending", ""
		if err := addAgentMsgObligation(tx, o); err != nil {
			return false, err
		}
	}
	if threadID != "" {
		if err := noteAgentMsgThreadHop(tx, inbound.ToSession, threadID, hop, now); err != nil {
			return false, err
		}
	}
	if closeRequestID != "" && closeStatus != "" {
		if _, err := closeAgentMsgRequest(tx, closeRequestID, closeStatus, now); err != nil {
			return false, err
		}
	}
	if closePeer {
		if _, err := tx.Exec(`UPDATE agent_msg_requests SET status = 'replied', closedAt = ?
WHERE status = 'open' AND session = ? AND toHost = ? AND toAgent = ? AND grantId = ?`, now, inbound.ToSession, inbound.FromHost, inbound.FromAgent, inbound.GrantID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// AdmitPaddlerEvent journals a non-message event and queues it in one
// paddler's inbox. Publishing the same (kind, id) twice is a no-op.
func (s *Store) AdmitPaddlerEvent(item PaddlerInboxItem) (inserted bool, err error) {
	if item.Kind == "message_received" || item.Kind == "" || item.ID == "" {
		return false, errors.New("paddler events need a non-message kind and an id")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := paddlerInboxOpen(tx, item.Slug); err != nil {
		return false, err
	}
	now := s.now().UnixMilli()
	if inserted, err := insertOrchestrationEvent(tx, item.Kind, item.ID, item.Payload, now); err != nil || !inserted {
		return false, err
	}
	if err := insertPaddlerInboxRow(tx, item.Kind, item.ID, item.Slug, laneOr(item.Lane, item.ID), now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// paddlerInboxOpen reports ErrPaddlerInboxGone for a missing or archived
// paddler. Paused paddlers keep collecting work.
func paddlerInboxOpen(tx *sql.Tx, slug string) error {
	var status string
	err := tx.QueryRow(`SELECT status FROM paddlers WHERE slug = ?`, slug).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || status == "archived" {
		return ErrPaddlerInboxGone
	}
	return err
}

func insertOrchestrationEvent(tx *sql.Tx, kind, id, payload string, now int64) (bool, error) {
	res, err := tx.Exec(`INSERT INTO orchestration_events (kind, id, payload, createdAt) VALUES (?, ?, ?, ?)
ON CONFLICT(kind, id) DO NOTHING`, kind, id, payload, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func insertPaddlerInboxRow(tx *sql.Tx, kind, id, slug, lane string, now int64) error {
	_, err := tx.Exec(`INSERT INTO orchestration_paddler_inbox (kind, eventId, slug, lane, readyAt) VALUES (?, ?, ?, ?, ?)`, kind, id, slug, lane, now)
	return err
}

// laneOr is thread, the conversation an item continues, or else a lane of
// the item's own: work that belongs to no thread starts a fresh one.
func laneOr(thread, id string) string {
	if thread != "" {
		return thread
	}
	return "event:" + id
}

// ArmPaddlerInboxAsk associates an admitted ask with the turn that received
// it. Replaying the inbox item may re-arm a still-open obligation.
func (s *Store) ArmPaddlerInboxAsk(requestID, messageID, promptID string) error {
	_, err := s.db.Exec(`UPDATE agent_msg_obligations SET status = 'open', armedPrompt = ?
WHERE requestId = ? AND messageId = ? AND status IN ('pending', 'open')`, promptID, requestID, messageID)
	return err
}

func (s *Store) PaddlerInboxCounts() (map[string]PaddlerInboxSummary, error) {
	rows, err := s.db.Query(`SELECT slug, SUM(claimed = 0), SUM(claimed = 1), 0 FROM orchestration_paddler_inbox WHERE state = 'pending' GROUP BY slug
UNION ALL
SELECT slug, 0, 0, COUNT(*) FROM orchestration_paddler_inbox WHERE state = 'failed' AND acknowledgedAt IS NULL GROUP BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]PaddlerInboxSummary)
	for rows.Next() {
		var slug string
		var pending, delivering, failed int
		if err := rows.Scan(&slug, &pending, &delivering, &failed); err != nil {
			return nil, err
		}
		summary := counts[slug]
		summary.Pending += pending
		summary.Delivering += delivering
		summary.Failed += failed
		counts[slug] = summary
	}
	return counts, rows.Err()
}

// PaddlerInboxEntry is one inbox item as the user sees it in a paddler's
// details: still queued, or finished and not yet pruned.
type PaddlerInboxEntry struct {
	PaddlerInboxItem
	State   string
	Claimed bool
	// CreatedAt is when the event was admitted; ReadyAt when the item may
	// next be tried (later than CreatedAt after a retry); AcknowledgedAt
	// when the user dismissed a failure, or a later run superseded it.
	CreatedAt, ReadyAt, FinishedAt, AcknowledgedAt int64
	// Session is the session the latest attempt was handed to; empty before
	// one, and for items delivered before this was recorded.
	Session string
}

// PaddlerInboxEntries lists a paddler's most recent inbox items, newest
// first, at most limit of them.
func (s *Store) PaddlerInboxEntries(ctx context.Context, slug string, limit int) ([]PaddlerInboxEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.eventId, i.slug, i.kind, COALESCE(e.payload, ''), i.attempts,
	CASE WHEN i.lane = '' THEN 'event:' || i.eventId ELSE i.lane END, i.state, i.claimed,
	COALESCE(e.createdAt, i.readyAt), i.readyAt, COALESCE(i.finishedAt, 0), COALESCE(i.acknowledgedAt, 0), i.session
FROM orchestration_paddler_inbox AS i
LEFT JOIN orchestration_events AS e ON e.kind = i.kind AND e.id = i.eventId
WHERE i.slug = ? ORDER BY i.seq DESC LIMIT ?`, slug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaddlerInboxEntry
	for rows.Next() {
		var e PaddlerInboxEntry
		if err := rows.Scan(&e.ID, &e.Slug, &e.Kind, &e.Payload, &e.Attempts, &e.Lane, &e.State, &e.Claimed, &e.CreatedAt, &e.ReadyAt, &e.FinishedAt, &e.AcknowledgedAt, &e.Session); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PaddlerInboxClaim is one attempt against a pending item. A discard keeps
// the claim slot until its worker returns, even across re-registration.
type PaddlerInboxClaim struct {
	Item PaddlerInboxItem
	seq  int64
}

// Only examine the head of each lane of an active paddler. A paddler with
// one lane (every session policy but per-thread) has a single head: a
// retrying head blocks later work for that paddler, not work for another
// paddler. With several lanes, a retrying head blocks only its own lane,
// and at most lanes items are claimed at once.
const readyInboxHeads = `
FROM paddlers AS i
JOIN orchestration_paddler_inbox AS head ON head.slug = i.slug AND head.state = 'pending' AND head.claimed = 0
WHERE i.status = 'active' AND NOT EXISTS (
	SELECT 1 FROM orchestration_paddler_inbox AS e WHERE e.slug = i.slug AND e.seq < head.seq
	  AND (e.state = 'pending' OR e.claimed = 1) AND (i.lanes <= 1 OR e.lane = head.lane)
) AND NOT EXISTS (
	SELECT 1 FROM orchestration_paddler_inbox AS c WHERE c.slug = i.slug AND c.claimed = 1 AND (i.lanes <= 1 OR c.lane = head.lane)
) AND (SELECT COUNT(*) FROM orchestration_paddler_inbox AS c WHERE c.slug = i.slug AND c.claimed = 1) < MAX(i.lanes, 1)`

func (s *Store) ClaimPaddlerInbox(ctx context.Context) (*PaddlerInboxClaim, error) {
	var c PaddlerInboxClaim
	err := s.db.QueryRowContext(ctx, `UPDATE orchestration_paddler_inbox SET claimed = 1, attempts = attempts + 1 WHERE seq = (
	SELECT head.seq `+readyInboxHeads+` AND head.readyAt <= ? ORDER BY head.seq LIMIT 1
) RETURNING seq, eventId, slug, kind, (
	SELECT payload FROM orchestration_events WHERE kind = orchestration_paddler_inbox.kind AND id = orchestration_paddler_inbox.eventId
), attempts, CASE WHEN lane = '' THEN 'event:' || eventId ELSE lane END`, s.now().UnixMilli()).Scan(&c.seq, &c.Item.ID, &c.Item.Slug, &c.Item.Kind, &c.Item.Payload, &c.Item.Attempts, &c.Item.Lane)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) NextPaddlerInboxReadyAt(ctx context.Context) (time.Time, error) {
	var ms sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(head.readyAt) `+readyInboxHeads).Scan(&ms); err != nil || !ms.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(ms.Int64), nil
}

// PaddlerInboxClaimed checks whether an attempt is still eligible just
// before presentation, after any startup or prompt-queue delay.
func (s *Store) PaddlerInboxClaimed(item PaddlerInboxItem) (bool, error) {
	var claimed bool
	err := s.db.QueryRow(`SELECT EXISTS (
	SELECT 1 FROM orchestration_paddler_inbox AS q JOIN paddlers AS i ON i.slug = q.slug
	WHERE q.kind = ? AND q.eventId = ? AND q.slug = ? AND q.attempts = ?
	  AND q.state = 'pending' AND q.claimed = 1 AND i.status = 'active'
)`, item.Kind, item.ID, item.Slug, item.Attempts).Scan(&claimed)
	return claimed, err
}

// SetPaddlerInboxSession records the session a claimed attempt is handed to,
// so the user can open it from the inbox. A retry records its own session.
func (s *Store) SetPaddlerInboxSession(item PaddlerInboxItem, sessionID string) error {
	_, err := s.db.Exec(`UPDATE orchestration_paddler_inbox SET session = ?
WHERE kind = ? AND eventId = ? AND slug = ? AND attempts = ? AND claimed = 1`, sessionID, item.Kind, item.ID, item.Slug, item.Attempts)
	return err
}

// RecoverPaddlerInbox releases interrupted workers' slots at startup. A
// claim with no recorded result does not spend an attempt (at-least-once).
func (s *Store) RecoverPaddlerInbox(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE orchestration_paddler_inbox SET claimed = 0, attempts = attempts - (state = 'pending') WHERE claimed = 1`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FinishPaddlerInbox records the outcome or releases a retry. A zero
// retryAt means the retry limit was reached. Pausing during a retryable
// attempt holds the item without spending that attempt.
func (s *Store) FinishPaddlerInbox(ctx context.Context, claim *PaddlerInboxClaim, deliveryErr error, retry bool, retryAt time.Time) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var state, status string
	item := claim.Item
	err = tx.QueryRowContext(ctx, `SELECT q.state, COALESCE(i.status, '')
FROM orchestration_paddler_inbox AS q LEFT JOIN paddlers AS i ON i.slug = q.slug
WHERE q.seq = ? AND q.claimed = 1 AND q.attempts = ?`, claim.seq, item.Attempts).Scan(&state, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	now := s.now().UnixMilli()
	var finishedAt, readyAt sql.NullInt64
	attempts := item.Attempts
	outcome := state
	if state != "discarded" {
		switch {
		case deliveryErr == nil:
			state, outcome = "done", "done"
			finishedAt = sql.NullInt64{Int64: now, Valid: true}
			if item.Kind == "timer_fired" {
				if err := supersedeTimerFailures(ctx, tx, item, claim.seq, now); err != nil {
					return "", err
				}
			}
		case errors.Is(deliveryErr, ErrPaddlerInboxRemoved):
			state, outcome = "discarded", "discarded"
			finishedAt = sql.NullInt64{Int64: now, Valid: true}
		case retry && status == "paused":
			outcome = "paused"
			attempts--
		case retry && !retryAt.IsZero():
			outcome = "retry"
			readyAt = sql.NullInt64{Int64: retryAt.UnixMilli(), Valid: true}
		default:
			state, outcome = "failed", "failed"
			finishedAt = sql.NullInt64{Int64: now, Valid: true}
			if item.Kind == "message_received" {
				if _, err := tx.ExecContext(ctx, `UPDATE agent_msg_obligations SET status = 'closed', closedAt = ? WHERE status = 'pending' AND messageId = ?`, now, item.ID); err != nil {
					return "", err
				}
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE orchestration_paddler_inbox SET claimed = 0, state = ?, attempts = ?,
readyAt = COALESCE(?, readyAt), finishedAt = COALESCE(?, finishedAt) WHERE seq = ?`, state, attempts, readyAt, finishedAt, claim.seq); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return outcome, nil
}

// supersedeTimerFailures acknowledges earlier failed fires of the timer a
// delivered timer_fired item came from: a recurring schedule that ran again
// no longer needs its missed runs flagged. Messages are never superseded.
func supersedeTimerFailures(ctx context.Context, tx *sql.Tx, item PaddlerInboxItem, seq, now int64) error {
	var ev struct {
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(item.Payload), &ev); err != nil || ev.Fields["timerId"] == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE orchestration_paddler_inbox SET acknowledgedAt = ?
WHERE slug = ? AND kind = 'timer_fired' AND state = 'failed' AND acknowledgedAt IS NULL AND seq < ? AND eventId IN (
	SELECT id FROM orchestration_events WHERE kind = 'timer_fired' AND json_valid(payload) AND json_extract(payload, '$.fields.timerId') = ?
)`, now, item.Slug, seq, ev.Fields["timerId"])
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("paddler inbox timer failures superseded by a later run", "paddler", item.Slug, "timer_id", ev.Fields["timerId"], "event_id", item.ID, "acknowledged", n)
	}
	return nil
}

// AcknowledgePaddlerInboxFailures dismisses a paddler's failed inbox items:
// the one (kind, id) names, or every unacknowledged one when id is empty.
// The items stay listed until pruned but no longer count as failures.
func (s *Store) AcknowledgePaddlerInboxFailures(ctx context.Context, slug, kind, id string) (int64, error) {
	query := `UPDATE orchestration_paddler_inbox SET acknowledgedAt = ? WHERE slug = ? AND state = 'failed' AND acknowledgedAt IS NULL`
	args := []any{s.now().UnixMilli(), slug}
	if id != "" {
		query += ` AND kind = ? AND eventId = ?`
		args = append(args, kind, id)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func discardPaddlerInbox(tx *sql.Tx, slug string, now int64) (int64, error) {
	if _, err := tx.Exec(`UPDATE agent_msg_obligations SET status = 'closed', closedAt = ?
WHERE status = 'pending' AND messageId IN (
	SELECT eventId FROM orchestration_paddler_inbox WHERE slug = ? AND state = 'pending' AND kind = 'message_received'
)`, now, slug); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE orchestration_paddler_inbox SET state = 'discarded', finishedAt = ? WHERE slug = ? AND state = 'pending'`, now, slug)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func prunePaddlerInbox(tx *sql.Tx, before int64) error {
	if _, err := tx.Exec(`DELETE FROM orchestration_paddler_inbox WHERE claimed = 0 AND finishedAt < ?`, before); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM orchestration_events
WHERE createdAt < ? AND NOT EXISTS (
	SELECT 1 FROM orchestration_paddler_inbox WHERE kind = orchestration_events.kind AND eventId = orchestration_events.id
)`, before); err != nil {
		return err
	}
	return pruneOrchestration(tx, before)
}
