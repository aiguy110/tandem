package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// Messages between agents linked by an invite (docs/federation.md, "Agent
// invites"). Their hosts are not in one fleet: a message travels on exactly one
// peer link, named by Envelope.Grant, and that link alone says who sends it, who
// receives it and whether it may pass. It is checked when a message is sent,
// when it arrives and before a queued message reaches its agent.

// PeerTransport carries messages to the hosts of peer links.
type PeerTransport interface {
	// SendPeer delivers env over link. An error is a transport failure: the
	// message is retried.
	SendPeer(ctx context.Context, link store.PeerLink, env Envelope) (Result, error)
}

// SetPeers wires the transport for peer links. Wire it before starting
// services or accepting deliveries.
func (s *Service) SetPeers(p PeerTransport) { s.peers = p }

// PeerLinksChanged settles what a link's creation or end affects: open asks,
// waiting messages, and the agents each side sees.
func (s *Service) PeerLinksChanged() {
	s.invalidateDirectory()
	s.Kick()
}

// EndpointFor resolves a local session or paddler endpoint to the one its
// messages go out as, which is what a peer link attaches to.
func (s *Service) EndpointFor(agent string) (Address, error) {
	if slug, ok := paddlerSlug(agent); ok {
		if e, found := s.paddlerEndpoint(slug); found && e.Status != "archived" {
			return s.paddlerAddress(slug), nil
		}
		return Address{}, &Rejection{Code: ErrInvalid, Message: "no such paddler " + slug}
	}
	sess := s.opts.Sessions.Get(agent)
	if sess == nil {
		return Address{}, &Rejection{Code: ErrInvalid, Message: "no open agent " + agent}
	}
	if sess.Spec.Subagent != nil {
		return Address{}, &Rejection{Code: ErrInvalid, Message: "a subagent cannot take messages"}
	}
	return s.addressOf(sess), nil
}

// ValidHostAlias reports whether name can stand for a host in a reference.
func ValidHostAlias(name string) bool { return refToken.MatchString(name) }

// FleetHostNames maps the node IDs of this host and its federation to their
// display names.
func (s *Service) FleetHostNames() map[string]string { return s.fleetHostNames() }

var errPeerLinkEnded = errors.New("the invite link of this message ended before it reached the agent")

// livePeerLink returns a link that still carries messages.
func (s *Service) livePeerLink(id string) (*store.PeerLink, *Rejection) {
	link, err := s.st.PeerLink(id)
	if err != nil {
		slog.Error("peer link lookup failed", "grant", id, "error", err)
		return nil, &Rejection{Code: ErrHostUnreachable, Message: "invite link lookup failed"}
	}
	if !link.Active(ms(s.now())) {
		return nil, &Rejection{Code: ErrInviteEnded, Message: "the invite link " + endedHow(link)}
	}
	return link, nil
}

func endedHow(link *store.PeerLink) string {
	if link != nil {
		switch link.EndReason {
		case store.PeerLinkRevoked:
			return "was revoked on this host"
		case store.PeerLinkPeerRevoked:
			return "was revoked on the other host"
		case store.PeerLinkAgentGone:
			return "ended because its agent was removed"
		}
	}
	return "expired"
}

// routePeer decides whether env leaves on a peer link and sets env.Grant. An
// envelope that already names one (an answer, a retry) keeps it: when that link
// ended, the message fails rather than move to another.
func (s *Service) routePeer(env *Envelope) *Rejection {
	if env.To.Host == s.selfID() {
		return nil
	}
	if env.Grant != "" {
		link, rej := s.livePeerLink(env.Grant)
		if rej != nil {
			return rej
		}
		return maySendOn(link, *env)
	}
	if env.Kind == KindSystem {
		return nil
	}
	link, known := s.peerLinkTo(env.From.Agent, env.To)
	now := ms(s.now())
	if !link.Active(now) && env.FromSession != "" && env.FromSession != env.From.Agent {
		// Minions are linked to an exact session, not its paddler identity.
		if direct, _ := s.peerLinkTo(env.FromSession, env.To); direct.Active(now) {
			link = direct
		}
	}
	if link.Active(now) {
		if rej := maySendOn(link, *env); rej != nil {
			return rej
		}
		env.Grant = link.ID
		env.To = peerAddress(link)
		return nil
	}
	if !known {
		return nil
	}
	// Not in the fleet, so nothing else could carry it.
	if link != nil {
		return &Rejection{Code: ErrInviteEnded, Message: "the invite link with this agent " + endedHow(link) + "; your user can create a new invite"}
	}
	return &Rejection{Code: ErrNoLink, Message: "no invite links you with this agent; your user can create one"}
}

