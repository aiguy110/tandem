package store

import (
	"database/sql"
	"errors"
)

// Telegram (docs/channels.md, "Telegram"): one bot per paddler, the people
// linked to each bot, single-use invites, the topics that map Telegram
// conversations to messaging threads, and the attention cards sent to the
// owner.

const telegramSchema = `
CREATE TABLE IF NOT EXISTS telegram_bots (
        paddler         TEXT PRIMARY KEY,
        token           TEXT NOT NULL,
        botId           INTEGER NOT NULL UNIQUE,
        username        TEXT NOT NULL,
        topics          INTEGER NOT NULL DEFAULT 0,
        strangerNoticed INTEGER NOT NULL DEFAULT 0,
        updateOffset    INTEGER NOT NULL DEFAULT 0,
        createdAt       INTEGER NOT NULL,
        approvals       INTEGER NOT NULL DEFAULT 1
      );
CREATE TABLE IF NOT EXISTS telegram_links (
        paddler  TEXT NOT NULL,
        tgUserId INTEGER NOT NULL,
        handle   TEXT NOT NULL,
        chatId   INTEGER NOT NULL,
        tgName   TEXT NOT NULL DEFAULT '',
        linkedAt INTEGER NOT NULL,
        PRIMARY KEY (paddler, tgUserId),
        UNIQUE (paddler, handle)
      );
CREATE TABLE IF NOT EXISTS telegram_invites (
        codeHash  TEXT PRIMARY KEY,
        paddler   TEXT NOT NULL,
        handle    TEXT NOT NULL,
        expiresAt INTEGER NOT NULL,
        usedAt    INTEGER NOT NULL DEFAULT 0
      );
CREATE TABLE IF NOT EXISTS telegram_topics (
        paddler   TEXT NOT NULL,
        chatId    INTEGER NOT NULL,
        topicId   INTEGER NOT NULL,
        threadId  TEXT NOT NULL DEFAULT '',
        createdAt INTEGER NOT NULL,
        PRIMARY KEY (paddler, chatId, topicId)
      );
CREATE INDEX IF NOT EXISTS telegram_topics_thread ON telegram_topics (paddler, chatId, threadId);
CREATE TABLE IF NOT EXISTS telegram_cards (
        id        INTEGER PRIMARY KEY AUTOINCREMENT,
        cardId    TEXT NOT NULL,
        raisedAt  INTEGER NOT NULL,
        revision  TEXT NOT NULL,
        paddler   TEXT NOT NULL,
        chatId    INTEGER NOT NULL,
        topicId   INTEGER NOT NULL,
        messageId INTEGER NOT NULL DEFAULT 0,
        step      INTEGER NOT NULL DEFAULT 0,
        answers   TEXT NOT NULL DEFAULT '[]',
        picked    TEXT NOT NULL DEFAULT '[]',
        closed    INTEGER NOT NULL DEFAULT 0,
        UNIQUE (cardId, raisedAt, revision, paddler)
      );
CREATE TABLE IF NOT EXISTS telegram_card_messages (
        card      INTEGER NOT NULL,
        messageId INTEGER NOT NULL,
        PRIMARY KEY (card, messageId)
      );
CREATE INDEX IF NOT EXISTS telegram_card_messages_id ON telegram_card_messages (messageId);`

// TelegramBot is a paddler's Telegram bot. Token is the Bot API token; it
// never leaves the daemon.
type TelegramBot struct {
	Paddler         string
	Token           string
	BotID           int64
	Username        string
	Topics          bool
	StrangerNoticed bool
	Offset          int64
	CreatedAt       int64
	// Approvals sends permission requests and forms to the owner's chat. New
	// bots start with it on; only SetTelegramApprovals changes it.
	Approvals bool
}

// TelegramLink ties a Telegram user to a person (or the owner) on one bot.
type TelegramLink struct {
	Paddler  string
	TgUserID int64
	Handle   string
	ChatID   int64
	TgName   string
	LinkedAt int64
}

// TelegramTopic maps one topic of a private or group chat (0: the main chat)
// to a messaging thread.
type TelegramTopic struct {
	Paddler  string
	ChatID   int64
	TopicID  int64
	ThreadID string
}

