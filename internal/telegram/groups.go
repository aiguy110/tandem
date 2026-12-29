package telegram

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/aiguy110/tandem/internal/store"
)

// A bot serves the groups the owner authorized with a group invite, and in
// them hears only people linked to it. A topic belongs to one paddler. In
// the main chat, and in topics no bot owns, a message goes to the bot it
// mentions or replies to, else to the group's default paddler.

// groupNote tells the paddler that its answer has an audience. It must not
// carry anything members who are not linked control, such as the title.
const groupNote = "[Written in a Telegram group. Everyone in the group sees your replies on this thread, so answer once, not once per person.]\n\n"

// groupRepeatWindow is how long the same text on a thread counts as one
// answer addressed to several people.
const groupRepeatWindow = 2 * time.Minute

type groupSend struct {
	person string
	at     time.Time
}

func isGroup(c Chat) bool { return c.Type == "group" || c.Type == "supergroup" }

func (m *Manager) handleGroup(ctx context.Context, c *Client, b store.TelegramBot, msg Message, log *slog.Logger) {
	topic := int64(0)
	if msg.IsTopicMessage {
		topic = msg.MessageThreadID
	}
	replyWith := func(text string, kb *Keyboard) {
		if _, err := c.SendMessage(ctx, msg.Chat.ID, topic, text, kb); err != nil {
			log.Warn("telegram reply failed", "error", err)
		}
	}
	reply := func(text string) { replyWith(text, nil) }
	link, err := m.opts.Store.TelegramLinkByUser(b.Paddler, msg.From.ID)
	if err != nil {
		log.Error("telegram link lookup failed", "error", err)
		return
	}
	reach := false
	if link != nil {
		log = log.With("person", link.Handle)
		if reach, err = m.mayReach(link.Handle, b.Paddler); err != nil {
			log.Error("telegram paddler grant lookup failed", "error", err)
			return
		}
	}
	code, start := startCommand(msg.Text, b.Username)
	if start && code != "" {
		if !reach {
			log.Info("telegram group invite refused", "reason", "sender is not linked")
			reply("Open your own invite to @" + b.Username + " first, then add me to the group with a group invite.")
			return
		}
		m.redeemGroup(ctx, c, b, msg, code, replyWith, log)
		return
	}
	group, err := m.opts.Store.TelegramGroup(b.Paddler, msg.Chat.ID)
	if err != nil {
		log.Error("telegram group lookup failed", "error", err)
		return
	}
	if group == nil {
		us, _ := addressed(msg, b)
		added := joined(msg, b)
		explain := reach && (us || start || added)
		log.Info("telegram message in a group that is not authorized ignored", "addressed", us, "bot_added", added, "explained", explain)
		if explain {
			reply(unauthorizedGroupText(b, added))
		}
		return
	}
	if msg.Chat.Title != "" && msg.Chat.Title != group.Title {
		if err := m.opts.Store.SetTelegramGroupTitle(b.Paddler, msg.Chat.ID, msg.Chat.Title); err != nil {
			log.Warn("telegram group title update failed", "error", err)
		}
	}
	if !reach {
		log.Info("telegram group message ignored; sender is not linked or has no grant")
		return
	}
	if start {
		reply(fmt.Sprintf("You are linked as %s. Mention @%s to start a conversation with %s here.", link.Handle, b.Username, b.Paddler))
		return
	}
	_, named, dashboard := command(msg.Text, b.Username, "/dashboard")
	if dashboard && named {
		m.sendGroupDashboard(ctx, b, replyWith, log)
		return
	}
	owned := false
	if topic != 0 {
		owner, err := m.opts.Store.TelegramGroupTopicOwner(msg.Chat.ID, topic)
		if err != nil {
			log.Error("telegram topic owner lookup failed", "error", err)
			return
		}
		if owner != "" && owner != b.Paddler {
			log.Debug("telegram group message is in another paddler's topic", "owner", owner)
			return
		}
		owned = owner != ""
	}
	us, other := addressed(msg, b)
	if !owned && !us && (other || !group.Default) {
		log.Debug("telegram group message is not for this bot", "for_other_bot", other)
		return
	}
	if dashboard {
		m.sendGroupDashboard(ctx, b, replyWith, log)
		return
	}
	text := stripMention(msg.Text, b.Username)
	attached := msg.files()
	if text == "" && len(attached) == 0 {
		// A bare mention has text; Telegram's notices do not.
		if msg.Text != "" || msg.unsupported() {
			reply("Only text and files reach " + b.Paddler + ".")
		}
		return
	}
	files, problem := download(ctx, c, attached, log)
	if problem != "" {
		reply(problem)
		return
	}
	m.forward(ctx, c, b, *link, place{chatID: msg.Chat.ID, topic: topic, topics: msg.Chat.IsForum, author: msg.From.shortName()}, text, files, log)
}