// maySendOn checks the direction. The receiving host counts the budget.
func maySendOn(link *store.PeerLink, env Envelope) *Rejection {
	if env.Kind == KindSystem {
		return nil
	}
	if link.BudgetOut <= 0 {
		return &Rejection{Code: ErrAccessDenied, Message: "the invite link only lets this agent message you, not the reverse"}
	}
	if env.Kind == KindAsk && link.BudgetIn <= 0 {
		return &Rejection{Code: ErrAccessDenied, Message: "the invite link does not let this agent answer; send a message that expects no reply"}
	}
	return nil
}

func peerAddress(l *store.PeerLink) Address {
	return Address{Host: l.PeerHost, Agent: l.PeerAgent, Name: l.PeerName}
}

// peerLinkTo returns the link from a local endpoint to peer: the active one
// that lasts longest, else one that ended. known reports that peer's host is
// reachable by invite only.
func (s *Service) peerLinkTo(localAgent string, peer Address) (link *store.PeerLink, known bool) {
	links, err := s.st.PeerLinksOf(localAgent)
	if err != nil {
		slog.Error("peer links lookup failed", "endpoint", localAgent, "error", err)
	}
	now := ms(s.now())
	for i := range links {
		l := &links[i]
		if l.PeerHost != peer.Host || l.PeerAgent != peer.Agent {
			continue
		}
		if l.Active(now) && (!link.Active(now) || link.BudgetOut <= 0 && l.BudgetOut > 0) || link == nil {
			link = l
		}
	}
	return link, s.invitedOnly(peer.Host)
}

// invitedOnly reports whether host is known from an invite and not from the
// fleet.
func (s *Service) invitedOnly(host string) bool {
	if _, inFleet := s.fleetHostNames()[host]; inFleet {
		return false
	}
	peers, err := s.st.IrohPeers()
	if err != nil {
		slog.Error("Iroh peers lookup failed", "error", err)
	}
	for _, p := range peers {
		if p.HostID == host {
			return true
		}
	}
	return false
}

// sendPeer delivers env over its peer link, checked anew for each attempt.
func (s *Service) sendPeer(ctx context.Context, env Envelope) (Result, error) {
	link, rej := s.livePeerLink(env.Grant)
	if rej == nil {
		rej = maySendOn(link, env)
	}
	if rej != nil {
		if rej.Code == ErrHostUnreachable {
			return Result{}, rej
		}
		return rejected(env.ID, rej.Code, rej.Message), nil
	}
	if s.peers == nil {
		return Result{}, errors.New("this host cannot reach hosts outside its fleet")
	}
	return s.peers.SendPeer(ctx, *link, env)
}

// DeliverPeer accepts an envelope that arrived over link. The link, not the
// envelope, names both agents, so a peer can neither pose as another agent nor
// reach one that did not invite it, and a rename on either side needs no notice.
func (s *Service) DeliverPeer(ctx context.Context, link store.PeerLink, env Envelope) Result {
	env.Grant = link.ID
	env.From = peerAddress(&link)
	env.To = Address{Host: s.selfID(), Agent: link.LocalAgent}
	env.FromSession, env.Answers = "", nil
	return s.deliver(ctx, link.PeerHost, env)
}

// checkPeerDelivery is checkLink for an envelope on a peer link.
func (s *Service) checkPeerDelivery(env Envelope, log *slog.Logger) (mode, linkID string, rej *Result) {
	fail := func(code, msg string) (string, string, *Result) {
		r := rejected(env.ID, code, msg)
		return "", "", &r
	}
	link, denied := s.livePeerLink(env.Grant)
	if denied != nil {
		return fail(denied.Code, denied.Message)
	}
	if link.BudgetIn <= 0 {
		return fail(ErrAccessDenied, "the invite does not allow messages in this direction")
	}
	if env.Kind == KindAsk && link.BudgetOut <= 0 {
		return fail(ErrAccessDenied, "the invite does not allow an answer")
	}
	if env.Hop < 0 || env.Hop > DefaultMaxHops {
		return fail(ErrHopLimit, fmt.Sprintf("hop %d exceeds the link limit of %d", env.Hop, DefaultMaxHops))
	}
	used, err := s.st.AgentMsgInboundSince(link.ID, ms(s.now().Add(-time.Hour)))
	if err != nil {
		log.Error("peer link budget lookup failed", "grant", link.ID, "error", err)
		return fail(ErrHostUnreachable, "budget lookup failed")
	}
	if used >= link.BudgetIn {
		return fail(ErrBudgetExceeded, fmt.Sprintf("the invite allows %d messages per hour", link.BudgetIn))
	}
	return DeliverySteer, link.ID, nil
}

// mayStart is the last check before a queued message becomes a prompt turn.
func (s *Service) mayStart(env Envelope, log *slog.Logger) error {
	if env.Grant == "" {
		return nil
	}
	if _, rej := s.livePeerLink(env.Grant); rej != nil {
		log.Warn("queued message dropped: its invite link ended", "grant", env.Grant, "detail", rej.Message)
		if env.Kind == KindAsk {
			s.closeObligation(env.RequestID)
		}
		return errPeerLinkEnded
	}
	return nil
}

