package store

import (
	"database/sql"
	"errors"
)

// Dashboard access (docs/channels.md, "Dashboards"): what people other than
// the owner may do with a paddler's pinned dashboard, and the collections it
// may use for them. It is separate from permission to message the paddler.

const dashboardAccessSchema = `
CREATE TABLE IF NOT EXISTS dashboard_people (
        slug      TEXT NOT NULL,
        handle    TEXT NOT NULL,
        level     TEXT NOT NULL,
        updatedAt INTEGER NOT NULL,
        PRIMARY KEY (slug, handle)
      );
CREATE TABLE IF NOT EXISTS dashboard_collections (
        slug       TEXT NOT NULL,
        owner      TEXT NOT NULL,
        collection TEXT NOT NULL,
        createdAt  INTEGER NOT NULL,
        PRIMARY KEY (slug, owner, collection)
      );`

// Dashboard levels. No row means no access.
const (
	DashboardView = "view"
	DashboardEdit = "edit"
)

// ErrNoPerson means a handle names no person on this host.
var ErrNoPerson = errors.New("no such person on this host")

// DashboardCollection is a collection of the paddler Owner that a dashboard
// may use for people other than the owner.
type DashboardCollection struct {
	Owner      string
	Collection string
}

// SetDashboardLevel sets a person's level on slug's dashboard; "" removes it.
func (s *Store) SetDashboardLevel(slug, handle, level string) error {
	if level == "" {
		_, err := s.db.Exec(`DELETE FROM dashboard_people WHERE slug = ? AND handle = ?`, slug, handle)
		return err
	}
	res, err := s.db.Exec(`INSERT INTO dashboard_people (slug, handle, level, updatedAt)
SELECT ?, handle, ?, ? FROM agent_msg_people WHERE handle = ?
ON CONFLICT (slug, handle) DO UPDATE SET level = excluded.level, updatedAt = excluded.updatedAt`, slug, level, s.now().UnixMilli(), handle)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNoPerson
	}
	return nil
}

// DashboardLevel returns a person's level on slug's dashboard, or "".
func (s *Store) DashboardLevel(slug, handle string) (string, error) {
	var level string
	err := s.db.QueryRow(`SELECT level FROM dashboard_people WHERE slug = ? AND handle = ?`, slug, handle).Scan(&level)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return level, err
}

// DashboardLevels maps the people with access to slug's dashboard to their
// levels.
func (s *Store) DashboardLevels(slug string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT handle, level FROM dashboard_people WHERE slug = ?`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var handle, level string
		if err := rows.Scan(&handle, &level); err != nil {
			return nil, err
		}
		out[handle] = level
	}
	return out, rows.Err()
}

// SetDashboardCollection allows slug's dashboard to use a collection for
// people other than the owner, or stops allowing it.
func (s *Store) SetDashboardCollection(slug string, c DashboardCollection, allowed bool) error {
	if !allowed {
		_, err := s.db.Exec(`DELETE FROM dashboard_collections WHERE slug = ? AND owner = ? AND collection = ?`, slug, c.Owner, c.Collection)
		return err
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO dashboard_collections (slug, owner, collection, createdAt) VALUES (?, ?, ?, ?)`, slug, c.Owner, c.Collection, s.now().UnixMilli())
	return err
}

// DashboardCollections returns the collections slug's dashboard may use for
// people other than the owner.
func (s *Store) DashboardCollections(slug string) (map[DashboardCollection]bool, error) {
	rows, err := s.db.Query(`SELECT owner, collection FROM dashboard_collections WHERE slug = ?`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[DashboardCollection]bool{}
	for rows.Next() {
		var c DashboardCollection
		if err := rows.Scan(&c.Owner, &c.Collection); err != nil {
			return nil, err
		}
		out[c] = true
	}
	return out, rows.Err()
}
