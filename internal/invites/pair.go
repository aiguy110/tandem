package invites

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// pairLifetime is how long a pairing ticket can be redeemed. The link it
	// becomes has no deadline.
	pairLifetime = time.Hour
	// showEnded is how long an ended host link is listed.
	showEnded = 24 * time.Hour
	// claimEvery is how often a host asks whether its claim was confirmed.
	claimEvery = 5 * time.Second
)

// HostAccess is what a host link allows, seen from this host.
//
//ts:name HostLinkAccess
//ts:export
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
	ID string `json:"id"`
	// Endpoint is this host's own key, which the peer's user sees.
	Endpoint string `json:"endpoint" ts:"optional"`
	Role     string `json:"role" ts:"'issuer' | 'importer'"`
	// State of a move (see Replaces) can also be "offered", until this host's
	// user agrees, and "accepted", until the new link works; that of a pairing
	// by phrase "claimed", until the issuer's user agrees, and "confirmed",
	// until the other host redeems it again.
	State     string `json:"state" ts:"'issued' | 'offered' | 'accepted' | 'claimed' | 'confirmed' | 'active' | 'ended'"`
	EndReason string `json:"endReason,omitempty"`
	// Replaces says that the link takes the place of a tree link, and what the
	// peer was there: store.TreeParent or TreeChild.
	Replaces string `json:"replaces,omitempty" ts:"'parent' | 'child'"`
	// PeerHost is empty until the ticket is redeemed. PeerName is what this
	// host calls it; PeerHostName is what it calls itself, which proves
	// nothing; PeerEndpoint is the key it proved.
	PeerHost     string `json:"peerHost,omitempty"`
	PeerName     string `json:"peerName,omitempty"`
	PeerHostName string `json:"peerHostName,omitempty"`
	PeerEndpoint string `json:"peerEndpoint,omitempty"`
	HostAccess
	CreatedAt int64 `json:"createdAt"`
	ExpiresAt int64 `json:"expiresAt,omitempty"` // until the link is active
	PairedAt  int64 `json:"pairedAt,omitempty"`
	EndedAt   int64 `json:"endedAt,omitempty"`
	// Path is as in Info.
	Path string `json:"path,omitempty" ts:"LinkPath"`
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
	// Confirm: the other host's user has to agree before the link starts.
	Confirm bool `json:"confirm,omitempty"`
}

// PairCreate makes a ticket that pairs this host with whichever host redeems
// it, and returns the ticket, which is not kept. want is the most either host
// gets; the redeemer may lower it.
func (s *Service) PairCreate(ctx context.Context, want HostAccess) (string, HostLinkInfo, error) {
	return s.pairCreate(ctx, want, func(ctx context.Context) (ticket, string, []byte, error) {
		t, text, err := s.newTicket(ctx, hostTicketPrefix)
		return t, text, nil, err
	})
}

// PairCreatePhrase is PairCreate for a phrase instead of a ticket. A person
// here has to confirm the host that redeems it.
func (s *Service) PairCreatePhrase(ctx context.Context, want HostAccess) (string, HostLinkInfo, error) {
	return s.pairCreate(ctx, want, func(ctx context.Context) (ticket, string, []byte, error) { return s.newPhrase(ctx, kindHost) })
}

func (s *Service) pairCreate(ctx context.Context, want HostAccess, issue func(context.Context) (ticket, string, []byte, error)) (string, HostLinkInfo, error) {
	if err := want.check(); err != nil {
		return "", HostLinkInfo{}, err
	}
	t, text, record, err := issue(ctx)
	if err != nil {
		return "", HostLinkInfo{}, err
	}
	now := s.now()
	l := store.HostLink{ID: t.ID, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, Verifier: verifier(t.Secret),
		Access: want.Access.String(), Granted: want.Grants.String(), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(pairLifetime).UnixMilli(), PhraseRecord: record}
	if err := s.st.AddHostTicket(l); err != nil {
		return "", HostLinkInfo{}, err
	}
	slog.Info("host pairing ticket created", "grant", l.ID, "access", l.Access, "granted", l.Granted, "relayed", len(t.Addr.Relays) > 0, "phrase", record != nil)
	s.changed()
	s.Wake()
	return text, s.hostInfo(l, nil), nil
}