// sweepPeerLinks ends links past their deadline, and the asks that waited on
// any link that ended. Messages still in the outbox fail at their next attempt.
func (s *Service) sweepPeerLinks(now time.Time) {
	expired, err := s.st.ExpirePeerLinks(ms(now))
	if err != nil {
		slog.Error("peer link expiry failed", "error", err)
	}
	for _, l := range expired {
		slog.Info("peer link expired", "grant", l.ID, "role", l.Role, "redeemed", l.EndpointID != "", "endpoint", l.LocalAgent, "peer_host", l.PeerHost)
	}
	reqs, err := s.st.StrandedAgentMsgRequests()
	if err != nil {
		slog.Error("stranded asks lookup failed", "error", err)
	}
	for _, r := range reqs {
		if !s.giveUpRequest(r, "gone", ErrInviteEnded, now) {
			continue
		}
		link, _ := s.st.PeerLink(r.GrantID)
		peer := Address{Host: r.ToHost, Agent: r.ToAgent, Name: r.ToName}
		slog.Info("agent ask ended with its peer link", "request_id", r.RequestID, "grant", r.GrantID, "session_id", r.Session)
		s.deliverSystem(r.Session, EventRecipientGone, fmt.Sprintf("The invite link with %s %s before it answered request %s.", s.Ref(peer), endedHow(link), r.RequestID), r.RequestID, r.ThreadID, peer)
	}
	if n, err := s.st.CloseStrandedAgentMsgObligations(ms(now)); err != nil {
		slog.Error("stranded obligations close failed", "error", err)
	} else if n > 0 {
		slog.Info("agent obligations ended with their peer link", "obligations", n)
		s.summaryChanged()
	}
}

// addPeerHostNames adds the hosts known from invites, under the name this host
// gave them. The fleet's own entry for a host wins.
func (s *Service) addPeerHostNames(t hostNameTable) {
	peers, err := s.st.IrohPeers()
	if err != nil {
		slog.Error("Iroh peers lookup failed", "error", err)
		return
	}
	for _, p := range peers {
		if _, ok := t[p.HostID]; !ok {
			t[p.HostID] = p.Alias
		}
	}
}

// resolvePeer resolves a reference to an agent an invite links the endpoint
// with, including one whose link ended, so sending explains that.
func (s *Service) resolvePeer(localAgent, hostID, raw string, names hostNameTable) (Address, bool) {
	sel, ok := parsePeerSel(raw)
	if !ok {
		return Address{}, false
	}
	links, err := s.st.PeerLinksOf(localAgent)
	if err != nil {
		slog.Error("peer links lookup failed", "endpoint", localAgent, "error", err)
		return Address{}, false
	}
	now := ms(s.now())
	var ended *store.PeerLink
	for i := range links {
		l := &links[i]
		if l.PeerHost != hostID || !sel.names(names, peerAddress(l)) {
			continue
		}
		if l.Active(now) {
			return peerAddress(l), true
		}
		if ended == nil && s.invitedOnly(hostID) {
			ended = l
		}
	}
	if ended != nil {
		return peerAddress(ended), true
	}
	return Address{}, false
}

// peerMention handles a mention of an agent on a host known from an invite:
// a mention never grants anything there.
func (s *Service) peerMention(localAgent string, dest Address) (known bool, err error) {
	link, invited := s.peerLinkTo(localAgent, dest)
	if link.Active(ms(s.now())) {
		return true, nil
	}
	if invited {
		return true, errors.New("its host is not in this fleet; only an invite can link you")
	}
	return false, nil
}

// peerDirectory lists the agents invites link an endpoint with. Nothing else
// on their hosts is visible.
func (s *Service) peerDirectory(localAgent string) []DirectoryEntry {
	links, err := s.st.PeerLinksOf(localAgent)
	if err != nil {
		slog.Error("peer links lookup failed", "endpoint", localAgent, "error", err)
		return nil
	}
	now := ms(s.now())
	names := s.hostNames()
	seen := map[string]int{}
	var out []DirectoryEntry
	for i := range links {
		l := &links[i]
		if !l.Active(now) {
			continue
		}
		a := peerAddress(l)
		if at, ok := seen[a.String()]; ok {
			out[at].CanMessage = out[at].CanMessage || l.BudgetOut > 0
			continue
		}
		seen[a.String()] = len(out)
		out = append(out, DirectoryEntry{
			Ref: refFor(names, a), Address: a, HostName: names[a.Host], Status: "linked",
			Card:       "Outside this fleet; linked by an invite until " + rfc3339(l.ExpiresAt),
			CanMessage: l.BudgetOut > 0,
		})
	}
	return out
}
