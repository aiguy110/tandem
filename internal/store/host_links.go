package store

import (
	"crypto/subtle"
	"database/sql"
	"errors"
)

// Host links pair this host with another one over Iroh (docs/federation.md,
// "Host links"). Each host keeps its own row under the same ID, with one access
// level per direction. The issuer's row starts as an unredeemed ticket.

const hostLinkSchema = `
CREATE TABLE IF NOT EXISTS host_links (
        id         TEXT PRIMARY KEY,
        role       TEXT NOT NULL,
        state      TEXT NOT NULL,
        endReason  TEXT NOT NULL DEFAULT '',
        verifier   BLOB,
        endpointId TEXT NOT NULL DEFAULT '',
        peerHost   TEXT NOT NULL DEFAULT '',
        access     TEXT NOT NULL,
        granted    TEXT NOT NULL,
        createdAt  INTEGER NOT NULL,
        expiresAt  INTEGER NOT NULL DEFAULT 0,
        pairedAt   INTEGER NOT NULL DEFAULT 0,
        endedAt    INTEGER NOT NULL DEFAULT 0,
        notify     INTEGER NOT NULL DEFAULT 0
      );
CREATE UNIQUE INDEX IF NOT EXISTS host_links_active ON host_links(endpointId) WHERE state = 'active';`

// HostLinkNoAccess is the access level of a direction that is switched off.
const HostLinkNoAccess = "none"

// HostLinkReplaced ends a link when the same two hosts pair again.
const HostLinkReplaced = "replaced"

// HostLink is this host's record of a pairing ticket and the link it became.
// Roles, states and end reasons are those of a PeerLink.
type HostLink struct {
	ID         string
	Role       string
	State      string
	EndReason  string
	Verifier   []byte // issuer only: hash of the ticket's secret
	EndpointID string // the peer's authenticated Iroh endpoint
	PeerHost   string
	// Access is what this host may do on the peer, as the peer last said;
	// Granted is what the peer may do here. A ticket holds the most each may be.
	Access    string
	Granted   string
	CreatedAt int64
	ExpiresAt int64 // the ticket's deadline; the link itself has none
	PairedAt  int64
	EndedAt   int64
	// Notify: the peer has not been told yet of a change made here.
	Notify bool
}

const hostLinkColumns = `id, role, state, endReason, verifier, endpointId, peerHost, access, granted, createdAt, expiresAt, pairedAt, endedAt, notify`

func scanHostLink(row interface{ Scan(...any) error }) (HostLink, error) {
	var l HostLink
	err := row.Scan(&l.ID, &l.Role, &l.State, &l.EndReason, &l.Verifier, &l.EndpointID, &l.PeerHost, &l.Access, &l.Granted,
		&l.CreatedAt, &l.ExpiresAt, &l.PairedAt, &l.EndedAt, &l.Notify)
	return l, err
}

