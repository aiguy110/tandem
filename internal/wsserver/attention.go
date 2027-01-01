package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/wire"
)

var attentionCommands = commands{
	"list_attention":   {run: func(c *connection, m clientMessage) { c.sendAttention(m.CorrID) }, parallelForward: true},
	"attention_update": {run: (*connection).updateAttention},
}

type attentionFields struct {
	// attention_update: a command from a rail card's menu.
	Until            int64  `json:"until,omitempty"`
	Bin              string `json:"bin,omitempty"`
	Rank             string `json:"rank,omitempty"`
	AttentionVersion string `json:"attentionVersion,omitempty"`
}

// A command from a rail card's menu.
//
//wire:command attention_update
type attentionUpdateCommand struct {
	NotificationID string `json:"notificationId"`
	Action         string `json:"action" ts:"'dismiss' | 'remind' | 'correct' | 'unhandle' | 'open'"`
	// Until is for remind, in ms since the epoch.
	Until int64 `json:"until,omitempty"`
	// Bin or Rank is for correct.
	Bin  string `json:"bin,omitempty" ts:"TurnBin"`
	Rank string `json:"rank,omitempty" ts:"'higher' | 'lower'"`
	// AttentionVersion is for open.
	AttentionVersion string `json:"attentionVersion,omitempty"`
	anyCommand
}

// AttentionUpdate is a command from a rail card's menu.
type AttentionUpdate struct {
	ID      string
	Action  string // "dismiss", "remind", "correct", "unhandle" or "open"
	Until   int64  // remind: when the card comes back, Unix milliseconds
	Bin     string // correct: the bin the turn belongs in, or
	Rank    string // whether it should rank "higher" or "lower"
	Version string // open: version of the script notification shown to the user
}

type remoteAttentionSnapshot struct {
	name    string
	items   []attention.Item
	ready   bool
	legacy  bool
	pending bool
}

type attentionEnvelope struct {
	T     string           `json:"t"`
	Items []attention.Item `json:"items"`
	Error string           `json:"error"`
}

func (c *connection) sendAttention(corrID json.RawMessage) {
	h := c.server
	if h.opts.Attention == nil {
		c.send(ackMessage{reply: reply{CorrID: corrID}, Error: "list_attention not implemented yet"})
		return
	}
	h.attentionMu.Lock()
	c.send(attentionFeedMessage{reply: reply{CorrID: corrID}, Items: h.attentionItemsLocked(h.sees(c.scope))})
	h.attentionMu.Unlock()
	h.syncRemoteAttention("")
}

func (h *Handler) attentionItemsLocked(see func(string) bool) []attention.Item {
	items := h.opts.Attention.List("open", 0, nil)
	localCount := len(items)
	for hostID, snapshot := range h.remoteAttention {
		if see(hostID) {
			items = append(items, snapshot.items...)
		}
	}
	if len(items) != localCount {
		sort.Slice(items, func(i, j int) bool {
			if items[i].RaisedAt != items[j].RaisedAt {
				return items[i].RaisedAt > items[j].RaisedAt
			}
			return items[i].ID < items[j].ID
		})
	}
	return items
}

func (h *Handler) broadcastAttention() {
	h.attentionMu.Lock()
	h.broadcastAttentionLocked()
	h.attentionMu.Unlock()
}

func (h *Handler) broadcastAttentionLocked() {
	h.broadcastVisible(func(see func(string) bool) wire.Message {
		return attentionFeedMessage{Items: h.attentionItemsLocked(see)}
	})
}

func canRelayAttention(host federation.Host) bool {
	return host.ID != "" && !host.Local && !host.Upstream && host.Status == "connected" && host.Access != federation.LevelNone.String()
}

// syncRemoteAttention drops disconnected feeds and fetches new hosts. A push
// from a relay is also a change signal for its descendants, whose own lists we
// fetch over their route instead of accepting (and duplicating) relayed items.
func (h *Handler) syncRemoteAttention(relay string) {
	if h.opts.Attention == nil || h.opts.Federation == nil {
		return
	}
	h.attentionMu.Lock()
	defer h.attentionMu.Unlock()
	connected := make(map[string]bool)
	changed := false
	for _, host := range h.federationHosts() {
		if !canRelayAttention(host) {
			continue
		}
		connected[host.ID] = true
		current := h.remoteAttention[host.ID]
		if current == nil {
			current = &remoteAttentionSnapshot{}
			h.remoteAttention[host.ID] = current
		}
		if current.name != host.Name {
			current.name = host.Name
			for i := range current.items {
				current.items[i].HostName = host.Name
				changed = true
			}
		}
		refresh := relay != "" && len(host.Route) > 1 && host.Route[0] == relay
		if refresh || (!current.ready && !current.pending) {
			request := *current
			request.pending = true
			h.remoteAttention[host.ID] = &request
			go h.fetchRemoteAttention(host.ID, &request)
		}
	}
	for id, current := range h.remoteAttention {
		if !connected[id] {
			changed = changed || len(current.items) != 0
			delete(h.remoteAttention, id)
		}
	}
	if changed {
		h.broadcastAttentionLocked()
	}
}

