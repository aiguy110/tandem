package invites

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// An introduction links an agent here to one on a host this one may not know,
// because a user of a third host, paired with both, mentioned one agent to the
// other (docs/federation.md, "Introductions"). That host carries the ticket
// from one to the other; the link is then an ordinary invite link between the
// two, except that a later mention moves its deadline.

// Introduction is one host's answer to the host that introduces two agents.
type Introduction struct {
	// Agent is what the local agent sends as.
	Agent messaging.Address `json:"agent"`
	// Fleet: both hosts are in one fleet, so an ordinary link fits instead.
	Fleet bool `json:"fleet,omitempty"`
	// InviteID is the link, or the invite it will become.
	InviteID string `json:"inviteId,omitempty"`
	// Ticket is a credential for the peer to redeem; empty when a link exists.
	Ticket string `json:"ticket,omitempty"`
	// Unknown: this host has no such active link with the peer.
	Unknown bool `json:"unknown,omitempty"`
}

// introduced resolves the local agent of an introduction and checks its peer.
func (s *Service) introduced(agent string, peer messaging.Address, by string) (Introduction, error) {
	if by == "" || !wireID.MatchString(peer.Host) || !wireID.MatchString(peer.Agent) {
		return Introduction{}, errors.New("an introduction names the introducing host and the peer agent")
	}
	local, err := s.msg.EndpointFor(agent)
	if err != nil {
		return Introduction{}, err
	}
	out := Introduction{Agent: local}
	if peer.Host == s.msg.SelfID() {
		return out, errors.New("both agents are on this host")
	}
	_, out.Fleet = s.msg.FleetHostNames()[peer.Host]
	return out, nil
}

// activeWith returns the active links between a local agent and a peer agent,
// the longest-lived first.
func (s *Service) activeWith(localAgent string, peer messaging.Address) ([]store.PeerLink, error) {
	links, err := s.st.PeerLinksOf(localAgent)
	if err != nil {
		return nil, err
	}
	now := s.now().UnixMilli()
	out := links[:0]
	for _, l := range links {
		if l.PeerHost == peer.Host && l.PeerAgent == peer.Agent && l.Active(now) {
			out = append(out, l)
		}
	}
	return out, nil
}

// IntroduceCreate prepares the link of agent with peer: it returns the link
// they have, extended if it came from an introduction, or a ticket for the
// peer's host. gone names a link the peer's host said it does not have.
func (s *Service) IntroduceCreate(ctx context.Context, agent string, peer messaging.Address, gone, by string) (Introduction, error) {
	out, err := s.introduced(agent, peer, by)
	if err != nil || out.Fleet {
		return out, err
	}
	links, err := s.activeWith(out.Agent.Agent, peer)
	if err != nil {
		return out, err
	}
	for _, l := range links {
		if l.ID == gone {
			s.peerEnded(l)
			continue
		}
		out.InviteID = l.ID
		return out, s.extend(l, by)
	}
	t, text, err := s.newTicket(ctx, ticketPrefix)
	if err != nil {
		return out, err
	}
	now := s.now()
	l := store.PeerLink{ID: t.ID, Verifier: verifier(t.Secret), LocalAgent: out.Agent.Agent, PeerHost: peer.Host, PeerAgent: peer.Agent,
		BudgetIn: DefaultBudget, BudgetOut: DefaultBudget, CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(MaxLifetime).UnixMilli(), IntroducedBy: by}
	if err := s.st.AddPeerInvite(l); err != nil {
		return out, err
	}
	slog.Info("introduction created", "grant", l.ID, "endpoint", l.LocalAgent, "peer_host", peer.Host, "peer_agent", peer.Agent, "introduced_by", by)
	s.Wake()
	out.InviteID, out.Ticket = t.ID, text
	return out, nil
}

// IntroduceAccept finishes on the peer's host what IntroduceCreate began: it
// redeems the ticket, or without one extends the link id.
func (s *Service) IntroduceAccept(ctx context.Context, agent string, peer messaging.Address, id, ticket, by string) (Introduction, error) {
	out, err := s.introduced(agent, peer, by)
	if err != nil || out.Fleet {
		return out, err
	}
	links, err := s.activeWith(out.Agent.Agent, peer)
	if err != nil {
		return out, err
	}
	out.InviteID = id
	if ticket == "" {
		for _, l := range links {
			if l.ID == id {
				return out, s.extend(l, by)
			}
		}
		slog.Info("introduction names a link this host does not have", "grant", id, "endpoint", out.Agent.Agent, "peer_host", peer.Host, "introduced_by", by)
		out.Unknown = true
		return out, nil
	}
	made, err := s.redeem(ctx, ticket, agent, "", Scope{}, &introducer{peer: peer, by: by})
	if err != nil {
		return out, err
	}
	out.InviteID = made.ID
	// The peer made a ticket because it has no link left with this agent.
	for _, l := range links {
		if l.ID != made.ID && l.EndpointID == made.PeerEndpoint {
			s.peerEnded(l)
		}
	}
	return out, nil
}

// introducer says whom the ticket of an introduction must come from.
type introducer struct {
	peer messaging.Address
	by   string
}

// extend renews an introduced link. One that people made keeps its terms.
func (s *Service) extend(l store.PeerLink, by string) error {
	if l.IntroducedBy == "" {
		slog.Info("introduction found a link people made; its terms stay", "grant", l.ID, "endpoint", l.LocalAgent, "peer_host", l.PeerHost, "introduced_by", by)
		return nil
	}
	now := s.now()
	moved, err := s.st.ExtendPeerLink(l.ID, now.Add(MaxLifetime).UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	slog.Info("introduced link renewed", "grant", l.ID, "endpoint", l.LocalAgent, "peer_host", l.PeerHost, "introduced_by", by, "moved", moved)
	if moved {
		s.linksChanged()
	}
	return nil
}
