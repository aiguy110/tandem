package messaging

import (
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// A message to a person is shown on one channel. A reply goes to the channel
// the person last wrote from on its thread. An app channel (Gemini) cannot
// notify anyone: it shows messages only when asked. So after
// replyChannelWindow a message on such a thread goes to the person's push
// channel (Telegram) instead, like one the agent starts itself. Tandem picks
// the channel; the agent only addresses the person.

// replyChannelWindow is how long after the person's last message on a thread
// replies still go to the app channel it came through.
const replyChannelWindow = time.Hour

// isAppChannel reports whether name is a channel with its own credential,
// through which an app acts for a person. Built-in channels, where the person
// writes themselves, have names with a ":", which credentials cannot.
func isAppChannel(name string) bool { return name != "" && !strings.Contains(name, ":") }

// replyChannel picks the channel to show m, a message to a person, on. ""
// leaves it to every channel.
func (s *Service) replyChannel(m store.UserMessage, log *slog.Logger) string {
	push := ""
	if slug, ok := paddlerSlug(m.PeerAgent); ok && m.PeerHost == s.selfID() && s.opts.PushChannel != nil {
		var err error
		if push, err = s.opts.PushChannel(m.Handle, slug); err != nil {
			log.Error("push channel lookup failed", "error", err)
		}
	}
	if m.ThreadID == "" {
		return push
	}
	last, err := s.st.LastSentUserMessage(m.Handle, m.ThreadID)
	if err != nil {
		log.Error("reply channel lookup failed", "thread_id", m.ThreadID, "error", err)
		return push
	}
	if last == nil {
		return push
	}
	if !isAppChannel(last.Channel) {
		return firstNonEmpty(push, last.Channel)
	}
	if push != "" && m.At-last.At >= replyChannelWindow.Milliseconds() {
		return push
	}
	channels, err := s.st.MessageChannels()
	if err != nil {
		log.Error("reply channel lookup failed", "thread_id", m.ThreadID, "error", err)
		return push
	}
	for _, c := range channels {
		if c.Name == last.Channel && c.Handle == m.Handle {
			return c.Name
		}
	}
	return push // the channel was revoked
}
