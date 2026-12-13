package store

// Attention cards (docs/agent-messaging.md, "Asking the human for
// attention"): the open request_attention cards, kept so a daemon restart
// shows them again. cardKey is "" for a session's unkeyed card.
const attentionSchema = `
CREATE TABLE IF NOT EXISTS attention_cards (
        sessionId TEXT NOT NULL,
        cardKey   TEXT NOT NULL DEFAULT '',
        title     TEXT NOT NULL,
        message   TEXT NOT NULL DEFAULT '',
        raisedAt  INTEGER NOT NULL,
        PRIMARY KEY (sessionId, cardKey)
      );
`

// AttentionCard is one open attention card. RaisedAt is Unix milliseconds of
// the latest raise.
type AttentionCard struct {
	SessionID string
	Key       string
	Title     string
	Message   string
	RaisedAt  int64
}

// PutAttentionCard saves c, replacing the session's card with the same key,
// and returns it with RaisedAt set to now.
func (s *Store) PutAttentionCard(c AttentionCard) (AttentionCard, error) {
	c.RaisedAt = s.now().UnixMilli()
	_, err := s.db.Exec(`INSERT INTO attention_cards (sessionId, cardKey, title, message, raisedAt) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(sessionId, cardKey) DO UPDATE SET title = excluded.title, message = excluded.message, raisedAt = excluded.raisedAt`,
		c.SessionID, c.Key, c.Title, c.Message, c.RaisedAt)
	return c, err
}

// DeleteAttentionCard removes one card of a session.
func (s *Store) DeleteAttentionCard(sessionID, key string) error {
	_, err := s.db.Exec(`DELETE FROM attention_cards WHERE sessionId = ? AND cardKey = ?`, sessionID, key)
	return err
}

// DeleteAttentionCards removes every card of a session.
func (s *Store) DeleteAttentionCards(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM attention_cards WHERE sessionId = ?`, sessionID)
	return err
}

// AttentionCards lists every saved card, oldest raise first.
func (s *Store) AttentionCards() ([]AttentionCard, error) {
	rows, err := s.db.Query(`SELECT sessionId, cardKey, title, message, raisedAt FROM attention_cards ORDER BY raisedAt, sessionId, cardKey`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AttentionCard
	for rows.Next() {
		var c AttentionCard
		if err := rows.Scan(&c.SessionID, &c.Key, &c.Title, &c.Message, &c.RaisedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