func (h *Handler) receiveRemoteAttention(hostID string, payload json.RawMessage) {
	if h.opts.Attention == nil || h.opts.Federation == nil {
		return
	}
	var message attentionEnvelope
	if json.Unmarshal(payload, &message) != nil || message.Items == nil {
		return
	}
	h.attentionMu.Lock()
	for _, host := range h.federationHosts() {
		if host.ID != hostID || !canRelayAttention(host) {
			continue
		}
		h.setRemoteAttentionLocked(hostID, host.Name, message.Items, false)
		h.attentionMu.Unlock()
		h.syncRemoteAttention(hostID)
		return
	}
	h.attentionMu.Unlock()
}

func (h *Handler) fetchRemoteAttention(hostID string, request *remoteAttentionSnapshot) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := h.opts.Federation.Call(ctx, hostID, json.RawMessage(`{"t":"list_attention"}`))
	var message attentionEnvelope
	ok := err == nil && json.Unmarshal(raw, &message) == nil
	// Only fall back for an unimplemented command, not an access denial or
	// a network error. The legacy protocol knows system cards only.
	legacy := ok && message.T == "ack" && message.Error == "list_attention not implemented yet"
	h.attentionMu.Lock()
	defer h.attentionMu.Unlock()
	if h.remoteAttention[hostID] != request {
		return // A newer push/fetch or a disconnect superseded this response.
	}
	request.pending = false
	if ok && message.T == "attention_feed" && message.Items != nil {
		h.setRemoteAttentionLocked(hostID, request.name, message.Items, false)
	} else if legacy {
		h.mu.Lock()
		items, known := h.remoteNotifications[hostID]
		h.mu.Unlock()
		h.setRemoteAttentionLocked(hostID, request.name, legacyAttention(items), true)
		if !known {
			go h.fetchHostNotifications(hostID)
		}
	}
}

func legacyAttention(items []notifications.Notification) []attention.Item {
	out := make([]attention.Item, 0, len(items))
	for _, item := range items {
		out = append(out, attention.FromNotification(item))
	}
	return out
}

func (h *Handler) updateLegacyAttention(hostID string, items []notifications.Notification) {
	if h.opts.Attention == nil {
		return
	}
	h.attentionMu.Lock()
	defer h.attentionMu.Unlock()
	if current := h.remoteAttention[hostID]; current != nil && current.legacy {
		h.setRemoteAttentionLocked(hostID, current.name, legacyAttention(items), true)
	}
}

func (h *Handler) setRemoteAttentionLocked(hostID, name string, items []attention.Item, legacy bool) {
	var own []attention.Item
	for _, item := range items {
		if item.HostID != "" || item.ResolvedAt != 0 {
			continue
		}
		if _, _, nested := SplitRemoteSessionID(item.ID); nested {
			continue
		}
		item.HostID, item.HostName = hostID, name
		item.ID = remoteSessionID(hostID, item.ID)
		if item.Subject != "" && attention.SessionKind(item.Kind) {
			item.Subject = remoteSessionID(hostID, item.Subject)
		}
		// Session and proposal commands already carry the owning route. Only
		// system_notification_action needs a namespaced source ID.
		switch item.Kind {
		case "paddler_proposal", "trigger_proposal":
		default:
			if item.SourceRef != "" && (!attention.SessionKind(item.Kind) || item.Kind == "request_attention") {
				item.SourceRef = remoteSessionID(hostID, item.SourceRef)
			}
		}
		own = append(own, item)
	}
	old := h.remoteAttention[hostID]
	h.remoteAttention[hostID] = &remoteAttentionSnapshot{name: name, items: own, ready: true, legacy: legacy}
	if (old == nil && len(own) != 0) || (old != nil && !reflect.DeepEqual(old.items, own)) {
		h.broadcastAttentionLocked()
	}
}

func (c *connection) updateAttention(m clientMessage) {
	if hostID, localID, ok := SplitRemoteSessionID(m.NotificationID); ok {
		m.HostID, m.NotificationID = hostID, localID
		c.forwardFederation(m)
		return
	}
	if c.server.opts.UpdateAttention == nil {
		c.commandError(m, errors.New("notification menus are unavailable"))
		return
	}
	if err := c.server.opts.UpdateAttention(context.Background(), AttentionUpdate{ID: m.NotificationID,
		Action: m.Action, Until: m.Until, Bin: m.Bin, Rank: m.Rank, Version: m.AttentionVersion}); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, "")
}