func hostLinkByID(db peerLinkQuerier, id string) (*HostLink, error) {
	l, err := scanHostLink(db.QueryRow(`SELECT `+hostLinkColumns+` FROM host_links WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// HostLink returns one host link, or nil.
func (s *Store) HostLink(id string) (*HostLink, error) { return hostLinkByID(s.db, id) }

// HostLinks lists every host link and pairing ticket, newest first.
func (s *Store) HostLinks() ([]HostLink, error) {
	rows, err := s.db.Query(`SELECT ` + hostLinkColumns + ` FROM host_links ORDER BY createdAt DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HostLink{}
	for rows.Next() {
		l, err := scanHostLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// AddHostTicket stores an unredeemed pairing ticket.
func (s *Store) AddHostTicket(l HostLink) error {
	if l.ID == "" || len(l.Verifier) == 0 || l.ExpiresAt <= 0 {
		return errors.New("invalid pairing ticket")
	}
	_, err := s.db.Exec(`INSERT INTO host_links (id, role, state, verifier, access, granted, createdAt, expiresAt) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkIssuer, PeerLinkIssued, l.Verifier, l.Access, l.Granted, l.CreatedAt, l.ExpiresAt)
	return err
}

// HostTicket returns the pairing whose ticket is (id, verifier): one that can
// be redeemed, or the link it became.
func (s *Store) HostTicket(id string, verifier []byte, now int64) (*HostLink, error) {
	return hostTicket(s.db, id, verifier, now)
}

func hostTicket(db peerLinkQuerier, id string, verifier []byte, now int64) (*HostLink, error) {
	l, err := hostLinkByID(db, id)
	if err != nil {
		return nil, err
	}
	if l == nil || l.Role != PeerLinkIssuer || subtle.ConstantTimeCompare(l.Verifier, verifier) != 1 {
		return nil, ErrInviteUnknown
	}
	if l.State == PeerLinkEnded || l.State == PeerLinkIssued && now >= l.ExpiresAt {
		return nil, ErrInviteEnded
	}
	return l, nil
}

// RedeemHostTicket turns a ticket into an active link with peer, at the access
// levels given. Redeeming it again from the same endpoint returns the link as
// it stands, so a peer that lost the confirmation can recover it.
func (s *Store) RedeemHostTicket(id string, verifier []byte, access, granted string, peer IrohPeer, now int64) (l *HostLink, first bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if l, err = hostTicket(tx, id, verifier, now); err != nil {
		return nil, false, err
	}
	if l.State == PeerLinkActive {
		if l.EndpointID != peer.EndpointID || l.PeerHost != peer.HostID {
			return nil, false, ErrInviteUsed
		}
		return l, false, nil
	}
	if err := bindIrohPeer(tx, peer, now); err != nil {
		return nil, false, err
	}
	if err := replaceHostLinks(tx, peer.EndpointID, now); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`UPDATE host_links SET state = ?, endpointId = ?, peerHost = ?, access = ?, granted = ?, pairedAt = ? WHERE id = ?`,
		PeerLinkActive, peer.EndpointID, peer.HostID, access, granted, now, id); err != nil {
		return nil, false, err
	}
	if l, err = hostLinkByID(tx, id); err != nil {
		return nil, false, err
	}
	return l, true, tx.Commit()
}

// ImportHostLink stores a pairing this host redeemed. Importing it again
// changes nothing, except that a link ended here stays ended.
func (s *Store) ImportHostLink(l HostLink, peer IrohPeer) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if have, err := hostLinkByID(tx, l.ID); err != nil || have != nil {
		return err
	}
	if err := bindIrohPeer(tx, peer, l.CreatedAt); err != nil {
		return err
	}
	if err := replaceHostLinks(tx, peer.EndpointID, l.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO host_links (id, role, state, endpointId, peerHost, access, granted, createdAt, pairedAt) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkImporter, PeerLinkActive, peer.EndpointID, peer.HostID, l.Access, l.Granted, l.CreatedAt, l.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

// replaceHostLinks ends what pairing the same hosts again supersedes. Both
// hosts do it, so neither has to tell the other.
func replaceHostLinks(tx *sql.Tx, endpointID string, at int64) error {
	_, err := tx.Exec(`UPDATE host_links SET state = ?, endReason = ?, endedAt = ?, notify = 0 WHERE endpointId = ? AND state = ?`,
		PeerLinkEnded, HostLinkReplaced, at, endpointID, PeerLinkActive)
	return err
}

// SetHostLinkGranted changes what the peer of an active link may do here, and
// reports whether that was a change. The peer is to be told.
func (s *Store) SetHostLinkGranted(id, level string) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET granted = ?, notify = 1 WHERE id = ? AND state = ? AND granted != ?`, level, id, PeerLinkActive, level))
}

// SetHostLinkAccess records what the peer says this host may do there.
func (s *Store) SetHostLinkAccess(id, level string) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET access = ? WHERE id = ? AND state = ? AND access != ?`, level, id, PeerLinkActive, level))
}

// EndHostLink ends a link or withdraws a ticket, and reports whether it was
// live. The peer is to be told when this host ended a link.
func (s *Store) EndHostLink(id, reason string, at int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET state = ?, endReason = ?, endedAt = ?, notify = (? AND endpointId != '') WHERE id = ? AND state != ?`,
		PeerLinkEnded, reason, at, reason == PeerLinkRevoked, id, PeerLinkEnded))
}

// HostLinkNotified records that the peer knows a link's state as l has it. A
// change made since then still has to be told.
func (s *Store) HostLinkNotified(l HostLink) error {
	_, err := s.db.Exec(`UPDATE host_links SET notify = 0 WHERE id = ? AND state = ? AND granted = ?`, l.ID, l.State, l.Granted)
	return err
}

// PruneHostLinks drops links that ended before before and whose peer knows,
// and tickets nobody redeemed in time.
func (s *Store) PruneHostLinks(before, now int64) (bool, error) {
	return changed(s.db.Exec(`DELETE FROM host_links WHERE state = ?1 AND notify = 0 AND endedAt < ?2 OR state = ?3 AND expiresAt <= ?4`,
		PeerLinkEnded, before, PeerLinkIssued, now))
}

func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
