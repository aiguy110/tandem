package telegram

import (
	"context"
	"log/slog"

	"github.com/aiguy110/tandem/internal/store"
)

// Telegram allows Mini App buttons only in private chats, so in a group the
// dashboard opens through a link to the bot's Main Mini App, which the user
// sets up once in BotFather (docs/channels.md, "Dashboards"). The link grants
// nothing: the dashboard listener checks everyone who opens it.

// States of GroupDashboard.
const (
	groupDashboardReady   = "ready"
	groupDashboardSetup   = "setup"   // no Main Mini App in BotFather yet
	groupDashboardUnknown = "unknown" // Telegram could not be asked
)

// GroupDashboard is how a paddler's dashboard opens from groups.
type GroupDashboard struct {
	State string `json:"state" ts:"'ready' | 'setup' | 'unknown'"`
	// Link opens the dashboard once State is ready.
	Link string `json:"link"`
	// AppURL is the address BotFather asks for.
	AppURL string `json:"appUrl"`
}

// groupDashboard returns nil if the paddler has no dashboard to open.
func (m *Manager) groupDashboard(ctx context.Context, b store.TelegramBot) (*GroupDashboard, error) {
	url, err := m.dashboardURL(b.Paddler)
	if err != nil || url == "" {
		return nil, err
	}
	d := &GroupDashboard{State: groupDashboardSetup, Link: "https://t.me/" + b.Username + "?startapp", AppURL: url}
	ctx, cancel := context.WithTimeout(ctx, menuCallTimeout)
	defer cancel()
	me, err := m.client(b).GetMe(ctx)
	switch {
	case err != nil:
		slog.Warn("telegram Mini App check failed", "paddler", b.Paddler, "bot", b.Username, "error", err)
		d.State = groupDashboardUnknown
	case me.HasMainWebApp:
		d.State = groupDashboardReady
	}
	return d, nil
}

func (d *GroupDashboard) keyboard() *Keyboard {
	return &Keyboard{InlineKeyboard: [][]Button{{{Text: "Dashboard", URL: d.Link}}}}
}

// sendGroupDashboard answers /dashboard in a group.
func (m *Manager) sendGroupDashboard(ctx context.Context, b store.TelegramBot, reply func(string, *Keyboard), log *slog.Logger) {
	d, err := m.groupDashboard(ctx, b)
	if err != nil {
		log.Error("telegram group dashboard lookup failed", "error", err)
		reply("Tandem could not look up the dashboard. Try again later.", nil)
		return
	}
	if d == nil {
		log.Info("telegram group dashboard requested", "state", "none")
		reply(b.Paddler+" has no dashboard to open here.", nil)
		return
	}
	log.Info("telegram group dashboard requested", "state", d.State)
	switch d.State {
	case groupDashboardReady:
		reply(b.Paddler+"'s dashboard. It opens only for people who were given access.", d.keyboard())
	case groupDashboardSetup:
		reply("The dashboard can't open from groups yet. The owner can set that up under Telegram in Tandem's paddler details.", nil)
	default:
		reply("Telegram could not be asked about the dashboard. Try again later.", nil)
	}
}

// addGroupDashboards fills in how the dashboards of bots in groups open there.
func (m *Manager) addGroupDashboards(ctx context.Context, bots []BotStatus) error {
	for i := range bots {
		if len(bots[i].Groups) == 0 {
			continue
		}
		b, err := m.opts.Store.TelegramBot(bots[i].Paddler)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		if bots[i].GroupDashboard, err = m.groupDashboard(ctx, *b); err != nil {
			return err
		}
	}
	return nil
}
