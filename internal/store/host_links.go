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

// movedLinksSchema lists the configured URLs of tree links that were moved to
// Iroh. They are not dialled again while they stay in the configuration.
const movedLinksSchema = `
CREATE TABLE IF NOT EXISTS federation_moved_links (
        side    TEXT NOT NULL,
        url     TEXT NOT NULL,
        movedAt INTEGER NOT NULL,
        PRIMARY KEY (side, url)
      );`

// HostLinkNoAccess is the access level of a direction that is switched off.
const HostLinkNoAccess = "none"

// HostLinkReplaced ends a link when the same two hosts pair again.
const HostLinkReplaced = "replaced"

// A host link may replace the federation tree link the two hosts have. Its
// ticket is for that peer only and travels over the tree link. The other host
// keeps it, as HostLinkOffered until a person there agrees and as
// HostLinkAccepted until it has redeemed it.
const (
	HostLinkOffered  = "offered"
	HostLinkAccepted = "accepted"

	HostLinkDeclined = "declined" // end reason: the other host's user said no
	HostLinkFailed   = "failed"   // end reason: the ticket could not be redeemed

	// TreeParent and TreeChild say what the peer of a tree link is to this host.
	TreeParent = "parent"
	TreeChild  = "child"
)

// A phrase can be overheard, so redeeming one only claims the pairing. Both
// hosts keep a claimed row, which gives neither any access. The issuer's user
// confirms the host that claimed it, and the link starts when that host redeems
// again.
const (
	HostLinkClaimed   = "claimed"
	HostLinkConfirmed = "confirmed" // issuer only

	// claimLifetime is how long a claim waits for the issuer's user.
	claimLifetime = int64(60 * 60 * 1000)
)

// ErrMoveRunning refuses a second move of one tree link.
var ErrMoveRunning = errors.New("a move of the link with that host is already under way")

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
	PeerName   string // what the peer of a claimed link calls itself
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
	// Replaces is TreeParent or TreeChild when the link takes the place of a
	// tree link. PeerHost is then known from the start.
	Replaces string
	// Ticket is what a host that was offered a move, or that claimed a pairing,
	// has to redeem.
	Ticket string
	// PhraseRecord is the published record of a ticket that was handed over as a
	// phrase and is still unused.
	PhraseRecord []byte
}

const hostLinkColumns = `id, role, state, endReason, verifier, endpointId, peerHost, access, granted, createdAt, expiresAt, pairedAt, endedAt, notify, replaces, ticket, peerName, phraseRecord`

