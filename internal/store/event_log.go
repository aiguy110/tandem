package store

import (
	"database/sql"
	"errors"
	"strings"
)

// The event log keeps this host's recent bus events for subscribers on other
// hosts (docs/orchestration.md, "Subscribing to other hosts"). eventLogState
// names the log, so a subscriber notices a reset database, and records the
// last sequence number that was pruned. remote_event_cursors is the other
// side: how far this host has read each host's log.
const eventLogSchema = `
CREATE TABLE IF NOT EXISTS event_log (
        seq       INTEGER PRIMARY KEY AUTOINCREMENT,
        kind      TEXT NOT NULL,
        eventId   TEXT NOT NULL,
        payload   TEXT NOT NULL,
        createdAt INTEGER NOT NULL,
        UNIQUE (kind, eventId)
      );
CREATE TABLE IF NOT EXISTS event_log_state (
        id     INTEGER PRIMARY KEY CHECK (id = 1),
        log    TEXT NOT NULL,
        pruned INTEGER NOT NULL DEFAULT 0
      );
INSERT OR IGNORE INTO event_log_state (id, log) VALUES (1, lower(hex(randomblob(8))));
CREATE TABLE IF NOT EXISTS remote_event_cursors (
        hostId TEXT PRIMARY KEY,
        log    TEXT NOT NULL,
        seq    INTEGER NOT NULL
      );
`

// EventCursor is a position in one host's event log: everything up to Seq was
// handled.
type EventCursor struct {
	Log string `json:"log"`
	Seq int64  `json:"seq"`
}

// AppendEventLog logs an event, and reports false if it was there already.
func (s *Store) AppendEventLog(kind, id, payload string) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO event_log (kind, eventId, payload, createdAt) VALUES (?, ?, ?, ?)`, kind, id, payload, s.now().UnixMilli())
	return affected(res, err)
}

// EventLogPage is a stretch of the event log.
type EventLogPage struct {
	Events []string // payloads, oldest first
	// Next is the position after the page.
	Next EventCursor
	// More means that events follow the page.
	More bool
	// Missed means that events after the requested position are gone: they
	// were pruned, or the log is not the one the position is from.
	Missed bool
}

// ReadEventLog returns up to limit events of the given kinds after a position,
// at most about maxBytes of them. Without a position it returns the end of
// the log and no events.
func (s *Store) ReadEventLog(after *EventCursor, kinds []string, limit, maxBytes int) (EventLogPage, error) {
	var page EventLogPage
	// One read transaction, so an event logged or pruned meanwhile cannot
	// fall between the queries.
	tx, err := s.db.Begin()
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	var head, pruned int64
	if err := tx.QueryRow(`SELECT log, pruned, MAX(pruned, COALESCE((SELECT MAX(seq) FROM event_log), 0)) FROM event_log_state`).Scan(&page.Next.Log, &pruned, &head); err != nil {
		return page, err
	}
	page.Next.Seq = head
	if after == nil {
		return page, nil
	}
	from := after.Seq
	if after.Log != page.Next.Log || from > head {
		page.Missed = true
		return page, nil
	}
	if from < pruned {
		page.Missed, from = true, pruned
	}
	if len(kinds) == 0 {
		return page, nil
	}
	args := make([]any, 0, len(kinds)+3)
	args = append(args, from, head)
	for _, kind := range kinds {
		args = append(args, kind)
	}
	rows, err := tx.Query(`SELECT seq, payload FROM event_log WHERE seq > ? AND seq <= ? AND kind IN (?`+strings.Repeat(", ?", len(kinds)-1)+`) ORDER BY seq LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	size, last := 0, from
	for rows.Next() {
		var seq int64
		var payload string
		if err := rows.Scan(&seq, &payload); err != nil {
			return page, err
		}
		if len(page.Events) == limit || (len(page.Events) > 0 && size+len(payload) > maxBytes) {
			page.More, page.Next.Seq = true, last
			break
		}
		size += len(payload)
		last = seq
		page.Events = append(page.Events, payload)
	}
	return page, rows.Err()
}

// PruneEventLog drops events logged before a time (unix ms) and all but the
// newest keep, and returns how many went.
func (s *Store) PruneEventLog(before int64, keep int) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var through sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(seq) FROM event_log
WHERE createdAt < ? OR seq <= (SELECT seq FROM event_log ORDER BY seq DESC LIMIT 1 OFFSET ?)`, before, keep).Scan(&through); err != nil || !through.Valid {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM event_log WHERE seq <= ?`, through.Int64)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE event_log_state SET pruned = ?`, through.Int64); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// RemoteEventCursors returns how far this host has read other hosts' logs, by
// node ID.
func (s *Store) RemoteEventCursors() (map[string]EventCursor, error) {
	rows, err := s.db.Query(`SELECT hostId, log, seq FROM remote_event_cursors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]EventCursor{}
	for rows.Next() {
		var host string
		var c EventCursor
		if err := rows.Scan(&host, &c.Log, &c.Seq); err != nil {
			return nil, err
		}
		out[host] = c
	}
	return out, rows.Err()
}

// RemoteEventCursor returns how far this host has read another host's log,
// nil when it has not started.
func (s *Store) RemoteEventCursor(hostID string) (*EventCursor, error) {
	var c EventCursor
	err := s.db.QueryRow(`SELECT log, seq FROM remote_event_cursors WHERE hostId = ?`, hostID).Scan(&c.Log, &c.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// DeleteRemoteEventCursor forgets a host no script subscribes to any more.
func (s *Store) DeleteRemoteEventCursor(hostID string) error {
	_, err := s.db.Exec(`DELETE FROM remote_event_cursors WHERE hostId = ?`, hostID)
	return err
}

// RemoteEventMatch queues one event of another host for a subscribed script
// job. ID must differ from that of any other host's event.
type RemoteEventMatch struct {
	Kind, ID string
	OrchJobMatch
}

// QueueRemoteEvents records that hostID's log was read up to next and queues
// what matched, in one transaction: an event is neither lost nor delivered
// twice when the daemon stops in between. It returns how many it queued.
func (s *Store) QueueRemoteEvents(hostID string, next EventCursor, matches []RemoteEventMatch) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	var queued int64
	for _, m := range matches {
		n, err := queueAutomationEvent(tx, m.Kind, m.ID, m.OrchJobMatch, now)
		if err != nil {
			return 0, err
		}
		queued += n
	}
	if _, err := tx.Exec(`INSERT INTO remote_event_cursors (hostId, log, seq) VALUES (?, ?, ?)
ON CONFLICT(hostId) DO UPDATE SET log = excluded.log, seq = excluded.seq`, hostID, next.Log, next.Seq); err != nil {
		return 0, err
	}
	return queued, tx.Commit()
}

func queueAutomationEvent(tx *sql.Tx, kind, id string, m OrchJobMatch, now int64) (int64, error) {
	res, err := tx.Exec(`INSERT INTO automation_event_queue (jobId, eventKind, eventId, payload, chain, nextAt, createdAt)
SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM automation_jobs WHERE id = ? AND enabled = 1)
ON CONFLICT DO NOTHING`, m.JobID, kind, id, m.Payload, m.Chain, now+AutomationEventGather.Milliseconds(), now, m.JobID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
