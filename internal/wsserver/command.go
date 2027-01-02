package wsserver

import (
	"fmt"
	"log/slog"
	"time"
)

// command is how the daemon serves one message a browser or another host sends.
// To add a message, add its entry to its feature's commands, next to the
// handler, and give it an access level in internal/federation/access.go.
type command struct {
	// run serves the command on this host.
	run func(*connection, clientMessage)
	// lane is the worker of the connection that takes the command, including
	// one for another host. laneFor overrides it per message.
	lane    lane
	laneFor func(clientMessage) lane
	// background serves the command in a goroutine, for work that would hold
	// up the connection's other commands and that none of them waits for.
	background bool
	// local commands are never relayed: a hostId is only an argument.
	local bool
	// parallelForward relays the command concurrently with the connection's
	// other commands: for read-only listings, which may take a child a while (a
	// repository scan), and for commands that may wait long for another host.
	// Their replies are correlated or idempotent snapshots, so reordering them
	// is harmless.
	parallelForward bool
	// remoteTimeout is how long another host may take; nil means
	// defaultRemoteTimeout.
	remoteTimeout func(clientMessage) time.Duration
	// remoteRequest corrects the relayed request, whose fields are those of
	// clientMessage, where the command gives a field another meaning.
	remoteRequest func(m clientMessage, request map[string]any)
	// remoteReply sees another host's reply before the browser gets it.
	remoteReply func(c *connection, m clientMessage, hostID string, reply hostMessage)
	// afterRemote runs in a goroutine once another host answered or failed.
	afterRemote func(c *connection, hostID string)
	// logReceipt is for user-initiated actions whose arrival time is worth
	// recording: when one feels stuck, comparing the browser's send time with
	// the log line separates a late send from a late daemon.
	logReceipt bool
}

// lane is where a connection's reader hands a command.
type lane int

const (
	// laneCommands runs commands one at a time, in the order received.
	laneCommands lane = iota
	// laneReader runs the command on the reader itself. It must not block.
	laneReader
	// laneSubscriptions orders changes to what the connection watches. Those
	// for another host are ordered per session instead (routeRemote).
	laneSubscriptions
	// laneBrowser orders input to the shared browser.
	laneBrowser
	// laneOwn gives each command a goroutine, also while another host serves
	// it. It is for commands that may take seconds to minutes and that nothing
	// later on the connection depends on.
	laneOwn
)

// commands are a feature's messages by their type ("t").
type commands map[string]command

// commandTable has every command. init fills it because the handlers refer to
// it themselves when they relay a command.
var commandTable = commands{}

func init() {
	for _, feature := range []commands{
		annotationCommands,
		artifactCommands,
		attentionCommands,
		audioCommands,
		automationCommands,
		browserCommands,
		cleanupCommands,
		dashboardCommands,
		diagnosticCommands,
		dirCommands,
		heldCommands,
		historyCommands,
		hostCommands,
		hostRequestCommands,
		inferenceCommands,
		inviteCommands,
		lineageCommands,
		mcpAuthCommands,
		messagingCommands,
		newSessionCommands,
		notificationCommands,
		orchestrationCommands,
		paddlerCommands,
		profileCommands,
		promptCommands,
		quickSendCommands,
		sessionCommands,
		subscriptionCommands,
		telegramCommands,
		terminalCommands,
	} {
		for name, cmd := range feature {
			if _, ok := commandTable[name]; ok {
				panic("wsserver: two handlers for command " + name)
			}
			commandTable[name] = cmd
		}
	}
}

const defaultRemoteTimeout = 30 * time.Second

func within(d time.Duration) func(clientMessage) time.Duration {
	return func(clientMessage) time.Duration { return d }
}

// spawnTimeout is for commands that start a session: a remote spawn may install
// the agent runtime before acknowledging.
func spawnTimeout(m clientMessage) time.Duration {
	if m.Spec.Paddler != nil {
		return paddlerLaunchTimeout + time.Minute
	}
	return 10 * time.Minute
}

// dispatch hands a received command to its lane.
func (c *connection) dispatch(m clientMessage) {
	cmd := commandTable[m.T]
	lane := cmd.lane
	if cmd.laneFor != nil {
		lane = cmd.laneFor(m)
	}
	switch lane {
	case laneReader:
		c.handle(m)
	case laneSubscriptions:
		c.enqueueSubscription(m)
	case laneBrowser:
		c.enqueueBrowser(m)
	case laneOwn:
		go c.handle(m)
	default:
		c.enqueueCommand(m)
	}
}

// handle serves one command: here, or on the host it names.
func (c *connection) handle(m clientMessage) {
	started := time.Now()
	defer func() {
		elapsed := time.Since(started)
		if elapsed >= 250*time.Millisecond {
			slog.Warn("websocket slow command", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "elapsed_ms", elapsed.Milliseconds())
		} else {
			slog.Debug("websocket command completed", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "elapsed_ms", elapsed.Milliseconds())
		}
	}()
	if allow := c.server.opts.AllowCommand; allow != nil && !allow(m.T) {
		c.commandError(m, fmt.Errorf("%s is not available on this daemon", m.T))
		return
	}
	cmd, known := commandTable[m.T]
	if cmd.local {
		cmd.run(c, m)
		return
	}
	if m.HostID == "" {
		m.HostID = m.Spec.HostID
	}
	if m.HostID == "" && m.SessionID != "" {
		if hostID, sessionID, ok := SplitRemoteSessionID(m.SessionID); ok {
			m.HostID, m.SessionID = hostID, sessionID
		}
	}
	if m.TargetSessionID != "" {
		// A reorder target must live on the same daemon as the moved session:
		// each host owns the order of its own sessions.
		targetHost, targetID, remote := SplitRemoteSessionID(m.TargetSessionID)
		if !remote {
			targetID = m.TargetSessionID
		}
		if targetHost != m.HostID {
			c.commandError(m, fmt.Errorf("reorder target %s is not on the same host as %s", m.TargetSessionID, m.SessionID))
			return
		}
		m.TargetSessionID = targetID
	}
	switch {
	case m.HostID != "":
		// Also an unknown command: the other host may be newer.
		c.routeRemote(cmd, m)
	case !known:
		c.send(ackMessage{reply: replyTo(m), Error: m.T + " not implemented yet"})
	case cmd.background:
		go cmd.run(c, m)
	default:
		cmd.run(c, m)
	}
}
