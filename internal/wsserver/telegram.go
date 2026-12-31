package wsserver

import (
	"context"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/telegram"
)

func (c *connection) handleTelegramAdmin(m clientMessage) {
	reply := withCorr(map[string]any{"t": "telegram_admin"}, m.CorrID)
	if svc := c.server.opts.Telegram; svc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		result, err := svc.Admin(ctx, telegram.AdminRequest{
			Action: m.Action, Slug: m.Slug, BotToken: m.BotToken, Person: m.Person,
			ChatID: m.ChatID, Default: m.GroupDefault, Approvals: m.Approvals,
		})
		if err == nil {
			reply["bots"] = result.Bots
			if result.Invite != nil {
				reply["invite"] = result.Invite
			}
		} else {
			slog.Warn("telegram browser action failed", "paddler", m.Slug, "action", m.Action, "error", err)
			reply["error"] = err.Error()
		}
	} else {
		reply["error"] = "Telegram is unavailable on this host"
	}
	c.send(reply)
}
