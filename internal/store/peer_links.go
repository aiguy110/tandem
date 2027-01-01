package store

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
)

// Peer links connect one local agent to one agent on a host outside the fleet,
// over Iroh (docs/federation.md, "Agent invites"). Each host keeps its own row
// under the same ID. The issuer's row starts as an unredeemed invite.

const peerLinkSchema = `
CREATE TABLE IF NOT EXISTS iroh_identity (
        singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
        secretKey BLOB NOT NULL
      );
CREATE TABLE IF NOT EXISTS iroh_peers (
        endpointId TEXT PRIMARY KEY,
        hostId     TEXT NOT NULL UNIQUE,
        name       TEXT NOT NULL DEFAULT '',
        alias      TEXT NOT NULL DEFAULT '',
        address    TEXT NOT NULL DEFAULT '',
        updatedAt  INTEGER NOT NULL
      );
CREATE TABLE IF NOT EXISTS peer_links (
        id         TEXT PRIMARY KEY,
        role       TEXT NOT NULL,
        state      TEXT NOT NULL,
        endReason  TEXT NOT NULL DEFAULT '',
        verifier   BLOB,
        localAgent TEXT NOT NULL,
        endpointId TEXT NOT NULL DEFAULT '',
        peerHost   TEXT NOT NULL DEFAULT '',
        peerAgent  TEXT NOT NULL DEFAULT '',
        peerName   TEXT NOT NULL DEFAULT '',
        budgetIn   INTEGER NOT NULL,
        budgetOut  INTEGER NOT NULL,
        createdAt  INTEGER NOT NULL,
        redeemedAt INTEGER NOT NULL DEFAULT 0,
        expiresAt  INTEGER NOT NULL,
        endedAt    INTEGER NOT NULL DEFAULT 0,
        notify     INTEGER NOT NULL DEFAULT 0,
        introducedBy TEXT NOT NULL DEFAULT '',
        redeemBy   INTEGER NOT NULL DEFAULT 0,
        phraseRecord BLOB
      );
CREATE INDEX IF NOT EXISTS peer_links_local ON peer_links(localAgent, state);`

// PeerLink roles, states and end reasons.
const (
	PeerLinkIssuer   = "issuer"
	PeerLinkImporter = "importer"

	PeerLinkIssued = "issued" // an invite nobody has redeemed
	PeerLinkActive = "active"
	PeerLinkEnded  = "ended"

	PeerLinkExpired     = "expired"
	PeerLinkRevoked     = "revoked"         // by a person on this host
	PeerLinkPeerRevoked = "revoked_by_peer" // by the other host
	PeerLinkAgentGone   = "agent_gone"      // the local agent was deleted or archived
)

var (
	// ErrInviteUnknown covers an unknown ID and a wrong secret alike.
	ErrInviteUnknown = errors.New("the invite is unknown or its ticket is damaged")
	ErrInviteUsed    = errors.New("the ticket was already used; ask for a new one")
	ErrInviteEnded   = errors.New("the invite expired or was revoked")
	// ErrPeerBound: a host ID belongs to the first endpoint that used it while
	// that endpoint has a live link.
	ErrPeerBound = errors.New("that host ID or Iroh endpoint is already linked under another identity")
)

// PeerLink is this host's record of an invite and the link it became.
type PeerLink struct {
	ID         string
	Role       string
	State      string
	EndReason  string
	Verifier   []byte // issuer only: hash of the ticket's secret
	LocalAgent string
	EndpointID string // the peer's authenticated Iroh endpoint
	PeerHost   string
	PeerAgent  string
	PeerName   string
	// BudgetIn and BudgetOut are messages per hour from and to the peer.
	// 0 forbids the direction.
	BudgetIn   int
	BudgetOut  int
	CreatedAt  int64
	RedeemedAt int64
	ExpiresAt  int64
	EndedAt    int64
	// Notify: the peer has not been told yet that this host ended the link.
	Notify bool
	// IntroducedBy is the host whose user's mention made the link, "" when
	// people made it with an invite. Only an introduced link can be extended.
	// Before it is redeemed, PeerHost and PeerAgent say who may redeem it.
	IntroducedBy string
	// RedeemBy is when an unredeemed invite stops working if that is before
	// ExpiresAt, which the link keeps; 0 otherwise.
	RedeemBy int64
	// PhraseRecord is what an invite handed over as a phrase publishes while
	// nobody has redeemed it: public, signed, and encrypted with the phrase.
	PhraseRecord []byte
}

// Deadline is when the link, or the unredeemed invite, ends (unix ms).
func (l *PeerLink) Deadline() int64 {
	if l.State == PeerLinkIssued && l.RedeemBy != 0 {
		return min(l.RedeemBy, l.ExpiresAt)
	}
	return l.ExpiresAt
}

