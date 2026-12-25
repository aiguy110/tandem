package store

import (
	"database/sql"
	"errors"
)

// People (docs/agent-messaging.md, "People"): the persons other than the
// owner who may message this host's paddlers through a channel, the paddlers
// each may reach, and which people each session and thread acts for.

const peopleSchema = `
CREATE TABLE IF NOT EXISTS agent_msg_people (
        handle    TEXT PRIMARY KEY,
        name      TEXT NOT NULL DEFAULT '',
        createdAt INTEGER NOT NULL
      );
CREATE TABLE IF NOT EXISTS agent_msg_person_grants (
        handle    TEXT NOT NULL,
        slug      TEXT NOT NULL,
        createdAt INTEGER NOT NULL,
        PRIMARY KEY (handle, slug)
      );
CREATE TABLE IF NOT EXISTS agent_msg_session_people (
        sessionId TEXT NOT NULL,
        person    TEXT NOT NULL,
        updatedAt INTEGER NOT NULL,
        PRIMARY KEY (sessionId, person)
      );
CREATE TABLE IF NOT EXISTS agent_msg_thread_people (
        threadId  TEXT NOT NULL,
        person    TEXT NOT NULL,
        updatedAt INTEGER NOT NULL,
        PRIMARY KEY (threadId, person)
      );`

// Person is someone other than the owner who may message paddlers here.
// Paddlers lists the slugs of the paddlers the person may reach.
type Person struct {
	Handle    string
	Name      string
	CreatedAt int64
	Paddlers  []string
}

// UpsertPerson adds a person or renames an existing one, and grants the
// listed paddlers (existing grants are kept).
func (s *Store) UpsertPerson(handle, name string, paddlers []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	if _, err := tx.Exec(`INSERT INTO agent_msg_people (handle, name, createdAt) VALUES (?, ?, ?)
ON CONFLICT(handle) DO UPDATE SET name = CASE WHEN excluded.name = '' THEN name ELSE excluded.name END`, handle, name, now); err != nil {
		return err
	}
	for _, slug := range paddlers {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO agent_msg_person_grants (handle, slug, createdAt) VALUES (?, ?, ?)`, handle, slug, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RevokePersonGrant removes one paddler grant; it reports whether it existed.
func (s *Store) RevokePersonGrant(handle, slug string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM agent_msg_person_grants WHERE handle = ? AND slug = ?`, handle, slug)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := deleteTelegramPerson(tx, slug, handle); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DeletePerson forgets a person, their grants, and every channel acting for
// them. It reports whether the person existed.
func (s *Store) DeletePerson(handle string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM agent_msg_people WHERE handle = ?`, handle)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	for _, q := range []string{
		`DELETE FROM agent_msg_person_grants WHERE handle = ?`,
		`DELETE FROM dashboard_people WHERE handle = ?`,
		`DELETE FROM agent_msg_user_cursors WHERE channel IN (SELECT name FROM agent_msg_channels WHERE handle = ?)`,
		`DELETE FROM agent_msg_channels WHERE handle = ?`,
		`DELETE FROM telegram_topics AS t WHERE EXISTS (SELECT 1 FROM telegram_links l WHERE l.handle = ? AND l.paddler = t.paddler AND l.chatId = t.chatId)`,
		`DELETE FROM telegram_cards AS c WHERE EXISTS (SELECT 1 FROM telegram_links l WHERE l.handle = ? AND l.paddler = c.paddler AND l.chatId = c.chatId)`,
		`DELETE FROM telegram_links WHERE handle = ?`,
		`DELETE FROM telegram_invites WHERE handle = ?`,
		`DELETE FROM agent_msg_user_cursors WHERE handle = ? AND channel LIKE 'telegram:%'`,
	} {
		if _, err := tx.Exec(q, handle); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// PersonByHandle returns a person with their grants, or nil.
func (s *Store) PersonByHandle(handle string) (*Person, error) {
	var p Person
	err := s.db.QueryRow(`SELECT handle, name, createdAt FROM agent_msg_people WHERE handle = ?`, handle).Scan(&p.Handle, &p.Name, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if p.Paddlers, err = s.personGrants(handle); err != nil {
		return nil, err
	}
	return &p, nil
}

// People lists every person, by handle, with their grants.
func (s *Store) People() ([]Person, error) {
	rows, err := s.db.Query(`SELECT handle, name, createdAt FROM agent_msg_people ORDER BY handle`)
	if err != nil {
		return nil, err
	}
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.Handle, &p.Name, &p.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Paddlers, err = s.personGrants(out[i].Handle); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) personGrants(handle string) ([]string, error) {
	return s.queryStrings(`SELECT slug FROM agent_msg_person_grants WHERE handle = ? ORDER BY slug`, handle)
}

// PersonMayReach reports whether handle is granted the paddler slug.
func (s *Store) PersonMayReach(handle, slug string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM agent_msg_person_grants WHERE handle = ? AND slug = ?`, handle, slug).Scan(&n)
	return n > 0, err
}

// NoteActingFor records that a session, and the thread it is speaking on,
// act for people (each "<hostId>/<handle>"). threadID may be empty.
func (s *Store) NoteActingFor(sessionID, threadID string, people []string) error {
	if len(people) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	for _, p := range people {
		if sessionID != "" {
			if _, err := tx.Exec(`INSERT INTO agent_msg_session_people (sessionId, person, updatedAt) VALUES (?, ?, ?)
ON CONFLICT(sessionId, person) DO UPDATE SET updatedAt = excluded.updatedAt`, sessionID, p, now); err != nil {
				return err
			}
		}
		if threadID != "" {
			if _, err := tx.Exec(`INSERT INTO agent_msg_thread_people (threadId, person, updatedAt) VALUES (?, ?, ?)
ON CONFLICT(threadId, person) DO UPDATE SET updatedAt = excluded.updatedAt`, threadID, p, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ActingFor lists the people a session, or the thread it speaks on, acts
// for, sorted and without duplicates.
func (s *Store) ActingFor(sessionID, threadID string) ([]string, error) {
	return s.queryStrings(`SELECT person FROM agent_msg_session_people WHERE sessionId = ?
UNION SELECT person FROM agent_msg_thread_people WHERE threadId = ? AND threadId != ''
ORDER BY 1`, sessionID, threadID)
}

// PruneActingForThreads forgets which people threads untouched since before
// acted for. A session keeps its people for as long as it exists.
func (s *Store) PruneActingForThreads(before int64) error {
	_, err := s.db.Exec(`DELETE FROM agent_msg_thread_people WHERE updatedAt < ?`, before)
	return err
}

func (s *Store) queryStrings(query string, args ...any) ([]string, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
