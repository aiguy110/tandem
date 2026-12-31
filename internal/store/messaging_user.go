package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// User endpoint persistence (docs/agent-messaging.md, "The user as an
// endpoint"): the messages a person exchanges with agents, each channel's
// read position, and the narrow credentials channels use.

const userEndpointSchema = `
CREATE TABLE IF NOT EXISTS agent_msg_user_messages (
        seq       INTEGER PRIMARY KEY AUTOINCREMENT,
        id        TEXT NOT NULL UNIQUE,
        handle    TEXT NOT NULL,
        direction TEXT NOT NULL,
        threadId  TEXT NOT NULL DEFAULT '',
        peerHost  TEXT NOT NULL,
        peerAgent TEXT NOT NULL,
        peerName  TEXT NOT NULL DEFAULT '',
        kind      TEXT NOT NULL,
        requestId TEXT NOT NULL DEFAULT '',
        body      TEXT NOT NULL,
        channel   TEXT NOT NULL DEFAULT '',
        at        INTEGER NOT NULL,
        sessionId TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS agent_msg_user_messages_handle ON agent_msg_user_messages(handle, seq);
CREATE TABLE IF NOT EXISTS agent_msg_user_cursors (
        handle    TEXT NOT NULL,
        channel   TEXT NOT NULL,
        seq       INTEGER NOT NULL,
        updatedAt INTEGER NOT NULL,
        PRIMARY KEY (handle, channel)
      );
CREATE TABLE IF NOT EXISTS agent_msg_channels (
        name       TEXT PRIMARY KEY,
        handle     TEXT NOT NULL,
        tokenHash  TEXT NOT NULL UNIQUE,
        allowedTo  TEXT NOT NULL,
        createdAt  INTEGER NOT NULL,
        lastUsedAt INTEGER NOT NULL DEFAULT 0
      );`

// UserMessage is one message to (direction "in") or from ("out") a user
// endpoint. Peer is the agent on the other side.
type UserMessage struct {
	Seq       int64
	ID        string
	Handle    string
	Direction string
	ThreadID  string
	PeerHost  string
	PeerAgent string
	PeerName  string
	Kind      string
	RequestID string
	Body      string
	// Channel is the channel a message was sent through ("out"), or the
	// only one meant to show it ("in"; "" for any).
	Channel string
	At      int64
	// SessionID is the session on this host that sent an "in" message, also
	// when it spoke for a paddler; empty for any other sender.
	SessionID string
}

const userMessageColumns = `seq, id, handle, direction, threadId, peerHost, peerAgent, peerName, kind, requestId, body, channel, at, sessionId`

