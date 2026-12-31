package invites

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// pairLifetime is how long a pairing ticket can be redeemed. The link it
	// becomes has no deadline.
	pairLifetime = time.Hour
	// showEnded is how long an ended host link is listed.
	showEnded = 24 * time.Hour
)

// HostAccess is what a host link allows, seen from this host.
type HostAccess struct {
	Access federation.Level `json:"access"` // what this host may do on the other
	Grants federation.Level `json:"grants"` // what the other host may do here
}

func (a HostAccess) check() error {
	if a.Access == federation.LevelDirectory || a.Grants == federation.LevelDirectory {
		return errors.New("a host link gives none, view, message, operate or admin access")
	}
	if a.Access == federation.LevelNone && a.Grants == federation.LevelNone {
		return errors.New("the hosts must get access in at least one direction")
	}
	return nil
}

// within lowers a to what max allows.
func (a HostAccess) within(max HostAccess) HostAccess {
	return HostAccess{Access: min(a.Access, max.Access), Grants: min(a.Grants, max.Grants)}
}

// mirrored is the same link seen from the other host.
func (a HostAccess) mirrored() HostAccess { return HostAccess{Access: a.Grants, Grants: a.Access} }

func accessOf(l store.HostLink) HostAccess {
	return HostAccess{Access: storedLevel(l.Access), Grants: storedLevel(l.Granted)}
}

// storedLevel reads a level of the store; one it cannot read gives nothing.
func storedLevel(raw string) federation.Level {
	level, _ := federation.ParseLevel(raw)
	return level
}

// HostLinkInfo is a host link or pairing ticket as the UI shows it.
type HostLinkInfo struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	State     string `json:"state"`
	EndReason string `json:"endReason,omitempty"`
	// Replaces says that the link takes the place of a tree link, and what the
	// peer was there: store.TreeParent or TreeChild.
	Replaces string `json:"replaces,omitempty"`
	// PeerHost is empty until the ticket is redeemed. PeerName is what this
	// host calls it; PeerHostName is what it calls itself, which proves
	// nothing; PeerEndpoint is the key it proved.
	PeerHost     string `json:"peerHost,omitempty"`
	PeerName     string `json:"peerName,omitempty"`
	PeerHostName string `json:"peerHostName,omitempty"`
	PeerEndpoint string `json:"peerEndpoint,omitempty"`
	HostAccess
	CreatedAt int64 `json:"createdAt"`
	ExpiresAt int64 `json:"expiresAt,omitempty"` // of an unredeemed ticket
	PairedAt  int64 `json:"pairedAt,omitempty"`
	EndedAt   int64 `json:"endedAt,omitempty"`
	// Path is as in Info.
	Path string `json:"path,omitempty"`
	// PeerUnaware: the other host does not know yet of a change made here.
	PeerUnaware bool `json:"peerUnaware,omitempty"`
}

// HostPreview is what a pairing ticket offers, before it is redeemed: the most
// either host may get, seen from this one.
type HostPreview struct {
	ID           string `json:"id"`
	PeerHost     string `json:"peerHost"`
	PeerHostName string `json:"peerHostName,omitempty"`
	PeerEndpoint string `json:"peerEndpoint"`
	HostAccess
	ExpiresAt int64 `json:"expiresAt"`
	// Replaces: the two hosts are paired already, and this would replace it.
	Replaces bool `json:"replaces,omitempty"`
}

// PairCreate makes a ticket that pairs this host with whichever host redeems
// it, and returns the ticket, which is not kept. want is the most either host
// gets; the redeemer may lower it.
func (s *Service) PairCreate(ctx context.Context, want HostAccess) (string, HostLinkInfo, error) {
	if err := want.check(); err != nil {
		return "", HostLinkInfo{}, err
	}
	t, text, err := s.newTicket(ctx, hostTicketPrefix)
	if err != nil {
		return "", HostLinkInfo{}, err
	}
	now := s.now()
	l := store.HostLink{ID: t.ID, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, Verifier: verifier(t.Secret),
		Access: want.Access.String(), Granted: want.Grants.String(), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(pairLifetime).UnixMilli()}
	if err := s.st.AddHostTicket(l); err != nil {
		return "", HostLinkInfo{}, err
	}
	slog.Info("host pairing ticket created", "grant", l.ID, "access", l.Access, "granted", l.Granted, "relayed", len(t.Addr.Relays) > 0)
	s.changed()
	s.Wake()
	return text, s.hostInfo(l, nil), nil
}

