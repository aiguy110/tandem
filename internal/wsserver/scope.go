package wsserver

import (
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/wire"
)

// A connection's scope says which hosts besides this one it hears of and may
// address. Browsers have none and see every host. The federation loopbacks
// have one, so a host this one is paired with (docs/federation.md, "Host
// links") stays out of reach for the other hosts that control this one: the
// user gave it access to this host, not through it.

type federationPairs interface {
	// Paired reports whether hostID is reached over a host link.
	Paired(hostID string) bool
}

func seeAll(string) bool { return true }

// sees returns which hosts a connection of this scope may see. "" names this
// host. An unknown scope sees no other host.
func (h *Handler) sees(scope string) func(hostID string) bool {
	switch scope {
	case "":
		return seeAll
	case federation.ScopeTree:
		pairs, ok := h.opts.Federation.(federationPairs)
		if !ok {
			return seeAll
		}
		return func(hostID string) bool { return hostID == "" || !pairs.Paired(hostID) }
	default:
		return func(hostID string) bool { return hostID == "" }
	}
}

// hostsFor is the host list for a connection of this scope.
func (h *Handler) hostsFor(scope string) []federation.Host {
	return h.visibleHosts(h.sees(scope))
}

func (h *Handler) visibleHosts(see func(string) bool) []federation.Host {
	hosts := h.federationHosts()
	out := make([]federation.Host, 0, len(hosts))
	for _, host := range hosts {
		if host.Local || see(host.ID) {
			out = append(out, host)
		}
	}
	return out
}

// broadcastVisible sends every connection the message build makes from what
// its scope may see.
func (h *Handler) broadcastVisible(build func(see func(string) bool) wire.Message) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	messages := map[string]wire.Message{}
	for _, c := range connections {
		message := messages[c.scope]
		if message == nil {
			message = build(h.sees(c.scope))
			messages[c.scope] = message
		}
		c.send(message)
	}
}
