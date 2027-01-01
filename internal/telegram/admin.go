package telegram

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

const Path = "/internal/telegram"

var tokenPattern = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{1,128}$`)

//ts:name TelegramBotStatus
type BotStatus struct {
	Paddler  string       `json:"paddler"`
	Username string       `json:"username"`
	Topics   bool         `json:"topics"`
	Links    []LinkStatus `json:"links" ts:"nonnull"`
	// Approvals: permission requests and forms go to the owner's chat. Older
	// hosts omit it.
	Approvals bool `json:"approvals" ts:"optional"`
	// Groups are the group chats the bot serves. Older hosts omit them.
	Groups []GroupStatus `json:"groups" ts:"nonnull,optional"`
	// GroupDashboard is set when the bot serves a group and has a dashboard.
	GroupDashboard *GroupDashboard `json:"groupDashboard,omitempty"`
}

//ts:name TelegramGroupStatus
type GroupStatus struct {
	ChatID int64  `json:"chatId"`
	Title  string `json:"title"`
	// Default: main-chat messages that address no bot go to this paddler.
	Default bool `json:"default"`
}

//ts:name TelegramLinkStatus
type LinkStatus struct {
	Person       string `json:"person"`
	TelegramName string `json:"telegramName"`
}

//ts:name TelegramInvite
type Invite struct {
	Link string `json:"link"`
	// Command does the same as a group invite's link when sent in the group.
	// Telegram may not send it for a bot that is already a member.
	Command   string    `json:"command,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (m *Manager) Status(slug string) ([]BotStatus, error) {
	bots, err := m.opts.Store.TelegramBots()
	if err != nil {
		return nil, err
	}
	links, err := m.opts.Store.TelegramLinks(slug)
	if err != nil {
		return nil, err
	}
	groups, err := m.opts.Store.TelegramGroups(slug)
	if err != nil {
		return nil, err
	}
	out := make([]BotStatus, 0, len(bots))
	for _, b := range bots {
		if slug != "" && slug != b.Paddler {
			continue
		}
		status := BotStatus{Paddler: b.Paddler, Username: b.Username, Topics: b.Topics, Approvals: b.Approvals, Links: []LinkStatus{}, Groups: []GroupStatus{}}
		for _, l := range links {
			if l.Paddler == b.Paddler {
				status.Links = append(status.Links, LinkStatus{Person: l.Handle, TelegramName: l.TgName})
			}
		}
		for _, g := range groups {
			if g.Paddler == b.Paddler {
				status.Groups = append(status.Groups, GroupStatus{ChatID: g.ChatID, Title: g.Title, Default: g.Default})
			}
		}
		out = append(out, status)
	}
	return out, nil
}

func (m *Manager) Connect(ctx context.Context, slug, token string) error {
	p, err := m.opts.Store.Paddler(slug)
	if err != nil {
		return err
	}
	if p == nil || p.Status == "archived" {
		return errors.New("paddler is not registered or is archived")
	}
	token = strings.TrimSpace(token)
	if !tokenPattern.MatchString(token) {
		return errors.New("invalid BotFather token format")
	}
	c := m.client(store.TelegramBot{Token: token})
	u, err := c.GetMe(ctx)
	if err != nil {
		return err
	}
	if !u.IsBot || u.ID == 0 || u.Username == "" {
		return errors.New("Telegram did not identify a bot with a username")
	}
	bots, err := m.opts.Store.TelegramBots()
	if err != nil {
		return err
	}
	for _, b := range bots {
		if b.BotID == u.ID && b.Paddler != slug {
			return errors.New("this bot is already connected to another paddler")
		}
	}
	// Do not delete somebody else's webhook. A bot dedicated to Tandem must
	// not have one configured.
	if err := c.checkWebhook(ctx); err != nil {
		return err
	}
	m.menuMu.Lock()
	defer m.menuMu.Unlock()
	for _, b := range bots {
		if b.Paddler == slug && b.BotID != u.ID {
			m.removeMenuButtons(ctx, b)
		}
	}
	if err := m.opts.Store.PutTelegramBot(store.TelegramBot{Paddler: slug, Token: token, BotID: u.ID, Username: u.Username, Topics: u.HasTopicsEnabled}); err != nil {
		return err
	}
	m.Kick()
	slog.Info("telegram bot connected", "paddler", slug, "bot", u.Username, "bot_id", u.ID, "topics", u.HasTopicsEnabled)
	return nil
}

func (m *Manager) disconnect(ctx context.Context, slug string) error {
	m.menuMu.Lock()
	defer m.menuMu.Unlock()
	b, err := m.opts.Store.TelegramBot(slug)
	if err != nil || b == nil {
		return err
	}
	m.removeMenuButtons(ctx, *b)
	if _, err := m.opts.Store.DeleteTelegramBot(slug); err != nil {
		return err
	}
	m.Kick()
	slog.Info("telegram bot disconnected", "paddler", slug)
	return nil
}

func (m *Manager) Invite(slug, person string) (Invite, error) {
	if person == "" {
		person = messaging.OwnerHandle
	}
	b, err := m.opts.Store.TelegramBot(slug)
	if err != nil {
		return Invite{}, err
	}
	if b == nil {
		return Invite{}, errors.New("paddler has no connected Telegram bot")
	}
	ok, err := m.mayReach(person, slug)
	if err != nil {
		return Invite{}, err
	}
	if !ok {
		return Invite{}, errors.New("person does not have a grant for this paddler")
	}
	code, expires, err := newInviteCode()
	if err != nil {
		return Invite{}, err
	}
	if err := m.opts.Store.AddTelegramInvite(hashCode(code), slug, person, expires.UnixMilli()); err != nil {
		return Invite{}, err
	}
	slog.Info("telegram invite created", "paddler", slug, "person", person, "expires_at", expires)
	return Invite{Link: "https://t.me/" + b.Username + "?start=" + code, ExpiresAt: expires}, nil
}

