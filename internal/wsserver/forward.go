package wsserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
)

// Federation is the parent-side transport used for host-qualified browser
// protocol requests. The payload is intentionally an opaque browser envelope
// so new commands (including history/resume and browser controls) do not need
// a parallel federation RPC definition.
type Federation interface {
	Hosts() []federation.Host
	Call(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

type FederationEvents interface {
	Subscribe(func(string, json.RawMessage)) func()
}

func (h *Handler) broadcastFederationEvent(hostID string, payload json.RawMessage) {
	var envelope hostMessage
	if json.Unmarshal(payload, &envelope) != nil {
		return
	}
	normalizeSessionEnvelope(envelope)
	if envelope["t"] == "attention_feed" {
		h.receiveRemoteAttention(hostID, payload)
		return
	}
	if envelope["t"] == "system_notifications" {
		var relayed struct {
			Notifications []notifications.Notification `json:"notifications"`
		}
		if json.Unmarshal(payload, &relayed) != nil {
			return
		}
		h.setRemoteNotifications(hostID, relayed.Notifications)
		// A host folds its own descendants' notifications into the list it
		// pushes, so a change there is the only signal that one of theirs
		// changed. Those hosts are tracked under their own route IDs; re-read
		// them so an entry withdrawn two hops away does not linger here.
		h.refreshDescendantNotifications(hostID)
		return
	}
	// A relayed "hosts" list is the remote daemon's own view of its fleet (it
	// follows e.g. a forwarded notification action). Forwarding it would make
	// browsers replace this daemon's host list with the remote's, dropping the
	// remote itself and rendering it offline. Treat it as a change signal.
	if envelope["t"] == "federation_hosts_changed" || envelope["t"] == "hosts" {
		if envelope["t"] == "hosts" {
			slog.Debug("replacing relayed remote hosts list with local view", "host_id", hostID)
		}
		h.syncHostNotifications()
		h.syncRemoteAttention("")
		h.broadcastHosts()
		// Sessions on hosts reached through a relay arrive only inside its
		// topology, so a topology change can be the sole signal that one of
		// their sessions opened or closed.
		h.broadcastAgents()
		return
	}
	if envelope["t"] == "agents" {
		h.broadcastAgents()
		return
	}
	// Only daemons act on it, so it goes on to the hosts beyond this one.
	if envelope["t"] == EventsLogged {
		h.sendEventsLogged(hostID)
		return
	}
	// A reconnected host lost every subscription its previous tunnel carried.
	// A relayed "resubscribe" is an intermediate reporting the same for one
	// of its descendants, which this daemon reaches as hostID.
	if envelope["t"] == "federation_host_connected" || envelope["t"] == "resubscribe" {
		h.requestRemoteResubscribe(hostID)
		return
	}
	remoteID := ""
	if sessionID, ok := envelope["sessionId"].(string); ok && sessionID != "" {
		remoteID = remoteSessionID(hostID, sessionID)
		envelope["sessionId"] = remoteID
		envelope["agentId"] = remoteID
	}
	envelope["hostId"] = hostID
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		if !h.sees(c.scope)(hostID) {
			continue
		}
		if remoteID != "" {
			c.mu.Lock()
			_, subscribed := c.remoteSubs[remoteID]
			if envelope["t"] == "agent_closed" {
				delete(c.remoteSubs, remoteID)
			}
			c.mu.Unlock()
			if !subscribed {
				continue
			}
		}
		if envelope["t"] == "browser_frame" && remoteID != "" {
			c.queueFrame(remoteID, envelope.encode())
			continue
		}
		c.sendHost(envelope)
	}
}

// requestRemoteResubscribe asks every connection subscribed to a session on
// hostID to subscribe again. Only the client knows its channels and last
// seen seq, so it re-sends the subscribe and replays whatever it missed.
func (h *Handler) requestRemoteResubscribe(hostID string) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	notified := 0
	for _, c := range connections {
		var sessionIDs []string
		c.mu.Lock()
		for remoteID := range c.remoteSubs {
			if owner, _, ok := SplitRemoteSessionID(remoteID); ok && owner == hostID {
				sessionIDs = append(sessionIDs, remoteID)
			}
		}
		c.mu.Unlock()
		if len(sessionIDs) == 0 {
			continue
		}
		sort.Strings(sessionIDs)
		c.send(resubscribeMessage{HostID: hostID, SessionIDs: sessionIDs})
		notified++
	}
	slog.Info("requested resubscribe after remote host reconnect", "host_id", hostID, "connections", notified)
}

