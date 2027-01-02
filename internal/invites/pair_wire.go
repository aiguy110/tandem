package invites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

// The host protocol has requests like the invite protocol's, and a tunnel that
// a host opens to control its peer. Both hosts open one when each may do
// something on the other.

const (
	tunnelPath = "/v1/tunnel"
	// grantHeader and hostHeader name the link and the caller of a tunnel.
	grantHeader = "Tandem-Grant"
	hostHeader  = "Tandem-Host"
)

// hostOffer is a pairing, seen from the issuer.
type hostOffer struct {
	Host hostInfo `json:"host"`
	HostAccess
	ExpiresInMs int64 `json:"expiresInMs"`
	// Confirm: the issuer's user still has to agree to the host that redeems,
	// so a redemption only claims the pairing.
	Confirm bool `json:"confirm,omitempty"`
}

// hostRedemption carries the levels its user agreed to, again seen from the
// issuer.
type hostRedemption struct {
	proof
	Host hostInfo `json:"host"`
	HostAccess
}

// hostGrant tells a peer what a link gives it now.
type hostGrant struct {
	Grant  string           `json:"grant"`
	Access federation.Level `json:"access"`
	Ended  bool             `json:"ended,omitempty"`
}

// validPeerHost reports whether a peer may go by this host ID. "local" is how
// every daemon calls itself.
func validPeerHost(id string) bool { return federation.ValidHostID(id) && id != "local" }

func (o *hostOffer) clean() error {
	if !validPeerHost(o.Host.ID) || o.HostAccess.check() != nil {
		return errors.New("the other host sent an invalid pairing")
	}
	o.Host.Name = cleanName(o.Host.Name)
	return nil
}

func (s *Service) callHost(ctx context.Context, addr iroh.Address, path string, body, out any) error {
	return s.request(ctx, dialTarget{addr, HostALPN}, path, body, out)
}

// tellGrant tells the peer of a host link what this host changed. Until then
// the peer finds out when it next opens a tunnel.
func (s *Service) tellGrant(ctx context.Context, l store.HostLink) {
	addr, err := s.reach(l.EndpointID)
	if err == nil {
		err = s.callHost(ctx, addr, "/v1/grant", hostGrant{Grant: l.ID, Access: storedLevel(l.Granted), Ended: l.State == store.PeerLinkEnded}, nil)
	}
	var we *wireError
	switch {
	case errors.As(err, &we) && we.Code == codeEnded:
		s.hostLinkGone(l)
		err = nil
	case errors.As(err, &we) && we.Code == codeUnknown:
		err = nil // the peer never finished redeeming it
	}
	if err != nil {
		slog.Info("peer not yet told of a host link change", "grant", l.ID, "peer_endpoint", l.EndpointID, "error", err)
		return
	}
	if err := s.st.HostLinkNotified(l); err != nil {
		slog.Error("host link notice could not be stored", "grant", l.ID, "error", err)
		return
	}
	slog.Info("peer told of a host link change", "grant", l.ID, "peer_endpoint", l.EndpointID, "state", l.State, "granted", l.Granted)
	s.changed()
}

// hostLinkGone records that the peer no longer has a host link.
func (s *Service) hostLinkGone(l store.HostLink) {
	ended, err := s.st.EndHostLink(l.ID, store.PeerLinkPeerRevoked, s.now().UnixMilli())
	if err != nil {
		slog.Error("host link end could not be stored", "grant", l.ID, "error", err)
		return
	}
	if ended {
		slog.Info("host link ended by the other host", "grant", l.ID, "peer_host", l.PeerHost)
		s.hostsChanged()
	}
}

// Peers implements federation.PeerTransport.
func (s *Service) Peers() ([]federation.Peer, error) {
	links, err := s.st.HostLinks()
	if err != nil {
		return nil, err
	}
	peers, err := s.peers()
	if err != nil {
		return nil, err
	}
	var out []federation.Peer
	for _, l := range links {
		if l.State == store.PeerLinkActive {
			a := accessOf(l)
			out = append(out, federation.Peer{GrantID: l.ID, HostID: l.PeerHost, Name: hostLabel(l, peers), EndpointID: l.EndpointID, Access: a.Access, Granted: a.Grants})
		}
	}
	return out, nil
}

// PeerPath implements federation.PeerTransport.
func (s *Service) PeerPath(endpointID string) string { return s.path(endpointID) }

// NoteAccess implements federation.PeerTransport.
func (s *Service) NoteAccess(grantID string, level federation.Level) {
	changed, err := s.st.SetHostLinkAccess(grantID, level.String())
	if err != nil {
		slog.Error("host link access could not be stored", "grant", grantID, "error", err)
		return
	}
	if changed {
		slog.Info("the other host changed this host's access", "grant", grantID, "access", level.String())
		s.hostsChanged()
	}
}

