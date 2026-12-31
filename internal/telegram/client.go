// Package telegram runs one Telegram bot per paddler (docs/channels.md,
// "Telegram"): it long-polls each bot, turns linked people's messages in
// private chats and authorized groups into messages to the paddler, sends the
// paddler's replies back, and shows the owner request_attention cards with
// buttons.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultAPIBase is the Telegram Bot API.
const DefaultAPIBase = "https://api.telegram.org"

// textLimit keeps each sent message under Telegram's 4096-character cap.
const textLimit = 4000

// topicNameLimit is Telegram's cap on a topic name.
const topicNameLimit = 128

// User is a Telegram user or bot.
type User struct {
	ID               int64  `json:"id"`
	IsBot            bool   `json:"is_bot"`
	FirstName        string `json:"first_name"`
	LastName         string `json:"last_name,omitempty"`
	Username         string `json:"username,omitempty"`
	HasTopicsEnabled bool   `json:"has_topics_enabled,omitempty"`
	// HasMainWebApp: the bot has a Main Mini App, set up in BotFather.
	HasMainWebApp bool `json:"has_main_web_app,omitempty"`
}

// DisplayName is how logs and cards name the user.
func (u User) DisplayName() string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if u.Username != "" {
		if name == "" {
			return "@" + u.Username
		}
		return name + " (@" + u.Username + ")"
	}
	if name == "" {
		return fmt.Sprintf("user %d", u.ID)
	}
	return name
}

// shortName is how a group topic names the user.
func (u User) shortName() string {
	if name := strings.TrimSpace(u.FirstName); name != "" {
		return name
	}
	return u.DisplayName()
}

// Chat is the chat a message belongs to.
type Chat struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	Title   string `json:"title,omitempty"`
	IsForum bool   `json:"is_forum,omitempty"`
}

// Entity marks a mention or command in a message's text, in UTF-16 units.
type Entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *User  `json:"user,omitempty"`
}

// Message is the part of a Telegram message the bridge reads.
type Message struct {
	MessageID       int64  `json:"message_id"`
	MessageThreadID int64  `json:"message_thread_id,omitempty"`
	IsTopicMessage  bool   `json:"is_topic_message,omitempty"`
	From            *User  `json:"from,omitempty"`
	Chat            Chat   `json:"chat"`
	Text            string `json:"text,omitempty"`

	Entities          []Entity `json:"entities,omitempty"`
	ReplyTo           *Message `json:"reply_to_message,omitempty"`
	MigrateToChatID   int64    `json:"migrate_to_chat_id,omitempty"`
	MigrateFromChatID int64    `json:"migrate_from_chat_id,omitempty"`

	// NewChatMembers and GroupChatCreated announce who was added to a group,
	// and a new group with its first members.
	NewChatMembers   []User `json:"new_chat_members,omitempty"`
	GroupChatCreated bool   `json:"group_chat_created,omitempty"`

	// Caption is the text of a message with a file.
	Caption         string   `json:"caption,omitempty"`
	CaptionEntities []Entity `json:"caption_entities,omitempty"`
	// Photo holds one photo in several sizes, the largest last.
	Photo     []File `json:"photo,omitempty"`
	Document  *File  `json:"document,omitempty"`
	Video     *File  `json:"video,omitempty"`
	VideoNote *File  `json:"video_note,omitempty"`
	Audio     *File  `json:"audio,omitempty"`
	Voice     *File  `json:"voice,omitempty"`
	// These only matter as things the bridge does not carry (unsupported).
	Sticker  json.RawMessage `json:"sticker,omitempty"`
	Location json.RawMessage `json:"location,omitempty"`
	Contact  json.RawMessage `json:"contact,omitempty"`
	Poll     json.RawMessage `json:"poll,omitempty"`
	Dice     json.RawMessage `json:"dice,omitempty"`
	// MediaGroupID joins the messages of an album; album holds the others
	// once merged (files.go).
	MediaGroupID string `json:"media_group_id,omitempty"`
	album        []Message
}

