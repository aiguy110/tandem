package wsserver

import (
	"context"
	"errors"
	"time"

	"github.com/aiguy110/tandem/internal/mcpauth"
)

var mcpAuthCommands = commands{
	"list_mcp_servers":    {run: (*connection).handleMCPAuth},
	"begin_mcp_auth":      {run: (*connection).handleMCPAuth},
	"sign_out_mcp_server": {run: (*connection).handleMCPAuth},
	"recheck_mcp_server":  {run: (*connection).handleMCPAuth},
}

//wire:command begin_mcp_auth
type beginMCPAuthCommand struct {
	ID string `json:"id"`
	// Origin is where the sign-in returns to.
	Origin string `json:"origin"`
	anyCommand
}

// MCPAuth is the daemon's OAuth holder for remote MCP servers; see
// internal/mcpauth and docs/mcp-auth.md.
type MCPAuth interface {
	List() []mcpauth.Status
	Begin(ctx context.Context, key, redirectOrigin string) (string, error)
	SignOut(key string) error
	Recheck(ctx context.Context, key string) error
}

var errMCPAuthUnavailable = errors.New("MCP authorization is unavailable")

func (c *connection) handleMCPAuth(m clientMessage) {
	auth := c.server.opts.MCPAuth
	switch m.T {
	case "list_mcp_servers":
		if auth == nil {
			c.send(mcpServersMessage{reply: replyTo(m), Error: errMCPAuthUnavailable.Error()})
			return
		}
		c.send(mcpServersMessage{reply: replyTo(m), Servers: auth.List()})
	case "begin_mcp_auth":
		if auth == nil {
			c.send(mcpAuthURLMessage{reply: replyTo(m), Error: errMCPAuthUnavailable.Error()})
			return
		}
		// Discovery and client registration are network round trips; keep
		// them off this browser's command loop.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			authURL, err := auth.Begin(ctx, m.ID, m.Origin)
			if err != nil {
				c.send(mcpAuthURLMessage{reply: replyTo(m), Error: err.Error()})
				return
			}
			c.send(mcpAuthURLMessage{reply: replyTo(m), URL: authURL})
		}()
	case "sign_out_mcp_server":
		if auth == nil {
			c.commandError(m, errMCPAuthUnavailable)
			return
		}
		if err := auth.SignOut(m.ID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, "")
	case "recheck_mcp_server":
		if auth == nil {
			c.commandError(m, errMCPAuthUnavailable)
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := auth.Recheck(ctx, m.ID); err != nil {
				c.commandError(m, err)
				return
			}
			c.commandAck(m, "")
		}()
	}
}

// BroadcastMCPServers pushes the current MCP server auth states to every
// browser so an open MCP servers panel follows sign-ins, refreshes, and
// revocations without polling.
func (h *Handler) BroadcastMCPServers() {
	if h.opts.MCPAuth == nil {
		return
	}
	h.broadcast(mcpServersMessage{Servers: h.opts.MCPAuth.List()}, nil)
}
