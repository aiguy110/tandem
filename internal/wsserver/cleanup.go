package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/registry"
)

// listCleanupTimeout bounds one cleanup listing; inspecting a slow or hung
// repository must not hold the reply forever.
const listCleanupTimeout = 2 * time.Minute

func (c *connection) listCleanup(m clientMessage) {
	idleAfter := registry.DefaultCleanupIdleAfter
	if m.IdleHours > 0 {
		idleAfter = time.Duration(m.IdleHours * float64(time.Hour))
	}
	ctx, cancel := context.WithTimeout(context.Background(), listCleanupTimeout)
	defer cancel()
	report, err := c.server.opts.Registry.CleanupList(ctx, idleAfter)
	if err != nil {
		slog.Warn("cleanup list failed", "connection_id", c.id, "idle_after", idleAfter.String(), "error", err)
		c.send(cleanupListMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(cleanupListMessage{reply: replyTo(m), Report: report})
}

func (c *connection) cleanupDiskUsage(m clientMessage) {
	du, err := c.server.opts.Registry.CleanupDiskUsage(context.Background(), m.Path)
	if err != nil {
		slog.Warn("cleanup disk usage failed", "connection_id", c.id, "path", m.Path, "error", err)
		c.send(cleanupDiskUsageMessage{reply: replyTo(m), Path: m.Path, Error: err.Error()})
		return
	}
	c.send(cleanupDiskUsageMessage{reply: replyTo(m), Path: m.Path, Usage: &du})
}

func (c *connection) cleanupAction(m clientMessage) {
	if m.SessionID == "" && m.Path == "" {
		c.commandError(m, errors.New("sessionId or path is required"))
		return
	}
	var children []string
	if m.SessionID != "" {
		children = c.server.opts.Registry.SubagentIDs(m.SessionID)
	}
	err := c.server.opts.Registry.CleanupApply(context.Background(), registry.CleanupAction{
		Action: m.Action, SessionID: m.SessionID, Path: m.Path, AcceptLoss: m.AcceptLoss,
	})
	if err != nil {
		c.commandError(m, err)
		return
	}
	if m.SessionID != "" {
		c.server.broadcastClosed(m.SessionID)
		for _, child := range children {
			c.server.broadcastClosed(child)
		}
		if c.server.opts.Federation != nil || len(children) > 0 {
			c.server.broadcastAgents()
		}
	}
	c.commandAck(m, m.SessionID)
}