// joined reports whether msg announces that the bot is now in the group.
func joined(msg Message, b store.TelegramBot) bool {
	return msg.GroupChatCreated || slices.ContainsFunc(msg.NewChatMembers, func(u User) bool { return u.ID == b.BotID })
}

// unauthorizedGroupText says how to authorize a group. A group invite's link
// adds the bot before it sends the code, so added allows for a code to come.
func unauthorizedGroupText(b store.TelegramBot, added bool) string {
	text := "This group is not authorized for " + b.Paddler + " yet, so I ignore messages here."
	if added {
		text += " If you just used a group invite, I should confirm in a moment. If I don't:"
	} else {
		text += " To authorize it:"
	}
	return text + fmt.Sprintf("\n\n1. In Tandem, the owner opens Paddler Details → Telegram for %s and chooses Create group invite."+
		"\n2. Copy the /start@%s command shown there and send it in this group, from an account linked to me.", b.Paddler, b.Username)
}

// redeemGroup authorizes the group a linked person used a group invite in.
func (m *Manager) redeemGroup(ctx context.Context, c *Client, b store.TelegramBot, msg Message, code string, reply func(string, *Keyboard), log *slog.Logger) {
	err := m.opts.Store.RedeemTelegramGroupInvite(hashCode(code), b.Paddler, msg.Chat.ID, msg.Chat.Title)
	if errors.Is(err, store.ErrTelegramInvite) {
		log.Info("telegram group invite refused", "reason", "unknown, used or expired")
		reply("This group invite is unknown, used or expired. Ask for a new one.", nil)
		return
	}
	if err != nil {
		log.Error("telegram group invite redemption failed", "error", err)
		reply("Linking this group failed. Try again later.", nil)
		return
	}
	text := fmt.Sprintf("%s is in this group. Mention @%s to start a conversation. I only hear people linked to me; everyone in the group sees the replies.", b.Paddler, b.Username)
	if !msg.Chat.IsForum {
		text += "\n\nTurn on Topics in the group's settings to give each conversation its own topic."
	}
	member, err := c.GetChatMember(ctx, msg.Chat.ID, b.BotID)
	if err != nil {
		log.Warn("telegram bot rights check failed", "error", err)
	} else if member.Status != "administrator" || !member.CanManageTopics {
		text += "\n\nMake me an admin who can manage topics. Until then I may see only commands and replies to me, not mentions, and can't open topics."
	}
	log.Info("telegram group authorized", "forum", msg.Chat.IsForum, "bot_status", member.Status, "can_manage_topics", member.CanManageTopics)
	var kb *Keyboard
	if d, err := m.groupDashboard(ctx, b); err != nil {
		log.Warn("telegram group dashboard lookup failed", "error", err)
	} else if d != nil && d.State == groupDashboardReady {
		text += fmt.Sprintf("\n\nSend /dashboard@%s for a link to the dashboard.", b.Username)
		kb = d.keyboard()
	}
	reply(text, kb)
}

// migrateGroup follows a group that got a new chat ID. Telegram announces it
// in both the old and the new chat.
func (m *Manager) migrateGroup(b store.TelegramBot, msg Message, log *slog.Logger) bool {
	from, to := msg.Chat.ID, msg.MigrateToChatID
	if msg.MigrateFromChatID != 0 {
		from, to = msg.MigrateFromChatID, msg.Chat.ID
	}
	if to == 0 || from == to {
		return false
	}
	moved, err := m.opts.Store.MigrateTelegramGroup(b.Paddler, from, to)
	if err != nil {
		log.Error("telegram group migration failed", "from_chat_id", from, "to_chat_id", to, "error", err)
	} else if moved {
		log.Info("telegram group migrated", "from_chat_id", from, "to_chat_id", to)
	}
	return true
}