// routeRemote relays a command to the host it names without letting a slow host
// hold up what does not depend on it.
func (c *connection) routeRemote(cmd command, m clientMessage) {
	if cmd.lane != laneSubscriptions {
		if cmd.parallelForward {
			go c.forwardFederation(m)
			return
		}
		c.forwardFederation(m)
		return
	}
	// Fleet reconnects must not hold local commands behind an offline
	// host's timeout. Chain each remote session's subscription changes
	// so subscribe/unsubscribe still execute in browser order.
	key := remoteSessionID(m.HostID, m.SessionID)
	c.mu.Lock()
	if c.remoteSubscriptionTails == nil {
		c.remoteSubscriptionTails = make(map[string]chan struct{})
	}
	previous := c.remoteSubscriptionTails[key]
	completed := make(chan struct{})
	c.remoteSubscriptionTails[key] = completed
	c.mu.Unlock()
	slog.Debug("remote subscription queued without blocking browser commands", "type", m.T, "host_id", m.HostID, "session_id", m.SessionID, "waiting_for_previous", previous != nil)
	go func() {
		defer close(completed)
		if previous != nil {
			select {
			case <-previous:
			case <-c.done:
				return
			}
		}
		select {
		case <-c.done:
			return
		default:
		}
		c.forwardFederation(m)
		c.mu.Lock()
		if c.remoteSubscriptionTails[key] == completed {
			delete(c.remoteSubscriptionTails, key)
		}
		c.mu.Unlock()
	}()
}

