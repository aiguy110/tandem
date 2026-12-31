package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// captionLimit is Telegram's cap on a caption, in UTF-16 units.
	captionLimit = 1024
	// maxPhotoBytes is Telegram's cap on a photo; larger images go as
	// documents.
	maxPhotoBytes = 10 << 20
	// uploadTimeout bounds one upload.
	uploadTimeout = 5 * time.Minute
	// fileChannelPrefix starts the channel name kept with a message that was
	// sent with its file. deliverLoop skips it like any channel's but its own.
	fileChannelPrefix = "telegram-file:"
)

// SendFile sends one file from a paddler to the person it is for, in the topic
// of its thread: in the group the thread started in, else in the person's
// private chat. A file one of them refuses is an error and never goes to the
// other. It returns the channel to record the message under.
func (m *Manager) SendFile(ctx context.Context, p messaging.FilePush) (string, error) {
	log := slog.With("paddler", p.Slug, "person", p.Handle, "thread_id", p.ThreadID, "file_bytes", len(p.File.Data), "mime_type", p.File.MIMEType)
	unavailable := func(format string, args ...any) error {
		return &messaging.Rejection{Code: messaging.ErrRecipientUnavailable, Message: fmt.Sprintf(format, args...)}
	}
	if n := len(utf16.Encode([]rune(p.Caption))); n > captionLimit {
		return "", &messaging.Rejection{Code: messaging.ErrInvalid, Message: fmt.Sprintf("the text of a message with a file is its caption, at most %d characters; this one has %d. Send the long text as a message of its own", captionLimit, n)}
	}
	b, err := m.opts.Store.TelegramBot(p.Slug)
	if err != nil {
		return "", fmt.Errorf("telegram bot lookup: %w", err)
	}
	if b == nil {
		return "", unavailable("files reach people through Telegram, and paddler %s has no Telegram bot", p.Slug)
	}
	log = log.With("bot", b.Username)
	l, err := m.opts.Store.TelegramLinkByHandle(p.Slug, p.Handle)
	if err != nil {
		return "", fmt.Errorf("telegram link lookup: %w", err)
	}
	if l == nil {
		return "", unavailable("%s is not linked to paddler %s's Telegram bot", p.Handle, p.Slug)
	}
	if ok, err := m.mayReach(p.Handle, p.Slug); err != nil {
		return "", fmt.Errorf("paddler grant lookup: %w", err)
	} else if !ok {
		return "", unavailable("%s no longer has access to paddler %s", p.Handle, p.Slug)
	}
	group, err := m.opts.Store.TelegramGroupTopicForThread(p.Slug, p.ThreadID)
	if err != nil {
		return "", fmt.Errorf("telegram group topic lookup: %w", err)
	}
	c := m.client(*b)
	var chatID, topic int64
	var kb *Keyboard
	if group != nil {
		chatID, topic = group.ChatID, group.TopicID
		log = log.With("group_chat_id", chatID)
	} else {
		chatID = l.ChatID
		log = log.With("chat_id", chatID)
		if topic, err = m.privateTopic(ctx, c, *b, *l, p.ThreadID, p.Caption, log); err != nil {
			return "", fmt.Errorf("telegram topic lookup: %w", err)
		}
		if p.Handle == messaging.OwnerHandle {
			kb = m.sessionLink(p.SessionID)
		}
	}
	if err := sendFile(ctx, c, chatID, topic, p.Caption, p.File, kb, log); err != nil {
		var apiErr *APIError
		switch {
		case group != nil && errors.As(err, &apiErr):
			return "", unavailable("the file was not delivered: Telegram refused it in this thread's group (%d %s). To send it to %s's private chat instead, omit threadId", apiErr.Code, apiErr.Description, p.Handle)
		case IsAPIError(err, http.StatusForbidden):
			return "", unavailable("the file was not delivered: %s has blocked the bot or left the chat", p.Handle)
		case errors.As(err, &apiErr):
			return "", unavailable("the file was not delivered: Telegram refused it (%d %s)", apiErr.Code, apiErr.Description)
		}
		return "", unavailable("the upload to Telegram broke off (%v), so the file may or may not have arrived; ask %s before sending it again", err, p.Handle)
	}
	log.Info("telegram file delivered", "topic_id", topic, "session_id", p.SessionID)
	return fileChannelPrefix + p.Slug, nil
}

