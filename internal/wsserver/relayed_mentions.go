package wsserver

import (
	"context"
	"slices"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
)

// relayedMentionTimeout bounds how long linking mentions may delay relaying a
// prompt; the browser gives up on an unacknowledged one after 15 s.
const relayedMentionTimeout = 8 * time.Second

type relayedMentionLinker interface {
	LinkRelayedMentions(ctx context.Context, hostID, agentID string, refs []string) map[string]string
}

// linkRelayedMentions links the agents a prompt from this daemon's own browser
// mentions with the agent on hostID it is about to be relayed to, and rewrites
// references that host could not resolve (docs/agent-messaging.md, "Mention
// links").
func (h *Handler) linkRelayedMentions(hostID string, m *clientMessage) {
	linker, ok := h.opts.Messaging.(relayedMentionLinker)
	if !ok {
		return
	}
	agent := m.SessionID
	switch m.T {
	case "prompt", "steer":
	case "quick_send":
		agent = messaging.PaddlerEndpointID(m.Slug)
	default:
		return
	}
	text := m.Text
	for _, b := range m.Blocks {
		if b.Type == "text" {
			text += "\n" + b.Text
		}
	}
	refs := session.SessionMentionRefs(text)
	if len(refs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayedMentionTimeout)
	defer cancel()
	renamed := linker.LinkRelayedMentions(ctx, hostID, agent, refs)
	if len(renamed) == 0 {
		return
	}
	m.Text = session.RewriteMentionRefs(m.Text, renamed)
	m.Blocks = slices.Clone(m.Blocks)
	for i := range m.Blocks {
		if m.Blocks[i].Type == "text" {
			m.Blocks[i].Text = session.RewriteMentionRefs(m.Blocks[i].Text, renamed)
		}
	}
}