// introductionWindow is how long the ticket of an introduction works. The
// introducing host uses it at once.
const introductionWindow = 10 * 60 * 1000 // ms

// Active reports whether the link carries messages at now (unix ms).
func (l *PeerLink) Active(now int64) bool {
	return l != nil && l.State == PeerLinkActive && now < l.ExpiresAt
}

// IrohPeer binds a peer's Tandem host ID to the Iroh endpoint that proved it.
type IrohPeer struct {
	EndpointID string
	HostID     string
	Name       string // as the peer calls itself
	Alias      string // as this host calls it; unique among its host names
	Address    string // JSON iroh.Address, the last one heard from it
	UpdatedAt  int64
}

// IrohSecretKey returns this host's Iroh key, creating it on first use.
func (s *Store) IrohSecretKey() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO iroh_identity (singleton, secretKey) VALUES (1, ?)`, key); err != nil {
		return nil, err
	}
	var stored []byte
	if err := s.db.QueryRow(`SELECT secretKey FROM iroh_identity WHERE singleton = 1`).Scan(&stored); err != nil {
		return nil, err
	}
	if len(stored) != 32 {
		return nil, fmt.Errorf("stored Iroh key has %d bytes", len(stored))
	}
	return stored, nil
}

const peerLinkColumns = `id, role, state, endReason, verifier, localAgent, endpointId, peerHost, peerAgent, peerName, budgetIn, budgetOut, createdAt, redeemedAt, expiresAt, endedAt, notify, introducedBy, redeemBy, phraseRecord`

func scanPeerLink(row interface{ Scan(...any) error }) (PeerLink, error) {
	var l PeerLink
	err := row.Scan(&l.ID, &l.Role, &l.State, &l.EndReason, &l.Verifier, &l.LocalAgent, &l.EndpointID, &l.PeerHost, &l.PeerAgent, &l.PeerName,
		&l.BudgetIn, &l.BudgetOut, &l.CreatedAt, &l.RedeemedAt, &l.ExpiresAt, &l.EndedAt, &l.Notify, &l.IntroducedBy, &l.RedeemBy, &l.PhraseRecord)
	return l, err
}

type peerLinkQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

func peerLinkByID(db peerLinkQuerier, id string) (*PeerLink, error) {
	l, err := scanPeerLink(db.QueryRow(`SELECT `+peerLinkColumns+` FROM peer_links WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// PeerLink returns one link, or nil.
func (s *Store) PeerLink(id string) (*PeerLink, error) { return peerLinkByID(s.db, id) }

