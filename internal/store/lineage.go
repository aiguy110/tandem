package store

import (
	"database/sql"
	"errors"

	"github.com/aiguy110/tandem/internal/lineage"
)

// Lineage is kept as long as the session it describes: unlike message
// receipts and threads, it is never pruned.
const lineageSchema = `
CREATE TABLE IF NOT EXISTS session_origins (
        sessionId   TEXT PRIMARY KEY,
        kind        TEXT NOT NULL,
        host        TEXT NOT NULL,
        agent       TEXT NOT NULL,
        fromSession TEXT NOT NULL,
        name        TEXT NOT NULL,
        threadId    TEXT NOT NULL,
        messageId   TEXT NOT NULL,
        at          INTEGER NOT NULL
      );
CREATE INDEX IF NOT EXISTS session_origins_from ON session_origins(host, fromSession) WHERE fromSession != '';
CREATE TABLE IF NOT EXISTS session_requests (
        sessionId   TEXT NOT NULL,
        seq         INTEGER NOT NULL,
        promptId    TEXT NOT NULL,
        kind        TEXT NOT NULL,
        host        TEXT NOT NULL,
        agent       TEXT NOT NULL,
        fromSession TEXT NOT NULL,
        name        TEXT NOT NULL,
        threadId    TEXT NOT NULL,
        messageId   TEXT NOT NULL,
        at          INTEGER NOT NULL,
        PRIMARY KEY (sessionId, seq)
      );`

// SessionOrigin is who started a session.
type SessionOrigin struct {
	lineage.Source
	// SessionName is the current name of Source.Session when it is on this host.
	SessionName string `json:"sessionName,omitempty"`
	At          int64  `json:"at"`
}

// SessionRequest is one request a session took after it started.
type SessionRequest struct {
	SessionOrigin
	// Seq is the request's event in the session's transcript.
	Seq int64 `json:"seq"`
	// PromptID is the turn that handled it, as turn_ended names it. A request
	// steered into a running turn has that turn's ID.
	PromptID string `json:"promptId"`
}

// StartedSession is a session on this host that another session started.
type StartedSession struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Kind      string `json:"kind" ts:"LineageKind"`
	At        int64  `json:"at"`
	Closed    bool   `json:"closed,omitempty"`
}

// SessionLineage is a session's origin (nil when it was not recorded), the
// sessions on this host it started, and its latest requests, newest first.
type SessionLineage struct {
	Origin   *SessionOrigin   `json:"origin,omitempty"`
	Started  []StartedSession `json:"started" ts:"nonnull"`
	Requests []SessionRequest `json:"requests" ts:"nonnull"`
	// RequestCount counts every request, also those not in Requests.
	RequestCount int `json:"requestCount"`
}

// SetSessionOrigin records who started a session. The first record stands.
func (s *Store) SetSessionOrigin(sessionID string, src lineage.Source) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO session_origins (sessionId, kind, host, agent, fromSession, name, threadId, messageId, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, src.Kind, src.Host, src.Agent, src.Session, src.Name, src.ThreadID, src.MessageID, s.now().UnixMilli())
	return err
}

// AddSessionRequest records a request a session took.
func (s *Store) AddSessionRequest(sessionID string, seq int64, promptID string, src lineage.Source) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO session_requests (sessionId, seq, promptId, kind, host, agent, fromSession, name, threadId, messageId, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, seq, promptID, src.Kind, src.Host, src.Agent, src.Session, src.Name, src.ThreadID, src.MessageID, s.now().UnixMilli())
	return err
}

// TurnRequests returns the event seqs of the requests one turn took.
func (s *Store) TurnRequests(sessionID, promptID string) (map[int64]bool, error) {
	rows, err := s.db.Query(`SELECT seq FROM session_requests WHERE sessionId = ? AND promptId = ?`, sessionID, promptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		out[seq] = true
	}
	return out, rows.Err()
}

// lineageSourceColumns selects a source from o (an origin or request row)
// joined to its session, f.
const (
	lineageSourceColumns = `o.kind, o.host, o.agent, o.fromSession, o.name, o.threadId, o.messageId, COALESCE(f.name, ''), o.at`
	lineageSourceJoin    = ` LEFT JOIN sessions AS f ON o.host = '' AND f.id = o.fromSession`
)

func (o *SessionOrigin) fields() []any {
	return []any{&o.Kind, &o.Host, &o.Agent, &o.Session, &o.Name, &o.ThreadID, &o.MessageID, &o.SessionName, &o.At}
}

// SessionLineage reads a session's lineage, with at most limit requests.
func (s *Store) SessionLineage(sessionID string, limit int) (SessionLineage, error) {
	out := SessionLineage{Requests: []SessionRequest{}}
	var origin SessionOrigin
	err := s.db.QueryRow(`SELECT `+lineageSourceColumns+` FROM session_origins AS o`+lineageSourceJoin+` WHERE o.sessionId = ?`, sessionID).Scan(origin.fields()...)
	switch {
	case err == nil:
		out.Origin = &origin
	case !errors.Is(err, sql.ErrNoRows):
		return SessionLineage{}, err
	}
	if out.Started, err = s.SessionsStartedBy("", sessionID); err != nil {
		return SessionLineage{}, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM session_requests WHERE sessionId = ?`, sessionID).Scan(&out.RequestCount); err != nil {
		return SessionLineage{}, err
	}
	rows, err := s.db.Query(`SELECT `+lineageSourceColumns+`, o.seq, o.promptId FROM session_requests AS o`+lineageSourceJoin+` WHERE o.sessionId = ? ORDER BY o.seq DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return SessionLineage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var r SessionRequest
		if err := rows.Scan(append(r.fields(), &r.Seq, &r.PromptID)...); err != nil {
			return SessionLineage{}, err
		}
		out.Requests = append(out.Requests, r)
	}
	return out, rows.Err()
}

// SessionsStartedBy lists the sessions on this host that a session started,
// newest first. host is the node ID of that session's host, "" for this one.
func (s *Store) SessionsStartedBy(host, sessionID string) ([]StartedSession, error) {
	rows, err := s.db.Query(`SELECT s.id, s.name, o.kind, o.at, s.closedAt IS NOT NULL FROM session_origins AS o JOIN sessions AS s ON s.id = o.sessionId
WHERE o.host = ? AND o.fromSession = ? AND o.fromSession != '' ORDER BY o.at DESC, s.id`, host, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StartedSession{}
	for rows.Next() {
		var c StartedSession
		if err := rows.Scan(&c.SessionID, &c.Name, &c.Kind, &c.At, &c.Closed); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
