package store

import (
	"database/sql"
	"errors"
)

// Held messages are prompts and quick sends that wait on this host until the
// agent invites they mention are redeemed (docs/federation.md, "Agent
// invites"). A row whose message went out or was removed stays for a while as
// "done" without its payload, so that a repeated request changes nothing.
const heldMessageSchema = `
CREATE TABLE IF NOT EXISTS held_messages (
        id         TEXT PRIMARY KEY,
        localAgent TEXT NOT NULL,
        payload    TEXT NOT NULL,
        state      TEXT NOT NULL,
        error      TEXT NOT NULL DEFAULT '',
        attempt    INTEGER NOT NULL DEFAULT 0,
        createdAt  INTEGER NOT NULL
      );`

const (
	HeldWaiting = "waiting" // for its invites, or for the next delivery pass
	HeldSending = "sending"
	HeldFailed  = "failed"
	HeldDone    = "done" // sent or removed
)

type HeldMessage struct {
	ID string
	// LocalAgent is the messaging endpoint it is for: a session, or
	// "paddler:<slug>" for a quick send.
	LocalAgent string
	Payload    string
	State      string
	Error      string
	Attempt    int // deliveries that failed before this one
	CreatedAt  int64
}

const heldMessageColumns = `id, localAgent, payload, state, error, attempt, createdAt`

func scanHeldMessage(row interface{ Scan(...any) error }) (m HeldMessage, err error) {
	err = row.Scan(&m.ID, &m.LocalAgent, &m.Payload, &m.State, &m.Error, &m.Attempt, &m.CreatedAt)
	return m, err
}

// AddHeldMessage stores a waiting message; added is false when its ID exists.
func (s *Store) AddHeldMessage(m HeldMessage) (added bool, err error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO held_messages (id, localAgent, payload, state, createdAt) VALUES (?, ?, ?, ?, ?)`,
		m.ID, m.LocalAgent, m.Payload, HeldWaiting, m.CreatedAt)
	return oneRow(res, err)
}

// HeldMessage returns one message, or nil.
func (s *Store) HeldMessage(id string) (*HeldMessage, error) {
	m, err := scanHeldMessage(s.db.QueryRow(`SELECT `+heldMessageColumns+` FROM held_messages WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// HeldMessages lists the messages that are not done, oldest first.
func (s *Store) HeldMessages() ([]HeldMessage, error) {
	rows, err := s.db.Query(`SELECT `+heldMessageColumns+` FROM held_messages WHERE state != ? ORDER BY createdAt, rowid`, HeldDone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HeldMessage{}
	for rows.Next() {
		m, err := scanHeldMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateHeldMessage stores m's payload, state, error and attempt if the
// message is still in state from.
func (s *Store) UpdateHeldMessage(m HeldMessage, from string) (updated bool, err error) {
	res, err := s.db.Exec(`UPDATE held_messages SET payload = ?, state = ?, error = ?, attempt = ? WHERE id = ? AND state = ?`,
		m.Payload, m.State, m.Error, m.Attempt, m.ID, from)
	return oneRow(res, err)
}

// PruneHeldMessages drops messages from before before.
func (s *Store) PruneHeldMessages(before int64) error {
	_, err := s.db.Exec(`DELETE FROM held_messages WHERE state != ? AND createdAt < ?`, HeldSending, before)
	return err
}

func oneRow(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
