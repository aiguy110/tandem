package wsserver

import (
	"errors"
	"log/slog"
	"time"
)

// Only other hosts send these.
var hostRequestCommands = commands{
	"read_events":       {run: (*connection).handleHostRequest, background: true, parallelForward: true},
	"read_turn":         {run: (*connection).handleHostRequest, background: true, parallelForward: true},
	"read_attention":    {run: (*connection).handleHostRequest, background: true, parallelForward: true},
	"mark_turn_handled": {run: (*connection).handleHostRequest, background: true, parallelForward: true},
}

// HostResult is the reply to the commands with which scripts on another host
// read this one's events, turns and cards, and mark turns handled.
const HostResult = "host_result"

// EventsLogged tells the other hosts that this one logged an event for them.
// It says nothing about the event: a host with access reads it.
const EventsLogged = "events_logged"

func (c *connection) handleHostRequest(m clientMessage) {
	if c.server.opts.HostRequest == nil {
		c.commandError(m, errors.New("this host does not answer requests of other hosts"))
		return
	}
	started := time.Now()
	log := slog.With("connection_id", c.id, "type", m.T, "origin", m.FederationOrigin)
	result, err := c.server.opts.HostRequest(m.T, m.FederationOrigin, m.InferenceRequest)
	if err != nil {
		log.Warn("host request refused", "error", err)
		c.commandError(m, err)
		return
	}
	log.Info("host request answered", "duration_ms", time.Since(started).Milliseconds())
	c.sendHost(hostMessage{"t": HostResult, "result": result}.answering(m.CorrID))
}

// BroadcastEventsLogged tells the other hosts that this one logged an event.
func (h *Handler) BroadcastEventsLogged() { h.sendEventsLogged("") }

// sendEventsLogged tells every federation connection that may see hostID that
// it logged an event. Browsers have no use for it.
func (h *Handler) sendEventsLogged(hostID string) {
	message := hostMessage{"t": EventsLogged}
	if hostID != "" {
		message["hostId"] = hostID
	}
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		if c.scope != "" {
			connections = append(connections, c)
		}
	}
	h.mu.Unlock()
	for _, c := range connections {
		if h.sees(c.scope)(hostID) {
			c.sendHost(message)
		}
	}
}
