package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

// Messages agents send to the Tandem user show as cards in the web UI's
// notifications rail, one per agent, until the user has seen them: they
// dismiss the card, prompt that agent's session, write to the agent from the
// channel the messages are meant for, that channel reads past them, or a
// channel that notifies the user itself (Telegram) delivers them. What the
// web UI has seen is kept per agent as a read position beside the channels' own, under the channel
// name "web:<host>/<agent>", which no channel can take (channel names start
// with a letter or digit and hold no ':').

// UserCardPrefix starts the notification ID of a user-message card.
const UserCardPrefix = "usermsg:"

const (
	webCursorPrefix = "web:"
	// userCardLookback bounds how far back a restart looks for unread
	// messages, so old history does not flood the rail.
	userCardLookback = 7 * 24 * time.Hour
	userCardPreview  = 200
)

type userCards struct {
	mu sync.Mutex
	m  map[string]*userCard // by notification ID
}

type userCard struct {
	peerHost, peerAgent, name string
	lastSeq                   int64
	unseen                    []unseenMessage // oldest first, never empty
}

type unseenMessage struct {
	seq     int64
	preview string
	ask     bool
	channel string // the channel meant to show it, "" for any
}

// IsUserMessageNotification reports whether id names a user-message card.
func IsUserMessageNotification(id string) bool { return strings.HasPrefix(id, UserCardPrefix) }

func userCardID(host, agent string) string { return UserCardPrefix + host + "/" + agent }

func webCursor(host, agent string) string { return webCursorPrefix + host + "/" + agent }

// webChannelCursor is the read position of peer's messages meant for one
// channel. It moves while messages for another keep the card open.
func webChannelCursor(host, agent, channel string) string {
	return webCursor(host, agent) + "#" + channel
}

// noteUserMessage adds a message the owner received to its sender's card.
func (s *Service) noteUserMessage(m store.UserMessage) {
	if s.opts.Notifications == nil || m.Handle != OwnerHandle || m.Direction != "in" {
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	s.addToCardLocked(m)
}

func (s *Service) addToCardLocked(m store.UserMessage) {
	if s.cards.m == nil {
		s.cards.m = map[string]*userCard{}
	}
	id := userCardID(m.PeerHost, m.PeerAgent)
	c := s.cards.m[id]
	if c == nil {
		c = &userCard{peerHost: m.PeerHost, peerAgent: m.PeerAgent}
		s.cards.m[id] = c
	}
	c.name = firstNonEmpty(m.PeerName, c.name, m.PeerAgent)
	c.lastSeq = m.Seq
	c.unseen = append(c.unseen, unseenMessage{seq: m.Seq, preview: previewText(m.Body, userCardPreview), ask: m.Kind == KindAsk, channel: m.Channel})
	s.opts.Notifications.Upsert(s.userCardNotification(id, c))
}

func (s *Service) userCardNotification(id string, c *userCard) notifications.Notification {
	n := notifications.Notification{ID: id, Severity: "success", Title: "Message from " + c.name, Message: c.unseen[len(c.unseen)-1].preview}
	if len(c.unseen) > 1 {
		n.Title = fmt.Sprintf("%d messages from %s", len(c.unseen), c.name)
	}
	if slices.ContainsFunc(c.unseen, func(m unseenMessage) bool { return m.ask }) {
		n.Severity = "attention"
	}
	if c.peerHost == s.selfID() {
		if slug, ok := paddlerSlug(c.peerAgent); ok {
			n.Actions = append(n.Actions, notifications.Action{ID: "ui:open-paddler:" + slug, Label: "Open paddler", Primary: true})
		} else {
			n.Actions = append(n.Actions, notifications.Action{ID: "ui:focus-session:" + c.peerAgent, Label: "Open session", Primary: true})
		}
	}
	n.Actions = append(n.Actions, notifications.Action{ID: "dismiss", Label: "Mark read"})
	return n
}

// previewText is s on one line, cut to at most n runes.
func previewText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimRight(string([]rune(s)[:n-1]), " ") + "…"
}