// PairCheck asks the issuer what a pairing ticket or phrase offers, without
// using it up.
func (s *Service) PairCheck(ctx context.Context, text string) (HostPreview, error) {
	t, err := s.resolve(ctx, text, kindHost, true)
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
		ExpiresAt: asked.UnixMilli() + o.ExpiresInMs, Replaces: replaces, Confirm: o.Confirm}, nil
}

// PairRedeem uses up a ticket or phrase and pairs this host with the one that
// issued it. A phrase only claims the pairing: tend finishes it once the other
// host's user has confirmed this host. After a lost reply, redeeming again
// finishes the job.
func (s *Service) PairRedeem(ctx context.Context, text string, want HostAccess) (HostLinkInfo, error) {
	if err := want.check(); err != nil {
		return HostLinkInfo{}, err
	}
	t, err := s.resolve(ctx, text, kindHost, false)
	if err != nil {
		return HostLinkInfo{}, err
	}
	if have, err := s.st.HostLink(t.ID); err != nil {
		return HostLinkInfo{}, err
	} else if have != nil && have.State != store.PeerLinkActive && have.State != store.HostLinkClaimed {
		return HostLinkInfo{}, store.ErrInviteEnded
	}
	if err := s.redeemHost(ctx, t, want, nil); err != nil {
		return HostLinkInfo{}, err
	}
	return s.hostLink(t.ID)
}

