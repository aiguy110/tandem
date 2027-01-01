package wsserver

import (
	"context"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/telegram"
)

var telegramCommands = commands{
	"telegram_admin": {run: (*connection).handleTelegramAdmin, background: true, logReceipt: true},
}

type telegramFields struct {
	BotToken string `json:"botToken,omitempty"`
	// ChatID and GroupDefault are telegram_admin's group and default choice.
	ChatID       int64 `json:"chatId,omitempty"`
	GroupDefault bool  `json:"groupDefault,omitempty"`
	// Approvals is telegram_admin's choice to send approvals to Telegram.
	Approvals bool `json:"approvals,omitempty"`
}

//wire:command telegram_admin
type telegramAdminCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'status' | 'disconnect' | 'invite_group' | 'unlink_group' | 'default_group' | 'approvals' | 'connect' | 'invite' | 'unlink'"`
	// ChatID is for unlink_group and default_group.
	ChatID       int64 `json:"chatId,omitempty"`
	GroupDefault bool  `json:"groupDefault,omitempty"`
	Approvals    bool  `json:"approvals,omitempty"`
	// BotToken is for connect.
	BotToken string `json:"botToken,omitempty"`
	// Person is for invite and unlink.
	Person string `json:"person,omitempty"`
	hostCommand
}

func (c *connection) handleTelegramAdmin(m clientMessage) {
	out := telegramAdminMessage{reply: replyTo(m)}
	if svc := c.server.opts.Telegram; svc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		result, err := svc.Admin(ctx, telegram.AdminRequest{
			Action: m.Action, Slug: m.Slug, BotToken: m.BotToken, Person: m.Person,
			ChatID: m.ChatID, Default: m.GroupDefault, Approvals: m.Approvals,
		})
		if err == nil {
			out.AdminResult = &result
		} else {
			slog.Warn("telegram browser action failed", "paddler", m.Slug, "action", m.Action, "error", err)
			out.Error = err.Error()
		}
	} else {
		out.Error = "Telegram is unavailable on this host"
	}
	c.send(out)
}
