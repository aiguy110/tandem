package telegram

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// Messaging is the part of the messaging service the bridge uses.
type Messaging interface {
	UserSend(ctx context.Context, handle, channel string, allowed []string, to, body, threadID string, answers *messaging.RequestRef, files []messaging.File) (messaging.UserSendResult, error)
	UserMessages(ctx context.Context, handle string, after int64, threadID string, limit int, wait time.Duration) ([]messaging.UserMessage, error)
	// UserMessageDelivered reports that a person was shown a message.
	UserMessageDelivered(handle, endpoint string, seq int64)
}

// Options wires a Manager to the daemon.
type Options struct {
	Store     *store.Store
	Messaging Messaging
	// PaddlerOfSession reports the paddler a live session speaks for.
	PaddlerOfSession func(sessionID string) (string, bool)
	// Card returns an attention item by ID.
	Card func(id string) (attention.Item, bool)
	// OpenCards lists the attention items eligible for delivery.
	OpenCards func() []attention.Item
	// Approve picks an option of a permission request.
	Approve func(shown attention.Item, optionID string) error
	// Answer answers a form.
	Answer func(shown attention.Item, answer elicitation.Answer) error
	// Replied resolves a card whose reply was sent to its session, if the card
	// shown is still current.
	Replied func(shown attention.Item) error
	// Replying hears that a reply to an open card is on its way to the card's
	// session. The returned function says that Replied ran or the reply failed.
	Replying func(shown attention.Item) (done func())
	// Raise puts an item in the attention feed.
	Raise func(attention.Item)
	// DashboardURL is the HTTPS origin of the dashboard listener; "" shows no
	// Dashboard buttons.
	DashboardURL string
	// PublicURL is the HTTPS origin of the Tandem UI; "" sends the owner no
	// links to sessions.
	PublicURL string
	// Token is the daemon bearer token the admin route requires.
	Token string
	// APIBase overrides the Bot API URL (tests).
	APIBase string
	HTTP    *http.Client
	// PollTimeout is the getUpdates long-poll; 0 means 50s.
	PollTimeout time.Duration
	// ReadWait is how long an outbound reader waits for messages; 0 means
	// 50s.
	ReadWait time.Duration
	// AlbumWait is how long to wait for the rest of an album; 0 means 1s.
	AlbumWait time.Duration
}

// Manager runs every connected bot.
type Manager struct {
	opts Options
	kick chan struct{}
	// cardWake coalesces feed changes; reconciliation reads the durable state.
	cardWake chan struct{}
	// menuWake coalesces changes that may affect Dashboard buttons.
	menuWake chan struct{}

	mu      sync.Mutex
	running map[string]context.CancelFunc
	// cardMu serializes changes to cards sent to Telegram.
	cardMu sync.Mutex
	// menuMu serializes Dashboard button changes; menuRetry is when a failed
	// one may be tried again.
	menuMu    sync.Mutex
	menuRetry map[menuButton]time.Time
	// groupMu serializes sends to groups; groupSent remembers recent ones.
	groupMu   sync.Mutex
	groupSent map[[sha256.Size]byte]groupSend
}

// ChannelPrefix starts the messaging channel name of a paddler's bot
// ("telegram:<slug>"); each linked person reads after their own position
// on it.
const ChannelPrefix = "telegram:"

// New returns a Manager; Run starts it.
func New(opts Options) *Manager {
	if opts.PollTimeout == 0 {
		opts.PollTimeout = 50 * time.Second
	}
	if opts.ReadWait == 0 {
		opts.ReadWait = 50 * time.Second
	}
	if opts.AlbumWait == 0 {
		opts.AlbumWait = albumWait
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{Timeout: opts.PollTimeout + 25*time.Second}
	}
	return &Manager{opts: opts, kick: make(chan struct{}, 1), cardWake: make(chan struct{}, 1), menuWake: make(chan struct{}, 1), running: map[string]context.CancelFunc{}, menuRetry: map[menuButton]time.Time{}, groupSent: map[[sha256.Size]byte]groupSend{}}
}