// InviteGroup mints a link that adds the bot to a group and authorizes that
// group. It asks for the admin right to manage topics.
func (m *Manager) InviteGroup(slug string) (Invite, error) {
	b, err := m.opts.Store.TelegramBot(slug)
	if err != nil {
		return Invite{}, err
	}
	if b == nil {
		return Invite{}, errors.New("paddler has no connected Telegram bot")
	}
	code, expires, err := newInviteCode()
	if err != nil {
		return Invite{}, err
	}
	if err := m.opts.Store.AddTelegramGroupInvite(hashCode(code), slug, expires.UnixMilli()); err != nil {
		return Invite{}, err
	}
	slog.Info("telegram group invite created", "paddler", slug, "expires_at", expires)
	return Invite{
		Link:      "https://t.me/" + b.Username + "?startgroup=" + code + "&admin=manage_topics",
		Command:   "/start@" + b.Username + " " + code,
		ExpiresAt: expires,
	}, nil
}

func newInviteCode() (string, time.Time, error) {
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", time.Time{}, err
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), time.Now().UTC().Add(24 * time.Hour).Truncate(time.Millisecond), nil
}

func (m *Manager) mayReach(person, slug string) (bool, error) {
	if person == messaging.OwnerHandle {
		return true, nil
	}
	return m.opts.Store.PersonMayReach(person, slug)
}

// AdminRequest is shared by the CLI and browser admin transports.
type AdminRequest struct {
	Action   string `json:"action"`
	Slug     string `json:"slug"`
	BotToken string `json:"botToken,omitempty"`
	Person   string `json:"person,omitempty"`
	// ChatID names a group for unlink_group and default_group; Default is
	// whether default_group makes the paddler the group's default.
	ChatID  int64 `json:"chatId,omitempty"`
	Default bool  `json:"groupDefault,omitempty"`
	// Approvals is whether the approvals action sends permission requests and
	// forms to the owner's chat.
	Approvals bool `json:"approvals,omitempty"`
}

//ts:name TelegramAdminResult
//ts:export
type AdminResult struct {
	Bots   []BotStatus `json:"bots" ts:"nonnull"`
	Invite *Invite     `json:"invite,omitempty"`
}

func (m *Manager) Admin(ctx context.Context, req AdminRequest) (AdminResult, error) {
	var out AdminResult
	if req.Action != "status" && req.Slug == "" {
		return out, errors.New("paddler is required")
	}
	switch req.Action {
	case "status":
	case "connect":
		if err := m.Connect(ctx, req.Slug, req.BotToken); err != nil {
			return out, err
		}
	case "disconnect":
		if err := m.disconnect(ctx, req.Slug); err != nil {
			return out, err
		}
	case "invite":
		invite, err := m.Invite(req.Slug, req.Person)
		if err != nil {
			return out, err
		}
		out.Invite = &invite
	case "invite_group":
		invite, err := m.InviteGroup(req.Slug)
		if err != nil {
			return out, err
		}
		out.Invite = &invite
	case "unlink_group":
		removed, err := m.opts.Store.DeleteTelegramGroup(req.Slug, req.ChatID)
		if err != nil {
			return out, err
		}
		if !removed {
			return out, errors.New("this bot does not serve that group")
		}
		slog.Info("telegram group unlinked", "paddler", req.Slug, "chat_id", req.ChatID)
	case "default_group":
		served, err := m.opts.Store.SetTelegramGroupDefault(req.Slug, req.ChatID, req.Default)
		if err != nil {
			return out, err
		}
		if !served {
			return out, errors.New("this bot does not serve that group")
		}
		slog.Info("telegram group default changed", "paddler", req.Slug, "chat_id", req.ChatID, "default", req.Default)
	case "approvals":
		connected, err := m.opts.Store.SetTelegramApprovals(req.Slug, req.Approvals)
		if err != nil {
			return out, err
		}
		if !connected {
			return out, errors.New("paddler has no connected Telegram bot")
		}
		m.AttentionChanged()
		slog.Info("telegram approvals changed", "paddler", req.Slug, "approvals", req.Approvals)
	case "unlink":
		if req.Person == "" {
			return out, errors.New("person is required")
		}
		removed, err := m.opts.Store.DeleteTelegramLink(req.Slug, req.Person)
		if err != nil {
			return out, err
		}
		if removed {
			m.Kick()
			slog.Info("telegram person unlinked", "paddler", req.Slug, "person", req.Person)
		}
	default:
		return out, errors.New("unknown Telegram admin action")
	}
	var err error
	if out.Bots, err = m.Status(req.Slug); err != nil {
		return out, err
	}
	return out, m.addGroupDashboards(ctx, out.Bots)
}

func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, message string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	if m.opts.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+m.opts.Token)) != 1 {
		fail(http.StatusUnauthorized, "unauthorized")
		return
	}
	var req AdminRequest
	switch r.Method {
	case http.MethodGet:
		req = AdminRequest{Action: "status", Slug: r.URL.Query().Get("paddler")}
	case http.MethodPost:
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			fail(http.StatusBadRequest, "invalid Telegram admin request")
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		fail(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	out, err := m.Admin(ctx, req)
	if err != nil {
		slog.Warn("telegram admin action failed", "action", req.Action, "paddler", req.Slug, "error", err)
		fail(http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}
