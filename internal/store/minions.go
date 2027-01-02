package store

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
)

// A minion grant owns both an ordinary host link and an agent messaging link.
// Closing either (including archiving its agent) ends the other in the same
// transaction. No underlying link exists until the claim is approved.
const minionSchema = `
CREATE TABLE IF NOT EXISTS minions (
    id TEXT PRIMARY KEY,
    role TEXT NOT NULL,
    state TEXT NOT NULL,
    localAgent TEXT NOT NULL,
    endpointId TEXT NOT NULL DEFAULT '',
    peerHost TEXT NOT NULL DEFAULT '',
    peerName TEXT NOT NULL DEFAULT '',
    peerUser TEXT NOT NULL DEFAULT '',
    models TEXT NOT NULL,
    confirm INTEGER NOT NULL DEFAULT 0,
    createdAt INTEGER NOT NULL,
    redeemBy INTEGER NOT NULL DEFAULT 0,
    deadline INTEGER NOT NULL,
    endedAt INTEGER NOT NULL DEFAULT 0,
    endReason TEXT NOT NULL DEFAULT '',
    verifier BLOB,
    phraseRecord BLOB
);
CREATE TRIGGER IF NOT EXISTS minion_host_ended AFTER UPDATE OF state ON host_links
WHEN NEW.state = 'ended' AND OLD.state != 'ended' BEGIN
    UPDATE minions SET state = 'ended', endedAt = NEW.endedAt, endReason = NEW.endReason, verifier = NULL, phraseRecord = NULL
    WHERE id = NEW.id AND state != 'ended';
END;
CREATE TRIGGER IF NOT EXISTS minion_agent_ended AFTER UPDATE OF state ON peer_links
WHEN NEW.state = 'ended' AND OLD.state != 'ended' BEGIN
    UPDATE minions SET state = 'ended', endedAt = NEW.endedAt, endReason = NEW.endReason, verifier = NULL, phraseRecord = NULL
    WHERE id = NEW.id AND state != 'ended';
END;
CREATE TRIGGER IF NOT EXISTS minion_ended AFTER UPDATE OF state ON minions
WHEN NEW.state = 'ended' AND OLD.state != 'ended' BEGIN
    UPDATE host_links SET state = 'ended', endedAt = NEW.endedAt, endReason = NEW.endReason,
        notify = (NEW.endReason IN ('revoked', 'agent_gone')) WHERE id = NEW.id AND state != 'ended';
    UPDATE peer_links SET state = 'ended', endedAt = NEW.endedAt, endReason = NEW.endReason,
        notify = (NEW.endReason IN ('revoked', 'agent_gone')) WHERE id = NEW.id AND state != 'ended';
END;`

// Minion is the common lifetime and binding of the grants on one host.
// Times are unix milliseconds local to the host.
type Minion struct {
	ID, Role, State, LocalAgent, EndpointID, PeerHost, PeerName, PeerUser string
	Models                                                                []string
	Confirm                                                               bool
	CreatedAt, RedeemBy, Deadline, EndedAt                                int64
	EndReason                                                             string
	Verifier, PhraseRecord                                                []byte
}

const minionColumns = `id, role, state, localAgent, endpointId, peerHost, peerName, peerUser, models, confirm, createdAt, redeemBy, deadline, endedAt, endReason, verifier, phraseRecord`

func scanMinion(row interface{ Scan(...any) error }) (Minion, error) {
	var m Minion
	var models string
	err := row.Scan(&m.ID, &m.Role, &m.State, &m.LocalAgent, &m.EndpointID, &m.PeerHost, &m.PeerName, &m.PeerUser, &models,
		&m.Confirm, &m.CreatedAt, &m.RedeemBy, &m.Deadline, &m.EndedAt, &m.EndReason, &m.Verifier, &m.PhraseRecord)
	if err == nil {
		err = json.Unmarshal([]byte(models), &m.Models)
	}
	return m, err
}

