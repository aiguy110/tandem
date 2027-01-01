package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/wire"
)

var notificationCommands = commands{
	"list_system_notifications": {run: (*connection).listSystemNotifications, parallelForward: true},
	// An action can spawn a session (the updater's setup agent) or download and
	// verify a release, so it gets a spawn's budget.
	"system_notification_action": {run: (*connection).systemNotificationAction, lane: laneOwn, remoteTimeout: spawnTimeout, afterRemote: (*connection).rereadHostNotifications},
}

//wire:command system_notification_action
type systemNotificationActionCommand struct {
	NotificationID string `json:"notificationId"`
	Action         string `json:"action"`
	anyCommand
}

func (c *connection) sendSystemNotifications(corrID json.RawMessage) {
	c.send(systemNotificationsMessage{reply: reply{CorrID: corrID}, Notifications: c.server.systemNotifications(c.server.sees(c.scope))})
}

// systemNotifications merges this daemon's own notifications with those
// relayed from connected agent hosts. A remote item keeps the host's title and
// message but carries a host-namespaced ID, so acting on it routes back over
// the tunnel to the daemon that raised it rather than hitting the parent's own
// update service.
func (h *Handler) systemNotifications(see func(string) bool) []notifications.Notification {
	items := []notifications.Notification{}
	if h.opts.Notifications != nil {
		items = h.opts.Notifications.List()
	}
	names := map[string]string{}
	if h.opts.Federation != nil {
		for _, host := range h.opts.Federation.Hosts() {
			names[host.ID] = host.Name
		}
	}
	h.mu.Lock()
	hostIDs := make([]string, 0, len(h.remoteNotifications))
	for hostID := range h.remoteNotifications {
		if see(hostID) {
			hostIDs = append(hostIDs, hostID)
		}
	}
	sort.Strings(hostIDs)
	for _, hostID := range hostIDs {
		for _, item := range h.remoteNotifications[hostID] {
			item.ID = remoteSessionID(hostID, item.ID)
			item.HostID, item.HostName = hostID, names[hostID]
			items = append(items, item)
		}
	}
	h.mu.Unlock()
	return items
}

// setRemoteNotifications records a host's own notifications, and broadcasts a
// change. Two hosts that are paired in both directions receive each other's
// broadcasts, so answering a list that changed nothing would never end.
//
// Entries the host relays for its descendants are dropped: this daemon reaches
// each descendant under its route ID and tracks its list there, so keeping the
// relayed copy would show the same notification twice, once with a stale
// snapshot.
func (h *Handler) setRemoteNotifications(hostID string, items []notifications.Notification) {
	own := make([]notifications.Notification, 0, len(items))
	for _, item := range items {
		if _, _, nested := SplitRemoteSessionID(item.ID); nested {
			continue
		}
		own = append(own, item)
	}
	h.mu.Lock()
	changed := !slices.EqualFunc(h.remoteNotifications[hostID], own, func(a, b notifications.Notification) bool { return reflect.DeepEqual(a, b) })
	h.remoteNotifications[hostID] = own
	h.mu.Unlock()
	h.updateLegacyAttention(hostID, own)
	if changed {
		h.broadcastSystemNotifications(nil)
	}
}

// refreshDescendantNotifications re-reads the notifications of every connected
// host reached through the direct child hostID.
func (h *Handler) refreshDescendantNotifications(hostID string) {
	if h.opts.Federation == nil {
		return
	}
	for _, host := range h.opts.Federation.Hosts() {
		if host.Upstream || host.Status != "connected" || len(host.Route) < 2 || host.Route[0] != hostID {
			continue
		}
		go h.fetchHostNotifications(host.ID)
	}
}

