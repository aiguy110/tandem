package invites

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/store"
)

// Run serves peers and keeps the endpoint up while there is a link or ticket.
// A host that never used one starts nothing and contacts no relay.
func (s *Service) Run(ctx context.Context) {
	listeners := map[string]*listener{}
	for alpn, server := range s.servers {
		l := &listener{ctx: ctx, streams: make(chan iroh.Stream)}
		listeners[alpn] = l
		go func() {
			if err := server.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
				slog.Error("Iroh peer server stopped", "protocol", alpn, "error", err)
			}
		}()
	}
	go s.accept(ctx, listeners)
	defer func() {
		for _, server := range s.servers {
			server.Close()
		}
		s.tr.Stop()
	}()
	t := time.NewTicker(loopEvery)
	defer t.Stop()
	expiry := time.NewTimer(time.Hour)
	defer expiry.Stop()
	for {
		expiry.Stop()
		next, phrases, err := s.tendMinions(s.now())
		if err != nil {
			slog.Error("minion upkeep failed", "error", err)
		}
		s.tend(ctx, !next.IsZero(), phrases)
		var due <-chan time.Time
		if !next.IsZero() {
			expiry.Reset(next.Sub(s.now()))
			due = expiry.C
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-due:
		case <-s.wake:
		}
	}
}

// Wake makes Run look at the links now.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// AddressChanged is told each address the endpoint reports.
func (s *Service) AddressChanged(iroh.Address) {
	s.mu.Lock()
	s.greet = true
	s.mu.Unlock()
	s.changed()
	s.Wake()
}

// PathChanged is told that the path to a peer changed.
func (s *Service) PathChanged(string) { s.changed() }

func (s *Service) touch() {
	s.mu.Lock()
	s.lastUse = s.now()
	s.mu.Unlock()
}

// address is what peers may know of where this endpoint is.
func (s *Service) address() iroh.Address { return shareable(s.tr.Address(), s.tr.Relayed()) }

// online brings the endpoint up for a person who is waiting.
func (s *Service) online(ctx context.Context) (iroh.Address, error) {
	s.touch()
	s.mu.Lock()
	s.up = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, onlineWait)
	defer cancel()
	a, err := s.tr.Online(ctx)
	return shareable(a, s.tr.Relayed()), err
}

// tend does one round of upkeep.
func (s *Service) tend(ctx context.Context, minionNeeded bool, minionPhrases []openPhrase) {
	now := s.now()
	if err := s.st.PrunePeerLinks(now.Add(-keepEnded).UnixMilli()); err != nil {
		slog.Error("old peer links could not be removed", "error", err)
	}
	links, err := s.st.PeerLinks()
	if err != nil {
		slog.Error("peer links lookup failed", "error", err)
		return
	}
	peers := map[string]bool{} // endpoints with a live link
	needed := false
	var untold []store.PeerLink
	for _, l := range links {
		switch {
		case now.UnixMilli() >= l.Deadline(): // messaging marks it ended
		case l.State != store.PeerLinkEnded:
			needed = true
			if l.EndpointID != "" {
				peers[l.EndpointID] = true
			}
		case l.Notify:
			needed = true
			untold = append(untold, l)
		}
	}
	hosts, err := s.tendHosts(now, peers)
	if err != nil {
		slog.Error("host links lookup failed", "error", err)
		return
	}
	needed = needed || hosts.needed || minionNeeded
	s.mu.Lock()
	up, idle := s.up, now.Sub(s.lastUse) > idleStop
	s.up = needed || up && !idle
	greet := s.greet
	s.mu.Unlock()
	if !needed {
		if up && idle {
			s.tr.Stop()
		}
		return
	}
	if err := s.tr.Start(ctx); err != nil {
		slog.Error("Iroh peers are out of reach", "error", err)
		return
	}
	for _, p := range s.toPublish(now, append(openPhrases(now, links, hosts.links), minionPhrases...)) {
		go s.republish(ctx, p)
	}
	for _, l := range untold {
		go s.tellRevoked(ctx, l)
	}
	for _, l := range hosts.untold {
		go s.tellGrant(ctx, l)
	}
	for _, l := range hosts.moves {
		go s.finishMove(ctx, l)
	}
	for _, l := range hosts.claims {
		go s.finishPairing(ctx, l)
	}
	if greet && ctx.Err() == nil {
		s.mu.Lock()
		s.greet = false
		s.mu.Unlock()
		for id := range peers {
			go s.hello(ctx, id)
		}
	}
}

// tellRevoked tells the peer that this host ended a link. Until then the peer
// finds out when it next uses the link.
func (s *Service) tellRevoked(ctx context.Context, l store.PeerLink) {
	addr, err := s.reach(l.EndpointID)
	if err == nil {
		err = s.call(ctx, addr, "/v1/revoke", grantMessage{Grant: l.ID}, nil)
	}
	var we *wireError
	if errors.As(err, &we) && we.Code == codeUnknown {
		err = nil // the peer never finished redeeming it
	}
	if err != nil {
		slog.Info("peer not yet told of the end of its link", "grant", l.ID, "peer_endpoint", l.EndpointID, "error", err)
		return
	}
	if err := s.st.PeerLinkNotified(l.ID); err != nil {
		slog.Error("peer notice could not be stored", "grant", l.ID, "error", err)
		return
	}
	slog.Info("peer told of the end of its link", "grant", l.ID, "peer_endpoint", l.EndpointID)
}

// hello gives a peer this endpoint's address, and lets it send what waited.
func (s *Service) hello(ctx context.Context, endpointID string) {
	addr, err := s.reach(endpointID)
	if err == nil {
		err = s.call(ctx, addr, "/v1/hello", struct{}{}, nil)
	}
	if err != nil {
		slog.Info("peer did not get this host's address", "peer_endpoint", endpointID, "error", err)
	}
}

// accept hands each incoming stream to the server of its protocol.
func (s *Service) accept(ctx context.Context, to map[string]*listener) {
	for {
		st, err := s.tr.Accept(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("Iroh streams are no longer accepted", "error", err)
			}
			return
		}
		l := to[st.ALPN]
		if l == nil {
			slog.Warn("Iroh stream for an unknown protocol dropped", "peer_endpoint", st.Peer)
			st.Close()
			continue
		}
		select {
		case l.streams <- st:
		case <-ctx.Done():
			st.Close()
			return
		}
	}
}

// listener feeds one protocol's streams to its http.Server.
type listener struct {
	ctx     context.Context
	streams chan iroh.Stream
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case st := <-l.streams:
		return st, nil
	case <-l.ctx.Done():
		return nil, l.ctx.Err()
	}
}

func (l *listener) Close() error { return nil }

type addr struct{}

func (addr) Network() string { return "iroh" }
func (addr) String() string  { return "iroh" }

func (l *listener) Addr() net.Addr { return addr{} }
