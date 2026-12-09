package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/identity"
)

type Identities interface {
	List(context.Context) (identity.Roster, error)
	Create(context.Context, identity.CreateRequest) error
	Register(context.Context, string) error
	Action(context.Context, string, string) error
	Files(context.Context, string) (identity.Files, error)
	Update(context.Context, string, *string, *string) error
	History(context.Context, string) ([]identity.Commit, error)
	Revert(context.Context, string, string) error
	Promote(context.Context, string) error
	Resolve(context.Context, string, bool, *string, *string) error
}

func (c *connection) handleIdentities(m clientMessage) {
	svc := c.server.opts.Identities
	if svc == nil {
		c.sendIdentityError(m, errors.New("identities are unavailable"))
		return
	}
	timeout := 30 * time.Second
	if m.T == "identity_action" && m.Action == "new_session" {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var err error
	switch m.T {
	case "list_identities":
		var roster identity.Roster
		roster, err = svc.List(ctx)
		if err == nil {
			c.send(withCorr(identityEnvelope(roster), m.CorrID))
			return
		}
	case "identity_create":
		req := m.CreateRequest
		req.Name, req.Profile = m.Name, m.Profile
		err = svc.Create(ctx, req)
	case "identity_register":
		err = svc.Register(ctx, m.Home)
	case "identity_action":
		err = svc.Action(ctx, m.Slug, m.Action)
	case "identity_files":
		var files identity.Files
		files, err = svc.Files(ctx, m.Slug)
		if err == nil {
			c.send(withCorr(map[string]any{"t": "identity_files", "slug": files.Slug, "identityMd": files.IdentityMd, "memoryMd": files.MemoryMd}, m.CorrID))
			return
		}
	case "identity_update":
		err = svc.Update(ctx, m.Slug, m.IdentityMd, m.MemoryMd)
	case "identity_history":
		var history []identity.Commit
		history, err = svc.History(ctx, m.Slug)
		if err == nil {
			c.send(withCorr(map[string]any{"t": "identity_history", "slug": m.Slug, "commits": history}, m.CorrID))
			return
		}
	case "identity_revert":
		err = svc.Revert(ctx, m.Slug, m.SHA)
	case "identity_promote":
		err = svc.Promote(ctx, m.SessionID)
	case "identity_proposal_resolve":
		if m.Approve == nil {
			err = errors.New("approve is required")
		} else {
			err = svc.Resolve(ctx, m.ID, *m.Approve, m.IdentityMd, m.MemoryMd)
		}
	}
	if err != nil {
		c.sendIdentityError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": "ack", "ok": true}, m.CorrID))
}

func (c *connection) sendIdentityError(m clientMessage, err error) {
	slog.Warn("identity browser command failed", "connection_id", c.id, "type", m.T, "identity", m.Slug, "session_id", m.SessionID, "action", m.Action)
	c.send(withCorr(map[string]any{"t": "ack", "ok": false, "error": err.Error()}, m.CorrID))
}

func identityEnvelope(roster identity.Roster) map[string]any {
	return map[string]any{"t": "identities", "identities": roster.Identities, "available": roster.Available, "proposals": roster.Proposals}
}

// BroadcastIdentities sends the current identity and proposal roster as an
// ordinary host-wide event. The federation bridge stamps the sender's hostId.
func (h *Handler) BroadcastIdentities() {
	if h.opts.Identities == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	roster, err := h.opts.Identities.List(ctx)
	if err != nil {
		slog.Warn("identity roster broadcast failed", "error", err)
		return
	}
	h.broadcast(identityEnvelope(roster), nil)
}

// BroadcastIdentitySessionClosed handles sessions closed outside a browser
// close command, when their identity rotates or is archived.
func (h *Handler) BroadcastIdentitySessionClosed(sessionID string) {
	h.broadcastClosed(sessionID)
	h.broadcastAgents()
}
