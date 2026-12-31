package wsserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/invites"
)

// Invites links agents with agents on hosts outside the fleet.
type Invites interface {
	Create(ctx context.Context, agent string, sc invites.Scope) (ticket string, info invites.Info, err error)
	Check(ctx context.Context, ticket string) (invites.Preview, error)
	Redeem(ctx context.Context, ticket, agent, alias string, sc invites.Scope) (invites.Info, error)
	List(agent string) ([]invites.Info, error)
	Revoke(id string) (invites.Info, error)
	Relays() invites.Relays
	SetRelays(config.RelayConfig) (invites.Relays, error)
}

// BroadcastInvitesChanged tells invite views to refresh. It says nothing about
// the invites: a host that may only view this one hears it too.
func (h *Handler) BroadcastInvitesChanged() {
	h.broadcast(map[string]any{"t": "invites_changed"}, nil)
}

// inviteTimeout covers waiting for a relay and two requests to a slow peer.
const inviteTimeout = 100 * time.Second

// handleInvite serves invite_* and relay_settings, which only people send:
// agents have no tool for them. A ticket is a credential, so it is never logged and
// only its creator's browser gets it.
func (c *connection) handleInvite(m clientMessage) {
	svc := c.server.opts.Invites
	if svc == nil {
		c.commandError(m, errors.New("invites are unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), inviteTimeout)
	defer cancel()
	agent := m.SessionID
	if m.Slug != "" {
		agent = "paddler:" + m.Slug
	}
	scope := invites.Scope{BudgetIn: m.BudgetIn, BudgetOut: m.BudgetOut, Lifetime: time.Duration(m.LifetimeSec) * time.Second}
	reply := map[string]any{"t": m.T}
	var err error
	if (m.T == "invite_create" || m.T == "invite_redeem") && agent == "" {
		err = errors.New("name the session or paddler to link")
	}
	if err == nil {
		switch m.T {
		case "invite_create":
			reply["ticket"], reply["invite"], err = svc.Create(ctx, agent, scope)
		case "invite_check":
			reply["preview"], err = svc.Check(ctx, m.Ticket)
		case "invite_redeem":
			reply["invite"], err = svc.Redeem(ctx, m.Ticket, agent, m.Alias, scope)
		case "invite_list":
			reply["invites"], err = svc.List(agent)
		case "invite_revoke":
			reply["invite"], err = svc.Revoke(m.InviteID)
		case "relay_settings":
			if m.Relays == nil {
				reply["relays"] = svc.Relays()
			} else {
				reply["relays"], err = svc.SetRelays(*m.Relays)
			}
		default:
			err = fmt.Errorf("unknown invite command %q", m.T)
		}
	}
	if err != nil {
		slog.Warn("invite browser action failed", "type", m.T, "endpoint", agent, "grant", m.InviteID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(withCorr(reply, m.CorrID))
}
