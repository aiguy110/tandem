package store

import (
	"database/sql"
	"errors"
)

// Telegram groups (docs/channels.md, "Group chats"): the groups the owner
// authorized for each bot. Topics in them live in telegram_topics next to
// the private chats' ones; a topic other than the main chat (0) belongs to
// one paddler at a time.

const telegramGroupSchema = `
CREATE TABLE IF NOT EXISTS telegram_groups (
        paddler   TEXT NOT NULL,
        chatId    INTEGER NOT NULL,
        title     TEXT NOT NULL DEFAULT '',
        isDefault INTEGER NOT NULL DEFAULT 0,
        linkedAt  INTEGER NOT NULL,
        PRIMARY KEY (paddler, chatId)
      );
CREATE UNIQUE INDEX IF NOT EXISTS telegram_groups_default ON telegram_groups (chatId) WHERE isDefault = 1;`

// telegramGroupInvite is the handle of an invite that authorizes a group
// instead of linking a person. No person can have it.
const telegramGroupInvite = ""

// TelegramGroup is a group chat a bot may serve. Default means the paddler
// gets main-chat messages that address no bot.
type TelegramGroup struct {
	Paddler  string
	ChatID   int64
	Title    string
	Default  bool
	LinkedAt int64
}

// AddTelegramGroupInvite stores a single-use group invite by the hash of its
// code.
func (s *Store) AddTelegramGroupInvite(codeHash, slug string, expiresAt int64) error {
	return s.AddTelegramInvite(codeHash, slug, telegramGroupInvite, expiresAt)
}

// RedeemTelegramGroupInvite uses a group invite for slug's bot and
// authorizes the group. It returns ErrTelegramInvite for a bad code.
func (s *Store) RedeemTelegramGroupInvite(codeHash, slug string, chatID int64, title string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	res, err := tx.Exec(`UPDATE telegram_invites SET usedAt = ? WHERE codeHash = ? AND paddler = ? AND handle = ? AND usedAt = 0 AND expiresAt > ?
AND EXISTS (SELECT 1 FROM telegram_bots b JOIN paddlers p ON p.slug = b.paddler AND p.status != 'archived' WHERE b.paddler = telegram_invites.paddler)`,
		now, codeHash, slug, telegramGroupInvite, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrTelegramInvite
	}
	if _, err := tx.Exec(`INSERT INTO telegram_groups (paddler, chatId, title, linkedAt) VALUES (?, ?, ?, ?)
ON CONFLICT(paddler, chatId) DO UPDATE SET title = excluded.title`, slug, chatID, title, now); err != nil {
		return err
	}
	return tx.Commit()
}

func scanTelegramGroups(rows *sql.Rows, err error) ([]TelegramGroup, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramGroup
	for rows.Next() {
		var g TelegramGroup
		if err := rows.Scan(&g.Paddler, &g.ChatID, &g.Title, &g.Default, &g.LinkedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

const telegramGroupColumns = `paddler, chatId, title, isDefault, linkedAt`

// TelegramGroups lists the groups slug's bot serves, or every bot's when
// slug is "".
func (s *Store) TelegramGroups(slug string) ([]TelegramGroup, error) {
	return scanTelegramGroups(s.db.Query(`SELECT `+telegramGroupColumns+` FROM telegram_groups WHERE ? IN ('', paddler) ORDER BY paddler, title, chatId`, slug))
}

// TelegramGroup returns a group slug's bot serves, or nil when it is not
// authorized.
func (s *Store) TelegramGroup(slug string, chatID int64) (*TelegramGroup, error) {
	groups, err := scanTelegramGroups(s.db.Query(`SELECT `+telegramGroupColumns+` FROM telegram_groups WHERE paddler = ? AND chatId = ?`, slug, chatID))
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	return &groups[0], nil
}

// SetTelegramGroupTitle records a group's current title.
func (s *Store) SetTelegramGroupTitle(slug string, chatID int64, title string) error {
	_, err := s.db.Exec(`UPDATE telegram_groups SET title = ? WHERE paddler = ? AND chatId = ?`, title, slug, chatID)
	return err
}

// SetTelegramGroupDefault makes slug the group's default paddler, replacing
// any other, or stops it being the default. It reports whether slug's bot
// serves the group.
func (s *Store) SetTelegramGroupDefault(slug string, chatID int64, on bool) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if on {
		if _, err := tx.Exec(`UPDATE telegram_groups SET isDefault = 0 WHERE chatId = ? AND paddler != ?`, chatID, slug); err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(`UPDATE telegram_groups SET isDefault = ? WHERE paddler = ? AND chatId = ?`, on, slug, chatID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

// DeleteTelegramGroup withdraws a group's authorization and forgets its
// topics. It reports whether the group was authorized.
func (s *Store) DeleteTelegramGroup(slug string, chatID int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM telegram_groups WHERE paddler = ? AND chatId = ?`, slug, chatID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM telegram_topics WHERE paddler = ? AND chatId = ?`, slug, chatID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// MigrateTelegramGroup moves a group to the chat ID Telegram gave it when it
// became a supergroup (turning on topics does that). It reports whether
// slug's bot served the old chat.
func (s *Store) MigrateTelegramGroup(slug string, from, to int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE OR REPLACE telegram_groups SET chatId = ? WHERE paddler = ? AND chatId = ?`, to, slug, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE OR REPLACE telegram_topics SET chatId = ? WHERE paddler = ? AND chatId = ?`, to, slug, from); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ClaimTelegramGroupTopic maps a group topic to a thread of slug, unless the
// topic is already mapped. It reports whether slug got it.
func (s *Store) ClaimTelegramGroupTopic(t TelegramTopic) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO telegram_topics (paddler, chatId, topicId, threadId, createdAt)
SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM telegram_topics WHERE chatId = ? AND topicId = ? AND (topicId != 0 OR paddler = ?))`,
		t.Paddler, t.ChatID, t.TopicID, t.ThreadID, s.now().UnixMilli(), t.ChatID, t.TopicID, t.Paddler)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TelegramGroupTopicOwner returns the paddler a group topic belongs to, or
// "".
func (s *Store) TelegramGroupTopicOwner(chatID, topicID int64) (string, error) {
	var slug string
	err := s.db.QueryRow(`SELECT paddler FROM telegram_topics WHERE chatId = ? AND topicId = ?`, chatID, topicID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return slug, err
}

// TelegramGroupTopicForThread returns the group topic a thread of slug
// started in, or nil when it did not start in an authorized group.
func (s *Store) TelegramGroupTopicForThread(slug, threadID string) (*TelegramTopic, error) {
	t := TelegramTopic{Paddler: slug, ThreadID: threadID}
	err := s.db.QueryRow(`SELECT t.chatId, t.topicId FROM telegram_topics t
JOIN telegram_groups g ON g.paddler = t.paddler AND g.chatId = t.chatId
WHERE t.paddler = ? AND t.threadId = ? ORDER BY t.createdAt LIMIT 1`, slug, threadID).Scan(&t.ChatID, &t.TopicID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}
