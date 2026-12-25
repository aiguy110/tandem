package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
)

// Paddler persistence (docs/orchestration.md, "Sessions and paddlers").
// The paddler's files live in git; these tables hold its runtime state, its
// audit trail, and pending proposals. Like the agent messaging tables they are
// created by Open's additive migrations rather than the schema contract.

const paddlerSchema = `
CREATE TABLE IF NOT EXISTS paddlers (
        slug           TEXT PRIMARY KEY,
        home           TEXT NOT NULL,
        status         TEXT NOT NULL,
        primarySession TEXT NOT NULL DEFAULT '',
        createdAt      INTEGER NOT NULL,
        updatedAt      INTEGER NOT NULL,
        lanes          INTEGER NOT NULL DEFAULT 1,
        dashboard_artifact_id TEXT NOT NULL DEFAULT '',
        position       INTEGER NOT NULL DEFAULT 0
      );
CREATE UNIQUE INDEX IF NOT EXISTS paddlers_primary ON paddlers(primarySession) WHERE primarySession != '';
CREATE TABLE IF NOT EXISTS paddler_threads (
        slug         TEXT NOT NULL,
        thread       TEXT NOT NULL,
        session      TEXT NOT NULL,
        createdAt    INTEGER NOT NULL,
        lastActiveAt INTEGER NOT NULL,
        PRIMARY KEY (slug, thread)
      );
CREATE INDEX IF NOT EXISTS paddler_threads_session ON paddler_threads(session, createdAt);
CREATE TABLE IF NOT EXISTS paddler_audit (
        id     INTEGER PRIMARY KEY AUTOINCREMENT,
        slug   TEXT NOT NULL,
        at     INTEGER NOT NULL,
        actor  TEXT NOT NULL,
        action TEXT NOT NULL,
        detail TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS paddler_audit_slug ON paddler_audit(slug, at);
CREATE TABLE IF NOT EXISTS paddler_proposals (
        id              TEXT PRIMARY KEY,
        proposerSession TEXT NOT NULL DEFAULT '',
        promote         INTEGER NOT NULL DEFAULT 0,
        slug            TEXT NOT NULL,
        home            TEXT NOT NULL DEFAULT '',
        paddlerMd       TEXT NOT NULL,
        memoryMd        TEXT NOT NULL DEFAULT '',
        status          TEXT NOT NULL,
        createdAt       INTEGER NOT NULL,
        resolvedAt      INTEGER NOT NULL DEFAULT 0
      );
CREATE INDEX IF NOT EXISTS paddler_proposals_status ON paddler_proposals(status, createdAt);
CREATE TABLE IF NOT EXISTS paddler_former_slugs (
        formerSlug TEXT NOT NULL,
        slug       TEXT NOT NULL,
        createdAt  INTEGER NOT NULL,
        renamedAt  INTEGER NOT NULL,
        PRIMARY KEY (formerSlug, createdAt)
      );
CREATE INDEX IF NOT EXISTS paddler_former_slugs_slug ON paddler_former_slugs(slug);
`