// PairCheck asks the issuer what a pairing ticket offers, without using it up.
func (s *Service) PairCheck(ctx context.Context, text string) (HostPreview, error) {
	t, err := s.parse(text, hostTicketPrefix)
	if err != nil {
		return HostPreview{}, err
	}
	return s.pairCheck(ctx, t, "")
}

// pairCheck is PairCheck. moving is the only host that may have issued the
// ticket, when it replaces the tree link with that host.
func (s *Service) pairCheck(ctx context.Context, t ticket, moving string) (HostPreview, error) {
	if _, err := s.online(ctx); err != nil {
		return HostPreview{}, err
	}
	asked := s.now()
	var o hostOffer
	err := s.callHost(ctx, t.Addr, "/v1/check", proof{ID: t.ID, Secret: t.Secret}, &o)
	if err == nil {
		err = o.clean()
	}
	replaces := false
	if err == nil && moving != "" && o.Host.ID != moving {
		err = refused("the ticket is not from host %s", moving)
	}
	if err == nil {
		replaces, err = s.vetHost(o.Host.ID, t.Addr.ID, moving != "")
	}
	if err != nil {
		slog.Warn("host pairing check failed", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return HostPreview{}, err
	}
	slog.Info("host pairing ticket checked", "grant", t.ID, "peer_endpoint", t.Addr.ID, "peer_host", o.Host.ID)
	return HostPreview{ID: t.ID, PeerHost: o.Host.ID, PeerHostName: o.Host.Name, PeerEndpoint: t.Addr.ID, HostAccess: o.HostAccess.mirrored(),
		ExpiresAt: asked.UnixMilli() + o.ExpiresInMs, Replaces: replaces}, nil
}

// PairRedeem uses up a ticket and pairs this host with the one that issued it.
// After a lost confirmation, redeeming again finishes the job.
func (s *Service) PairRedeem(ctx context.Context, text string, want HostAccess) (HostLinkInfo, error) {
	if err := want.check(); err != nil {
		return HostLinkInfo{}, err
	}
	t, err := s.parse(text, hostTicketPrefix)
	if err != nil {
		return HostLinkInfo{}, err
	}
	if have, err := s.st.HostLink(t.ID); err != nil {
		return HostLinkInfo{}, err
	} else if have != nil && have.State != store.PeerLinkActive {
		return HostLinkInfo{}, store.ErrInviteEnded
	}
	if err := s.redeemHost(ctx, t, want, nil); err != nil {
		return HostLinkInfo{}, err
	}
	return s.hostLink(t.ID)
}

// redeemHost redeems a ticket and stores the link. move is the accepted move
// that it finishes, if any.
func (s *Service) redeemHost(ctx context.Context, t ticket, want HostAccess, move *store.HostLink) error {
	moving := ""
	if move != nil {
		moving = move.PeerHost
	}
	p, err := s.pairCheck(ctx, t, moving)
	if err != nil {
		return err
	}
	want = want.within(p.HostAccess)
	if err := want.check(); err != nil {
		return refused("%s", err)
	}
	host := hostInfo{ID: p.PeerHost, Name: p.PeerHostName}
	alias, err := s.pickAlias("", host, t.Addr.ID)
	if err != nil {
		return err
	}
	now := s.now().UnixMilli()
	var got hostOffer
	err = s.callHost(ctx, t.Addr, "/v1/redeem", hostRedemption{proof: proof{ID: t.ID, Secret: t.Secret}, Host: s.host(), HostAccess: want.mirrored()}, &got)
	if err == nil {
		err = got.clean()
	}
	if err == nil && got.Host.ID != host.ID {
		err = errors.New("the other host changed its identity while the ticket was redeemed")
	}
	if err != nil {
		slog.Warn("host pairing failed", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return err
	}
	// A repeated redemption gets the levels of the first one, until the other
	// host hears of want.Grants below.
	has := got.HostAccess.mirrored()
	l := store.HostLink{ID: t.ID, Access: has.Access.String(), Granted: has.Grants.String(), CreatedAt: now}
	if err := s.st.ImportHostLink(l, store.IrohPeer{EndpointID: t.Addr.ID, HostID: host.ID, Name: host.Name, Alias: alias, Address: encodeAddress(t.Addr)}); err != nil {
		slog.Error("redeemed host link could not be stored", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return err
	}
	stored, err := s.st.HostLink(t.ID)
	if err != nil {
		return err
	}
	if stored == nil || stored.State != store.PeerLinkActive {
		return store.ErrInviteEnded // cancelled here meanwhile
	}
	_, err = s.st.SetHostLinkGranted(t.ID, want.Grants.String())
	if move != nil {
		s.fed.LinkMoved(host.ID, move.Replaces)
	}
	if err != nil {
		return err
	}
	slog.Info("hosts paired", "grant", t.ID, "role", store.PeerLinkImporter, "peer_host", host.ID, "peer_endpoint", t.Addr.ID, "access", l.Access, "granted", want.Grants.String(), "moved", moving != "")
	s.hostsChanged()
	s.Wake()
	return nil
}

// HostLinks lists the host links and pairing tickets. Like List, it has idle
// peers dialled.
func (s *Service) HostLinks() ([]HostLinkInfo, error) {
	links, err := s.st.HostLinks()
	if err != nil {
		return nil, err
	}
	peers, err := s.peers()
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := []HostLinkInfo{}
	for _, l := range links {
		i := s.hostInfo(l, peers)
		switch {
		case i.State == store.PeerLinkEnded && !l.Notify && i.EndedAt < now.Add(-showEnded).UnixMilli(),
			i.EndReason == store.PeerLinkExpired:
			continue
		case i.State == store.PeerLinkActive && i.Path != iroh.PathDirect && i.Path != iroh.PathRelayed:
			s.probe(l.EndpointID)
		}
		out = append(out, i)
	}
	return out, nil
}

// SetHostGrant changes what the peer of a host link may do here, at once.
// Taking the last access of the two ends the link.
func (s *Service) SetHostGrant(id string, level federation.Level) (HostLinkInfo, error) {
	if level == federation.LevelDirectory {
		return HostLinkInfo{}, HostAccess{Grants: level}.check()
	}
	l, err := s.st.HostLink(id)
	if err != nil {
		return HostLinkInfo{}, err
	}
	if l == nil || l.State != store.PeerLinkActive {
		return HostLinkInfo{}, errors.New("that host link has ended")
	}
	if level == federation.LevelNone && accessOf(*l).Access == federation.LevelNone {
		return s.Unpair(id)
	}
	changed, err := s.st.SetHostLinkGranted(id, level.String())
	if err != nil {
		return HostLinkInfo{}, err
	}
	if changed {
		slog.Info("host link access changed", "grant", id, "peer_host", l.PeerHost, "before", l.Granted, "after", level.String())
		s.hostsChanged()
		s.Wake()
	}
	return s.hostLink(id)
}

// Unpair ends a host link in both directions, or withdraws a pairing ticket,
// or gives up a move that is not finished. The peer is told when it can be
// reached.
func (s *Service) Unpair(id string) (HostLinkInfo, error) {
	l, err := s.st.HostLink(id)
	if err != nil {
		return HostLinkInfo{}, err
	}
	ended, err := s.st.EndHostLink(id, store.PeerLinkRevoked, s.now().UnixMilli())
	if err != nil {
		return HostLinkInfo{}, err
	}
	if ended {
		slog.Info("host link ended", "grant", id, "before", l.State)
		if l.Replaces != "" && l.State != store.PeerLinkActive {
			go s.tellMoveCancelled(*l)
		}
		s.hostsChanged()
		s.Wake()
	}
	return s.hostLink(id)
}

// hostsChanged applies a change of the host links.
func (s *Service) hostsChanged() {
	s.fed.PeersChanged()
	s.msg.PeerLinksChanged() // messages may be waiting for the access
	s.changed()
}

func (s *Service) hostLink(id string) (HostLinkInfo, error) {
	l, err := s.st.HostLink(id)
	if err != nil {
		return HostLinkInfo{}, err
	}
	if l == nil {
		return HostLinkInfo{}, errors.New("no such host link")
	}
	peers, err := s.peers()
	if err != nil {
		return HostLinkInfo{}, err
	}
	return s.hostInfo(*l, peers), nil
}

func (s *Service) hostInfo(l store.HostLink, peers map[string]store.IrohPeer) HostLinkInfo {
	i := HostLinkInfo{ID: l.ID, Role: l.Role, State: l.State, EndReason: l.EndReason, HostAccess: accessOf(l),
		CreatedAt: l.CreatedAt, PairedAt: l.PairedAt, EndedAt: l.EndedAt, PeerUnaware: l.Notify, Replaces: l.Replaces}
	if l.State == store.PeerLinkIssued || l.State == store.HostLinkOffered {
		i.ExpiresAt = l.ExpiresAt
		if s.now().UnixMilli() >= l.ExpiresAt { // pruned soon
			i.State, i.EndReason, i.EndedAt = store.PeerLinkEnded, store.PeerLinkExpired, l.ExpiresAt
		}
	}
	if l.PeerHost != "" {
		i.PeerHost, i.PeerName, i.PeerHostName, i.PeerEndpoint = l.PeerHost, hostLabel(l, peers), peers[l.EndpointID].Name, l.EndpointID
		if l.Replaces != "" && l.PairedAt == 0 {
			if tree, ok := s.treeLink(l.PeerHost); ok {
				i.PeerName = tree.Name
			}
		}
		if l.State == store.PeerLinkActive {
			i.Path = s.path(l.EndpointID)
		}
	}
	return i
}

func hostLabel(l store.HostLink, peers map[string]store.IrohPeer) string {
	if alias := peers[l.EndpointID].Alias; alias != "" {
		return alias
	}
	return l.PeerHost
}

// vetHost refuses hosts that cannot be paired with this one, and reports
// whether they are paired already. A host of the federation tree has its
// access from there, until its link is moved.
func (s *Service) vetHost(hostID, endpointID string, moving bool) (paired bool, err error) {
	if hostID == s.msg.SelfID() {
		return false, refused("the other host has the same host ID as this one; was its Tandem home copied?")
	}
	links, err := s.st.HostLinks()
	if err != nil {
		return false, err
	}
	for _, l := range links {
		if l.State == store.PeerLinkActive && l.EndpointID == endpointID && l.PeerHost == hostID {
			return true, nil
		}
	}
	if _, ok := s.msg.FleetHostNames()[hostID]; ok && !moving {
		return false, refused("host %s is already in this fleet", hostID)
	}
	return false, nil
}

// tendHosts does the upkeep of the host links. It adds the peers of live ones
// to peers, and returns whether the endpoint is needed, which links the peer
// has to be told about, and which moves are to be finished.
func (s *Service) tendHosts(now time.Time, peers map[string]bool) (needed bool, untold, moves []store.HostLink, err error) {
	pruned, err := s.st.PruneHostLinks(now.Add(-keepEnded).UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, nil, nil, err
	}
	if pruned {
		s.changed()
	}
	links, err := s.st.HostLinks()
	if err != nil {
		return false, nil, nil, err
	}
	s.tendMoves(links)
	for _, l := range links {
		switch l.State {
		case store.PeerLinkIssued:
			needed = true
		case store.PeerLinkActive:
			needed = true
			peers[l.EndpointID] = true
		case store.HostLinkAccepted:
			needed = true
			moves = append(moves, l)
		}
		if l.Notify {
			needed = true
			untold = append(untold, l)
		}
	}
	return needed, untold, moves, nil
}
