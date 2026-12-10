package store

import (
	"database/sql"
	"errors"
	"log/slog"
)

// Identity persistence (docs/orchestration.md, "Sessions and identities").
// The identity's files live in git; these tables hold its runtime state, its
// audit trail, and pending proposals. Like the agent messaging tables they are
// created by Open's additive migrations rather than the schema contract.

const identitySchema = `
CREATE TABLE IF NOT EXISTS identities (
        slug           TEXT PRIMARY KEY,
        home           TEXT NOT NULL,
        status         TEXT NOT NULL,
        primarySession TEXT NOT NULL DEFAULT '',
        createdAt      INTEGER NOT NULL,
        updatedAt      INTEGER NOT NULL
      );
CREATE UNIQUE INDEX IF NOT EXISTS identities_primary ON identities(primarySession) WHERE primarySession != '';
CREATE TABLE IF NOT EXISTS identity_audit (
        id     INTEGER PRIMARY KEY AUTOINCREMENT,
        slug   TEXT NOT NULL,
        at     INTEGER NOT NULL,
        actor  TEXT NOT NULL,
        action TEXT NOT NULL,
        detail TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS identity_audit_slug ON identity_audit(slug, at);
CREATE TABLE IF NOT EXISTS identity_proposals (
        id              TEXT PRIMARY KEY,
        proposerSession TEXT NOT NULL DEFAULT '',
        promote         INTEGER NOT NULL DEFAULT 0,
        slug            TEXT NOT NULL,
        home            TEXT NOT NULL DEFAULT '',
        identityMd      TEXT NOT NULL,
        memoryMd        TEXT NOT NULL DEFAULT '',
        status          TEXT NOT NULL,
        createdAt       INTEGER NOT NULL,
        resolvedAt      INTEGER NOT NULL DEFAULT 0
      );
CREATE INDEX IF NOT EXISTS identity_proposals_status ON identity_proposals(status, createdAt);
`

// Identity is one registered identity. Home is the absolute path of its home
// directory; PrimarySession is the session consuming its inbox, or "".
type Identity struct {
	Slug           string
	Home           string
	Status         string
	PrimarySession string
	CreatedAt      int64
	UpdatedAt      int64
}

// IdentityAudit is one row of an identity's audit trail. Actor is "user" or
// the acting session's id.
type IdentityAudit struct {
	ID     int64
	Slug   string
	At     int64
	Actor  string
	Action string
	Detail string
}

// IdentityProposal is an agent-drafted identity awaiting a human decision.
// Home is "" for the home-base, else the absolute path of a repo.
type IdentityProposal struct {
	ID              string
	ProposerSession string
	Promote         bool
	Slug            string
	Home            string
	IdentityMd      string
	MemoryMd        string
	Status          string
	CreatedAt       int64
	ResolvedAt      int64
}

const identityColumns = `slug, home, status, primarySession, createdAt, updatedAt`

func scanIdentity(row interface{ Scan(...any) error }) (Identity, error) {
	var i Identity
	err := row.Scan(&i.Slug, &i.Home, &i.Status, &i.PrimarySession, &i.CreatedAt, &i.UpdatedAt)
	return i, err
}