// sendFile sends a file to one chat. An image is shown as a photo when
// Telegram takes it as one. What Telegram refuses it did not deliver, so each
// refusal is followed by a plainer attempt, always in the same chat.
func sendFile(ctx context.Context, c *Client, chatID, topic int64, caption string, f messaging.File, kb *Keyboard, log *slog.Logger) error {
	type attempt struct {
		method, field string
		topic         int64
		kb            *Keyboard
	}
	var attempts []attempt
	switch f.MIMEType {
	case "image/jpeg", "image/png", "image/webp":
		if len(f.Data) <= maxPhotoBytes {
			attempts = append(attempts, attempt{"sendPhoto", "photo", topic, kb})
		}
	}
	attempts = append(attempts, attempt{"sendDocument", "document", topic, kb})
	if topic != 0 || kb != nil {
		// The topic may have been deleted, or the button's address refused.
		attempts = append(attempts, attempt{"sendDocument", "document", 0, nil})
	}
	var err error
	for _, a := range attempts {
		if err = c.upload(ctx, a.method, a.field, chatID, a.topic, caption, f, a.kb); !IsAPIError(err, http.StatusBadRequest) {
			return err
		}
		log.Warn("telegram refused a file", "method", a.method, "topic_id", a.topic, "error", err)
	}
	return err
}

// upload posts a file to method in its form field.
func (c *Client) upload(ctx context.Context, method, field string, chatID, topic int64, caption string, f messaging.File, kb *Keyboard) error {
	var body bytes.Buffer
	body.Grow(len(f.Data) + 4<<10)
	w := multipart.NewWriter(&body)
	fields := [][2]string{{"chat_id", strconv.FormatInt(chatID, 10)}, {"caption", caption}}
	if topic != 0 {
		fields = append(fields, [2]string{"message_thread_id", strconv.FormatInt(topic, 10)})
	}
	if kb != nil {
		markup, err := json.Marshal(kb)
		if err != nil {
			return err
		}
		fields = append(fields, [2]string{"reply_markup", string(markup)})
	}
	for _, kv := range fields {
		if err := w.WriteField(kv[0], kv[1]); err != nil {
			return err
		}
	}
	part, err := w.CreateFormFile(field, strings.ToValidUTF8(f.Name, "_"))
	if err != nil {
		return err
	}
	if _, err := part.Write(f.Data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	hc := *c.http
	hc.Timeout = uploadTimeout
	up := *c
	up.http = &hc
	return up.send(ctx, method, w.FormDataContentType(), body.Bytes(), nil)
}

// privateTopic finds the topic of a thread in a person's private chat,
// opening one named after text when it has none. It is 0 for the main chat.
func (m *Manager) privateTopic(ctx context.Context, c *Client, b store.TelegramBot, l store.TelegramLink, threadID, text string, log *slog.Logger) (int64, error) {
	if !b.Topics {
		if threadID != "" {
			// Without topics the chat continues the paddler's latest thread.
			if err := m.opts.Store.PutTelegramTopic(store.TelegramTopic{Paddler: b.Paddler, ChatID: l.ChatID, ThreadID: threadID}); err != nil {
				log.Error("telegram chat thread map failed", "error", err)
			}
		}
		return 0, nil
	}
	if threadID != "" {
		t, err := m.opts.Store.TelegramTopicForThread(b.Paddler, l.ChatID, threadID)
		if err != nil {
			return 0, err
		}
		if t != nil && t.TopicID != 0 {
			return t.TopicID, nil
		}
	}
	t, err := c.CreateForumTopic(ctx, l.ChatID, topicName(text))
	if err != nil {
		log.Warn("telegram topic creation failed; sending to the main chat", "error", err)
		return 0, nil
	}
	if err := m.opts.Store.PutTelegramTopic(store.TelegramTopic{Paddler: b.Paddler, ChatID: l.ChatID, TopicID: t.MessageThreadID, ThreadID: threadID}); err != nil {
		log.Error("telegram topic map failed", "topic_id", t.MessageThreadID, "error", err)
	}
	return t.MessageThreadID, nil
}