func minionByID(q peerLinkQuerier, id string) (*Minion, error) {
	m, err := scanMinion(q.QueryRow(`SELECT `+minionColumns+` FROM minions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

func (s *Store) Minion(id string) (*Minion, error) { return minionByID(s.db, id) }

func (s *Store) Minions() ([]Minion, error) {
	rows, err := s.db.Query(`SELECT ` + minionColumns + ` FROM minions ORDER BY createdAt DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Minion
	for rows.Next() {
		m, err := scanMinion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) AddMinion(m Minion) error {
	models, err := json.Marshal(m.Models)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO minions (id, role, state, localAgent, models, confirm, createdAt, redeemBy, deadline, verifier, phraseRecord)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.ID, PeerLinkIssuer, PeerLinkIssued, m.LocalAgent, string(models), m.Confirm, m.CreatedAt, m.RedeemBy, m.Deadline, m.Verifier, m.PhraseRecord)
	return err
}

// ClaimMinion binds the phrase to one authenticated endpoint. Only that
// endpoint can repeat the claim after loss of a reply. It cannot acquire a
// different identity or agent on a later attempt.
func (s *Store) ClaimMinion(id string, verifier []byte, peer IrohPeer, user, agent string, budget int, now int64) (*Minion, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	m, err := minionByID(tx, id)
	if err != nil {
		return nil, false, err
	}
	if m == nil || m.Role != PeerLinkIssuer {
		return nil, false, ErrInviteUnknown
	}
	if m.State == PeerLinkEnded || now >= m.Deadline || m.State != PeerLinkActive && now >= m.RedeemBy {
		return nil, false, ErrInviteEnded
	}
	if subtle.ConstantTimeCompare(m.Verifier, verifier) != 1 {
		return nil, false, ErrInviteUnknown
	}
	if m.State != PeerLinkIssued && (m.EndpointID != peer.EndpointID || m.PeerHost != peer.HostID) {
		return nil, false, ErrInviteUsed
	}
	if m.State == PeerLinkActive || m.State == HostLinkClaimed {
		return m, false, nil
	}
	if m.State == PeerLinkIssued {
		m.EndpointID, m.PeerHost, m.PeerName, m.PeerUser = peer.EndpointID, peer.HostID, peer.Name, user
	}
	if m.State == PeerLinkIssued && m.Confirm {
		if err := checkIrohPeer(tx, peer, now); err != nil {
			return nil, false, err
		}
		m.State = HostLinkClaimed
	} else {
		if err := activateMinion(tx, *m, peer, agent, budget, now); err != nil {
			return nil, false, err
		}
		m.State = PeerLinkActive
	}
	_, err = tx.Exec(`UPDATE minions SET state = ?, endpointId = ?, peerHost = ?, peerName = ?, peerUser = ?, phraseRecord = NULL WHERE id = ?`,
		m.State, m.EndpointID, m.PeerHost, m.PeerName, m.PeerUser, m.ID)
	if err != nil {
		return nil, false, err
	}
	return m, true, tx.Commit()
}

func (s *Store) ApproveMinion(id string, now int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE minions SET state = ? WHERE id = ? AND role = ? AND state = ? AND redeemBy > ? AND deadline > ?`,
		HostLinkConfirmed, id, PeerLinkIssuer, HostLinkClaimed, now, now))
}

// ImportMinion atomically records the two links after home accepts the claim.
func (s *Store) ImportMinion(m Minion, peer IrohPeer, agent string, budget int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	have, err := minionByID(tx, m.ID)
	if err != nil {
		return err
	}
	if have != nil {
		if have.State == PeerLinkActive && have.Role == PeerLinkImporter && have.EndpointID == peer.EndpointID && have.PeerHost == peer.HostID {
			return nil
		}
		return ErrInviteEnded
	}
	models, err := json.Marshal(m.Models)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO minions (id, role, state, localAgent, endpointId, peerHost, peerName, models, createdAt, deadline)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.ID, PeerLinkImporter, PeerLinkActive, m.LocalAgent, peer.EndpointID, peer.HostID, peer.Name, string(models), m.CreatedAt, m.Deadline); err != nil {
		return err
	}
	if err := activateMinion(tx, m, peer, agent, budget, m.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func activateMinion(tx *sql.Tx, m Minion, peer IrohPeer, agent string, budget int, now int64) error {
	if err := bindIrohPeer(tx, peer, now); err != nil {
		return err
	}
	access, granted := "operate", HostLinkNoAccess
	if m.Role == PeerLinkImporter {
		access, granted = granted, access
	}
	// The active-endpoint uniqueness constraint refuses existing pairings; a
	// minion claim never replaces an existing host's access.
	if _, err := tx.Exec(`INSERT INTO host_links (id, role, state, endpointId, peerHost, access, granted, createdAt, pairedAt) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Role, PeerLinkActive, peer.EndpointID, peer.HostID, access, granted, m.CreatedAt, now); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO peer_links (id, role, state, localAgent, endpointId, peerHost, peerAgent, budgetIn, budgetOut, createdAt, redeemedAt, expiresAt)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.ID, m.Role, PeerLinkActive, m.LocalAgent, peer.EndpointID, peer.HostID, agent, budget, budget, m.CreatedAt, now, m.Deadline)
	return err
}

func (s *Store) EndMinion(id, reason string, at int64) (bool, error) {
	return changed(s.db.Exec(`UPDATE minions SET state = ?, endedAt = ?, endReason = ?, verifier = NULL, phraseRecord = NULL WHERE id = ? AND state != ?`,
		PeerLinkEnded, at, reason, id, PeerLinkEnded))
}

func (s *Store) PruneMinions(before int64) error {
	_, err := s.db.Exec(`DELETE FROM minions WHERE role = ? AND state = ? AND endedAt < ?`, PeerLinkIssuer, PeerLinkEnded, before)
	return err
}