// UpsertIdentity stores the identity, keeping its original creation time.
func (s *Store) UpsertIdentity(i Identity, audit ...IdentityAudit) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	if err := upsertIdentity(tx, i, now); err != nil {
		return err
	}
	for _, entry := range audit {
		if err := appendIdentityAudit(tx, entry, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func upsertIdentity(tx *sql.Tx, i Identity, now int64) error {
	if i.Slug == "" || i.Home == "" || i.Status == "" {
		return errors.New("invalid identity")
	}
	_, err := tx.Exec(`INSERT INTO identities (`+identityColumns+`) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(slug) DO UPDATE SET home=excluded.home, status=excluded.status, primarySession=excluded.primarySession, updatedAt=excluded.updatedAt`,
		i.Slug, i.Home, i.Status, i.PrimarySession, now, now)
	if err == nil && i.Status == "archived" {
		_, err = discardIdentityInbox(tx, i.Slug, now)
	}
	return err
}

// Identity returns the identity named slug, or nil.
func (s *Store) Identity(slug string) (*Identity, error) {
	i, err := scanIdentity(s.db.QueryRow(`SELECT `+identityColumns+` FROM identities WHERE slug = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &i, nil
}

// Identities lists every stored identity, archived ones included, by slug.
func (s *Store) Identities() ([]Identity, error) {
	rows, err := s.db.Query(`SELECT ` + identityColumns + ` FROM identities ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Identity{}
	for rows.Next() {
		i, err := scanIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// IdentitySlugForPrimary finds a registered non-archived identity by its
// primary's session ID. The caller checks registry liveness separately.
func (s *Store) IdentitySlugForPrimary(id string) (string, error) {
	var slug string
	err := s.db.QueryRow(`SELECT slug FROM identities WHERE primarySession = ? AND primarySession != '' AND status != 'archived'`, id).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return slug, err
}

// SetIdentityStatus changes an identity's status.
func (s *Store) SetIdentityStatus(slug, status string) error {
	const updateStatus = `UPDATE identities SET status = ?, updatedAt = ? WHERE slug = ?`
	now := s.now().UnixMilli()
	if status != "archived" {
		_, err := s.db.Exec(updateStatus, status, now, slug)
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(updateStatus, status, now, slug); err != nil {
		return err
	}
	return commitIdentityInboxDiscard(tx, slug, now)
}

// SetIdentityPrimary records the identity's primary session ("" for none).
func (s *Store) SetIdentityPrimary(slug, sessionID string) error {
	_, err := s.db.Exec(`UPDATE identities SET primarySession = ?, updatedAt = ? WHERE slug = ?`, sessionID, s.now().UnixMilli(), slug)
	return err
}

// ClearIdentityPrimary clears sessionID as the primary of whichever identity
// holds it. It reports the slug that was cleared, or "".
func (s *Store) ClearIdentityPrimary(sessionID string) (string, error) {
	var slug string
	err := s.db.QueryRow(`UPDATE identities SET primarySession = '', updatedAt = ? WHERE primarySession = ? AND primarySession != '' RETURNING slug`, s.now().UnixMilli(), sessionID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return slug, nil
}

// DeleteIdentity removes the identity row. Its audit trail is kept.
func (s *Store) DeleteIdentity(slug string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM identities WHERE slug = ?`, slug); err != nil {
		return err
	}
	return commitIdentityInboxDiscard(tx, slug, s.now().UnixMilli())
}

func commitIdentityInboxDiscard(tx *sql.Tx, slug string, now int64) error {
	n, err := discardIdentityInbox(tx, slug, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n != 0 {
		slog.Info("identity inbox items discarded", "identity", slug, "count", n, "outcome", "discarded")
	}
	return nil
}

// AddIdentityAudit appends one audit row.
func (s *Store) AddIdentityAudit(a IdentityAudit) error {
	return appendIdentityAudit(s.db, a, s.now().UnixMilli())
}

func appendIdentityAudit(db interface {
	Exec(string, ...any) (sql.Result, error)
}, a IdentityAudit, now int64) error {
	if a.At == 0 {
		a.At = now
	}
	_, err := db.Exec(`INSERT INTO identity_audit (slug, at, actor, action, detail) VALUES (?, ?, ?, ?, ?)`, a.Slug, a.At, a.Actor, a.Action, a.Detail)
	return err
}

// IdentityAuditLog returns the newest limit audit rows of one identity,
// newest first.
func (s *Store) IdentityAuditLog(slug string, limit int) ([]IdentityAudit, error) {
	rows, err := s.db.Query(`SELECT id, slug, at, actor, action, detail FROM identity_audit WHERE slug = ? ORDER BY id DESC LIMIT ?`, slug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IdentityAudit{}
	for rows.Next() {
		var a IdentityAudit
		if err := rows.Scan(&a.ID, &a.Slug, &a.At, &a.Actor, &a.Action, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const identityProposalColumns = `id, proposerSession, promote, slug, home, identityMd, memoryMd, status, createdAt, resolvedAt`

func scanIdentityProposal(row interface{ Scan(...any) error }) (IdentityProposal, error) {
	var p IdentityProposal
	var promote int
	err := row.Scan(&p.ID, &p.ProposerSession, &promote, &p.Slug, &p.Home, &p.IdentityMd, &p.MemoryMd, &p.Status, &p.CreatedAt, &p.ResolvedAt)
	p.Promote = promote != 0
	return p, err
}

// ReviseIdentityProposal replaces the drafts of a pending proposal, keeping
// its ID and creation time. Only its proposer may revise it; it reports
// false when the proposal is no longer pending or belongs to another session.
func (s *Store) ReviseIdentityProposal(p IdentityProposal) (bool, error) {
	promote := 0
	if p.Promote {
		promote = 1
	}
	res, err := s.db.Exec(`UPDATE identity_proposals SET promote = ?, slug = ?, home = ?, identityMd = ?, memoryMd = ?
WHERE id = ? AND proposerSession = ? AND status = 'pending'`, promote, p.Slug, p.Home, p.IdentityMd, p.MemoryMd, p.ID, p.ProposerSession)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// AddIdentityProposal stores a new proposal.
func (s *Store) AddIdentityProposal(p IdentityProposal) error {
	if p.ID == "" || p.Slug == "" || p.Status == "" {
		return errors.New("invalid identity proposal")
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = s.now().UnixMilli()
	}
	promote := 0
	if p.Promote {
		promote = 1
	}
	_, err := s.db.Exec(`INSERT INTO identity_proposals (`+identityProposalColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ProposerSession, promote, p.Slug, p.Home, p.IdentityMd, p.MemoryMd, p.Status, p.CreatedAt, p.ResolvedAt)
	return err
}

// IdentityProposal returns one proposal, or nil.
func (s *Store) IdentityProposal(id string) (*IdentityProposal, error) {
	p, err := scanIdentityProposal(s.db.QueryRow(`SELECT `+identityProposalColumns+` FROM identity_proposals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// PendingIdentityProposals lists undecided proposals, oldest first.
func (s *Store) PendingIdentityProposals() ([]IdentityProposal, error) {
	rows, err := s.db.Query(`SELECT ` + identityProposalColumns + ` FROM identity_proposals WHERE status = 'pending' ORDER BY createdAt, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IdentityProposal{}
	for rows.Next() {
		p, err := scanIdentityProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResolveIdentityProposal moves a pending proposal to status, recording the
// text that was approved. It reports false when the proposal was not pending.
func (s *Store) ResolveIdentityProposal(id, status, identityMd, memoryMd string) (bool, error) {
	res, err := s.db.Exec(`UPDATE identity_proposals SET status = ?, identityMd = ?, memoryMd = ?, resolvedAt = ? WHERE id = ? AND status = 'pending'`,
		status, identityMd, memoryMd, s.now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ApproveIdentityProposal registers the new identity, attaches its promoter
// if any, and records the approval and audit trail as one transition.
func (s *Store) ApproveIdentityProposal(p IdentityProposal, home string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	res, err := tx.Exec(`UPDATE identity_proposals SET status='approved', identityMd=?, memoryMd=?, resolvedAt=? WHERE id=? AND status='pending'`,
		p.IdentityMd, p.MemoryMd, now, p.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return errors.New("identity proposal is no longer pending")
	}
	i := Identity{Slug: p.Slug, Home: home, Status: "active"}
	audit := []IdentityAudit{
		{Slug: p.Slug, Actor: p.ProposerSession, Action: "create", Detail: "approved proposal " + p.ID},
		{Slug: p.Slug, Actor: "user", Action: "register", Detail: home},
		{Slug: p.Slug, Actor: "user", Action: "approve", Detail: p.ID},
	}
	if p.Promote {
		res, err := tx.Exec(`UPDATE sessions SET spec=json_set(spec, '$.identity', json_object('slug', ?, 'primary', json('true'), 'context', ''))
WHERE id=? AND closedAt IS NULL AND json_extract(spec, '$.identity') IS NULL`, p.Slug, p.ProposerSession)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return errors.New("the proposer closed or already belongs to an identity")
		}
		i.PrimarySession = p.ProposerSession
		audit = append(audit, IdentityAudit{Slug: p.Slug, Actor: "user", Action: "promote", Detail: p.ProposerSession})
	}
	if err := upsertIdentity(tx, i, now); err != nil {
		return err
	}
	for _, entry := range audit {
		if err := appendIdentityAudit(tx, entry, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