// Kick makes Run reconcile its bots and readers with the store now.
func (m *Manager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// AttentionChanged schedules reconciliation without blocking the feed.
func (m *Manager) AttentionChanged() {
	select {
	case m.cardWake <- struct{}{}:
	default:
	}
}

// Run starts and stops bot pollers and outbound readers to match the store
// until ctx ends. A paddler renamed or deleted elsewhere is picked up by the
// periodic reconcile.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-m.cardWake:
				m.syncCards(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-m.menuWake:
				m.syncMenus(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	lastPrune := time.Time{}
	for {
		m.reconcile(ctx, &wg)
		m.DashboardChanged()
		if time.Since(lastPrune) > 6*time.Hour {
			lastPrune = time.Now()
			if err := m.opts.Store.PruneTelegram(time.Now().Add(-30 * 24 * time.Hour).UnixMilli()); err != nil {
				slog.Warn("telegram prune failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			m.mu.Lock()
			for _, cancel := range m.running {
				cancel()
			}
			m.mu.Unlock()
			wg.Wait()
			return
		case <-tick.C:
			m.AttentionChanged()
		case <-m.kick:
			m.AttentionChanged()
		}
	}
}

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func (m *Manager) reconcile(ctx context.Context, wg *sync.WaitGroup) {
	bots, err := m.opts.Store.TelegramBots()
	if err != nil {
		slog.Error("telegram bots load failed", "error", err)
		return
	}
	links, err := m.opts.Store.TelegramLinks("")
	if err != nil {
		slog.Error("telegram links load failed", "error", err)
		return
	}
	want := map[string]func(context.Context){}
	byPaddler := map[string]store.TelegramBot{}
	for _, b := range bots {
		b := b
		byPaddler[b.Paddler] = b
		want[fmt.Sprintf("bot|%s|%d|%s|%t", b.Paddler, b.BotID, tokenKey(b.Token), b.Topics)] = func(ctx context.Context) { m.poll(ctx, b) }
	}
	for _, l := range links {
		l := l
		b, ok := byPaddler[l.Paddler]
		if !ok {
			continue
		}
		want[fmt.Sprintf("out|%s|%d|%s|%t|%s|%d|%d", l.Paddler, b.BotID, tokenKey(b.Token), b.Topics, l.Handle, l.TgUserID, l.LinkedAt)] = func(ctx context.Context) { m.deliverLoop(ctx, b, l) }
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, cancel := range m.running {
		if _, ok := want[key]; !ok {
			cancel()
			delete(m.running, key)
			slog.Info("telegram worker stopped", "worker", workerLabel(key))
		}
	}
	for key, run := range want {
		if _, ok := m.running[key]; ok {
			continue
		}
		wctx, cancel := context.WithCancel(ctx)
		m.running[key] = cancel
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(wctx)
		}()
		slog.Info("telegram worker started", "worker", workerLabel(key))
	}
}

// workerLabel drops the token fingerprint from a worker key for logs.
func workerLabel(key string) string {
	parts := strings.Split(key, "|")
	if len(parts) > 3 {
		parts = append(parts[:3], parts[4:]...)
	}
	return strings.Join(parts, "|")
}

func (m *Manager) client(b store.TelegramBot) *Client {
	return NewClient(m.opts.APIBase, b.Token, m.opts.HTTP)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// poll long-polls one bot and handles its updates in order.
func (m *Manager) poll(ctx context.Context, b store.TelegramBot) {
	log := slog.With("paddler", b.Paddler, "bot", b.Username, "bot_id", b.BotID)
	c := m.client(b)
	offset := b.Offset
	backoff := time.Second
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, m.opts.PollTimeout+20*time.Second)
		ups, err := c.GetUpdates(pctx, offset, m.opts.PollTimeout)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			wait := backoff
			switch {
			case IsAPIError(err, http.StatusUnauthorized, http.StatusNotFound):
				wait = 5 * time.Minute
				log.Error("telegram bot token rejected; reconnect the bot", "error", err)
			case IsAPIError(err, http.StatusConflict):
				wait = 30 * time.Second
				log.Warn("telegram getUpdates conflict: another poller or a webhook uses this bot", "error", err)
			default:
				log.Warn("telegram getUpdates failed", "error", err, "retry_in", wait)
				backoff = min(backoff*2, time.Minute)
			}
			if !sleepCtx(ctx, wait) {
				return
			}
			continue
		}
		backoff = time.Second
		for _, u := range mergeAlbums(completeAlbum(ctx, c, offset, ups, m.opts.AlbumWait, log)) {
			if ctx.Err() != nil {
				return
			}
			current, err := m.opts.Store.TelegramBot(b.Paddler)
			if err != nil {
				log.Warn("telegram poller could not check bot registration", "error", err)
				break
			}
			if current == nil || current.BotID != b.BotID || current.Token != b.Token || current.Topics != b.Topics {
				// Reconcile owns replacement; stop this obsolete stream immediately.
				m.Kick()
				return
			}
			m.handleUpdate(ctx, c, b, u)
			offset = u.UpdateID + 1
			if err := m.opts.Store.SetTelegramOffset(b.Paddler, b.BotID, offset); err != nil {
				log.Warn("telegram offset save failed", "offset", offset, "error", err)
			}
		}
	}
}

func (m *Manager) handleUpdate(ctx context.Context, c *Client, b store.TelegramBot, u Update) {
	log := slog.With("paddler", b.Paddler, "bot", b.Username, "update_id", u.UpdateID)
	if u.CallbackQuery != nil {
		m.handleCallback(ctx, c, b, *u.CallbackQuery, log)
		return
	}
	msg := u.Message
	if msg != nil {
		msg.normalize()
	}
	if msg == nil || m.migrateGroup(b, *msg, log) || msg.From == nil {
		return
	}
	log = log.With("tg_user_id", msg.From.ID, "chat_id", msg.Chat.ID, "topic_id", msg.MessageThreadID)
	if msg.From.IsBot {
		// In a group this is usually an admin who posts anonymously.
		log.Debug("telegram message from a bot or anonymous admin ignored", "chat_type", msg.Chat.Type)
		return
	}
	if isGroup(msg.Chat) {
		m.handleGroup(ctx, c, b, *msg, log)
		return
	}
	if msg.Chat.Type != "private" || msg.Chat.ID != msg.From.ID {
		log.Info("telegram message outside a private chat ignored", "chat_type", msg.Chat.Type)
		return
	}
	text := strings.TrimSpace(msg.Text)
	if code, ok := strings.CutPrefix(text, "/start "); ok {
		m.redeem(ctx, c, b, *msg, strings.TrimSpace(code), log)
		return
	}
	link, err := m.opts.Store.TelegramLinkByUser(b.Paddler, msg.From.ID)
	if err != nil {
		log.Error("telegram link lookup failed", "error", err)
		return
	}
	if link == nil {
		m.stranger(b, *msg.From, log)
		return
	}
	log = log.With("person", link.Handle)
	if ok, err := m.mayReach(link.Handle, b.Paddler); err != nil || !ok {
		log.Warn("telegram message ignored; paddler grant unavailable", "error", err)
		return
	}
	topic := int64(0)
	if msg.IsTopicMessage {
		topic = msg.MessageThreadID
	}
	reply := func(text string) {
		if _, err := c.SendMessage(ctx, msg.Chat.ID, topic, text, nil); err != nil {
			log.Warn("telegram reply failed", "error", err)
		}
	}
	if text == "/start" {
		reply(fmt.Sprintf("You are linked as %s. Messages here go to %s.", link.Handle, b.Paddler))
		return
	}
	attached := msg.files()
	if text == "" && len(attached) == 0 {
		if msg.unsupported() {
			reply("Only text and files reach " + b.Paddler + ".")
		} else {
			log.Debug("telegram message has no content; ignored", "topic_id", topic)
		}
		return
	}
	files, problem := download(ctx, c, attached, log)
	if problem != "" {
		reply(problem)
		return
	}
	at := place{chatID: msg.Chat.ID, topic: topic, topics: b.Topics}
	if link.Handle == messaging.OwnerHandle {
		card, answered, err := m.ownerReply(ctx, c, b, *msg, topic, text, len(files) > 0, log)
		if err != nil {
			// Sent on without its card, it could reach the wrong session.
			log.Error("telegram card reply failed; message not forwarded", "error", err)
			reply("Not delivered: Tandem could not match this to its request. Try again.")
			return
		}
		if answered {
			return
		}
		at.card = card
	}
	m.forward(ctx, c, b, *link, at, text, files, log)
}

// place is where a message was written: a chat and its topic (0: the main
// chat), and whether new topics can be opened there. author names the writer
// in a group and is "" in a private chat. card is the attention card the
// message is about, if any.
type place struct {
	chatID, topic int64
	topics        bool
	author        string
	card          *cardReply
}

func newThreadID() (string, error) {
	var entropy [10]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	return "thr_" + hex.EncodeToString(entropy[:]), nil
}

// forward sends a linked person's text and files to the paddler on the thread of its
// card or topic, opening a topic for a message written outside any.
func (m *Manager) forward(ctx context.Context, c *Client, b store.TelegramBot, link store.TelegramLink, at place, text string, files []messaging.File, log *slog.Logger) {
	chatID, topic := at.chatID, at.topic
	threadID := ""
	opened := false
	var answers *messaging.RequestRef
	if at.card != nil {
		card := at.card.card
		threadID = card.ThreadID
		if !isForm(card.CardID) { // what is written about a form is no answer to it
			answers = &messaging.RequestRef{Session: card.Session, Title: card.Title, Body: card.Body, Turn: isTurnCard(card), Closed: !at.card.open}
		}
		log = log.With("attention_id", card.CardID, "raised_by", card.Session)
		if at.card.open && answers != nil && m.opts.Replying != nil {
			defer m.opts.Replying(at.card.item)()
		}
	}
	if threadID == "" && topic == 0 && at.topics {
		// A message in the main chat starts a conversation in a new topic.
		echo := text
		if len(files) > 0 {
			echo = strings.TrimSpace(text + "\n[Attached: " + fileNames(files) + "]")
		}
		t, err := c.CreateForumTopic(ctx, chatID, topicName(firstNonEmpty(text, fileNames(files))))
		if err != nil {
			log.Warn("telegram topic creation failed; continuing the main chat's thread", "error", err)
		} else {
			opened = true
			topic = t.MessageThreadID
			log = log.With("topic_id", topic)
			if _, err := c.SendMessage(ctx, chatID, topic, firstNonEmpty(at.author, "You")+" wrote:\n"+echo, nil); err != nil {
				log.Warn("telegram topic echo failed", "error", err)
			}
		}
	}
	if threadID == "" && !opened {
		t, err := m.opts.Store.TelegramTopic(b.Paddler, chatID, topic)
		if err != nil {
			log.Error("telegram topic lookup failed", "error", err)
			return
		}
		if t != nil {
			threadID = t.ThreadID
		}
	}
	// A topic with a thread is its own conversation. Outside one, a short
	// message could be mistaken for the answer to an open request.
	loose := at.card == nil && link.Handle == messaging.OwnerHandle && (at.topic == 0 || threadID == "")
	if threadID == "" {
		var err error
		if threadID, err = newThreadID(); err != nil {
			log.Error("telegram thread ID generation failed", "error", err)
			return
		}
		// A paddler may answer before UserSend returns. Bind the topic first.
		t := store.TelegramTopic{Paddler: b.Paddler, ChatID: chatID, TopicID: topic, ThreadID: threadID}
		mapped := true
		if at.author != "" {
			// Several bots can share a group; one of them gets the topic.
			mapped, err = m.opts.Store.ClaimTelegramGroupTopic(t)
		} else {
			err = m.opts.Store.PutTelegramTopic(t)
		}
		if err != nil {
			log.Error("telegram topic map failed", "thread_id", threadID, "error", err)
			return
		}
		if !mapped {
			log.Info("telegram group topic already belongs to another paddler; message ignored")
			return
		}
	}
	body := text
	if at.author != "" {
		body = groupNote + text
	}
	if loose {
		note, err := m.pendingNote(b.Paddler, link.ChatID, at.author != "")
		if err != nil {
			log.Error("telegram open card lookup failed; message not forwarded", "error", err)
			if _, serr := c.SendMessage(ctx, chatID, topic, "Not delivered: Tandem could not check for open requests. Try again.", nil); serr != nil {
				log.Warn("telegram reply failed", "error", serr)
			}
			return
		}
		body = note + body
	}
	res, err := m.opts.Messaging.UserSend(ctx, link.Handle, ChannelPrefix+b.Paddler, []string{messaging.PaddlerEndpointID(b.Paddler)}, "", body, threadID, answers, files)
	if err != nil {
		log.Warn("telegram message not delivered", "thread_id", threadID, "error", err)
		if _, serr := c.SendMessage(ctx, chatID, topic, "Not delivered: "+err.Error(), nil); serr != nil {
			log.Warn("telegram reply failed", "error", serr)
		}
		return
	}
	log.Info("telegram message forwarded", "thread_id", res.ThreadID, "envelope_id", res.ID, "status", res.Status)
	if at.card != nil {
		m.replied(*at.card, log)
	}
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// redeem links the sender to the person an invite names.
func (m *Manager) redeem(ctx context.Context, c *Client, b store.TelegramBot, msg Message, code string, log *slog.Logger) {
	reply := func(text string) {
		if _, err := c.SendMessage(ctx, msg.Chat.ID, 0, text, nil); err != nil {
			log.Warn("telegram reply failed", "error", err)
		}
	}
	handle, err := m.opts.Store.RedeemTelegramInvite(hashCode(code), b.Paddler, store.TelegramLink{
		TgUserID: msg.From.ID, ChatID: msg.Chat.ID, TgName: msg.From.DisplayName(),
	})
	if errors.Is(err, store.ErrTelegramInvite) {
		log.Info("telegram invite refused", "reason", "unknown, used or expired")
		reply("This invite is unknown, used or expired. Ask for a new one.")
		return
	}
	if err != nil {
		log.Error("telegram invite redemption failed", "error", err)
		reply("Linking failed. Try again later.")
		return
	}
	log.Info("telegram user linked", "person", handle, "tg_name", msg.From.DisplayName())
	m.Kick()
	if handle == messaging.OwnerHandle {
		reply(fmt.Sprintf("Linked as the owner. Messages here go to %s, and its attention requests come here.", b.Paddler))
		return
	}
	reply(fmt.Sprintf("Linked as %s. Messages here go to %s.", handle, b.Paddler))
}

// StrangerKind is the attention kind, and the ID prefix before the paddler's
// slug, of the card about an unlinked sender.
const StrangerKind = "telegram_stranger"

// IsStrangerNotice reports whether an attention item ID is a stranger card.
func IsStrangerNotice(id string) bool { return strings.HasPrefix(id, StrangerKind+":") }

// stranger tells the owner, once per bot, that someone not linked wrote.
// Dismissing the card does not reset that, so the bot does not warn again.
func (m *Manager) stranger(b store.TelegramBot, from User, log *slog.Logger) {
	log.Info("telegram message from an unlinked user ignored", "tg_name", from.DisplayName())
	first, err := m.opts.Store.NoteTelegramStranger(b.Paddler, b.BotID)
	if err != nil {
		log.Error("telegram stranger note failed", "error", err)
		return
	}
	if !first || m.opts.Raise == nil {
		return
	}
	m.opts.Raise(attention.Item{
		ID: StrangerKind + ":" + b.Paddler, Kind: StrangerKind, Subject: "paddler:" + b.Paddler, SourceRef: fmt.Sprint(b.BotID),
		Title:    "Unknown Telegram user wrote to @" + b.Username,
		Message:  fmt.Sprintf("%s (Telegram ID %d) messaged %s's bot and was ignored. To let them in, add them as a person and run: tandem telegram invite %s <person>", from.DisplayName(), from.ID, b.Paddler, b.Paddler),
		Severity: "attention",
	})
}

// PushChannel returns messaging's PushChannel: a paddler's bot notifies the
// people linked to it.
func PushChannel(st *store.Store) func(handle, slug string) (string, error) {
	return func(handle, slug string) (string, error) {
		link, err := st.TelegramLinkByHandle(slug, handle)
		if err != nil || link == nil {
			return "", err
		}
		return ChannelPrefix + slug, nil
	}
}

// deliverLoop sends the paddler's messages to one linked person, except
// replies meant for another channel.
func (m *Manager) deliverLoop(ctx context.Context, b store.TelegramBot, l store.TelegramLink) {
	log := slog.With("paddler", b.Paddler, "bot", b.Username, "person", l.Handle, "chat_id", l.ChatID)
	c := m.client(b)
	channel := ChannelPrefix + b.Paddler
	endpoint := messaging.PaddlerEndpointID(b.Paddler)
	backoff := time.Second
	for ctx.Err() == nil {
		after, err := m.opts.Store.UserCursor(l.Handle, channel)
		if err != nil {
			log.Error("telegram cursor read failed", "error", err)
			if !sleepCtx(ctx, time.Minute) {
				return
			}
			continue
		}
		msgs, err := m.opts.Messaging.UserMessages(ctx, l.Handle, after, "", 50, m.opts.ReadWait)
		if err != nil {
			if ctx.Err() == nil {
				log.Error("telegram message read failed", "error", err)
				sleepCtx(ctx, time.Minute)
			}
			continue
		}
		for _, msg := range msgs {
			if msg.Direction == "in" && msg.PeerEndpoint == endpoint && msg.Channel != "" && !strings.HasPrefix(msg.Channel, ChannelPrefix) {
				log.Info("telegram delivery skipped; the reply belongs to another channel", "seq", msg.Seq, "envelope_id", msg.ID, "thread_id", msg.ThreadID, "reply_channel", msg.Channel)
			} else if msg.Direction == "in" && msg.PeerEndpoint == endpoint {
				current, err := m.opts.Store.TelegramLinkByUser(b.Paddler, l.TgUserID)
				if err != nil {
					log.Error("telegram delivery link check failed", "error", err)
					sleepCtx(ctx, time.Second)
					break
				}
				if current == nil || *current != l {
					m.Kick()
					return
				}
				ok, err := m.mayReach(l.Handle, b.Paddler)
				if err != nil || !ok {
					log.Warn("telegram delivery skipped; paddler grant unavailable", "error", err)
					sleepCtx(ctx, time.Second)
					break
				}
				if err := m.deliver(ctx, c, b, l, msg, log); err != nil {
					if ctx.Err() != nil {
						return
					}
					if IsAPIError(err, http.StatusBadRequest, http.StatusForbidden) {
						// Permanent for this message (the person blocked the
						// bot, or the text was refused): skip it.
						log.Warn("telegram delivery refused; message skipped", "seq", msg.Seq, "envelope_id", msg.ID, "error", err)
					} else {
						log.Warn("telegram delivery failed; will retry", "seq", msg.Seq, "envelope_id", msg.ID, "error", err, "retry_in", backoff)
						sleepCtx(ctx, backoff)
						backoff = min(backoff*2, 5*time.Minute)
						break
					}
				} else {
					m.opts.Messaging.UserMessageDelivered(l.Handle, endpoint, msg.Seq)
				}
			}
			backoff = time.Second
			if _, err := m.opts.Store.AdvanceUserCursor(l.Handle, channel, msg.Seq); err != nil {
				log.Error("telegram cursor advance failed", "seq", msg.Seq, "error", err)
			}
		}
	}
}

// sessionLink is a button that opens a session in Tandem
// (ui/src/sessionLinks.ts), or nil when there is no session or no address to
// link to. Only the owner can open Tandem, so it is for their private chat.
func (m *Manager) sessionLink(sessionID string) *Keyboard {
	if m.opts.PublicURL == "" || sessionID == "" {
		return nil
	}
	return &Keyboard{InlineKeyboard: [][]Button{{{Text: "Open in Tandem", URL: m.opts.PublicURL + "/#/session/" + url.PathEscape(sessionID)}}}}
}

// sendInTopic sends an agent's Markdown to a chat's topic, or to its main chat when the
// topic refuses it.
func sendInTopic(ctx context.Context, c *Client, chatID, topic int64, text string, kb *Keyboard, log *slog.Logger) error {
	_, err := c.SendRich(ctx, chatID, topic, richText{Body: text}, kb)
	if err != nil && topic != 0 && IsAPIError(err, http.StatusBadRequest) {
		// The topic may have been deleted.
		log.Warn("telegram send to topic failed; sending to the main chat", "topic_id", topic, "error", err)
		_, err = c.SendRich(ctx, chatID, 0, richText{Body: text}, kb)
	}
	return err
}

// deliver shows one message from the paddler in the topic of its thread: in
// the group the thread started in, else in the person's private chat.
func (m *Manager) deliver(ctx context.Context, c *Client, b store.TelegramBot, l store.TelegramLink, msg messaging.UserMessage, log *slog.Logger) error {
	log = log.With("seq", msg.Seq, "envelope_id", msg.ID, "thread_id", msg.ThreadID, "kind", msg.Kind)
	if done, err := m.deliverGroup(ctx, c, b, l.Handle, msg.ThreadID, msg.Body, log); done || err != nil {
		return err
	}
	topic := int64(0)
	if b.Topics {
		if msg.ThreadID != "" {
			t, err := m.opts.Store.TelegramTopicForThread(b.Paddler, l.ChatID, msg.ThreadID)
			if err != nil {
				return err
			}
			if t != nil {
				topic = t.TopicID
			}
		}
		if topic == 0 {
			t, err := c.CreateForumTopic(ctx, l.ChatID, topicName(msg.Body))
			if err != nil {
				log.Warn("telegram topic creation failed; sending to the main chat", "error", err)
			} else {
				topic = t.MessageThreadID
				if err := m.opts.Store.PutTelegramTopic(store.TelegramTopic{Paddler: b.Paddler, ChatID: l.ChatID, TopicID: topic, ThreadID: msg.ThreadID}); err != nil {
					log.Error("telegram topic map failed", "topic_id", topic, "error", err)
				}
			}
		}
	} else if msg.ThreadID != "" {
		// Without topics the chat continues the paddler's latest thread.
		if err := m.opts.Store.PutTelegramTopic(store.TelegramTopic{Paddler: b.Paddler, ChatID: l.ChatID, ThreadID: msg.ThreadID}); err != nil {
			log.Error("telegram chat thread map failed", "error", err)
		}
	}
	var link *Keyboard
	if l.Handle == messaging.OwnerHandle {
		link = m.sessionLink(msg.SessionID)
	}
	if err := sendInTopic(ctx, c, l.ChatID, topic, msg.Body, link, log); err != nil {
		return err
	}
	log.Info("telegram message delivered", "topic_id", topic, "session_id", msg.SessionID, "linked", link != nil)
	return nil
}