func scanHostLink(row interface{ Scan(...any) error }) (HostLink, error) {
	var l HostLink
	err := row.Scan(&l.ID, &l.Role, &l.State, &l.EndReason, &l.Verifier, &l.EndpointID, &l.PeerHost, &l.Access, &l.Granted,
		&l.CreatedAt, &l.ExpiresAt, &l.PairedAt, &l.EndedAt, &l.Notify, &l.Replaces, &l.Ticket, &l.PeerName, &l.PhraseRecord)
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

// AddHostTicket stores an unredeemed pairing ticket. One that replaces a tree
// link is for l.PeerHost, and there is one such ticket or offer at a time.
func (s *Store) AddHostTicket(l HostLink) error {
	if l.ID == "" || len(l.Verifier) == 0 || l.ExpiresAt <= 0 || (l.Replaces != "") != (l.PeerHost != "") {
		return errors.New("invalid pairing ticket")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if l.Replaces != "" {
		if err := noOtherMove(tx, l.PeerHost, l.CreatedAt); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO host_links (id, role, state, verifier, peerHost, access, granted, createdAt, expiresAt, replaces, phraseRecord) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkIssuer, PeerLinkIssued, l.Verifier, l.PeerHost, l.Access, l.Granted, l.CreatedAt, l.ExpiresAt, l.Replaces, l.PhraseRecord); err != nil {
		return err
	}
	return tx.Commit()
}

func noOtherMove(tx *sql.Tx, peerHost string, now int64) error {
	var running int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM host_links WHERE peerHost = ? AND (state = ? OR state IN (?, ?) AND expiresAt > ?)`,
		peerHost, HostLinkAccepted, PeerLinkIssued, HostLinkOffered, now).Scan(&running); err != nil {
		return err
	}
	if running > 0 {
		return ErrMoveRunning
	}
	return nil
}

// AddHostMove stores a peer's offer to replace the tree link with it. accepted
// says that this host needs no answer from a person.
func (s *Store) AddHostMove(l HostLink, accepted bool) error {
	if l.ID == "" || l.Ticket == "" || l.EndpointID == "" || l.PeerHost == "" || l.ExpiresAt <= 0 || l.Replaces != TreeParent && l.Replaces != TreeChild {
		return errors.New("invalid host link offer")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := noOtherMove(tx, l.PeerHost, l.CreatedAt); err != nil {
		return err
	}
	state := HostLinkOffered
	if accepted {
		state = HostLinkAccepted
	}
	if _, err := tx.Exec(`INSERT INTO host_links (id, role, state, endpointId, peerHost, access, granted, createdAt, expiresAt, replaces, ticket) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkImporter, state, l.EndpointID, l.PeerHost, l.Access, l.Granted, l.CreatedAt, l.ExpiresAt, l.Replaces, l.Ticket); err != nil {
		return err
	}
	return tx.Commit()
}

// AcceptHostMove notes that a person here agreed to an offer.
func (s *Store) AcceptHostMove(id string, now int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET state = ? WHERE id = ? AND state = ? AND expiresAt > ?`, HostLinkAccepted, id, HostLinkOffered, now))
}

// WithdrawHostTicket drops a ticket that nobody has redeemed.
func (s *Store) WithdrawHostTicket(id string) (bool, error) {
	return changed(s.db.Exec(`DELETE FROM host_links WHERE id = ? AND state = ?`, id, PeerLinkIssued))
}

// retireTreeLink removes the tree link with a peer, together with whatever
// would dial or admit it again. This host keeps the ID it had under a parent.
func retireTreeLink(tx *sql.Tx, side, peerHost string, now int64) error {
	switch side {
	case "":
		return nil
	case TreeChild:
		if _, err := tx.Exec(`INSERT OR REPLACE INTO federation_moved_links (side, url, movedAt) SELECT ?, url, ? FROM federation_adoptions WHERE hostId = ?`, side, now, peerHost); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM federation_adoptions WHERE hostId = ?`, peerHost); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM federation_slaves WHERE id = ?`, peerHost)
		return err
	case TreeParent:
		if _, err := tx.Exec(`INSERT INTO federation_identity (singleton, hostId) SELECT 1, hostId FROM federation_master WHERE singleton = 1
ON CONFLICT(singleton) DO UPDATE SET hostId = excluded.hostId`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO federation_moved_links (side, url, movedAt) SELECT ?, url, ? FROM federation_master WHERE url != ''`, side, now); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM federation_master`)
		return err
	}
	return errors.New("invalid tree link side " + side)
}

// MovedTreeLinks returns the configured URLs that are no longer to be dialled,
// by side.
func (s *Store) MovedTreeLinks() (map[string]map[string]bool, error) {
	rows, err := s.db.Query(`SELECT side, url FROM federation_moved_links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{TreeParent: {}, TreeChild: {}}
	for rows.Next() {
		var side, url string
		if err := rows.Scan(&side, &url); err != nil {
			return nil, err
		}
		if out[side] != nil {
			out[side][url] = true
		}
	}
	return out, rows.Err()
}

// ForgetMovedTreeLink lets a URL be dialled again.
func (s *Store) ForgetMovedTreeLink(side, url string) error {
	_, err := s.db.Exec(`DELETE FROM federation_moved_links WHERE side = ? AND url = ?`, side, url)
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
	if l.State == PeerLinkEnded || l.State != PeerLinkActive && now >= l.ExpiresAt {
		return nil, ErrInviteEnded
	}
	return l, nil
}