// migrateLegacyIdentityNames carries a database from before paddlers were
// renamed from "identities" (v0.47.0). It runs once, in one transaction, only
// while the legacy "identities" table exists: tables, columns and indexes are
// renamed, and the persisted values that spell the old name are rewritten --
// the "identity:<slug>" messaging endpoint, a session spec's "identity" key,
// and the "identity" field, scope and wake_identity action of stored
// triggers, intents and bus events. The indexes are dropped here and recreated
// under their new names by paddlerSchema.
func migrateLegacyIdentityNames(db *sql.DB) error {
	var found string
	switch err := db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'identities'").Scan(&found); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("inspect identities: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tableExists := func(name string) (bool, error) {
		var n int
		err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&n)
		return n > 0, err
	}
	steps := []string{
		"DROP INDEX IF EXISTS identities_primary",
		"DROP INDEX IF EXISTS identity_audit_slug",
		"DROP INDEX IF EXISTS identity_proposals_status",
		"ALTER TABLE identities RENAME TO paddlers",
	}
	for _, t := range []struct{ from, to string }{
		{"identity_audit", "paddler_audit"},
		{"identity_proposals", "paddler_proposals"},
		{"orchestration_identity_inbox", "orchestration_paddler_inbox"},
	} {
		present, err := tableExists(t.from)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", t.from, err)
		}
		if present {
			steps = append(steps, "ALTER TABLE "+t.from+" RENAME TO "+t.to)
		}
	}
	if present, err := tableExists("identity_proposals"); err != nil {
		return fmt.Errorf("inspect identity_proposals: %w", err)
	} else if present {
		steps = append(steps, "ALTER TABLE paddler_proposals RENAME COLUMN identityMd TO paddlerMd")
	}
	// Endpoint columns hold a session id or "identity:<slug>".
	endpointColumns := map[string][]string{
		"agent_msg_links":         {"fromAgent", "toSession"},
		"agent_msg_inbound":       {"toSession", "fromAgent"},
		"agent_msg_outbox":        {"fromSession", "toAgent"},
		"agent_msg_requests":      {"session", "toAgent"},
		"agent_msg_obligations":   {"session", "askerAgent"},
		"agent_msg_link_requests": {"session", "peerAgent"},
		"agent_msg_settings":      {"sessionId"},
		"agent_msg_threads":       {"sessionId"},
	}
	for table, columns := range endpointColumns {
		present, err := tableExists(table)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", table, err)
		}
		if !present {
			continue
		}
		for _, c := range columns {
			steps = append(steps, fmt.Sprintf("UPDATE %s SET %s = 'paddler:' || substr(%s, 10) WHERE %s LIKE 'identity:%%'", table, c, c, c))
		}
	}
	// JSON text columns. `":"identity:` only matches a string value that
	// begins with the endpoint prefix: inside an escaped string (message text)
	// the quotes carry backslashes. `"identity":` is the object key.
	jsonColumns := []struct{ table, column string }{
		{"agent_msg_outbox", "envelope"},
		{"orchestration_events", "payload"},
		{"orchestration_triggers", "spec"},
		{"orchestration_intents", "match"},
	}
	for _, c := range jsonColumns {
		present, err := tableExists(c.table)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", c.table, err)
		}
		if !present {
			continue
		}
		steps = append(steps, fmt.Sprintf(`UPDATE %[1]s SET %[2]s = replace(replace(replace(%[2]s, '":"identity:', '":"paddler:'), '"identity":', '"paddler":'), '":"wake_identity"', '":"wake_paddler"') WHERE %[2]s LIKE '%%identity%%'`, c.table, c.column))
	}
	steps = append(steps, `UPDATE sessions SET spec = json_set(json_remove(spec, '$.identity'), '$.paddler', json(json_extract(spec, '$.identity'))) WHERE json_extract(spec, '$.identity') IS NOT NULL`)
	for _, step := range steps {
		if _, err := tx.Exec(step); err != nil {
			return fmt.Errorf("migrate identities to paddlers (%s): %w", step, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate identities to paddlers: %w", err)
	}
	slog.Info("migrated identities to paddlers")
	return nil
}

// Paddler is one registered paddler. Home is the absolute path of its home
// directory; PrimarySession is the session consuming its inbox, or "".
type Paddler struct {
	Slug           string
	Home           string
	Status         string
	PrimarySession string
	CreatedAt      int64
	UpdatedAt      int64
	// Lanes is how many inbox items the paddler works at once (read-only
	// here; SetPaddlerLanes writes it).
	Lanes int
	// DashboardArtifactID is the pinned artifact, managed by SetPaddlerDashboard.
	DashboardArtifactID string
}

// PaddlerAudit is one row of a paddler's audit trail. Actor is "user" or
// the acting session's id.
type PaddlerAudit struct {
	ID     int64
	Slug   string
	At     int64
	Actor  string
	Action string
	Detail string
}

// PaddlerProposal is an agent-drafted paddler awaiting a human decision.
// Home is "" for the home-base, else the absolute path of a repo.
type PaddlerProposal struct {
	ID              string
	ProposerSession string
	Promote         bool
	Slug            string
	Home            string
	PaddlerMd       string
	MemoryMd        string
	BasePaddlerMd   *string // non-nil only for a revision of a registered paddler
	Status          string
	CreatedAt       int64
	ResolvedAt      int64
}

const paddlerColumns = `slug, home, status, primarySession, createdAt, updatedAt`

// paddlerSelectColumns adds the columns upserts leave alone.
const paddlerSelectColumns = paddlerColumns + `, lanes, dashboard_artifact_id`

func scanPaddler(row interface{ Scan(...any) error }) (Paddler, error) {
	var i Paddler
	err := row.Scan(&i.Slug, &i.Home, &i.Status, &i.PrimarySession, &i.CreatedAt, &i.UpdatedAt, &i.Lanes, &i.DashboardArtifactID)
	return i, err
}

// UpsertPaddler stores the paddler, keeping its original creation time.
func (s *Store) UpsertPaddler(i Paddler, audit ...PaddlerAudit) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	if err := upsertPaddler(tx, i, now); err != nil {
		return err
	}
	for _, entry := range audit {
		if err := appendPaddlerAudit(tx, entry, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func upsertPaddler(tx *sql.Tx, i Paddler, now int64) error {
	if i.Slug == "" || i.Home == "" || i.Status == "" {
		return errors.New("invalid paddler")
	}
	// A new registration goes to the end of the user's order; a returning one
	// keeps its place.
	_, err := tx.Exec(`INSERT INTO paddlers (`+paddlerColumns+`, position) VALUES (?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM paddlers))
ON CONFLICT(slug) DO UPDATE SET home=excluded.home, status=excluded.status, primarySession=excluded.primarySession, updatedAt=excluded.updatedAt`,
		i.Slug, i.Home, i.Status, i.PrimarySession, now, now)
	if err == nil && i.Status == "archived" {
		_, err = discardPaddlerInbox(tx, i.Slug, now)
	}
	return err
}

// Paddler returns the paddler named slug, or nil.
func (s *Store) Paddler(slug string) (*Paddler, error) {
	i, err := scanPaddler(s.db.QueryRow(`SELECT `+paddlerSelectColumns+` FROM paddlers WHERE slug = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &i, nil
}

// SetPaddlerDashboard changes the pin on this registration only.
func (s *Store) SetPaddlerDashboard(slug string, createdAt int64, artifactID string) error {
	result, err := s.db.Exec(`UPDATE paddlers SET dashboard_artifact_id = ? WHERE slug = ? AND createdAt = ? AND status != 'archived'`, artifactID, slug, createdAt)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("paddler is no longer registered or is archived")
	}
	return err
}

// Paddlers lists every stored paddler, archived ones included, in the
// user's order (ReorderPaddler); paddlers never reordered sort by slug.
func (s *Store) Paddlers() ([]Paddler, error) {
	rows, err := s.db.Query(`SELECT ` + paddlerSelectColumns + ` FROM paddlers ORDER BY position, slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Paddler{}
	for rows.Next() {
		i, err := scanPaddler(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// ReorderPaddler moves the non-archived paddler slug next to target: after it
// when after is set, else before it. Every non-archived paddler is renumbered
// so the stored order is exactly the one shown.
func (s *Store) ReorderPaddler(slug, target string, after bool) error {
	if slug == target {
		return errors.New("cannot move a paddler next to itself")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT slug FROM paddlers WHERE status != 'archived' ORDER BY position, slug`)
	if err != nil {
		return err
	}
	order := []string{}
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			rows.Close()
			return err
		}
		if row != slug {
			order = append(order, row)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	at := slices.Index(order, target)
	if at < 0 {
		return fmt.Errorf("paddler %q is not registered", target)
	}
	var moved int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM paddlers WHERE slug = ? AND status != 'archived'`, slug).Scan(&moved); err != nil {
		return err
	}
	if moved == 0 {
		return fmt.Errorf("paddler %q is not registered", slug)
	}
	if after {
		at++
	}
	order = slices.Insert(order, at, slug)
	for i, row := range order {
		if _, err := tx.Exec(`UPDATE paddlers SET position = ? WHERE slug = ?`, i+1, row); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PaddlerSlugForSession finds the registered non-archived paddler that
// sessionID speaks for: its primary, or a session holding one of its
// conversation threads (per-thread policy). The caller checks registry
// liveness separately.
func (s *Store) PaddlerSlugForSession(id string) (string, error) {
	var slug string
	err := s.db.QueryRow(`SELECT slug FROM paddlers WHERE status != 'archived' AND (
	(primarySession = ?1 AND primarySession != '')
	OR slug IN (SELECT slug FROM paddler_threads WHERE session = ?1)
) LIMIT 1`, id).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return slug, err
}

// SetPaddlerLanes records how many inbox lanes a paddler works at once.
func (s *Store) SetPaddlerLanes(slug string, lanes int) error {
	_, err := s.db.Exec(`UPDATE paddlers SET lanes = ? WHERE slug = ? AND lanes != ?`, lanes, slug, lanes)
	return err
}

// PaddlerThread maps one conversation thread of a per-thread paddler to
// the session holding it.
type PaddlerThread struct {
	Slug         string
	Thread       string
	Session      string
	CreatedAt    int64
	LastActiveAt int64
}

const paddlerThreadColumns = `slug, thread, session, createdAt, lastActiveAt`

func scanPaddlerThread(row interface{ Scan(...any) error }) (*PaddlerThread, error) {
	var t PaddlerThread
	err := row.Scan(&t.Slug, &t.Thread, &t.Session, &t.CreatedAt, &t.LastActiveAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// PaddlerThread returns the session mapping of one thread, or nil.
func (s *Store) PaddlerThread(slug, thread string) (*PaddlerThread, error) {
	return scanPaddlerThread(s.db.QueryRow(`SELECT `+paddlerThreadColumns+` FROM paddler_threads WHERE slug = ? AND thread = ?`, slug, thread))
}

// PaddlerThreadOfSession returns the first thread sessionID took on (the
// one it was started for), or nil when it holds none.
func (s *Store) PaddlerThreadOfSession(sessionID string) (*PaddlerThread, error) {
	return scanPaddlerThread(s.db.QueryRow(`SELECT `+paddlerThreadColumns+` FROM paddler_threads WHERE session = ? ORDER BY createdAt, thread LIMIT 1`, sessionID))
}

// SetPaddlerThread maps thread to sessionID, keeping the thread's creation
// time, and marks it active now.
func (s *Store) SetPaddlerThread(slug, thread, sessionID string) error {
	now := s.now().UnixMilli()
	_, err := s.db.Exec(`INSERT INTO paddler_threads (`+paddlerThreadColumns+`) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(slug, thread) DO UPDATE SET session = excluded.session, lastActiveAt = excluded.lastActiveAt`, slug, thread, sessionID, now, now)
	return err
}

// AddPaddlerThread maps thread to sessionID unless the thread is mapped
// already; it reports whether it did.
func (s *Store) AddPaddlerThread(slug, thread, sessionID string) (bool, error) {
	now := s.now().UnixMilli()
	res, err := s.db.Exec(`INSERT INTO paddler_threads (`+paddlerThreadColumns+`) VALUES (?, ?, ?, ?, ?) ON CONFLICT(slug, thread) DO NOTHING`, slug, thread, sessionID, now, now)
	return affected(res, err)
}

// PaddlerThreads lists a paddler's thread mappings, most recently active
// first, at most limit of them.
func (s *Store) PaddlerThreads(slug string, limit int) ([]PaddlerThread, error) {
	rows, err := s.db.Query(`SELECT `+paddlerThreadColumns+` FROM paddler_threads WHERE slug = ? ORDER BY lastActiveAt DESC, thread LIMIT ?`, slug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaddlerThread
	for rows.Next() {
		t, err := scanPaddlerThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// PaddlerThreadSessions lists the sessions holding a paddler's threads with
// when each was last active (its most recently active thread), newest first.
func (s *Store) PaddlerThreadSessions(slug string) ([]PaddlerThread, error) {
	rows, err := s.db.Query(`SELECT slug, '', session, MIN(createdAt), MAX(lastActiveAt) FROM paddler_threads
WHERE slug = ? GROUP BY session ORDER BY MAX(lastActiveAt) DESC`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaddlerThread
	for rows.Next() {
		t, err := scanPaddlerThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// SetPaddlerStatus changes a paddler's status.
func (s *Store) SetPaddlerStatus(slug, status string) error {
	const updateStatus = `UPDATE paddlers SET status = ?, updatedAt = ? WHERE slug = ?`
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
	return commitPaddlerInboxDiscard(tx, slug, now)
}

// SetPaddlerPrimary records the paddler's primary session ("" for none).
func (s *Store) SetPaddlerPrimary(slug, sessionID string) error {
	_, err := s.db.Exec(`UPDATE paddlers SET primarySession = ?, updatedAt = ? WHERE slug = ?`, sessionID, s.now().UnixMilli(), slug)
	return err
}

// ClearPaddlerPrimary clears sessionID as the primary of whichever paddler
// holds it. It reports the slug that was cleared, or "".
func (s *Store) ClearPaddlerPrimary(sessionID string) (string, error) {
	var slug string
	err := s.db.QueryRow(`UPDATE paddlers SET primarySession = '', updatedAt = ? WHERE primarySession = ? AND primarySession != '' RETURNING slug`, s.now().UnixMilli(), sessionID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return slug, nil
}

// DeletePaddler removes the paddler row. Its audit trail is kept.
func (s *Store) DeletePaddler(slug string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM paddlers WHERE slug = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM paddler_threads WHERE slug = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM collection_docs WHERE owner = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM collection_settings WHERE owner = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM dashboard_people WHERE slug = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM dashboard_collections WHERE ? IN (slug, owner)`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM paddler_former_slugs WHERE slug = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM agent_msg_person_grants WHERE slug = ?`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM telegram_bots WHERE paddler = ?`, slug); err != nil {
		return err
	}
	if err := deleteTelegramChats(tx, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM paddler_file_grants WHERE slug = ?`, slug); err != nil {
		return err
	}
	now := s.now().UnixMilli()
	// A paddler registered later under this slug starts with no failures.
	if _, err := tx.Exec(`UPDATE orchestration_paddler_inbox SET acknowledgedAt = ? WHERE slug = ? AND state = 'failed' AND acknowledgedAt IS NULL`, now, slug); err != nil {
		return err
	}
	return commitPaddlerInboxDiscard(tx, slug, now)
}

func commitPaddlerInboxDiscard(tx *sql.Tx, slug string, now int64) error {
	n, err := discardPaddlerInbox(tx, slug, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n != 0 {
		slog.Info("paddler inbox items discarded", "paddler", slug, "count", n, "outcome", "discarded")
	}
	return nil
}

// AddPaddlerAudit appends one audit row.
func (s *Store) AddPaddlerAudit(a PaddlerAudit) error {
	return appendPaddlerAudit(s.db, a, s.now().UnixMilli())
}

func appendPaddlerAudit(db interface {
	Exec(string, ...any) (sql.Result, error)
}, a PaddlerAudit, now int64) error {
	if a.At == 0 {
		a.At = now
	}
	_, err := db.Exec(`INSERT INTO paddler_audit (slug, at, actor, action, detail) VALUES (?, ?, ?, ?, ?)`, a.Slug, a.At, a.Actor, a.Action, a.Detail)
	return err
}

// PaddlerAuditLog returns the newest limit audit rows of one paddler,
// newest first.
func (s *Store) PaddlerAuditLog(slug string, limit int) ([]PaddlerAudit, error) {
	rows, err := s.db.Query(`SELECT id, slug, at, actor, action, detail FROM paddler_audit WHERE slug = ? ORDER BY id DESC LIMIT ?`, slug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PaddlerAudit{}
	for rows.Next() {
		var a PaddlerAudit
		if err := rows.Scan(&a.ID, &a.Slug, &a.At, &a.Actor, &a.Action, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const paddlerProposalColumns = `id, proposerSession, promote, slug, home, paddlerMd, memoryMd, basePaddlerMd, status, createdAt, resolvedAt`

func scanPaddlerProposal(row interface{ Scan(...any) error }) (PaddlerProposal, error) {
	var p PaddlerProposal
	var promote int
	err := row.Scan(&p.ID, &p.ProposerSession, &promote, &p.Slug, &p.Home, &p.PaddlerMd, &p.MemoryMd, &p.BasePaddlerMd, &p.Status, &p.CreatedAt, &p.ResolvedAt)
	p.Promote = promote != 0
	return p, err
}

// RevisePaddlerProposal replaces the drafts of a pending proposal, keeping
// its ID and creation time. Only its proposer may revise it; it reports
// false when the proposal is no longer pending or belongs to another session.
func (s *Store) RevisePaddlerProposal(p PaddlerProposal) (bool, error) {
	promote := 0
	if p.Promote {
		promote = 1
	}
	res, err := s.db.Exec(`UPDATE paddler_proposals SET promote = ?, slug = ?, home = ?, paddlerMd = ?, memoryMd = ?
WHERE id = ? AND proposerSession = ? AND status = 'pending'`, promote, p.Slug, p.Home, p.PaddlerMd, p.MemoryMd, p.ID, p.ProposerSession)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// AddPaddlerProposal stores a new proposal.
func (s *Store) AddPaddlerProposal(p PaddlerProposal) error {
	if p.ID == "" || p.Slug == "" || p.Status == "" {
		return errors.New("invalid paddler proposal")
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = s.now().UnixMilli()
	}
	promote := 0
	if p.Promote {
		promote = 1
	}
	_, err := s.db.Exec(`INSERT INTO paddler_proposals (`+paddlerProposalColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ProposerSession, promote, p.Slug, p.Home, p.PaddlerMd, p.MemoryMd, p.BasePaddlerMd, p.Status, p.CreatedAt, p.ResolvedAt)
	return err
}

// PaddlerProposal returns one proposal, or nil.
func (s *Store) PaddlerProposal(id string) (*PaddlerProposal, error) {
	p, err := scanPaddlerProposal(s.db.QueryRow(`SELECT `+paddlerProposalColumns+` FROM paddler_proposals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// PendingPaddlerProposals lists undecided proposals, oldest first.
func (s *Store) PendingPaddlerProposals() ([]PaddlerProposal, error) {
	rows, err := s.db.Query(`SELECT ` + paddlerProposalColumns + ` FROM paddler_proposals WHERE status = 'pending' ORDER BY createdAt, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PaddlerProposal{}
	for rows.Next() {
		p, err := scanPaddlerProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResolvePaddlerProposal moves a pending proposal to status, recording the
// text that was approved. It reports false when the proposal was not pending.
func (s *Store) ResolvePaddlerProposal(id, status, paddlerMd, memoryMd string) (bool, error) {
	res, err := s.db.Exec(`UPDATE paddler_proposals SET status = ?, paddlerMd = ?, memoryMd = ?, resolvedAt = ? WHERE id = ? AND status = 'pending'`,
		status, paddlerMd, memoryMd, s.now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ApprovePaddlerProposal records the approval and audit trail as one
// transition. For a new paddler it also registers it and attaches its
// promoter, if any.
func (s *Store) ApprovePaddlerProposal(p PaddlerProposal, home string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	res, err := tx.Exec(`UPDATE paddler_proposals SET status='approved', paddlerMd=?, memoryMd=?, resolvedAt=? WHERE id=? AND status='pending'`,
		p.PaddlerMd, p.MemoryMd, now, p.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return errors.New("paddler proposal is no longer pending")
	}
	if p.BasePaddlerMd != nil {
		if err := appendPaddlerAudit(tx, PaddlerAudit{Slug: p.Slug, Actor: "user", Action: "approve", Detail: p.ID}, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	i := Paddler{Slug: p.Slug, Home: home, Status: "active"}
	audit := []PaddlerAudit{
		{Slug: p.Slug, Actor: p.ProposerSession, Action: "create", Detail: "approved proposal " + p.ID},
		{Slug: p.Slug, Actor: "user", Action: "register", Detail: home},
		{Slug: p.Slug, Actor: "user", Action: "approve", Detail: p.ID},
	}
	if p.Promote {
		res, err := tx.Exec(`UPDATE sessions SET spec=json_set(spec, '$.paddler', json_object('slug', ?, 'primary', json('true'), 'context', ''))
WHERE id=? AND closedAt IS NULL AND json_extract(spec, '$.paddler') IS NULL`, p.Slug, p.ProposerSession)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return errors.New("the proposer closed or already belongs to a paddler")
		}
		i.PrimarySession = p.ProposerSession
		audit = append(audit, PaddlerAudit{Slug: p.Slug, Actor: "user", Action: "promote", Detail: p.ProposerSession})
	}
	if err := upsertPaddler(tx, i, now); err != nil {
		return err
	}
	for _, entry := range audit {
		if err := appendPaddlerAudit(tx, entry, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