// forwardFederation carries a host-qualified browser request over the
// persistent child tunnel. The child's loopback bridge returns the ordinary
// browser response unchanged, which preserves commands added after this code.
func (c *connection) forwardFederation(m clientMessage) {
	if !c.server.sees(c.scope)(m.HostID) {
		slog.Warn("refused a command for a host outside the connection's scope", "connection_id", c.id, "scope", c.scope, "type", m.T, "host_id", m.HostID, "origin", m.FederationOrigin)
		c.commandError(m, fmt.Errorf("unknown host %q", m.HostID))
		return
	}
	// Reserve at the parent as well: older children may ignore requestId.
	// A lost federation result remains uncertain rather than forwarding twice.
	requestKey := ""
	if m.RequestID != "" && (m.T == "prompt" || m.T == "steer" || m.T == "aside") {
		db := c.server.opts.PromptRequests
		if db == nil || len(m.RequestID) > 128 {
			c.commandError(m, errors.New("prompt deduplication unavailable"))
			return
		}
		requestKey = remoteSessionID(m.HostID, m.SessionID)
		payload, _ := json.Marshal([]any{m.T, m.Text, m.Blocks, m.IncludeQueue})
		hash := sha256.Sum256(payload)
		claimed, result, err := db.ClaimPromptRequest(requestKey, m.RequestID, hex.EncodeToString(hash[:]))
		if err != nil {
			c.commandError(m, err)
			return
		}
		if !claimed {
			var reply hostMessage
			if err := json.Unmarshal([]byte(result), &reply); err != nil {
				c.commandError(m, err)
				return
			}
			slog.Info("duplicate remote prompt reconciled", "session_id", requestKey, "request_id", m.RequestID)
			c.sendHost(reply.answering(m.CorrID))
			return
		}
	}

	if c.server.opts.Federation == nil {
		c.commandError(m, errors.New("remote hosts are unavailable"))
		return
	}
	hostID := m.HostID
	routeLogArgs := []any{"type", m.T, "host_id", hostID, "session_id", m.SessionID}
	routedDeleteWorktree := true
	if m.DeleteWorktree != nil {
		routedDeleteWorktree = *m.DeleteWorktree
	}
	if m.T == "close_agent" {
		routeLogArgs = append(routeLogArgs, "force", m.Force, "delete_worktree", routedDeleteWorktree, "deinit_submodules", m.DeinitSubmodules)
	}
	slog.Info("routing browser command to remote host", routeLogArgs...)
	if m.T == "spawn_agent" && m.Spec.HandoffFrom != "" {
		if sourceHostID, sourceSessionID, ok := SplitRemoteSessionID(m.Spec.HandoffFrom); ok {
			if sourceHostID != hostID {
				c.commandError(m, fmt.Errorf("hand-off source is on host %s, not target host %s", sourceHostID, hostID))
				return
			}
			// The destination daemon knows its session by the host-local id.
			m.Spec.HandoffFrom = sourceSessionID
		}
	}
	remoteID := ""
	if m.SessionID != "" {
		remoteID = remoteSessionID(hostID, m.SessionID)
	}
	if m.T == "subscribe" && remoteID != "" {
		// The child sends the replay snapshot before its correlated subscribe
		// acknowledgement, so install the filter before making the call.
		c.mu.Lock()
		c.remoteSubs[remoteID] = struct{}{}
		c.mu.Unlock()
	}
	// The child must execute locally; prevent its own wsserver from treating
	// this already-routed request as another federation hop.
	m.HostID, m.Spec.HostID = "", ""
	// A relayed command keeps its original requester, so the host that
	// executes it applies its access policy to that host, not to this relay.
	origin := m.FederationOrigin
	m.FederationOrigin = ""
	if origin == "" {
		for _, notice := range c.server.linkRelayedMentions(hostID, &m) {
			c.send(noticeMessage{Text: notice})
		}
	}
	payload, err := json.Marshal(m)
	if err != nil {
		c.commandError(m, err)
		return
	}
	cmd := commandTable[m.T]
	callTimeout := defaultRemoteTimeout
	if cmd.remoteTimeout != nil {
		callTimeout = cmd.remoteTimeout(m)
	}
	callCtx, cancel := context.WithTimeout(federation.WithOrigin(context.Background(), origin), callTimeout)
	defer cancel()
	var request map[string]any
	if err := json.Unmarshal(payload, &request); err != nil {
		c.commandError(m, err)
		return
	}
	if m.SessionID != "" {
		request["agentId"] = m.SessionID
	}
	if cmd.remoteRequest != nil {
		cmd.remoteRequest(m, request)
	}
	payload, err = json.Marshal(request)
	if err != nil {
		c.commandError(m, err)
		return
	}
	response, err := c.server.opts.Federation.Call(callCtx, hostID, payload)
	if cmd.afterRemote != nil {
		defer func() { go cmd.afterRemote(c, hostID) }()
	}
	if err != nil {
		if m.T == "subscribe" && remoteID != "" && errors.Is(err, context.DeadlineExceeded) {
			// The command reached a connected tunnel and is still queued on
			// the child, which will finish it and stream the replay and live
			// events as ordinary events. Dropping the filter here would discard
			// them, leaving this view frozen while commands keep working.
			slog.Warn("remote subscribe timed out; keeping live filter for the child's late replay", "host_id", hostID, "session_id", m.SessionID, "timeout", callTimeout)
			return
		}
		if m.T == "subscribe" && remoteID != "" && errors.Is(err, federation.ErrConnectionLost) {
			// The kept remoteSubs entry gets the client a resubscribe request
			// when the host reconnects, so there is nothing to report. Returning
			// now is what lets that resubscribe run: it queues behind this one.
			slog.Info("remote subscribe lost with its connection; resubscribing on reconnect", "host_id", hostID, "session_id", m.SessionID)
			return
		}
		// A failed subscribe keeps its remoteSubs entry: the client still wants
		// the session, and the entry is what gets it a resubscribe request once
		// the host is reachable again.
		slog.Warn("remote browser command failed", "type", m.T, "host_id", hostID, "session_id", m.SessionID, "error", err)
		c.commandError(m, err)
		return
	}
	slog.Info("remote browser command completed", "type", m.T, "host_id", hostID, "session_id", m.SessionID)
	var envelope hostMessage
	if err := json.Unmarshal(response, &envelope); err != nil {
		c.commandError(m, fmt.Errorf("remote host returned invalid protocol response: %w", err))
		return
	}
	if remoteErr, _ := envelope["error"].(string); remoteErr != "" {
		slog.Warn("remote browser command returned error", append(routeLogArgs, "error", remoteErr)...)
	}
	normalizeSessionEnvelope(envelope)
	// Parent corrIds are authoritative. A stale or malicious child response
	// must not satisfy a different browser request.
	if m.CorrID != nil {
		envelope["corrId"] = json.RawMessage(append([]byte(nil), m.CorrID...))
	}
	if sessionID, ok := envelope["sessionId"].(string); ok && sessionID != "" {
		envelope["sessionId"] = remoteSessionID(hostID, sessionID)
		envelope["agentId"] = envelope["sessionId"]
	}
	envelope["hostId"] = hostID
	if cmd.remoteReply != nil {
		cmd.remoteReply(c, m, hostID, envelope)
	}
	if m.T == "unsubscribe" && remoteID != "" {
		c.mu.Lock()
		delete(c.remoteSubs, remoteID)
		c.mu.Unlock()
	}
	if requestKey != "" {
		encoded, _ := json.Marshal(envelope)
		if err := c.server.opts.PromptRequests.CompletePromptRequest(requestKey, m.RequestID, string(encoded)); err != nil {
			slog.Error("remote prompt receipt persistence failed", "session_id", requestKey, "request_id", m.RequestID, "error", err)
			c.commandError(m, errors.New("remote prompt receipt could not be saved; check the chat and queue before retrying"))
			return
		}
	}
	c.sendHost(envelope)
}

