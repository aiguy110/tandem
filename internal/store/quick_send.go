package store

import (
	"database/sql"
	"errors"
)

// Quick send (docs/orchestration.md, "Quick send"): the browser's per-user
// choice of paddler targets. A target is an opaque "<hostId>/<slug>" key the
// browser builds; this daemon stores the preferences of the user it serves,
// whichever host the paddler lives on.
const quickSendSchema = `
CREATE TABLE IF NOT EXISTS quick_send_targets (
        target     TEXT PRIMARY KEY,
        lastUsedAt INTEGER NOT NULL DEFAULT 0,
        isDefault  INTEGER NOT NULL DEFAULT 0
      );
CREATE UNIQUE INDEX IF NOT EXISTS quick_send_one_default ON quick_send_targets(isDefault) WHERE isDefault = 1;
`

// QuickSendKind is the paddler inbox item kind of a quick-send message.
const QuickSendKind = "quick_send"

// QuickSendPrefs is the default target ("" for none) and each used target's
// last send time in Unix milliseconds.
type QuickSendPrefs struct {
	Default string           `json:"default" ts:"optional"`
	Recent  map[string]int64 `json:"recent" ts:"optional,nonnull"`
}

func (s *Store) QuickSendPrefs() (QuickSendPrefs, error) {
	prefs := QuickSendPrefs{Recent: map[string]int64{}}
	rows, err := s.db.Query(`SELECT target, lastUsedAt, isDefault FROM quick_send_targets`)
	if err != nil {
		return prefs, err
	}
	defer rows.Close()
	for rows.Next() {
		var target string
		var used int64
		var isDefault bool
		if err := rows.Scan(&target, &used, &isDefault); err != nil {
			return prefs, err
		}
		if isDefault {
			prefs.Default = target
		}
		if used > 0 {
			prefs.Recent[target] = used
		}
	}
	return prefs, rows.Err()
}

// SetQuickSendDefault makes target the default, or clears the default when
// target is "".
func (s *Store) SetQuickSendDefault(target string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE quick_send_targets SET isDefault = 0 WHERE isDefault = 1`); err != nil {
		return err
	}
	if target != "" {
		if _, err := tx.Exec(`INSERT INTO quick_send_targets (target, isDefault) VALUES (?, 1)
ON CONFLICT(target) DO UPDATE SET isDefault = 1`, target); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM quick_send_targets WHERE isDefault = 0 AND lastUsedAt = 0`); err != nil {
		return err
	}
	return tx.Commit()
}

// NoteQuickSendUsed records a successful send to target now.
func (s *Store) NoteQuickSendUsed(target string) error {
	if target == "" {
		return errors.New("quick-send target is required")
	}
	_, err := s.db.Exec(`INSERT INTO quick_send_targets (target, lastUsedAt) VALUES (?, ?)
ON CONFLICT(target) DO UPDATE SET lastUsedAt = excluded.lastUsedAt`, target, s.now().UnixMilli())
	return err
}

// QuickSendState reports a quick-send item's inbox state ("pending",
// "claimed" while an attempt presents it to a session, "done", "failed",
// "discarded"), or "" when it is unknown here.
func (s *Store) QuickSendState(id string) (string, error) {
	return s.PaddlerInboxState(QuickSendKind, id)
}

// PaddlerInboxState is QuickSendState for an item of any kind.
func (s *Store) PaddlerInboxState(kind, id string) (string, error) {
	var state string
	err := s.db.QueryRow(`SELECT CASE WHEN state = 'pending' AND claimed = 1 THEN 'claimed' ELSE state END
FROM orchestration_paddler_inbox WHERE kind = ? AND eventId = ?`, kind, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}
