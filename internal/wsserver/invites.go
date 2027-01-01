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
	"github.com/aiguy110/tandem/internal/wire"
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
	h.broadcast(invitesChangedMessage{}, nil)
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
	var out wire.Message
	var err error
	if (m.T == "invite_create" || m.T == "invite_redeem") && agent == "" {
		err = errors.New("name the session or paddler to link")
	}
	if err == nil {
		switch m.T {
		case "invite_create":
			created := inviteCreateMessage{reply: replyTo(m)}
			if m.Phrase {
				created.Phrase, created.Invite, err = svc.CreatePhrase(ctx, agent, scope)
			} else {
				created.Ticket, created.Invite, err = svc.Create(ctx, agent, scope)
			}
			out = created
		case "invite_check":
			var preview invites.Preview
			preview, err = svc.Check(ctx, m.Ticket)
			out = inviteCheckMessage{reply: replyTo(m), Preview: preview}
		case "invite_redeem":
			var invite invites.Info
			invite, err = svc.Redeem(ctx, m.Ticket, agent, m.Alias, scope)
			out = inviteMessage{T: m.T, reply: replyTo(m), Invite: invite}
		case "invite_list":
			var list []invites.Info
			list, err = svc.List(agent)
			out = inviteListMessage{reply: replyTo(m), Invites: list}
		case "invite_revoke":
			var invite invites.Info
			invite, err = svc.Revoke(m.InviteID)
			out = inviteMessage{T: m.T, reply: replyTo(m), Invite: invite}
		case "relay_settings":
			var relays invites.Relays
			if m.Relays == nil {
				relays = svc.Relays()
			} else {
				relays, err = svc.SetRelays(*m.Relays)
			}
			out = relaySettingsMessage{reply: replyTo(m), Relays: relays}
		default:
			err = fmt.Errorf("unknown invite command %q", m.T)
		}
	}
	if err != nil {
		slog.Warn("invite browser action failed", "type", m.T, "endpoint", agent, "grant", m.InviteID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(out)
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
	c.sendHost(hostMessage{"t": m.T, "introduction": intro}.answering(m.CorrID))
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
	var out wire.Message
	var hostReply hostMessage // instead of out, for what only another host sends
	want, err := hostAccess(m)
	if err == nil {
		switch m.T {
		case "host_pair_create":
			created := hostPairCreateMessage{reply: replyTo(m)}
			if m.Phrase {
				created.Phrase, created.Link, err = svc.PairCreatePhrase(ctx, want)
			} else {
				created.Ticket, created.Link, err = svc.PairCreate(ctx, want)
			}
			out = created
		case "host_pair_check":
			var preview invites.HostPreview
			preview, err = svc.PairCheck(ctx, m.Ticket)
			out = hostPairCheckMessage{reply: replyTo(m), Preview: preview}
		case "host_pair_redeem", "host_pair_confirm", "host_link_access", "host_link_unpair", "host_move":
			var link invites.HostLinkInfo
			switch m.T {
			case "host_pair_redeem":
				link, err = svc.PairRedeem(ctx, m.Ticket, want)
			case "host_pair_confirm":
				link, err = svc.ConfirmPairing(m.HostLinkID)
			case "host_link_access":
				link, err = svc.SetHostGrant(m.HostLinkID, want.Grants)
			case "host_link_unpair":
				link, err = svc.Unpair(m.HostLinkID)
			case "host_move":
				link, err = svc.Move(ctx, m.PeerHost, want)
			}
			out = hostLinkMessage{T: m.T, reply: replyTo(m), Link: link}
		case "host_links":
			links := hostLinksMessage{reply: replyTo(m), TreeLinks: svc.TreeLinks()}
			links.Links, err = svc.HostLinks()
			out = links
		case "host_move_offer":
			var state string
			state, err = svc.OfferMove(ctx, m.FederationOrigin, m.Ticket, want)
			hostReply = hostMessage{"t": m.T, "state": state}
		case "host_move_cancel":
			err = svc.CancelMove(m.FederationOrigin, m.HostLinkID)
			hostReply = hostMessage{"t": m.T}
		case "host_remove":
			err = svc.RemoveChild(m.PeerHost)
			out = hostRemoveMessage{reply: replyTo(m), PeerHost: m.PeerHost}
		default:
			err = fmt.Errorf("unknown host link command %q", m.T)
		}
	}
	if err != nil {
		slog.Warn("host link browser action failed", "type", m.T, "grant", m.HostLinkID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	if hostReply != nil {
		c.sendHost(hostReply.answering(m.CorrID))
		return
	}
	c.send(out)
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