// syncHostNotifications reconciles the relayed snapshots with the hosts that
// are actually connected: a disconnected host's notifications are dropped, and
// a newly connected one is asked for its current list. The initial fetch
// matters because a host only pushes its notifications when they change, so an
// update it noticed before this parent's tunnel existed would be invisible.
func (h *Handler) syncHostNotifications() {
	if h.opts.Federation == nil {
		return
	}
	connected := map[string]bool{}
	for _, host := range h.opts.Federation.Hosts() {
		// Hosts reached through this daemon's parent keep their
		// notifications (and the actions on them) to their own operators.
		if host.Status == "connected" && !host.Upstream {
			connected[host.ID] = true
		}
	}
	h.mu.Lock()
	dropped := false
	for hostID := range h.remoteNotifications {
		if !connected[hostID] {
			delete(h.remoteNotifications, hostID)
			dropped = true
		}
	}
	missing := make([]string, 0, len(connected))
	for hostID := range connected {
		if _, known := h.remoteNotifications[hostID]; !known {
			missing = append(missing, hostID)
		}
	}
	h.mu.Unlock()
	if dropped {
		h.broadcastSystemNotifications(nil)
	}
	for _, hostID := range missing {
		go h.fetchHostNotifications(hostID)
	}
}

func (h *Handler) fetchHostNotifications(hostID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := h.opts.Federation.Call(ctx, hostID, json.RawMessage(`{"t":"list_system_notifications"}`))
	if err != nil {
		slog.Warn("remote notification list fetch failed", "host_id", hostID, "error", err)
		return
	}
	var envelope struct {
		T             string                       `json:"t"`
		Notifications []notifications.Notification `json:"notifications"`
	}
	if json.Unmarshal(response, &envelope) != nil || envelope.T != "system_notifications" {
		slog.Warn("remote notification list fetch returned an unexpected reply", "host_id", hostID)
		return
	}
	slog.Debug("remote notification list refreshed", "host_id", hostID, "count", len(envelope.Notifications))
	h.setRemoteNotifications(hostID, envelope.Notifications)
}

// broadcastSystemNotifications matches the notifications.Center subscriber
// signature; the snapshot is recomputed here because it also folds in remote
// hosts, which the Center itself knows nothing about.
func (h *Handler) broadcastSystemNotifications([]notifications.Notification) {
	h.broadcastVisible(func(see func(string) bool) wire.Message {
		return systemNotificationsMessage{Notifications: h.systemNotifications(see)}
	})
}

func (c *connection) listSystemNotifications(m clientMessage) {
	// Pick up any host that connected before this parent cached its
	// notifications; the reply below carries whatever is already known.
	go c.server.syncHostNotifications()
	c.sendSystemNotifications(m.CorrID)
}

func (c *connection) systemNotificationAction(m clientMessage) {
	// A host-namespaced ID belongs to the daemon that raised it, whose
	// own update service owns the install/restart sequence.
	if hostID, localID, ok := SplitRemoteSessionID(m.NotificationID); ok {
		m.HostID, m.NotificationID = hostID, localID
		c.forwardFederation(m)
		return
	}
	if c.server.opts.NotificationAction == nil {
		c.commandError(m, errors.New("notification actions are unavailable"))
		return
	}
	sessionID, err := c.server.opts.NotificationAction(context.Background(), m.NotificationID, m.Action)
	if err != nil {
		c.commandError(m, err)
		return
	}
	if sessionID != "" {
		// The action spawned a session (the updater's setup agent) outside
		// the spawn commands. Other browsers, and a federation parent whose
		// view of this host is the snapshot carried by this broadcast, learn
		// of it only here. Broadcast before the ack so the snapshot leaves
		// ahead of the reply a parent will focus the returned ID from.
		slog.Info("notification action spawned session", "notification_id", m.NotificationID, "action", m.Action, "session_id", sessionID)
		c.server.broadcastAgents()
	}
	c.commandAck(m, sessionID)
	if c.server.opts.Federation != nil {
		c.send(hostsMessage{Hosts: c.server.hostsFor(c.scope)})
	}
}

// rereadHostNotifications follows an action sent to hostID. Whatever the action
// did (or failed to do because the entry was already gone), the host's list may
// have changed. Re-read it rather than trusting a push to arrive under this
// host's ID: hosts reached through another daemon only push as part of that
// daemon's list.
func (c *connection) rereadHostNotifications(hostID string) {
	c.server.fetchHostNotifications(hostID)
}
