package telegram

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// A linked person's private chat gets a Dashboard button, beside the message
// field, that opens the paddler's pinned dashboard as a Mini App
// (docs/channels.md, "Dashboards"). It is there while the paddler has a
// dashboard the person may open. The button grants nothing: the dashboard
// listener checks everyone who opens the page.

const (
	menuCallTimeout = 10 * time.Second
	// menuRetryWait and menuRefusedWait are how long to leave a button alone
	// after a failure, and after Telegram refused it (a blocked bot).
	menuRetryWait   = 5 * time.Minute
	menuRefusedWait = time.Hour
)

// menuButton is a button wanted in one chat; URL "" means none. LinkedAt
// makes linking again retry at once.
type menuButton struct {
	store.TelegramMenuButton
	LinkedAt int64
}

// DashboardChanged schedules an update of the Dashboard buttons without
// blocking: a pin or someone's access may have changed.
func (m *Manager) DashboardChanged() {
	select {
	case m.menuWake <- struct{}{}:
	default:
	}
}

// dashboardURL is where the listener serves a paddler's pinned dashboard, or
// "" if it has none or this host does not publish dashboards.
func (m *Manager) dashboardURL(slug string) (string, error) {
	if m.opts.DashboardURL == "" {
		return "", nil
	}
	p, err := m.opts.Store.Paddler(slug)
	if err != nil {
		return "", err
	}
	if p == nil || p.Status == "archived" || p.DashboardArtifactID == "" {
		return "", nil
	}
	return m.opts.DashboardURL + "/d/" + slug, nil
}

// wantedMenuButtons returns the button for every linked private chat of a
// connected bot.
func (m *Manager) wantedMenuButtons(bots map[int64]store.TelegramBot) (map[store.TelegramChat]menuButton, error) {
	links, err := m.opts.Store.TelegramLinks("")
	if err != nil {
		return nil, err
	}
	byPaddler := map[string][]store.TelegramLink{}
	for _, l := range links {
		byPaddler[l.Paddler] = append(byPaddler[l.Paddler], l)
	}
	want := map[store.TelegramChat]menuButton{}
	for _, b := range bots {
		if len(byPaddler[b.Paddler]) == 0 {
			continue
		}
		url, err := m.dashboardURL(b.Paddler)
		if err != nil {
			return nil, err
		}
		if url == "" {
			continue
		}
		levels, err := m.opts.Store.DashboardLevels(b.Paddler)
		if err != nil {
			return nil, err
		}
		for _, l := range byPaddler[b.Paddler] {
			if l.Handle != messaging.OwnerHandle && levels[l.Handle] == "" {
				continue
			}
			chat := store.TelegramChat{BotID: b.BotID, ChatID: l.ChatID}
			want[chat] = menuButton{store.TelegramMenuButton{TelegramChat: chat, URL: url}, l.LinkedAt}
		}
	}
	return want, nil
}

// syncMenus makes the Dashboard buttons in Telegram match the store.
func (m *Manager) syncMenus(ctx context.Context) {
	m.menuMu.Lock()
	defer m.menuMu.Unlock()
	list, err := m.opts.Store.TelegramBots()
	if err != nil {
		slog.Error("telegram dashboard buttons: bots load failed", "error", err)
		return
	}
	bots := make(map[int64]store.TelegramBot, len(list))
	for _, b := range list {
		bots[b.BotID] = b
	}
	shown, err := m.opts.Store.TelegramMenuButtons()
	if err != nil {
		slog.Error("telegram dashboard buttons load failed", "error", err)
		return
	}
	want, err := m.wantedMenuButtons(bots)
	if err != nil {
		slog.Error("telegram dashboard buttons: access load failed", "error", err)
		return
	}
	for _, s := range shown {
		w, ok := want[s.TelegramChat]
		switch {
		case ok && w.URL == s.URL:
			delete(want, s.TelegramChat)
		case !ok:
			want[s.TelegramChat] = menuButton{TelegramMenuButton: store.TelegramMenuButton{TelegramChat: s.TelegramChat}}
		}
	}
	now := time.Now()
	for _, w := range want {
		b, connected := bots[w.BotID]
		if !connected || now.Before(m.menuRetry[w]) {
			// A bot that is gone is caught up if it is connected again.
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if err := m.setMenuButton(ctx, b, w.TelegramMenuButton); err != nil {
			wait := menuRetryWait
			if IsAPIError(err, http.StatusBadRequest, http.StatusForbidden) {
				wait = menuRefusedWait
			}
			m.menuRetry[w] = now.Add(wait)
			continue
		}
		delete(m.menuRetry, w)
	}
}

// setMenuButton shows or removes one chat's button and records it.
func (m *Manager) setMenuButton(ctx context.Context, b store.TelegramBot, w store.TelegramMenuButton) error {
	log := slog.With("paddler", b.Paddler, "bot", b.Username, "chat_id", w.ChatID, "url", w.URL)
	ctx, cancel := context.WithTimeout(ctx, menuCallTimeout)
	defer cancel()
	if err := m.client(b).SetDashboardButton(ctx, w.ChatID, w.URL); err != nil {
		log.Warn("telegram dashboard button change failed", "error", err)
		return err
	}
	if err := m.opts.Store.PutTelegramMenuButton(w); err != nil {
		log.Error("telegram dashboard button save failed", "error", err)
		return err
	}
	log.Info("telegram dashboard button changed", "shown", w.URL != "")
	return nil
}

// removeMenuButtons takes down a bot's buttons before its token is forgotten.
// The caller holds menuMu. It gives up at the first failure: a leftover button
// opens a page that refuses everyone.
func (m *Manager) removeMenuButtons(ctx context.Context, b store.TelegramBot) {
	shown, err := m.opts.Store.TelegramMenuButtons()
	if err != nil {
		slog.Error("telegram dashboard buttons load failed", "paddler", b.Paddler, "error", err)
		return
	}
	for _, s := range shown {
		if s.BotID == b.BotID && m.setMenuButton(ctx, b, store.TelegramMenuButton{TelegramChat: s.TelegramChat}) != nil {
			return
		}
	}
}