// ChatMember is a member's standing in a chat.
type ChatMember struct {
	Status          string `json:"status"`
	CanManageTopics bool   `json:"can_manage_topics,omitempty"`
}

// CallbackQuery is a press of an inline button.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data,omitempty"`
}

// Update is one incoming event.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message,omitempty"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

// Button is an inline keyboard button: it opens URL, or sends CallbackData
// back to the bot.
type Button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// Keyboard is an inline keyboard: rows of buttons.
type Keyboard struct {
	InlineKeyboard [][]Button `json:"inline_keyboard"`
}

// linksOnly reports whether every button opens a URL, so that the message
// works without them.
func (k *Keyboard) linksOnly() bool {
	for _, row := range k.InlineKeyboard {
		for _, b := range row {
			if b.URL == "" {
				return false
			}
		}
	}
	return true
}

// ForumTopic is a created topic.
type ForumTopic struct {
	MessageThreadID int64  `json:"message_thread_id"`
	Name            string `json:"name"`
}

// APIError is an error the Bot API returned.
type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// IsAPIError reports whether err is a Bot API error with one of codes.
func IsAPIError(err error, codes ...int) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, c := range codes {
		if apiErr.Code == c {
			return true
		}
	}
	return false
}

// Client calls the Bot API for one bot. Its errors never contain the token.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// NewClient returns a client for the bot with token; base "" means
// DefaultAPIBase.
func NewClient(base, token string, hc *http.Client) *Client {
	if base == "" {
		base = DefaultAPIBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 75 * time.Second}
	}
	// The token is in the URL path; never forward it to a redirect target.
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hc = &client
	return &Client{base: strings.TrimRight(base, "/"), token: token, http: hc}
}

// call posts params to method and decodes the result into out. A 429 is
// retried once after the delay Telegram asks for.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(ctx, method, "application/json", body, out)
}

// send is call for an encoded body.
func (c *Client) send(ctx context.Context, method, contentType string, body []byte, out any) error {
	for attempt := 0; ; attempt++ {
		err := c.post(ctx, method, contentType, body, out)
		var apiErr *APIError
		if attempt == 0 && errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests && apiErr.RetryAfter > 0 && apiErr.RetryAfter <= 60 {
			select {
			case <-time.After(time.Duration(apiErr.RetryAfter) * time.Second):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return err
	}
}

func (c *Client) post(ctx context.Context, method, contentType string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram %s: build request failed", method)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Transport errors can contain the URL, which carries the token.
		return fmt.Errorf("telegram %s: request failed", method)
	}
	defer resp.Body.Close()
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d with an unreadable body", method, resp.StatusCode)
	}
	if !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &APIError{Method: method, Code: code, Description: strings.ReplaceAll(env.Description, c.token, "[redacted]"), RetryAfter: env.Parameters.RetryAfter}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("telegram %s: invalid result", method)
	}
	return nil
}

// GetMe returns the bot itself; it also checks the token.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	err := c.call(ctx, "getMe", struct{}{}, &u)
	return u, err
}

func (c *Client) checkWebhook(ctx context.Context) error {
	var info struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, "getWebhookInfo", struct{}{}, &info); err != nil {
		return err
	}
	if info.URL != "" {
		return errors.New("this bot has a webhook; use a dedicated bot or remove its webhook first")
	}
	return nil
}

// GetUpdates long-polls for updates from offset.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]Update, error) {
	var ups []Update
	err := c.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": int(timeout / time.Second), "allowed_updates": []string{"message", "callback_query"},
	}, &ups)
	return ups, err
}

// SendMessage sends plain text to a chat, in topic when it is not 0, split
// into several messages when long. It returns the last message sent.
func (c *Client) SendMessage(ctx context.Context, chatID, topic int64, text string, kb *Keyboard) (Message, error) {
	sent, err := c.sendParts(ctx, chatID, topic, text, kb)
	if len(sent) == 0 {
		return Message{}, err
	}
	return sent[len(sent)-1], err
}

