package store

// telegram_menu_buttons records the Dashboard buttons shown in private chats,
// so that they are changed only when needed and can be taken down. It is keyed
// by bot, not paddler: the button belongs to the chat with that bot, whichever
// paddler the bot speaks for.
const telegramMenuSchema = `
CREATE TABLE IF NOT EXISTS telegram_menu_buttons (
        botId  INTEGER NOT NULL,
        chatId INTEGER NOT NULL,
        url    TEXT NOT NULL,
        PRIMARY KEY (botId, chatId)
      );`

// TelegramChat is one chat with one bot.
type TelegramChat struct {
	BotID, ChatID int64
}

// TelegramMenuButton is the Dashboard button shown in a chat.
type TelegramMenuButton struct {
	TelegramChat
	URL string
}

// TelegramMenuButtons lists the buttons shown.
func (s *Store) TelegramMenuButtons() ([]TelegramMenuButton, error) {
	rows, err := s.db.Query(`SELECT botId, chatId, url FROM telegram_menu_buttons`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramMenuButton
	for rows.Next() {
		var b TelegramMenuButton
		if err := rows.Scan(&b.BotID, &b.ChatID, &b.URL); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// PutTelegramMenuButton records a button; URL "" records that it is gone.
func (s *Store) PutTelegramMenuButton(b TelegramMenuButton) error {
	if b.URL == "" {
		_, err := s.db.Exec(`DELETE FROM telegram_menu_buttons WHERE botId = ? AND chatId = ?`, b.BotID, b.ChatID)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO telegram_menu_buttons (botId, chatId, url) VALUES (?, ?, ?)
ON CONFLICT (botId, chatId) DO UPDATE SET url = excluded.url`, b.BotID, b.ChatID, b.URL)
	return err
}