// markUserPeerRead records that the owner has seen everything peer sent
// and removes its card.
func (s *Service) markUserPeerRead(host, agent, reason string) {
	if s.opts.Notifications == nil {
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	id := userCardID(host, agent)
	if c := s.cards.m[id]; c != nil {
		s.clearCardLocked(id, c, reason)
	}
}

// markUserPeerReadOn records that the owner, writing to peer on channel, has
// seen what peer sent there. Messages waiting on another channel stay.
func (s *Service) markUserPeerReadOn(channel, host, agent, reason string) {
	if s.opts.Notifications == nil {
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	id := userCardID(host, agent)
	if c := s.cards.m[id]; c != nil {
		s.readCardLocked(id, c, channel, c.lastSeq, reason)
	}
}

// readCardLocked takes the messages up to seq that channel shows off a card.
func (s *Service) readCardLocked(id string, c *userCard, channel string, seq int64, reason string) {
	s.dropUnseenLocked(id, c, reason, func(m unseenMessage) bool {
		return m.seq <= seq && (m.channel == "" || m.channel == channel)
	})
}

// dropUnseenLocked takes the messages seen reports off a card, and the card
// away with its last one.
func (s *Service) dropUnseenLocked(id string, c *userCard, reason string, seen func(unseenMessage) bool) {
	var left []unseenMessage
	read := map[string]int64{} // the last message taken off, by channel
	for _, m := range c.unseen {
		if seen(m) {
			read[m.channel] = m.seq
		} else {
			left = append(left, m)
		}
	}
	if len(read) == 0 {
		return
	}
	if len(left) == 0 {
		s.clearCardLocked(id, c, reason)
		return
	}
	log := slog.With("card", id, "reason", reason)
	for channel, seq := range read {
		// The position stops before a message still unread.
		if i := slices.IndexFunc(left, func(m unseenMessage) bool { return m.channel == channel }); i >= 0 {
			seq = min(seq, left[i].seq-1)
		}
		if _, err := s.st.AdvanceUserCursor(OwnerHandle, webChannelCursor(c.peerHost, c.peerAgent, channel), seq); err != nil {
			// A restart may show them again.
			log.Error("user message read position not saved", "channel", channel, "error", err)
		}
	}
	c.unseen = left
	s.opts.Notifications.Upsert(s.userCardNotification(id, c))
	log.Info("messages removed from user message card", "remaining", len(left))
}

// UserMessageDelivered takes a message off its sender's card: a channel with
// its own notifications has shown it to the user. An ask stays until the
// user answers it or marks it read. The card goes with its last message.
func (s *Service) UserMessageDelivered(handle, endpoint string, seq int64) {
	if s.opts.Notifications == nil || handle != OwnerHandle {
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	id := userCardID(s.selfID(), endpoint)
	c := s.cards.m[id]
	if c == nil {
		return
	}
	i := slices.IndexFunc(c.unseen, func(m unseenMessage) bool { return m.seq == seq })
	if i < 0 {
		return
	}
	log := slog.With("card", id, "seq", seq)
	if c.unseen[i].ask {
		log.Info("user message card kept after channel delivery: it asks for a reply")
		return
	}
	s.dropUnseenLocked(id, c, "channel_delivered", func(m unseenMessage) bool { return m.seq == seq })
}

// markUserReadThrough takes the messages at or below seq off the cards: the
// channel that shows them has read them.
func (s *Service) markUserReadThrough(channel string, seq int64, reason string) {
	if s.opts.Notifications == nil {
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	for id, c := range s.cards.m {
		s.readCardLocked(id, c, channel, seq, reason)
	}
}

func (s *Service) clearCardLocked(id string, c *userCard, reason string) {
	log := slog.With("card", id, "reason", reason, "seq", c.lastSeq, "count", len(c.unseen))
	if _, err := s.st.AdvanceUserCursor(OwnerHandle, webCursor(c.peerHost, c.peerAgent), c.lastSeq); err != nil {
		// The card still goes; a restart may show it again.
		log.Error("user message read position not saved", "error", err)
	}
	delete(s.cards.m, id)
	resolution := "answered"
	if reason == "dismissed" {
		resolution = "dismissed"
	}
	s.opts.Notifications.Resolve(id, resolution)
	log.Info("user message card cleared")
}

// HandleUserCardAction runs a user-message card's daemon-side action.
func (s *Service) HandleUserCardAction(_ context.Context, id, action string) (string, error) {
	if action != "dismiss" {
		return "", fmt.Errorf("unknown action %q", action)
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	c := s.cards.m[id]
	if c == nil {
		return "", fmt.Errorf("no such notification")
	}
	s.clearCardLocked(id, c, "dismissed")
	return "", nil
}

// UserPrompted clears the card of the agent a local session acts as: the
// user has turned to it.
func (s *Service) UserPrompted(sessionID string) {
	s.markUserPeerRead(s.selfID(), s.endpointOf(sessionID), "user_prompt")
}

// RestoreUserCards shows cards for the owner's unread messages of the last
// week. Call it once at startup, after sessions are restored.
func (s *Service) RestoreUserCards() {
	if s.opts.Notifications == nil {
		return
	}
	msgs, err := s.st.UserMessagesSince(OwnerHandle, "in", ms(s.now().Add(-userCardLookback)))
	if err != nil {
		slog.Error("user message cards not restored", "error", err)
		return
	}
	read, err := s.st.UserCursorsWithPrefix(OwnerHandle, webCursorPrefix)
	if err != nil {
		slog.Error("user message cards not restored", "error", err)
		return
	}
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	for _, m := range msgs {
		if m.Seq <= read[webCursor(m.PeerHost, m.PeerAgent)] || m.Seq <= read[webChannelCursor(m.PeerHost, m.PeerAgent, m.Channel)] {
			continue
		}
		s.addToCardLocked(m)
	}
	slog.Info("user message cards restored", "cards", len(s.cards.m))
}