// sendParts is SendMessage returning every message sent.
func (c *Client) sendParts(ctx context.Context, chatID, topic int64, text string, kb *Keyboard) ([]Message, error) {
	parts := splitText(text, textLimit)
	sent := make([]Message, 0, len(parts))
	for i, part := range parts {
		params := map[string]any{"chat_id": chatID, "text": part, "link_preview_options": map[string]bool{"is_disabled": true}}
		if topic != 0 {
			params["message_thread_id"] = topic
		}
		if kb != nil && i == len(parts)-1 {
			params["reply_markup"] = kb
		}
		var msg Message
		err := c.call(ctx, "sendMessage", params, &msg)
		if _, hasKeyboard := params["reply_markup"]; hasKeyboard && kb.linksOnly() && IsAPIError(err, http.StatusBadRequest) {
			// Telegram refuses addresses it finds invalid; the text matters more.
			slog.Warn("telegram refused a message with a link button; sending it without", "chat_id", chatID, "topic_id", topic, "error", err)
			delete(params, "reply_markup")
			err = c.call(ctx, "sendMessage", params, &msg)
		}
		if err != nil {
			return sent, err
		}
		sent = append(sent, msg)
	}
	return sent, nil
}

// EditMessageText replaces a message's text and keyboard (nil removes it).
func (c *Client) EditMessageText(ctx context.Context, chatID, messageID int64, text string, kb *Keyboard) error {
	params := map[string]any{"chat_id": chatID, "message_id": messageID, "text": truncate(text, textLimit)}
	if kb != nil {
		params["reply_markup"] = kb
	}
	return c.call(ctx, "editMessageText", params, nil)
}

// EditMessageReplyMarkup replaces a message's keyboard (nil removes it).
func (c *Client) EditMessageReplyMarkup(ctx context.Context, chatID, messageID int64, kb *Keyboard) error {
	if kb == nil {
		kb = &Keyboard{InlineKeyboard: [][]Button{}}
	}
	return c.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": chatID, "message_id": messageID, "reply_markup": kb}, nil)
}

// GetChatMember returns a user's standing in a chat.
func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (ChatMember, error) {
	var m ChatMember
	err := c.call(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": userID}, &m)
	return m, err
}

// CreateForumTopic opens a topic in a forum group, or in a private chat with
// a bot that has topics enabled.
func (c *Client) CreateForumTopic(ctx context.Context, chatID int64, name string) (ForumTopic, error) {
	var t ForumTopic
	err := c.call(ctx, "createForumTopic", map[string]any{"chat_id": chatID, "name": truncate(name, topicNameLimit)}, &t)
	return t, err
}

// AnswerCallbackQuery acknowledges a button press, optionally with a toast.
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	params := map[string]any{"callback_query_id": id}
	if text != "" {
		params["text"] = text
	}
	return c.call(ctx, "answerCallbackQuery", params, nil)
}

// SetDashboardButton puts a button that opens url as a Mini App in a private
// chat, in place of the bot's menu button; url "" restores that one.
func (c *Client) SetDashboardButton(ctx context.Context, chatID int64, url string) error {
	button := map[string]any{"type": "default"}
	if url != "" {
		button = map[string]any{"type": "web_app", "text": "Dashboard", "web_app": map[string]string{"url": url}}
	}
	return c.call(ctx, "setChatMenuButton", map[string]any{"chat_id": chatID, "menu_button": button}, nil)
}

// splitText cuts text into parts of at most n runes, preferring line breaks.
func splitText(text string, n int) []string {
	var parts []string
	for utf8.RuneCountInString(text) > n {
		runes := []rune(text)
		cut := n
		for i := n; i > n/2; i-- {
			if runes[i-1] == '\n' {
				cut = i
				break
			}
		}
		parts = append(parts, strings.TrimRight(string(runes[:cut]), "\n"))
		text = string(runes[cut:])
	}
	return append(parts, text)
}

// truncate bounds s to n runes.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// topicName names a topic after the first line of text.
func topicName(text string) string {
	line := strings.TrimSpace(text)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		line = "Conversation"
	}
	return truncate(line, 60)
}
