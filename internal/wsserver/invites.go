package wsserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/messaging"
)

// Invites links agents with agents on hosts outside the fleet, and pairs hosts.
type Invites interface {
	Create(ctx context.Context, agent string, sc invites.Scope) (ticket string, info invites.Info, err error)
	CreatePhrase(ctx context.Context, agent string, sc invites.Scope) (phrase string, info invites.Info, err error)
	Check(ctx context.Context, ticket string) (invites.Preview, error)
	Redeem(ctx context.Context, ticket, agent, alias string, sc invites.Scope) (invites.Info, error)
	List(agent string) ([]invites.Info, error)
	Revoke(id string) (invites.Info, error)
	IntroduceCreate(ctx context.Context, agent string, peer messaging.Address, gone, by string) (invites.Introduction, error)
	IntroduceAccept(ctx context.Context, agent string, peer messaging.Address, id, ticket, by string) (invites.Introduction, error)
	Relays() invites.Relays
	SetRelays(config.RelayConfig) (invites.Relays, error)

	PairCreate(ctx context.Context, want invites.HostAccess) (ticket string, info invites.HostLinkInfo, err error)
	PairCreatePhrase(ctx context.Context, want invites.HostAccess) (phrase string, info invites.HostLinkInfo, err error)
	PairCheck(ctx context.Context, ticket string) (invites.HostPreview, error)
	PairRedeem(ctx context.Context, ticket string, want invites.HostAccess) (invites.HostLinkInfo, error)
	ConfirmPairing(id string) (invites.HostLinkInfo, error)
	HostLinks() ([]invites.HostLinkInfo, error)
	SetHostGrant(id string, level federation.Level) (invites.HostLinkInfo, error)
	Unpair(id string) (invites.HostLinkInfo, error)

	TreeLinks() []federation.TreeLink
	Move(ctx context.Context, hostID string, want invites.HostAccess) (invites.HostLinkInfo, error)
	OfferMove(ctx context.Context, origin, ticket string, want invites.HostAccess) (state string, err error)
	CancelMove(origin, id string) error
	RemoveChild(hostID string) error
}

// BroadcastInvitesChanged tells views of invites and host links to refresh. It
// says nothing about them: a host that may only view this one hears it too.
func (h *Handler) BroadcastInvitesChanged() {
	h.broadcast(map[string]any{"t": "invites_changed"}, nil)
	// The host list says how each paired host is reached.
	for _, host := range h.federationHosts() {
		if host.Link != "" {
			h.broadcastHosts()
			return
		}
	}
}

// inviteTimeout covers looking up a phrase, waiting for a relay, and two
// requests to a peer, or one slow one.
const inviteTimeout = 100 * time.Second

// handleInvite serves invite_* and relay_settings, which only people send:
// agents have no tool for them. A ticket or phrase is a credential, so it is
// never logged and only its creator's browser gets it.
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
			if m.Phrase {
				reply["phrase"], reply["invite"], err = svc.CreatePhrase(ctx, agent, scope)
			} else {
				reply["ticket"], reply["invite"], err = svc.Create(ctx, agent, scope)
			}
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

// handleIntroduction serves introduction_*, which a host paired with this one
// sends when its user mentions an agent here to an agent on a third host, or
// the other way round (docs/federation.md, "Introductions"). The ticket passes
// through that host and is never logged.
func (c *connection) handleIntroduction(m clientMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), inviteTimeout)
	defer cancel()
	var intro invites.Introduction
	err := errors.New("introductions are unavailable on this host")
	if svc := c.server.opts.Invites; svc != nil {
		switch {
		case m.FederationOrigin == "" || m.To == nil:
			err = errors.New("an introduction comes from another host and names the peer")
		case m.T == "introduction_create":
			intro, err = svc.IntroduceCreate(ctx, m.SessionID, *m.To, m.InviteID, m.FederationOrigin)
		default:
			intro, err = svc.IntroduceAccept(ctx, m.SessionID, *m.To, m.InviteID, m.Ticket, m.FederationOrigin)
		}
	}
	if err != nil {
		slog.Warn("introduction failed", "type", m.T, "endpoint", m.SessionID, "grant", m.InviteID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": m.T, "introduction": intro}, m.CorrID))
}

// handleHostLink serves the host_* commands, which pair this host with others.
// Like invites, only people send them, and a ticket or phrase is never logged.
// The two exceptions, host_move_offer and host_move_cancel, come from the host
// at the other end of a tree link.
func (c *connection) handleHostLink(m clientMessage) {
	svc := c.server.opts.Invites
	if svc == nil {
		c.commandError(m, errors.New("host pairing is unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), inviteTimeout)
	defer cancel()
	reply := map[string]any{"t": m.T}
	want, err := hostAccess(m)
	if err == nil {
		switch m.T {
		case "host_pair_create":
			if m.Phrase {
				reply["phrase"], reply["link"], err = svc.PairCreatePhrase(ctx, want)
			} else {
				reply["ticket"], reply["link"], err = svc.PairCreate(ctx, want)
			}
		case "host_pair_check":
			reply["preview"], err = svc.PairCheck(ctx, m.Ticket)
		case "host_pair_redeem":
			reply["link"], err = svc.PairRedeem(ctx, m.Ticket, want)
		case "host_pair_confirm":
			reply["link"], err = svc.ConfirmPairing(m.HostLinkID)
		case "host_links":
			reply["treeLinks"] = svc.TreeLinks()
			reply["links"], err = svc.HostLinks()
		case "host_link_access":
			reply["link"], err = svc.SetHostGrant(m.HostLinkID, want.Grants)
		case "host_link_unpair":
			reply["link"], err = svc.Unpair(m.HostLinkID)
		case "host_move":
			reply["link"], err = svc.Move(ctx, m.PeerHost, want)
		case "host_move_offer":
			reply["state"], err = svc.OfferMove(ctx, m.FederationOrigin, m.Ticket, want)
		case "host_move_cancel":
			err = svc.CancelMove(m.FederationOrigin, m.HostLinkID)
		case "host_remove":
			reply["peerHost"], err = m.PeerHost, svc.RemoveChild(m.PeerHost)
		default:
			err = fmt.Errorf("unknown host link command %q", m.T)
		}
	}
	if err != nil {
		slog.Warn("host link browser action failed", "type", m.T, "grant", m.HostLinkID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(withCorr(reply, m.CorrID))
}

// hostAccess reads the levels a command names; the ones it needs are required,
// so a level left out never becomes a default.
func hostAccess(m clientMessage) (want invites.HostAccess, err error) {
	switch m.T {
	case "host_pair_create", "host_pair_redeem", "host_move", "host_move_offer":
		if want.Access, err = federation.ParseLevel(m.Access); err != nil {
			return want, err
		}
		want.Grants, err = federation.ParseLevel(m.Grants)
	case "host_link_access":
		want.Grants, err = federation.ParseLevel(m.Grants)
	}
	return want, err
}