// TelegramCard is an attention card sent to the owner through a bot, and
// how far the owner has answered it. Session raised it and holds ThreadID,
// the messaging thread of replies to the card; Title and Body are the request
// as shown. These four are empty on cards sent by versions before v0.70.1.
type TelegramCard struct {
	ID        int64
	CardID    string
	RaisedAt  int64
	Revision  string
	Paddler   string
	ChatID    int64
	TopicID   int64
	MessageID int64
	Step      int
	Answers   string
	Picked    string
	Closed    bool
	Session   string
	ThreadID  string
	Title     string
	Body      string
}

// PutTelegramBot connects or reconnects a paddler's bot. Reconnecting a
// different bot forgets the old bot's links, topics and cards, which belong
// to chats with that bot. The approvals setting is kept.
func (s *Store) PutTelegramBot(b TelegramBot) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldID int64
	err = tx.QueryRow(`SELECT botId FROM telegram_bots WHERE paddler = ?`, b.Paddler).Scan(&oldID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && oldID != b.BotID {
		if err := deleteTelegramChats(tx, b.Paddler); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO telegram_bots (paddler, token, botId, username, topics, createdAt) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(paddler) DO UPDATE SET token = excluded.token, username = excluded.username, topics = excluded.topics,
  updateOffset = CASE WHEN botId = excluded.botId THEN updateOffset ELSE 0 END,
  strangerNoticed = CASE WHEN botId = excluded.botId THEN strangerNoticed ELSE 0 END,
  botId = excluded.botId`,
		b.Paddler, b.Token, b.BotID, b.Username, b.Topics, s.now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteTelegramChats(tx *sql.Tx, slug string) error {
	for _, q := range []string{
		`DELETE FROM telegram_links WHERE paddler = ?`,
		`DELETE FROM telegram_invites WHERE paddler = ?`,
		`DELETE FROM telegram_topics WHERE paddler = ?`,
		`DELETE FROM telegram_groups WHERE paddler = ?`,
		`DELETE FROM telegram_cards WHERE paddler = ?`,
		`DELETE FROM agent_msg_user_cursors WHERE channel = 'telegram:' || ?`,
	} {
		if _, err := tx.Exec(q, slug); err != nil {
			return err
		}
	}
	return nil
}

// DeleteTelegramBot disconnects a paddler's bot and forgets its chats. It
// reports whether a bot was connected.
func (s *Store) DeleteTelegramBot(slug string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM telegram_bots WHERE paddler = ?`, slug)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := deleteTelegramChats(tx, slug); err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

const telegramBotColumns = `paddler, token, botId, username, topics, strangerNoticed, updateOffset, createdAt, approvals`

func scanTelegramBot(row interface{ Scan(...any) error }) (TelegramBot, error) {
	var b TelegramBot
	err := row.Scan(&b.Paddler, &b.Token, &b.BotID, &b.Username, &b.Topics, &b.StrangerNoticed, &b.Offset, &b.CreatedAt, &b.Approvals)
	return b, err
}

// TelegramBot returns a paddler's bot, or nil.
func (s *Store) TelegramBot(slug string) (*TelegramBot, error) {
	b, err := scanTelegramBot(s.db.QueryRow(`SELECT `+telegramBotColumns+` FROM telegram_bots WHERE paddler = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// TelegramBots lists every connected bot by paddler.
func (s *Store) TelegramBots() ([]TelegramBot, error) {
	rows, err := s.db.Query(`SELECT ` + telegramBotColumns + ` FROM telegram_bots ORDER BY paddler`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramBot
	for rows.Next() {
		b, err := scanTelegramBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetTelegramApprovals sets whether permission requests and forms go to the
// owner through slug's bot. It reports whether the paddler has a bot.
func (s *Store) SetTelegramApprovals(slug string, on bool) (bool, error) {
	res, err := s.db.Exec(`UPDATE telegram_bots SET approvals = ? WHERE paddler = ?`, on, slug)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTelegramOffset records the next update ID to fetch for a bot.
func (s *Store) SetTelegramOffset(slug string, botID, offset int64) error {
	_, err := s.db.Exec(`UPDATE telegram_bots SET updateOffset = ? WHERE paddler = ? AND botId = ?`, offset, slug, botID)
	return err
}

// NoteTelegramStranger marks that a bot has told the owner about an unknown
// sender. It reports whether this is the first time.
func (s *Store) NoteTelegramStranger(slug string, botID int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE telegram_bots SET strangerNoticed = 1 WHERE paddler = ? AND botId = ? AND strangerNoticed = 0`, slug, botID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AddTelegramInvite stores a single-use invite by the hash of its code.
func (s *Store) AddTelegramInvite(codeHash, slug, handle string, expiresAt int64) error {
	_, err := s.db.Exec(`INSERT INTO telegram_invites (codeHash, paddler, handle, expiresAt) VALUES (?, ?, ?, ?)`, codeHash, slug, handle, expiresAt)
	return err
}

// ErrTelegramInvite is returned for an unknown, used or expired invite.
var ErrTelegramInvite = errors.New("this invite is unknown, used or expired")

// RedeemTelegramInvite uses an invite for slug's bot and links the Telegram
// user to the invite's handle, replacing the handle's earlier link on this
// bot and the Telegram user's earlier link to another handle. The cursor of
// the bot's channel starts at the handle's newest message, so the bot does
// not replay old history. It returns the handle.
func (s *Store) RedeemTelegramInvite(codeHash, slug string, l TelegramLink) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	var handle string
	err = tx.QueryRow(`SELECT i.handle FROM telegram_invites i
JOIN telegram_bots b ON b.paddler = i.paddler
JOIN paddlers p ON p.slug = i.paddler AND p.status != 'archived'
WHERE i.codeHash = ? AND i.paddler = ? AND i.usedAt = 0 AND i.expiresAt > ?
AND (i.handle = 'owner' OR EXISTS (
  SELECT 1 FROM agent_msg_person_grants g WHERE g.handle = i.handle AND g.slug = i.paddler
))`, codeHash, slug, now).Scan(&handle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrTelegramInvite
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE telegram_invites SET usedAt = ? WHERE codeHash = ?`, now, codeHash); err != nil {
		return "", err
	}
	if err := deleteTelegramPersonChats(tx, slug, handle, l.TgUserID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`DELETE FROM telegram_links WHERE paddler = ? AND (handle = ? OR tgUserId = ?)`, slug, handle, l.TgUserID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO telegram_links (paddler, tgUserId, handle, chatId, tgName, linkedAt) VALUES (?, ?, ?, ?, ?, ?)`,
		slug, l.TgUserID, handle, l.ChatID, l.TgName, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO agent_msg_user_cursors (handle, channel, seq, updatedAt)
SELECT ?, 'telegram:' || ?, COALESCE(MAX(seq), 0), ? FROM agent_msg_user_messages WHERE handle = ?
ON CONFLICT(handle, channel) DO UPDATE SET seq = MAX(seq, excluded.seq), updatedAt = excluded.updatedAt`, handle, slug, now, handle); err != nil {
		return "", err
	}
	return handle, tx.Commit()
}

// DeleteTelegramLink unlinks handle from slug's bot. It reports whether a
// link existed.
func (s *Store) DeleteTelegramLink(slug, handle string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	n, err := deleteTelegramPerson(tx, slug, handle)
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

func deleteTelegramPerson(tx *sql.Tx, slug, handle string) (int64, error) {
	if _, err := tx.Exec(`DELETE FROM telegram_invites WHERE paddler = ? AND handle = ?`, slug, handle); err != nil {
		return 0, err
	}
	if err := deleteTelegramPersonChats(tx, slug, handle, 0); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM telegram_links WHERE paddler = ? AND handle = ?`, slug, handle)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func deleteTelegramPersonChats(tx *sql.Tx, slug, handle string, userID int64) error {
	for _, q := range []string{
		`DELETE FROM telegram_topics WHERE paddler = ? AND chatId IN (
SELECT chatId FROM telegram_links WHERE paddler = ? AND (handle = ? OR tgUserId = ?))`,
		`DELETE FROM telegram_cards WHERE paddler = ? AND chatId IN (
SELECT chatId FROM telegram_links WHERE paddler = ? AND (handle = ? OR tgUserId = ?))`,
	} {
		if _, err := tx.Exec(q, slug, slug, handle, userID); err != nil {
			return err
		}
	}
	return nil
}

func scanTelegramLinks(rows *sql.Rows, err error) ([]TelegramLink, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramLink
	for rows.Next() {
		var l TelegramLink
		if err := rows.Scan(&l.Paddler, &l.TgUserID, &l.Handle, &l.ChatID, &l.TgName, &l.LinkedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const telegramLinkColumns = `paddler, tgUserId, handle, chatId, tgName, linkedAt`

// TelegramLinks lists the people linked to slug's bot, or to every bot when
// slug is "".
func (s *Store) TelegramLinks(slug string) ([]TelegramLink, error) {
	if slug == "" {
		return scanTelegramLinks(s.db.Query(`SELECT ` + telegramLinkColumns + ` FROM telegram_links ORDER BY paddler, handle`))
	}
	return scanTelegramLinks(s.db.Query(`SELECT `+telegramLinkColumns+` FROM telegram_links WHERE paddler = ? ORDER BY handle`, slug))
}

// TelegramLinkByUser returns the link of a Telegram user on slug's bot, or
// nil.
func (s *Store) TelegramLinkByUser(slug string, tgUserID int64) (*TelegramLink, error) {
	links, err := scanTelegramLinks(s.db.Query(`SELECT `+telegramLinkColumns+` FROM telegram_links WHERE paddler = ? AND tgUserId = ?`, slug, tgUserID))
	if err != nil || len(links) == 0 {
		return nil, err
	}
	return &links[0], nil
}

// TelegramLinkByHandle returns handle's link on slug's bot, or nil.
func (s *Store) TelegramLinkByHandle(slug, handle string) (*TelegramLink, error) {
	links, err := scanTelegramLinks(s.db.Query(`SELECT `+telegramLinkColumns+` FROM telegram_links WHERE paddler = ? AND handle = ?`, slug, handle))
	if err != nil || len(links) == 0 {
		return nil, err
	}
	return &links[0], nil
}

// TelegramTopic returns the thread a chat topic maps to, or nil.
func (s *Store) TelegramTopic(slug string, chatID, topicID int64) (*TelegramTopic, error) {
	t := TelegramTopic{Paddler: slug, ChatID: chatID, TopicID: topicID}
	err := s.db.QueryRow(`SELECT threadId FROM telegram_topics WHERE paddler = ? AND chatId = ? AND topicId = ?`, slug, chatID, topicID).Scan(&t.ThreadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// TelegramTopicForThread returns the chat topic a thread is shown in, or
// nil.
func (s *Store) TelegramTopicForThread(slug string, chatID int64, threadID string) (*TelegramTopic, error) {
	t := TelegramTopic{Paddler: slug, ChatID: chatID, ThreadID: threadID}
	err := s.db.QueryRow(`SELECT topicId FROM telegram_topics WHERE paddler = ? AND chatId = ? AND threadId = ? ORDER BY createdAt DESC LIMIT 1`, slug, chatID, threadID).Scan(&t.TopicID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// TelegramTopicOfSession returns the chat's newest topic showing a thread that
// sessionID holds, or nil.
func (s *Store) TelegramTopicOfSession(slug string, chatID int64, sessionID string) (*TelegramTopic, error) {
	t := TelegramTopic{Paddler: slug, ChatID: chatID}
	err := s.db.QueryRow(`SELECT t.topicId, t.threadId FROM telegram_topics t JOIN paddler_threads p ON p.slug = t.paddler AND p.thread = t.threadId
WHERE t.paddler = ? AND t.chatId = ? AND t.topicId != 0 AND p.session = ? ORDER BY t.createdAt DESC, t.topicId DESC LIMIT 1`, slug, chatID, sessionID).Scan(&t.TopicID, &t.ThreadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// PutTelegramTopic maps a chat topic to a thread ("" until its first
// message starts one).
func (s *Store) PutTelegramTopic(t TelegramTopic) error {
	_, err := s.db.Exec(`INSERT INTO telegram_topics (paddler, chatId, topicId, threadId, createdAt) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(paddler, chatId, topicId) DO UPDATE SET threadId = excluded.threadId`, t.Paddler, t.ChatID, t.TopicID, t.ThreadID, s.now().UnixMilli())
	return err
}

const telegramCardColumns = `id, cardId, raisedAt, revision, paddler, chatId, topicId, messageId, step, answers, picked, closed, sessionId, threadId, title, body`

func scanTelegramCards(rows *sql.Rows, err error) ([]TelegramCard, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramCard
	for rows.Next() {
		var c TelegramCard
		if err := rows.Scan(&c.ID, &c.CardID, &c.RaisedAt, &c.Revision, &c.Paddler, &c.ChatID, &c.TopicID, &c.MessageID, &c.Step, &c.Answers, &c.Picked, &c.Closed, &c.Session, &c.ThreadID, &c.Title, &c.Body); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddTelegramCard records an attention card about to be sent. It returns
// false when this raise of the card was already recorded.
func (s *Store) AddTelegramCard(c TelegramCard) (int64, bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO telegram_cards (cardId, raisedAt, revision, paddler, chatId, topicId, sessionId, threadId, title, body) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CardID, c.RaisedAt, c.Revision, c.Paddler, c.ChatID, c.TopicID, c.Session, c.ThreadID, c.Title, c.Body)
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return id, true, err
}

// UpdateTelegramCard saves a card's place, answers, message and thread.
func (s *Store) UpdateTelegramCard(c TelegramCard) error {
	_, err := s.db.Exec(`UPDATE telegram_cards SET topicId = ?, messageId = ?, step = ?, answers = ?, picked = ?, closed = ?, sessionId = ?, threadId = ?, title = ?, body = ? WHERE id = ?`,
		c.TopicID, c.MessageID, c.Step, c.Answers, c.Picked, c.Closed, c.Session, c.ThreadID, c.Title, c.Body, c.ID)
	return err
}

// RepointTelegramCard makes a card stand for another raise of an attention
// item, so replies to its messages answer that one.
func (s *Store) RepointTelegramCard(id int64, cardID string, raisedAt int64, revision string) error {
	_, err := s.db.Exec(`UPDATE telegram_cards SET cardId = ?, raisedAt = ?, revision = ? WHERE id = ?`, cardID, raisedAt, revision, id)
	return err
}

// TelegramCard returns a card by its row ID, or nil.
func (s *Store) TelegramCard(id int64) (*TelegramCard, error) {
	cards, err := scanTelegramCards(s.db.Query(`SELECT `+telegramCardColumns+` FROM telegram_cards WHERE id = ?`, id))
	if err != nil || len(cards) == 0 {
		return nil, err
	}
	return &cards[0], nil
}

// OpenTelegramCards lists projected cards not yet closed.
func (s *Store) OpenTelegramCards(cardID string) ([]TelegramCard, error) {
	if cardID == "" {
		return scanTelegramCards(s.db.Query(`SELECT ` + telegramCardColumns + ` FROM telegram_cards WHERE closed = 0`))
	}
	return scanTelegramCards(s.db.Query(`SELECT `+telegramCardColumns+` FROM telegram_cards WHERE cardId = ? AND closed = 0`, cardID))
}

// AddTelegramCardMessage records a message a card was shown in, so a reply
// to it is known to be about the card.
func (s *Store) AddTelegramCardMessage(card, messageID int64) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO telegram_card_messages (card, messageId) VALUES (?, ?)`, card, messageID)
	return err
}

// TelegramCardFor returns the card, open or closed, that a chat message is
// about: the one shown in the message it replies to (0: none), else the one
// whose own topic it is in (0: the main chat, which is no card's), where a
// closed permission request or form does not count. Nil when it is about none.
func (s *Store) TelegramCardFor(slug string, chatID, topicID, replyTo int64) (*TelegramCard, error) {
	cards, err := scanTelegramCards(s.db.Query(`SELECT `+telegramCardColumns+` FROM telegram_cards
WHERE paddler = ?1 AND chatId = ?2 AND ((?3 != 0 AND topicId = ?3 AND NOT (closed = 1 AND (cardId LIKE 'permission:%' OR cardId LIKE 'elicitation:%')))
  OR (?4 != 0 AND id IN (SELECT card FROM telegram_card_messages WHERE messageId = ?4)))
ORDER BY EXISTS (SELECT 1 FROM telegram_card_messages AS r WHERE r.card = telegram_cards.id AND r.messageId = ?4) DESC, id DESC LIMIT 1`, slug, chatID, topicID, replyTo))
	if err != nil || len(cards) == 0 {
		return nil, err
	}
	return &cards[0], nil
}

// PruneTelegram forgets used or expired invites and closed cards older than
// before.
func (s *Store) PruneTelegram(before int64) error {
	if _, err := s.db.Exec(`DELETE FROM telegram_invites WHERE expiresAt < ? OR (usedAt > 0 AND usedAt < ?)`, before, before); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM telegram_cards WHERE closed = 1 AND raisedAt < ?`, before); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM telegram_card_messages WHERE card NOT IN (SELECT id FROM telegram_cards)`)
	return err
}
