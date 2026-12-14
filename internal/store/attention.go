package store

// Legacy request_attention cards, kept as an upgrade source for the feed.
// cardKey is "" for a session's unkeyed card.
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

// AttentionCard is a legacy open attention card. RaisedAt is Unix milliseconds.
type AttentionCard struct {
	SessionID string
	Key       string
	Title     string
	Message   string
	RaisedAt  int64
}

// DeleteAttentionCard removes a legacy card once it is present in the feed.
func (s *Store) DeleteAttentionCard(sessionID, key string) error {
	_, err := s.db.Exec(`DELETE FROM attention_cards WHERE sessionId = ? AND cardKey = ?`, sessionID, key)
	return err
}

// AttentionCards lists the legacy cards, oldest raise first.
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