// redeemHost redeems a ticket and stores the link, or the claim to it. move is
// the accepted move that it finishes, if any.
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
	got, err := s.callRedeem(ctx, t, host, want)
	if err != nil {
		slog.Warn("host pairing failed", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return err
	}
	if !got.Confirm {
		return s.storePaired(t, host, want, got, move)
	}
	text, err := t.encode(hostTicketPrefix)
	if err != nil {
		return err
	}
	now := s.now().UnixMilli()
	l := store.HostLink{ID: t.ID, EndpointID: t.Addr.ID, PeerHost: host.ID, PeerName: host.Name, Ticket: text,
		Access: got.Grants.String(), Granted: want.Grants.String(), CreatedAt: now, ExpiresAt: now + got.ExpiresInMs}
	if err := s.st.AddHostClaim(l); err != nil {
		slog.Error("host pairing claim could not be stored", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return err
	}
	slog.Info("host pairing waits for the other host's user", "grant", t.ID, "peer_host", host.ID, "peer_endpoint", t.Addr.ID, "access", l.Access, "granted", l.Granted)
	s.changed()
	s.Wake()
	return nil
}

// callRedeem asks host to redeem its ticket t. want is seen from this host.
func (s *Service) callRedeem(ctx context.Context, t ticket, host hostInfo, want HostAccess) (hostOffer, error) {
	var got hostOffer
	err := s.callHost(ctx, t.Addr, "/v1/redeem", hostRedemption{proof: proof{ID: t.ID, Secret: t.Secret}, Host: s.host(), HostAccess: want.mirrored()}, &got)
	if err == nil {
		err = got.clean()
	}
	if err == nil && got.Host.ID != host.ID {
		err = errors.New("the other host changed its identity while the ticket was redeemed")
	}
	return got, err
}

// storePaired stores the link that redeeming t gave.
func (s *Service) storePaired(t ticket, host hostInfo, want HostAccess, got hostOffer, move *store.HostLink) error {
	alias, err := s.pickAlias("", host, t.Addr.ID)
	if err != nil {
		return err
	}
	now := s.now().UnixMilli()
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
	slog.Info("hosts paired", "grant", t.ID, "role", store.PeerLinkImporter, "peer_host", host.ID, "peer_endpoint", t.Addr.ID, "access", l.Access, "granted", want.Grants.String(), "moved", move != nil)
	s.hostsChanged()
	s.Wake()
	return nil
}

// finishPairing asks whether the other host's user confirmed a claim of this
// host, and then stores the link.
func (s *Service) finishPairing(ctx context.Context, l store.HostLink) {
	done := s.finishing(l.ID)
	if done == nil {
		return
	}
	defer done()
	waiting, err := s.redeemClaim(ctx, l)
	var we *wireError
	switch {
	case ctx.Err() != nil || err == nil && !waiting:
		return
	case waiting:
		time.AfterFunc(claimEvery, s.Wake)
		return
	case !errors.As(err, &we) || we.Code == codeFailed:
		slog.Warn("host pairing claim not answered; trying again", "grant", l.ID, "peer_host", l.PeerHost, "error", err)
		return
	}
	reason := store.HostLinkFailed
	if we.Code == codeEnded {
		reason = store.HostLinkDeclined
	}
	ended, err := s.st.EndHostLink(l.ID, reason, s.now().UnixMilli())
	if err != nil {
		slog.Error("end of a host pairing claim could not be stored", "grant", l.ID, "error", err)
		return
	}
	if ended {
		slog.Warn("host pairing claim failed", "grant", l.ID, "peer_host", l.PeerHost, "code", we.Code, "error", we)
		s.changed()
	}
}

func (s *Service) redeemClaim(ctx context.Context, l store.HostLink) (waiting bool, err error) {
	t, err := s.parse(l.Ticket, hostTicketPrefix)
	if err != nil {
		return false, refused("%s", err)
	}
	if _, err := s.vetHost(l.PeerHost, l.EndpointID, false); err != nil {
		return false, err
	}
	host := hostInfo{ID: l.PeerHost, Name: l.PeerName}
	got, err := s.callRedeem(ctx, t, host, accessOf(l))
	if err != nil || got.Confirm {
		return err == nil, err
	}
	return false, s.storePaired(t, host, accessOf(l), got, nil)
}

// ConfirmPairing agrees to pair with the host that claimed a phrase. The link
// starts when that host next asks.
func (s *Service) ConfirmPairing(id string) (HostLinkInfo, error) {
	ok, err := s.st.ConfirmHostPairing(id, s.now().UnixMilli())
	if err != nil {
		return HostLinkInfo{}, err
	}
	if !ok {
		return HostLinkInfo{}, errors.New("that host no longer waits to be confirmed")
	}
	l, err := s.hostLink(id)
	if err != nil {
		return HostLinkInfo{}, err
	}
	slog.Info("host pairing confirmed by a person here", "grant", id, "peer_host", l.PeerHost, "peer_endpoint", l.PeerEndpoint)
	s.changed()
	s.Wake()
	return l, nil
}

// askPairing has this host's user confirm the host that claimed a phrase.
func (s *Service) askPairing(l store.HostLink) {
	name := l.PeerName
	if name == "" {
		name = l.PeerHost
	}
	s.notes.Upsert(notifications.Notification{
		ID: PairPrefix + l.ID, Severity: "attention",
		Title: "Pair with " + name + "?",
		// The collapsed card shows two lines, which have to include the key.
		Message: fmt.Sprintf("Only if that host shows that its key starts with %s. It used this host's pairing phrase and calls itself %s (%s), but the phrase could have been overheard, and the name proves nothing. %s",
			shortKey(l.EndpointID), name, l.PeerHost, accessOf(l).terms()),
		Actions: []notifications.Action{{ID: "confirm", Label: "Keys match, pair", Primary: true}, {ID: "decline", Label: "Decline"}},
	})
}

// shortKey is the part of an endpoint's key that people compare: 64 bits, far
// more than anyone can search for.
func shortKey(endpointID string) string {
	groups := []string{}
	for i := 0; i < 16 && i < len(endpointID); i += 4 {
		groups = append(groups, endpointID[i:min(i+4, len(endpointID))])
	}
	return strings.Join(groups, " ")
}

// tellPairingCancelled spares the other host's user a claim that has no effect.
func (s *Service) tellPairingCancelled(l store.HostLink) {
	t, err := s.parse(l.Ticket, hostTicketPrefix)
	if err == nil {
		err = s.callHost(context.Background(), t.Addr, "/v1/grant", hostGrant{Grant: l.ID, Ended: true}, nil)
	}
	if err != nil {
		slog.Info("peer not told of a cancelled pairing", "grant", l.ID, "peer_host", l.PeerHost, "error", err)
	}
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
		case i.State == store.PeerLinkActive && i.Path != PathDirect && i.Path != PathRelayed:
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
	if s.isMinion(id) {
		return HostLinkInfo{}, errors.New("a minion's access is fixed; dismiss the minion to end it")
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
// or gives up a move or claim that is not finished, or declines the host that
// made a claim. The peer is told when it can be reached.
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
		if l.Role == store.PeerLinkImporter && l.State == store.HostLinkClaimed {
			go s.tellPairingCancelled(*l)
		}
		s.hostsChanged()
		s.Wake()
	}
	return s.hostLink(id)
}

// hostsChanged applies a change of the host links.
func (s *Service) hostsChanged() {
	if s.onHostChange != nil {
		s.onHostChange()
	}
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
	i := HostLinkInfo{ID: l.ID, Endpoint: s.tr.ID(), Role: l.Role, State: l.State, EndReason: l.EndReason, HostAccess: accessOf(l),
		CreatedAt: l.CreatedAt, PairedAt: l.PairedAt, EndedAt: l.EndedAt, PeerUnaware: l.Notify, Replaces: l.Replaces}
	switch l.State {
	case store.PeerLinkIssued, store.HostLinkOffered, store.HostLinkClaimed, store.HostLinkConfirmed:
		i.ExpiresAt = l.ExpiresAt
		if s.now().UnixMilli() >= l.ExpiresAt { // pruned soon
			i.State, i.EndReason, i.EndedAt = store.PeerLinkEnded, store.PeerLinkExpired, l.ExpiresAt
		}
	}
	if l.PeerHost != "" {
		i.PeerHost, i.PeerName, i.PeerHostName, i.PeerEndpoint = l.PeerHost, hostLabel(l, peers), peers[l.EndpointID].Name, l.EndpointID
		if l.PeerName != "" && l.PairedAt == 0 {
			i.PeerHostName = l.PeerName
		}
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

// hostUpkeep is what the host links need done.
type hostUpkeep struct {
	links  []store.HostLink
	needed bool             // the endpoint has to run
	untold []store.HostLink // the peer has to be told about these
	moves  []store.HostLink // to be finished
	claims []store.HostLink // of this host, to be finished
}

// tendHosts does the upkeep of the host links that needs no endpoint. It adds
// the peers of live ones to peers.
func (s *Service) tendHosts(now time.Time, peers map[string]bool) (u hostUpkeep, err error) {
	pruned, err := s.st.PruneHostLinks(now.Add(-keepEnded).UnixMilli(), now.UnixMilli())
	if err != nil {
		return u, err
	}
	if pruned {
		s.changed()
	}
	if u.links, err = s.st.HostLinks(); err != nil {
		return u, err
	}
	s.tendQuestions(u.links)
	for _, l := range u.links {
		switch l.State {
		case store.PeerLinkIssued, store.HostLinkConfirmed:
			u.needed = true
		case store.PeerLinkActive:
			u.needed = true
			peers[l.EndpointID] = true
		case store.HostLinkAccepted:
			u.needed = true
			u.moves = append(u.moves, l)
		case store.HostLinkClaimed:
			u.needed = true
			if l.Role == store.PeerLinkImporter {
				u.claims = append(u.claims, l)
			}
		}
		if l.Notify {
			u.needed = true
			u.untold = append(u.untold, l)
		}
	}
	return u, nil
}