// DialHostInference opens an inference stream to the active host link.
func (s *Service) DialHostInference(ctx context.Context, grantID string) (net.Conn, error) {
	l, err := s.st.HostLink(grantID)
	if err != nil {
		return nil, err
	}
	if l == nil || l.State != store.PeerLinkActive {
		return nil, store.ErrInviteEnded
	}
	addr, err := s.reach(l.EndpointID)
	if err != nil {
		return nil, err
	}
	s.touch()
	return s.tr.Dial(ctx, addr, peerinference.ALPN)
}

// DialPeer implements federation.PeerTransport.
func (s *Service) DialPeer(ctx context.Context, grantID string) (*websocket.Conn, error) {
	l, err := s.st.HostLink(grantID)
	if err != nil {
		return nil, err
	}
	if l == nil || l.State != store.PeerLinkActive {
		return nil, store.ErrInviteEnded
	}
	addr, err := s.reach(l.EndpointID)
	if err != nil {
		return nil, err
	}
	s.touch()
	if err := s.tr.Start(ctx); err != nil {
		return nil, err
	}
	dialer := websocket.Dialer{HandshakeTimeout: callTimeout, EnableCompression: true, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return s.tr.Dial(ctx, addr, HostALPN)
	}}
	conn, res, err := dialer.DialContext(ctx, "ws://"+addr.ID+tunnelPath, http.Header{
		grantHeader: {l.ID}, hostHeader: {s.msg.SelfID()}, addressHeader: {encodeAddress(s.address())},
	})
	if res == nil {
		if ctx.Err() == nil {
			s.noAnswer(addr.ID)
		}
		return nil, fmt.Errorf("the other host does not answer: %w", err)
	}
	s.heardFrom(addr.ID, res.Header.Get(addressHeader))
	if err == nil {
		return conn, nil
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, maxBody)) // gorilla kept the start of it
	err = refusal(res.StatusCode, data)
	var we *wireError
	if errors.As(err, &we) {
		switch we.Code {
		case codeEnded:
			s.hostLinkGone(*l)
		case codeDenied:
			s.NoteAccess(l.ID, federation.LevelNone)
		}
	}
	return nil, err
}

// Server side.

func (s *Service) hostRoutes() http.Handler {
	mux := http.NewServeMux()
	if !s.minionOnly {
		handle(s, mux, "/v1/check", s.serveHostCheck)
		handle(s, mux, "/v1/redeem", s.serveHostRedeem)
		s.minionRoutes(mux)
	}
	handle(s, mux, "/v1/grant", s.serveHostGrant)
	mux.HandleFunc("GET "+tunnelPath, s.serveTunnel)
	return mux
}

func (s *Service) hostOffer(l *store.HostLink) hostOffer {
	return hostOffer{Host: s.host(), HostAccess: accessOf(*l), ExpiresInMs: l.ExpiresAt - s.now().UnixMilli(),
		Confirm: len(l.PhraseRecord) > 0 || l.State == store.HostLinkClaimed}
}