// AdmitUserMessage records a message delivered to a user endpoint together
// with its dedupe receipt and thread hop, in one transaction. inserted is
// false when the receipt already existed (a retried envelope).
func (s *Store) AdmitUserMessage(m UserMessage, inbound AgentMsgInbound, hop int) (seq int64, inserted bool, err error) {
	if m.ID == "" || m.ID != inbound.ID || m.Direction != "in" {
		return 0, false, errors.New("invalid user message admission")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	if m.At == 0 {
		m.At = now
	}
	if inserted, err = addAgentMsgInbound(tx, inbound, now); err != nil || !inserted {
		return 0, false, err
	}
	if seq, err = insertUserMessage(tx, m); err != nil {
		return 0, false, err
	}
	if m.ThreadID != "" {
		if err := noteAgentMsgThreadHop(tx, inbound.ToSession, m.ThreadID, hop, now); err != nil {
			return 0, false, err
		}
	}
	return seq, true, tx.Commit()
}

// AddUserMessage records a message a user sent (direction "out").
func (s *Store) AddUserMessage(m UserMessage) (int64, error) {
	if m.ID == "" || m.Direction != "out" {
		return 0, errors.New("invalid user message")
	}
	if m.At == 0 {
		m.At = s.now().UnixMilli()
	}
	return insertUserMessage(s.db, m)
}

func insertUserMessage(db agentMsgWriter, m UserMessage) (int64, error) {
	res, err := db.Exec(`INSERT INTO agent_msg_user_messages (id, handle, direction, threadId, peerHost, peerAgent, peerName, kind, requestId, body, channel, at, sessionId) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Handle, m.Direction, m.ThreadID, m.PeerHost, m.PeerAgent, m.PeerName, m.Kind, m.RequestID, m.Body, m.Channel, m.At, m.SessionID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UserMessages lists a user's messages after seq, oldest first, optionally
// only one thread's. A channel, when set, leaves out messages to the user
// meant for another channel. limit <= 0 means no limit.
func (s *Store) UserMessages(handle, channel string, after int64, threadID string, limit int) ([]UserMessage, error) {
	q := `SELECT ` + userMessageColumns + ` FROM agent_msg_user_messages WHERE handle = ? AND seq > ?`
	args := []any{handle, after}
	if threadID != "" {
		q += ` AND threadId = ?`
		args = append(args, threadID)
	}
	if channel != "" {
		q += ` AND (direction = 'out' OR channel IN ('', ?))`
		args = append(args, channel)
	}
	q += ` ORDER BY seq`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return s.queryUserMessages(q, args...)
}

// LastSentUserMessage returns the latest message a user sent on a thread, or
// nil.
func (s *Store) LastSentUserMessage(handle, threadID string) (*UserMessage, error) {
	msgs, err := s.queryUserMessages(`SELECT `+userMessageColumns+` FROM agent_msg_user_messages WHERE handle = ? AND threadId = ? AND direction = 'out' ORDER BY seq DESC LIMIT 1`, handle, threadID)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	return &msgs[0], nil
}

// UserMessagesSince lists a user's messages in one direction at or after
// atMs (unix milliseconds), oldest first.
func (s *Store) UserMessagesSince(handle, direction string, atMs int64) ([]UserMessage, error) {
	return s.queryUserMessages(`SELECT `+userMessageColumns+` FROM agent_msg_user_messages WHERE handle = ? AND direction = ? AND at >= ? ORDER BY seq`, handle, direction, atMs)
}

func (s *Store) queryUserMessages(q string, args ...any) ([]UserMessage, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserMessage
	for rows.Next() {
		var m UserMessage
		if err := rows.Scan(&m.Seq, &m.ID, &m.Handle, &m.Direction, &m.ThreadID, &m.PeerHost, &m.PeerAgent, &m.PeerName, &m.Kind, &m.RequestID, &m.Body, &m.Channel, &m.At, &m.SessionID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UserCursorsWithPrefix returns a user's read positions whose channel
// starts with prefix, by channel.
func (s *Store) UserCursorsWithPrefix(handle, prefix string) (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT channel, seq FROM agent_msg_user_cursors WHERE handle = ? AND substr(channel, 1, ?) = ?`, handle, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var channel string
		var seq int64
		if err := rows.Scan(&channel, &seq); err != nil {
			return nil, err
		}
		out[channel] = seq
	}
	return out, rows.Err()
}

// UserCursor is a channel's read position in a user's messages (0 when it
// has read nothing).
func (s *Store) UserCursor(handle, channel string) (int64, error) {
	var seq int64
	err := s.db.QueryRow(`SELECT seq FROM agent_msg_user_cursors WHERE handle = ? AND channel = ?`, handle, channel).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// AdvanceUserCursor moves a channel's read position forward to seq; it
// never moves backward. It returns the stored position.
func (s *Store) AdvanceUserCursor(handle, channel string, seq int64) (int64, error) {
	_, err := s.db.Exec(`INSERT INTO agent_msg_user_cursors (handle, channel, seq, updatedAt) VALUES (?, ?, ?, ?)
ON CONFLICT(handle, channel) DO UPDATE SET seq = MAX(seq, excluded.seq), updatedAt = excluded.updatedAt`,
		handle, channel, seq, s.now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return s.UserCursor(handle, channel)
}

// MessageChannel is a credential a channel (a Gemini tool, a Telegram bridge)
// uses to act for one user: it may send only to AllowedTo (endpoint IDs on
// this host) and read only that user's messages.
type MessageChannel struct {
	Name       string
	Handle     string
	TokenHash  string
	AllowedTo  []string
	CreatedAt  int64
	LastUsedAt int64
}

// ErrChannelExists is returned when a channel name is already taken.
var ErrChannelExists = errors.New("a channel with that name already exists")

const messageChannelColumns = `name, handle, tokenHash, allowedTo, createdAt, lastUsedAt`

func scanMessageChannel(row interface{ Scan(...any) error }) (MessageChannel, error) {
	var c MessageChannel
	var allowed string
	if err := row.Scan(&c.Name, &c.Handle, &c.TokenHash, &allowed, &c.CreatedAt, &c.LastUsedAt); err != nil {
		return MessageChannel{}, err
	}
	if err := json.Unmarshal([]byte(allowed), &c.AllowedTo); err != nil {
		return MessageChannel{}, err
	}
	return c, nil
}

// AddMessageChannel stores a new channel credential.
func (s *Store) AddMessageChannel(c MessageChannel) error {
	if c.Name == "" || c.Handle == "" || c.TokenHash == "" || len(c.AllowedTo) == 0 {
		return errors.New("invalid message channel")
	}
	allowed, err := json.Marshal(c.AllowedTo)
	if err != nil {
		return err
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = s.now().UnixMilli()
	}
	_, err = s.db.Exec(`INSERT INTO agent_msg_channels (`+messageChannelColumns+`) VALUES (?, ?, ?, ?, ?, 0)`, c.Name, c.Handle, c.TokenHash, string(allowed), c.CreatedAt)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: agent_msg_channels.name") {
		return ErrChannelExists
	}
	return err
}

// MessageChannelByTokenHash finds the channel holding a credential.
func (s *Store) MessageChannelByTokenHash(hash string) (*MessageChannel, error) {
	c, err := scanMessageChannel(s.db.QueryRow(`SELECT `+messageChannelColumns+` FROM agent_msg_channels WHERE tokenHash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// MessageChannels lists every channel credential, by name.
func (s *Store) MessageChannels() ([]MessageChannel, error) {
	rows, err := s.db.Query(`SELECT ` + messageChannelColumns + ` FROM agent_msg_channels ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageChannel
	for rows.Next() {
		c, err := scanMessageChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteMessageChannel revokes a channel credential and forgets its read
// position. It reports whether the channel existed.
func (s *Store) DeleteMessageChannel(name string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM agent_msg_channels WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM agent_msg_user_cursors WHERE channel = ?`, name); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// TouchMessageChannel records that a channel used its credential.
func (s *Store) TouchMessageChannel(name string) error {
	_, err := s.db.Exec(`UPDATE agent_msg_channels SET lastUsedAt = ? WHERE name = ?`, s.now().UnixMilli(), name)
	return err
}
