package store

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Verdicts outlive their attention items, which are pruned after a week, so
// corrections can be used for tuning. They point at the turn's events instead
// of copying its text.
const turnVerdictsSchema = `
CREATE TABLE IF NOT EXISTS turn_verdicts (
        sessionId     TEXT NOT NULL,
        seq           INTEGER NOT NULL,
        judgedAt      INTEGER NOT NULL,
        bin           TEXT NOT NULL,
        probabilities TEXT NOT NULL,
        needs         REAL NOT NULL,
        awaited       REAL NOT NULL,
        score         REAL NOT NULL,
        folded        INTEGER NOT NULL,
        model         TEXT NOT NULL,
        backend       TEXT NOT NULL,
        questions     TEXT NOT NULL,
        correctedBin  TEXT NOT NULL DEFAULT '',
        correctedRank TEXT NOT NULL DEFAULT '',
        correctedAt   INTEGER NOT NULL DEFAULT 0,
        repliedAt     INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY (sessionId, seq)
      );
`

// TurnVerdict is a decision model's judgement of the turn that ended at Seq.
type TurnVerdict struct {
	SessionID     string
	Seq           int64
	JudgedAt      int64
	Bin           string
	Probabilities map[string]float64
	Needs         float64
	Awaited       float64
	Score         float64
	Folded        bool
	Model         string
	Backend       string
	Questions     string // version of the questions asked

	// The user's latest correction, one of the two; see CorrectTurnVerdict.
	CorrectedBin  string
	CorrectedRank string
}

// TurnVerdict returns the verdict on the turn that ended at seq, or nil.
func (s *Store) TurnVerdict(sessionID string, seq int64) (*TurnVerdict, error) {
	v := TurnVerdict{SessionID: sessionID, Seq: seq}
	var probabilities string
	err := s.db.QueryRow(`SELECT judgedAt, bin, probabilities, needs, awaited, score, folded, model, backend, questions, correctedBin, correctedRank
FROM turn_verdicts WHERE sessionId = ? AND seq = ?`, sessionID, seq).Scan(&v.JudgedAt, &v.Bin, &probabilities, &v.Needs, &v.Awaited,
		&v.Score, &v.Folded, &v.Model, &v.Backend, &v.Questions, &v.CorrectedBin, &v.CorrectedRank)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, json.Unmarshal([]byte(probabilities), &v.Probabilities)
}

// PutTurnVerdict stores a new verdict, without any correction.
func (s *Store) PutTurnVerdict(v TurnVerdict) error {
	probabilities, err := json.Marshal(v.Probabilities)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO turn_verdicts
(sessionId, seq, judgedAt, bin, probabilities, needs, awaited, score, folded, model, backend, questions)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.SessionID, v.Seq, v.JudgedAt, v.Bin, string(probabilities), v.Needs, v.Awaited, v.Score, v.Folded, v.Model, v.Backend, v.Questions)
	return err
}

// CorrectTurnVerdict records the user's correction: the bin the turn belonged
// in, or whether it should have ranked "higher" or "lower". The latest wins.
func (s *Store) CorrectTurnVerdict(sessionID string, seq int64, bin, rank string, at int64) error {
	result, err := s.db.Exec(`UPDATE turn_verdicts SET correctedBin = ?, correctedRank = ?, correctedAt = ? WHERE sessionId = ? AND seq = ?`,
		bin, rank, at, sessionID, seq)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("no stored verdict for this turn")
	}
	return nil
}

// MarkTurnReplied records the user's first message after the session's latest
// judged turn. A reply to a folded card hints that it ranked too low.
func (s *Store) MarkTurnReplied(sessionID string, at int64) error {
	_, err := s.db.Exec(`UPDATE turn_verdicts SET repliedAt = ?
WHERE sessionId = ? AND repliedAt = 0 AND seq = (SELECT MAX(seq) FROM turn_verdicts WHERE sessionId = ?)`, at, sessionID, sessionID)
	return err
}

// EventsBefore visits a session's events of the given kinds older than seq,
// newest first, until visit returns false. visit must not use the store.
func (s *Store) EventsBefore(sessionID string, seq int64, kinds []string, visit func(StoredEvent) bool) error {
	return s.visitEvents(`SELECT seq, kind, payload, ts FROM events WHERE sessionId = ? AND seq < ?
AND kind IN (SELECT value FROM json_each(?)) ORDER BY seq DESC`, sessionID, seq, kinds, visit)
}

// EventsAfter visits a session's events of the given kinds newer than seq,
// oldest first, until visit returns false. visit must not use the store.
func (s *Store) EventsAfter(sessionID string, seq int64, kinds []string, visit func(StoredEvent) bool) error {
	return s.visitEvents(`SELECT seq, kind, payload, ts FROM events WHERE sessionId = ? AND seq > ?
AND kind IN (SELECT value FROM json_each(?)) ORDER BY seq`, sessionID, seq, kinds, visit)
}

func (s *Store) visitEvents(query, sessionID string, seq int64, kinds []string, visit func(StoredEvent) bool) error {
	encoded, err := json.Marshal(kinds)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(query, sessionID, seq, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ev StoredEvent
		if err := rows.Scan(&ev.Seq, &ev.Kind, &ev.Payload, &ev.TS); err != nil {
			return err
		}
		if !visit(ev) {
			return nil
		}
	}
	return rows.Err()
}
