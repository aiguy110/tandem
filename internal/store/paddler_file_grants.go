package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Paddler file grants: directories the user lets every session of a paddler
// read and write below although they lie outside the session's workspace.
// They are keyed by slug, follow renames, and go with the paddler on delete.

const paddlerFileGrantSchema = `
CREATE TABLE IF NOT EXISTS paddler_file_grants (
        slug      TEXT NOT NULL,
        path      TEXT NOT NULL,
        createdAt INTEGER NOT NULL,
        PRIMARY KEY (slug, path)
      );`

// PaddlerFileGrant is one directory a paddler's sessions may access.
type PaddlerFileGrant struct {
	Path      string
	CreatedAt int64
}

// PaddlerFileGrants lists slug's granted directories, oldest first.
func (s *Store) PaddlerFileGrants(slug string) ([]PaddlerFileGrant, error) {
	rows, err := s.db.Query(`SELECT path, createdAt FROM paddler_file_grants WHERE slug = ? ORDER BY createdAt, path`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaddlerFileGrant
	for rows.Next() {
		var g PaddlerFileGrant
		if err := rows.Scan(&g.Path, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SessionPaddlerFileGrants reports the paddler sessionID speaks for, from its
// persisted spec (which promotion and renames keep current), and that
// paddler's granted directories. slug is "" for a session of no paddler.
func (s *Store) SessionPaddlerFileGrants(sessionID string) (slug string, dirs []string, err error) {
	var spec sql.NullString
	err = s.db.QueryRow(`SELECT json_extract(spec, '$.paddler.slug') FROM sessions WHERE id = ? AND json_valid(spec)`, sessionID).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !spec.Valid) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	dirs, err = s.queryStrings(`SELECT path FROM paddler_file_grants WHERE slug = ? ORDER BY path`, spec.String)
	return spec.String, dirs, err
}

// AddPaddlerFileGrant records dir as granted to slug and audits it. Granting
// a directory already granted is a no-op.
func (s *Store) AddPaddlerFileGrant(slug, dir, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	res, err := tx.Exec(`INSERT OR IGNORE INTO paddler_file_grants (slug, path, createdAt) VALUES (?, ?, ?)`, slug, dir, now)
	if err != nil {
		return fmt.Errorf("grant %s files under %s: %w", slug, dir, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if err := appendPaddlerAudit(tx, PaddlerAudit{Slug: slug, Actor: actor, Action: "file_grant", Detail: dir}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokePaddlerFileGrant removes one grant and audits it; it reports whether
// the grant existed.
func (s *Store) RevokePaddlerFileGrant(slug, dir, actor string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM paddler_file_grants WHERE slug = ? AND path = ?`, slug, dir)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if err := appendPaddlerAudit(tx, PaddlerAudit{Slug: slug, Actor: actor, Action: "file_grant_revoke", Detail: dir}, s.now().UnixMilli()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