// deliverGroup sends a message to the group topic its thread started in. It
// reports false when the thread is not a group's, or Telegram refused the
// message there, and it should go to the person's private chat.
func (m *Manager) deliverGroup(ctx context.Context, c *Client, b store.TelegramBot, person, threadID, body string, log *slog.Logger) (bool, error) {
	if threadID == "" {
		return false, nil
	}
	t, err := m.opts.Store.TelegramGroupTopicForThread(b.Paddler, threadID)
	if err != nil || t == nil {
		return false, err
	}
	log = log.With("group_chat_id", t.ChatID, "topic_id", t.TopicID)
	key := sha256.Sum256([]byte(b.Paddler + "\x00" + threadID + "\x00" + body))
	// Each person's reader delivers on its own. Sending under the lock makes
	// a text addressed to several of them appear once.
	m.groupMu.Lock()
	defer m.groupMu.Unlock()
	now := time.Now()
	for k, s := range m.groupSent {
		if now.Sub(s.at) > groupRepeatWindow {
			delete(m.groupSent, k)
		}
	}
	if s, ok := m.groupSent[key]; ok && s.person != person {
		log.Info("telegram group message already shown for another person", "first_person", s.person)
		return true, nil
	}
	if err := sendInTopic(ctx, c, t.ChatID, t.TopicID, body, nil, log); err != nil {
		if IsAPIError(err, http.StatusBadRequest, http.StatusForbidden) {
			log.Warn("telegram group refused a message; using the private chat", "error", err)
			return false, nil
		}
		return false, err
	}
	m.groupSent[key] = groupSend{person: person, at: now}
	log.Info("telegram message delivered to group")
	return true, nil
}

// startCommand parses "/start", "/start CODE" and their "/start@bot" forms.
func startCommand(text, username string) (code string, ok bool) {
	code, _, ok = command(text, username, "/start")
	return code, ok
}

// command parses "NAME ARGS" and "NAME@bot ARGS". named reports the second
// form; one that names another bot is not ok.
func command(text, username, name string) (args string, named, ok bool) {
	cmd, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	got, bot, named := strings.Cut(cmd, "@")
	if got != name || named && !strings.EqualFold(bot, username) {
		return "", false, false
	}
	return strings.TrimSpace(rest), named, true
}

// addressed reports whether a message mentions this bot or replies to it,
// or else does so to another bot. Mentions win over the reply.
func addressed(msg Message, b store.TelegramBot) (us, other bool) {
	var units []uint16
	for _, e := range msg.Entities {
		switch e.Type {
		case "mention", "bot_command":
			// Offsets count UTF-16 units.
			if units == nil {
				units = utf16.Encode([]rune(msg.Text))
			}
			if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > len(units) {
				continue
			}
			_, name, ok := strings.Cut(string(utf16.Decode(units[e.Offset:e.Offset+e.Length])), "@")
			switch {
			case !ok:
			case strings.EqualFold(name, b.Username):
				us = true
			case strings.HasSuffix(strings.ToLower(name), "bot"):
				other = true // Telegram requires the suffix of bot usernames.
			}
		case "text_mention":
			if e.User != nil && e.User.IsBot {
				us = us || e.User.ID == b.BotID
				other = other || e.User.ID != b.BotID
			}
		}
	}
	if us || other {
		return us, other && !us
	}
	if r := msg.ReplyTo; r != nil && r.From != nil && r.From.IsBot {
		return r.From.ID == b.BotID, r.From.ID != b.BotID
	}
	return false, false
}

// stripMention drops a leading "@bot", which only addresses the message.
func stripMention(text, username string) string {
	text = strings.TrimSpace(text)
	at := "@" + username
	if len(text) < len(at) || !strings.EqualFold(text[:len(at)], at) {
		return text
	}
	rest := text[len(at):]
	if trimmed := strings.TrimLeft(rest, " \t\n,:"); trimmed != rest || rest == "" {
		return trimmed
	}
	return text // a longer username
}