// remoteSessionID namespaces a host-local identifier. Session IDs are the main
// use; system-notification IDs share the encoding so SplitRemoteSessionID can
// route an action back to the host that raised it. The parts stay readable
// on purpose — these IDs surface in the UI, and a host ID never contains the
// "~" separator (federation.ValidHostID enforces that), so the session ID is
// simply the remainder and may contain anything.
func remoteSessionID(hostID, sessionID string) string {
	// An intermediate already namespaces a descendant for its own browser.
	// Each higher layer must replace that namespace rather than wrapping it,
	// otherwise a three-hop fleet produces fed~A~fed~B~session and cannot
	// route a selected session back to the leaf cleanly.
	for {
		_, inner, ok := SplitRemoteSessionID(sessionID)
		if !ok {
			break
		}
		sessionID = inner
	}
	return remoteIDPrefix + hostID + "~" + sessionID
}

const remoteIDPrefix = "fed~"

// legacyRemoteIDPrefix is the original base64 encoding of the same pair. It is
// still decoded so IDs held by an already-open browser tab (or an in-flight
// notification action) keep routing after an upgrade.
const legacyRemoteIDPrefix = "federation~"

// SplitRemoteSessionID decodes a namespaced federated session ID back into the
// owning host and that host's local session ID.
func SplitRemoteSessionID(id string) (hostID, sessionID string, ok bool) {
	if rest, found := strings.CutPrefix(id, remoteIDPrefix); found {
		host, agent, split := strings.Cut(rest, "~")
		if !split || host == "" || agent == "" {
			return "", "", false
		}
		return host, agent, true
	}
	rest, found := strings.CutPrefix(id, legacyRemoteIDPrefix)
	if !found {
		return "", "", false
	}
	encodedHost, encodedAgent, split := strings.Cut(rest, "~")
	if !split {
		return "", "", false
	}
	host, err := base64.RawURLEncoding.DecodeString(encodedHost)
	if err != nil || len(host) == 0 {
		return "", "", false
	}
	agent, err := base64.RawURLEncoding.DecodeString(encodedAgent)
	if err != nil || len(agent) == 0 {
		return "", "", false
	}
	return string(host), string(agent), true
}