// RedeemHostTicket turns a ticket into an active link with peer, at the access
// levels given. Redeeming it again from the same endpoint returns the link as
// it stands, so a peer that lost the confirmation can recover it. A ticket that
// was handed over as a phrase is only claimed, and becomes active when it is
// redeemed again after ConfirmHostPairing, at the levels that were confirmed.
// changed says whether this call changed the state.
func (s *Store) RedeemHostTicket(id string, verifier []byte, access, granted string, peer IrohPeer, now int64) (l *HostLink, changed bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if l, err = hostTicket(tx, id, verifier, now); err != nil {
		return nil, false, err
	}
	if l.State != PeerLinkIssued {
		if l.EndpointID != peer.EndpointID || l.PeerHost != peer.HostID {
			return nil, false, ErrInviteUsed
		}
		if l.State != HostLinkConfirmed {
			return l, false, nil
		}
		access, granted = l.Access, l.Granted
	}
	if l.PeerHost != "" && l.PeerHost != peer.HostID {
		return nil, false, ErrInviteUnknown
	}
	if len(l.PhraseRecord) > 0 {
		if err := checkIrohPeer(tx, peer, now); err != nil {
			return nil, false, err
		}
		if _, err := tx.Exec(`UPDATE host_links SET state = ?, endpointId = ?, peerHost = ?, peerName = ?, access = ?, granted = ?, expiresAt = ?, phraseRecord = NULL WHERE id = ?`,
			HostLinkClaimed, peer.EndpointID, peer.HostID, peer.Name, access, granted, now+claimLifetime, id); err != nil {
			return nil, false, err
		}
		if l, err = hostLinkByID(tx, id); err != nil {
			return nil, false, err
		}
		return l, true, tx.Commit()
	}
	if err := bindIrohPeer(tx, peer, now); err != nil {
		return nil, false, err
	}
	if err := replaceHostLinks(tx, peer.EndpointID, now); err != nil {
		return nil, false, err
	}
	if err := retireTreeLink(tx, l.Replaces, peer.HostID, now); err != nil {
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

// ConfirmHostPairing notes that a person here agreed to pair with the host that
// claimed a phrase.
func (s *Store) ConfirmHostPairing(id string, now int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET state = ? WHERE id = ? AND role = ? AND state = ? AND expiresAt > ?`,
		HostLinkConfirmed, id, PeerLinkIssuer, HostLinkClaimed, now))
}

// AddHostClaim stores a pairing this host claimed with a phrase. Claiming it
// again changes nothing.
func (s *Store) AddHostClaim(l HostLink) error {
	if l.ID == "" || l.Ticket == "" || l.EndpointID == "" || l.PeerHost == "" || l.ExpiresAt <= 0 {
		return errors.New("invalid host pairing claim")
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO host_links (id, role, state, endpointId, peerHost, peerName, access, granted, createdAt, expiresAt, ticket) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, PeerLinkImporter, HostLinkClaimed, l.EndpointID, l.PeerHost, l.PeerName, l.Access, l.Granted, l.CreatedAt, l.ExpiresAt, l.Ticket)
	return err
}

// ImportHostLink stores a pairing this host redeemed, or completes a claim or
// an accepted move. Importing it again changes nothing, and a link ended here
// stays ended.
func (s *Store) ImportHostLink(l HostLink, peer IrohPeer) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	have, err := hostLinkByID(tx, l.ID)
	if err != nil || have != nil && have.State != HostLinkAccepted && have.State != HostLinkClaimed {
		return err
	}
	if have != nil && (have.PeerHost != peer.HostID || have.EndpointID != peer.EndpointID) {
		return errors.New("the ticket belongs to another host")
	}
	if err := bindIrohPeer(tx, peer, l.CreatedAt); err != nil {
		return err
	}
	if err := replaceHostLinks(tx, peer.EndpointID, l.CreatedAt); err != nil {
		return err
	}
	if have != nil {
		if err := retireTreeLink(tx, have.Replaces, have.PeerHost, l.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE host_links SET state = ?, access = ?, granted = ?, pairedAt = ?, ticket = '' WHERE id = ?`,
			PeerLinkActive, l.Access, l.Granted, l.CreatedAt, l.ID); err != nil {
			return err
		}
		return tx.Commit()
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
	var minion bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM minions WHERE endpointId = ? AND state = ?)`, endpointID, PeerLinkActive).Scan(&minion); err != nil {
		return err
	}
	if minion {
		return errors.New("an active minion cannot be paired as a regular host")
	}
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

// EndHostLink ends a link, or withdraws a ticket or offer, and reports whether
// it was live. The peer is to be told when this host ended a link.
func (s *Store) EndHostLink(id, reason string, at int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE host_links SET state = ?, endReason = ?, endedAt = ?, notify = (? AND state = ?), ticket = '', phraseRecord = NULL WHERE id = ? AND state != ?`,
		PeerLinkEnded, reason, at, reason == PeerLinkRevoked, PeerLinkActive, id, PeerLinkEnded))
}

// HostLinkNotified records that the peer knows a link's state as l has it. A
// change made since then still has to be told.
func (s *Store) HostLinkNotified(l HostLink) error {
	_, err := s.db.Exec(`UPDATE host_links SET notify = 0 WHERE id = ? AND state = ? AND granted = ?`, l.ID, l.State, l.Granted)
	return err
}

// PruneHostLinks drops links that ended before before and whose peer knows,
// and tickets, offers and claims nobody took up in time.
func (s *Store) PruneHostLinks(before, now int64) (bool, error) {
	return changed(s.db.Exec(`DELETE FROM host_links WHERE state = ?1 AND notify = 0 AND endedAt < ?2 OR state IN (?3, ?5, ?6, ?7) AND expiresAt <= ?4`,
		PeerLinkEnded, before, PeerLinkIssued, now, HostLinkOffered, HostLinkClaimed, HostLinkConfirmed))
}

func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