func (s *Store) queryPeerLinks(where string, args ...any) ([]PeerLink, error) {
	rows, err := s.db.Query(`SELECT `+peerLinkColumns+` FROM peer_links `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PeerLink{}
	for rows.Next() {
		l, err := scanPeerLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// PeerLinks lists every link and invite, newest first.
func (s *Store) PeerLinks() ([]PeerLink, error) {
	return s.queryPeerLinks(`ORDER BY createdAt DESC, id`)
}

// PeerLinksOf lists the redeemed links of a local agent, ended ones included,
// the longest-lived first.
func (s *Store) PeerLinksOf(localAgent string) ([]PeerLink, error) {
	return s.queryPeerLinks(`WHERE localAgent = ? AND endpointId != '' ORDER BY expiresAt DESC, id`, localAgent)
}

// PeerLinksToNotify lists links this host ended and whose peer may not know.
func (s *Store) PeerLinksToNotify() ([]PeerLink, error) {
	return s.queryPeerLinks(`WHERE notify = 1`)
}

// AddPeerInvite stores an unredeemed invite.
func (s *Store) AddPeerInvite(l PeerLink) error {
	if l.ID == "" || l.LocalAgent == "" || len(l.Verifier) == 0 || l.ExpiresAt <= 0 {
		return errors.New("invalid peer invite")
	}
	_, err := s.db.Exec(`INSERT INTO peer_links (id, role, state, verifier, localAgent, peerHost, peerAgent, budgetIn, budgetOut, createdAt, expiresAt, introducedBy, redeemBy, phraseRecord) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkIssuer, PeerLinkIssued, l.Verifier, l.LocalAgent, l.PeerHost, l.PeerAgent, l.BudgetIn, l.BudgetOut, l.CreatedAt, l.ExpiresAt, l.IntroducedBy, l.RedeemBy, l.PhraseRecord)
	return err
}

// PeerInvite returns the invite whose ticket is (id, verifier) if it can still
// be redeemed, by endpointID and peerAgent when it already was.
func (s *Store) PeerInvite(id string, verifier []byte, now int64) (*PeerLink, error) {
	return peerInvite(s.db, id, verifier, now)
}

func peerInvite(db peerLinkQuerier, id string, verifier []byte, now int64) (*PeerLink, error) {
	l, err := peerLinkByID(db, id)
	if err != nil {
		return nil, err
	}
	if l == nil || l.Role != PeerLinkIssuer || subtle.ConstantTimeCompare(l.Verifier, verifier) != 1 {
		return nil, ErrInviteUnknown
	}
	if l.State == PeerLinkEnded || now >= l.Deadline() || l.State == PeerLinkIssued && l.IntroducedBy != "" && now >= l.CreatedAt+introductionWindow {
		return nil, ErrInviteEnded
	}
	return l, nil
}

// RedeemPeerInvite turns an invite into an active link for the peer in want,
// which also carries the narrowed budgets and deadline. Redeeming again for
// the same endpoint and agent returns the link as it stands, so a peer that
// lost the confirmation can recover it.
func (s *Store) RedeemPeerInvite(verifier []byte, want PeerLink, peer IrohPeer, now int64) (*PeerLink, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	l, err := peerInvite(tx, want.ID, verifier, now)
	if err != nil {
		return nil, err
	}
	if l.State == PeerLinkActive {
		if l.EndpointID != peer.EndpointID || l.PeerHost != peer.HostID || l.PeerAgent != want.PeerAgent {
			return nil, ErrInviteUsed
		}
		return l, nil
	}
	if l.IntroducedBy != "" && (l.PeerHost != peer.HostID || l.PeerAgent != want.PeerAgent) {
		return nil, ErrInviteUnknown
	}
	if err := bindIrohPeer(tx, peer, now); err != nil {
		return nil, err
	}
	res, err := tx.Exec(`UPDATE peer_links SET state = ?, endpointId = ?, peerHost = ?, peerAgent = ?, peerName = ?,
budgetIn = MIN(budgetIn, ?), budgetOut = MIN(budgetOut, ?), expiresAt = MIN(expiresAt, ?), redeemedAt = ?, phraseRecord = NULL
WHERE id = ? AND state = ?`, PeerLinkActive, peer.EndpointID, peer.HostID, want.PeerAgent, want.PeerName,
		want.BudgetIn, want.BudgetOut, want.ExpiresAt, now, want.ID, PeerLinkIssued)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errors.Join(ErrInviteUsed, err)
	}
	if l, err = peerLinkByID(tx, want.ID); err != nil {
		return nil, err
	}
	return l, tx.Commit()
}

// ImportPeerLink stores a link this host redeemed. Importing it again changes
// nothing, except that a link ended here stays ended.
func (s *Store) ImportPeerLink(l PeerLink, peer IrohPeer) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := bindIrohPeer(tx, peer, l.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO peer_links (id, role, state, localAgent, endpointId, peerHost, peerAgent, peerName, budgetIn, budgetOut, createdAt, redeemedAt, expiresAt, introducedBy)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, l.ID, PeerLinkImporter, PeerLinkActive, l.LocalAgent, peer.EndpointID, peer.HostID, l.PeerAgent, l.PeerName,
		l.BudgetIn, l.BudgetOut, l.CreatedAt, l.CreatedAt, l.ExpiresAt, l.IntroducedBy); err != nil {
		return err
	}
	return tx.Commit()
}

// checkIrohPeer refuses a peer whose host ID another endpoint speaks for. A
// claimed host ID proves nothing, so it never moves to another endpoint while
// the first one has a live link.
func checkIrohPeer(tx *sql.Tx, p IrohPeer, now int64) error {
	if p.EndpointID == "" || p.HostID == "" {
		return errors.New("invalid Iroh peer")
	}
	var live int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM iroh_peers p WHERE (p.hostId = ?1) != (p.endpointId = ?2) AND (
EXISTS (SELECT 1 FROM peer_links l WHERE l.endpointId = p.endpointId AND l.state = ?3 AND l.expiresAt > ?4) OR
EXISTS (SELECT 1 FROM host_links h WHERE h.endpointId = p.endpointId AND h.state = ?3))`, p.HostID, p.EndpointID, PeerLinkActive, now).Scan(&live); err != nil {
		return err
	}
	if live > 0 {
		return ErrPeerBound
	}
	return nil
}

// bindIrohPeer records which endpoint speaks for a host ID.
func bindIrohPeer(tx *sql.Tx, p IrohPeer, now int64) error {
	if err := checkIrohPeer(tx, p, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM iroh_peers WHERE (hostId = ?1) != (endpointId = ?2)`, p.HostID, p.EndpointID); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO iroh_peers (endpointId, hostId, name, alias, address, updatedAt) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(endpointId) DO UPDATE SET name = excluded.name, alias = CASE WHEN excluded.alias != '' THEN excluded.alias ELSE alias END,
address = excluded.address, updatedAt = excluded.updatedAt`, p.EndpointID, p.HostID, p.Name, p.Alias, p.Address, now)
	return err
}

// IrohPeers lists the known peers.
func (s *Store) IrohPeers() ([]IrohPeer, error) {
	rows, err := s.db.Query(`SELECT endpointId, hostId, name, alias, address, updatedAt FROM iroh_peers ORDER BY endpointId`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IrohPeer{}
	for rows.Next() {
		var p IrohPeer
		if err := rows.Scan(&p.EndpointID, &p.HostID, &p.Name, &p.Alias, &p.Address, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetIrohPeerAddress stores where a peer said it can now be reached.
func (s *Store) SetIrohPeerAddress(endpointID, address string) error {
	_, err := s.db.Exec(`UPDATE iroh_peers SET address = ?, updatedAt = ? WHERE endpointId = ? AND address != ?`, address, s.now().UnixMilli(), endpointID, address)
	return err
}

// EndPeerLink ends a link or withdraws an invite, and reports whether it was
// live. The peer is to be told when this host ended a redeemed link.
func (s *Store) EndPeerLink(id, reason string, at int64) (bool, error) {
	notify := reason == PeerLinkRevoked
	res, err := s.db.Exec(`UPDATE peer_links SET state = ?, endReason = ?, endedAt = ?, notify = (? AND endpointId != ''), phraseRecord = NULL WHERE id = ? AND state != ?`,
		PeerLinkEnded, reason, at, notify, id, PeerLinkEnded)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ExtendPeerLink moves the deadline of an active introduced link to expiresAt,
// never to an earlier time, and reports whether it moved.
func (s *Store) ExtendPeerLink(id string, expiresAt, now int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE peer_links SET expiresAt = ?1 WHERE id = ?2 AND state = ?3 AND introducedBy != '' AND expiresAt > ?4 AND expiresAt < ?1`,
		expiresAt, id, PeerLinkActive, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// endPeerLinksOf ends the links of a deleted or archived agent for good: an
// agent created later under the same name does not inherit them.
func endPeerLinksOf(db agentMsgWriter, localAgent string, at int64) error {
	_, err := db.Exec(`UPDATE peer_links SET state = ?, endReason = ?, endedAt = ?, notify = (endpointId != ''), phraseRecord = NULL WHERE localAgent = ? AND state != ?`,
		PeerLinkEnded, PeerLinkAgentGone, at, localAgent, PeerLinkEnded)
	return err
}

// PeerLinkNotified records that the peer knows a link ended.
func (s *Store) PeerLinkNotified(id string) error {
	_, err := s.db.Exec(`UPDATE peer_links SET notify = 0 WHERE id = ?`, id)
	return err
}

// ExpirePeerLinks ends links and invites past their deadline and returns them.
// A peer needs no notice of a deadline it knows, including one that passes
// while it could not be told of a revocation.
func (s *Store) ExpirePeerLinks(now int64) ([]PeerLink, error) {
	if _, err := s.db.Exec(`UPDATE peer_links SET notify = 0 WHERE notify = 1 AND expiresAt <= ?`, now); err != nil {
		return nil, err
	}
	due, err := s.queryPeerLinks(`WHERE state != ?1 AND (expiresAt <= ?2 OR state = ?3 AND redeemBy != 0 AND redeemBy <= ?2)`, PeerLinkEnded, now, PeerLinkIssued)
	if err != nil {
		return nil, err
	}
	for i := range due {
		if _, err := s.EndPeerLink(due[i].ID, PeerLinkExpired, now); err != nil {
			return nil, err
		}
	}
	return due, nil
}

// endedGrant matches rows whose peer link no longer carries messages.
const endedGrant = `grantId != '' AND NOT EXISTS (SELECT 1 FROM peer_links WHERE peer_links.id = grantId AND state = 'active')`

// StrandedAgentMsgRequests lists open asks whose peer link ended.
func (s *Store) StrandedAgentMsgRequests() ([]AgentMsgRequest, error) {
	return s.queryAgentMsgRequests(`SELECT ` + agentMsgRequestColumns + ` FROM agent_msg_requests WHERE status = 'open' AND ` + endedGrant)
}

// CloseStrandedAgentMsgObligations closes unanswered asks whose peer link
// ended, and returns how many.
func (s *Store) CloseStrandedAgentMsgObligations(at int64) (int64, error) {
	res, err := s.db.Exec(`UPDATE agent_msg_obligations SET status = 'closed', closedAt = ? WHERE status IN ('open', 'pending') AND `+endedGrant, at)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PrunePeerLinks drops links that ended before before, and peers without any.
func (s *Store) PrunePeerLinks(before int64) error {
	if _, err := s.db.Exec(`DELETE FROM peer_links WHERE state = ? AND notify = 0 AND endedAt < ?`, PeerLinkEnded, before); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM iroh_peers WHERE endpointId NOT IN (SELECT endpointId FROM peer_links) AND endpointId NOT IN (SELECT endpointId FROM host_links)`)
	return err
}
