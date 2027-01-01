package store

import "encoding/json"

const attentionItemsSchema = `
CREATE TABLE IF NOT EXISTS attention_items (
        lifetime   INTEGER PRIMARY KEY,
        id         TEXT NOT NULL,
        kind       TEXT NOT NULL,
        subject    TEXT NOT NULL,
        sourceRef  TEXT NOT NULL,
        title      TEXT NOT NULL,
        message    TEXT NOT NULL,
        severity   TEXT NOT NULL,
        hostId     TEXT NOT NULL,
        hostName   TEXT NOT NULL,
        blocking   INTEGER NOT NULL,
        transient  INTEGER NOT NULL,
        raisedAt   INTEGER NOT NULL,
        resolvedAt INTEGER NOT NULL DEFAULT 0,
        expiresAt  INTEGER NOT NULL,
        resolution TEXT NOT NULL DEFAULT '',
        details    BLOB,
        hiddenUntil INTEGER NOT NULL DEFAULT 0
      );
CREATE UNIQUE INDEX IF NOT EXISTS attention_items_open ON attention_items(id) WHERE resolvedAt = 0;
CREATE INDEX IF NOT EXISTS attention_items_resolved ON attention_items(resolvedAt) WHERE resolvedAt != 0;
`

// AttentionItem is one lifetime of an attention source. Subject identifies the
// session, or is a typed reference for non-session sources. Times are Unix
// milliseconds; ResolvedAt is zero while the item is open.
type AttentionItem struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Subject    string `json:"subject" ts:"optional"`
	SourceRef  string `json:"sourceRef" ts:"optional"`
	Title      string `json:"title"`
	Message    string `json:"message" ts:"optional"`
	Severity   string `json:"severity" ts:"'success' | 'attention' | 'failure'"`
	HostID     string `json:"hostId" ts:"optional"`
	HostName   string `json:"hostName" ts:"optional"`
	Blocking   bool   `json:"blocking"`
	Transient  bool   `json:"-"`
	RaisedAt   int64  `json:"raisedAt"`
	ResolvedAt int64  `json:"resolvedAt" ts:"optional"`
	ExpiresAt  int64  `json:"expiresAt" ts:"optional"`
	Resolution string `json:"resolution" ts:"optional"`
	// HiddenUntil keeps an open item's card out of the rail: until that time,
	// or until the item resolves when negative.
	HiddenUntil int64           `json:"hiddenUntil,omitempty"`
	Details     json.RawMessage `json:"details,omitempty"`
	// Chain carries orchestration causality to live callbacks only.
	Chain []string `json:"-"`
}

// PutAttentionItem inserts a new open lifetime or updates the existing one
// without changing its raise time. Resolved lifetimes are never replaced.
func (s *Store) PutAttentionItem(item AttentionItem) error {
	_, err := s.db.Exec(`INSERT INTO attention_items
(id, kind, subject, sourceRef, title, message, severity, hostId, hostName, blocking, transient, raisedAt, expiresAt, details, hiddenUntil)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) WHERE resolvedAt = 0 DO UPDATE SET
kind = excluded.kind, subject = excluded.subject, sourceRef = excluded.sourceRef,
title = excluded.title, message = excluded.message, severity = excluded.severity,
hostId = excluded.hostId, hostName = excluded.hostName, blocking = excluded.blocking,
transient = excluded.transient, expiresAt = excluded.expiresAt, details = excluded.details, hiddenUntil = excluded.hiddenUntil`,
		item.ID, item.Kind, item.Subject, item.SourceRef, item.Title, item.Message, item.Severity,
		item.HostID, item.HostName, item.Blocking, item.Transient, item.RaisedAt, item.ExpiresAt, []byte(item.Details), item.HiddenUntil)
	return err
}

// ResolveAttentionItem closes the open lifetime, if any.
func (s *Store) ResolveAttentionItem(id string, resolvedAt int64, resolution string) error {
	_, err := s.db.Exec(`UPDATE attention_items SET resolvedAt = ?, resolution = ? WHERE id = ? AND resolvedAt = 0`, resolvedAt, resolution, id)
	return err
}

// RenameAttentionItem gives the open lifetime a new ID. The Telegram messages
// that show it follow, so replies to them still answer it.
func (s *Store) RenameAttentionItem(id, newID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE telegram_cards SET cardId = ? WHERE cardId = ? AND closed = 0
AND raisedAt = (SELECT raisedAt FROM attention_items WHERE id = ? AND resolvedAt = 0)`, newID, id, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE attention_items SET id = ? WHERE id = ? AND resolvedAt = 0`, newID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// AttentionItemOpen reports whether the item id has an open lifetime.
func (s *Store) AttentionItemOpen(id string) (open bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM attention_items WHERE id = ? AND resolvedAt = 0)`, id).Scan(&open)
	return open, err
}

// AttentionItems returns open and resolved lifetimes in insertion order.
func (s *Store) AttentionItems() ([]AttentionItem, error) {
	rows, err := s.db.Query(`SELECT id, kind, subject, sourceRef, title, message, severity, hostId, hostName,
blocking, transient, raisedAt, resolvedAt, expiresAt, resolution, details, hiddenUntil FROM attention_items ORDER BY lifetime`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []AttentionItem
	for rows.Next() {
		var item AttentionItem
		var details []byte
		if err := rows.Scan(&item.ID, &item.Kind, &item.Subject, &item.SourceRef, &item.Title, &item.Message, &item.Severity,
			&item.HostID, &item.HostName, &item.Blocking, &item.Transient, &item.RaisedAt, &item.ResolvedAt, &item.ExpiresAt, &item.Resolution, &details, &item.HiddenUntil); err != nil {
			return nil, err
		}
		item.Details = details
		items = append(items, item)
	}
	return items, rows.Err()
}

// SweepAttentionItems purges history older than resolvedBefore and expires
// overdue items in one transaction. It returns just the newly resolved IDs.
// After a restart, transient sources have to raise anew even if their expiry
// hasn't passed.
func (s *Store) SweepAttentionItems(now, resolvedBefore int64, restart bool) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM attention_items WHERE resolvedAt != 0 AND resolvedAt < ?`, resolvedBefore); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`UPDATE attention_items SET resolvedAt = ?, resolution = 'expired'
WHERE resolvedAt = 0 AND ((expiresAt != 0 AND expiresAt <= ?) OR (? AND transient)) RETURNING id`, now, now, restart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var expired []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		expired = append(expired, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return expired, tx.Commit()
}