func (s *Service) serveHostCheck(_ context.Context, peer string, in proof) (any, error) {
	l, err := s.st.HostTicket(in.ID, verifier(in.Secret), s.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if l.State != store.PeerLinkIssued && l.EndpointID != peer {
		return nil, store.ErrInviteUsed
	}
	slog.Info("host pairing ticket checked by a peer", "grant", l.ID, "peer_endpoint", peer)
	return s.hostOffer(l), nil
}

func (s *Service) serveHostRedeem(_ context.Context, peer string, in hostRedemption) (any, error) {
	if !validPeerHost(in.Host.ID) || in.HostAccess.check() != nil {
		return nil, refused("invalid redemption")
	}
	now := s.now().UnixMilli()
	// Only someone who holds the ticket learns anything about this host.
	l, err := s.st.HostTicket(in.ID, verifier(in.Secret), now)
	if err != nil {
		return nil, err
	}
	want := in.HostAccess.within(accessOf(*l))
	if l.State == store.PeerLinkIssued && want.check() != nil {
		return nil, refused("that would give no access in either direction")
	}
	if l.Replaces != "" && in.Host.ID != l.PeerHost {
		return nil, refused("this ticket is for another host")
	}
	if _, err := s.vetHost(in.Host.ID, peer, l.Replaces != ""); err != nil {
		return nil, refused("%s", err)
	}
	host := hostInfo{ID: in.Host.ID, Name: cleanName(in.Host.Name)}
	alias, err := s.pickAlias("", host, peer)
	if err != nil {
		return nil, err
	}
	l, changed, err := s.st.RedeemHostTicket(in.ID, verifier(in.Secret), want.Access.String(), want.Grants.String(),
		store.IrohPeer{EndpointID: peer, HostID: host.ID, Name: host.Name, Alias: alias}, now)
	if err != nil {
		return nil, err
	}
	if l.State == store.HostLinkClaimed {
		if changed {
			slog.Info("host pairing claimed; waiting for a person here", "grant", l.ID, "peer_host", l.PeerHost, "peer_endpoint", peer, "access", l.Access, "granted", l.Granted)
			s.changed()
			s.Wake()
		}
		return s.hostOffer(l), nil
	}
	slog.Info("hosts paired", "grant", l.ID, "role", l.Role, "first", changed, "peer_host", l.PeerHost, "peer_endpoint", peer, "access", l.Access, "granted", l.Granted)
	if changed {
		if l.Replaces != "" {
			s.fed.LinkMoved(l.PeerHost, l.Replaces)
		}
		s.hostsChanged()
	}
	return s.hostOffer(l), nil
}

// hostLinkWith is linkWith for host links.
func (s *Service) hostLinkWith(peer, id string) (*store.HostLink, error) {
	l, err := s.st.HostLink(id)
	if err != nil {
		return nil, err
	}
	if l == nil || l.EndpointID == "" || l.EndpointID != peer {
		return nil, &wireError{codeUnknown, "no such host link"}
	}
	return l, nil
}

func (s *Service) serveHostGrant(_ context.Context, peer string, in hostGrant) (any, error) {
	l, err := s.hostLinkWith(peer, in.Grant)
	if err != nil {
		return nil, err
	}
	switch {
	case in.Ended:
		s.hostLinkGone(*l)
	case s.isMinion(l.ID):
		// Neither end can change a minion's access levels in place.
		return struct{}{}, nil
	case unfinished(l):
		return nil, errUnfinished
	case l.State != store.PeerLinkActive:
		return nil, &wireError{codeEnded, "the host link ended"}
	case in.Access == federation.LevelDirectory:
		return nil, refused("invalid access level")
	case in.Access == federation.LevelNone && accessOf(*l).Grants == federation.LevelNone:
		s.hostLinkGone(*l) // both took their access back at the same time
	default:
		s.NoteAccess(l.ID, in.Access)
	}
	return struct{}{}, nil
}

// errUnfinished answers a peer whose link is active already while this host
// waits for the reply to its redemption. The peer tries again; codeEnded would
// make it end the new link.
var errUnfinished = &wireError{codeFailed, "the link is not finished here yet"}

func unfinished(l *store.HostLink) bool {
	return l.State == store.HostLinkAccepted || l.State == store.HostLinkClaimed || l.State == store.HostLinkConfirmed
}

// mayTunnel returns the link a tunnel is for, if it gives the caller access.
func (s *Service) mayTunnel(peer string, h http.Header) (*store.HostLink, error) {
	l, err := s.hostLinkWith(peer, h.Get(grantHeader))
	switch {
	case err != nil:
		return nil, err
	case unfinished(l):
		return nil, errUnfinished
	case l.State != store.PeerLinkActive:
		return nil, &wireError{codeEnded, "the host link ended"}
	case !s.minionLive(l.ID):
		return nil, store.ErrInviteEnded
	case h.Get(hostHeader) != l.PeerHost:
		return nil, refused("the host ID changed since the hosts were paired; pair them again")
	case accessOf(*l).Grants == federation.LevelNone:
		return nil, &wireError{codeDenied, "the host link gives no access"}
	}
	return l, nil
}

func (s *Service) serveTunnel(w http.ResponseWriter, r *http.Request) {
	peer := r.Context().Value(peerKey{}).(string)
	s.touch()
	s.heardFrom(peer, r.Header.Get(addressHeader))
	header := http.Header{addressHeader: {encodeAddress(s.address())}}
	l, err := s.mayTunnel(peer, r.Header)
	if err != nil {
		we := toWire(err)
		slog.Warn("host tunnel refused", "grant", r.Header.Get(grantHeader), "peer_endpoint", peer, "code", we.Code, "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(addressHeader, header.Get(addressHeader))
		writeRefusal(w, we)
		return
	}
	// Iroh proved the caller; there is no browser and so no origin to check.
	up := websocket.Upgrader{EnableCompression: true, CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, header)
	if err != nil {
		slog.Warn("host tunnel upgrade failed", "grant", l.ID, "peer_endpoint", peer, "error", err)
		return
	}
	defer conn.Close()
	s.fed.ServePeer(conn, l.ID)
}
