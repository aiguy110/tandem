package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relay"
)

type pureGo struct {
	ep    *iroh.Endpoint
	conns chan net.Conn
	ctx   context.Context
	stop  context.CancelFunc
	event func(map[string]interface{})

	mu   sync.Mutex
	pool map[string]*iroh.Conn
}

func toAddress(a netaddr.EndpointAddr) Address {
	out := Address{ID: a.ID.String(), Relays: []string{}, Direct: []string{}}
	for _, u := range a.RelayURLs() {
		out.Relays = append(out.Relays, u.String())
	}
	for _, ip := range a.IPAddrs() {
		out.Direct = append(out.Direct, ip.String())
	}
	return out
}

func startPureGo(ctx context.Context, cfg Config) (Transport, error) {
	if cfg.ExtraRoots != "" { // no option for this; Go's own SSL_CERT_FILE works
		return nil, errors.New("go-iroh has no option for extra relay roots; set SSL_CERT_FILE")
	}
	raw, err := hex.DecodeString(cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	sk, err := key.SecretKeyFromSlice(raw)
	if err != nil {
		return nil, err
	}
	var relays []relay.Config
	if cfg.PublicRelays {
		// go-iroh's DefaultMap holds the canary relays; Iroh 1.7.0 uses these.
		for _, h := range []string{"use1-1", "usw1-1", "euc1-1", "aps1-1"} {
			u, err := netaddr.ParseRelayURL("https://" + h + ".relay.n0.iroh.link./")
			if err != nil {
				return nil, err
			}
			relays = append(relays, relay.NewConfig(u, &relay.QUICConfig{Port: relay.DefaultQUICPort}))
		}
	}
	for _, r := range cfg.Relays {
		u, err := netaddr.ParseRelayURL(r.URL)
		if err != nil {
			return nil, err
		}
		c := relay.NewConfig(u, &relay.QUICConfig{Port: relay.DefaultQUICPort})
		c.AuthToken = r.Token
		relays = append(relays, c)
	}
	mode := relay.ModeDisabled()
	if len(relays) > 0 {
		mode = relay.ModeCustom(relay.NewMap(relays...))
	}
	opts := []iroh.Option{iroh.WithSecretKey(sk), iroh.WithALPNs(cfg.ALPNs...), iroh.WithRelayMode(mode), iroh.WithBindAddr(netip.MustParseAddrPort("0.0.0.0:0"))}
	if cfg.RelayOnly {
		opts = append(opts, iroh.WithoutIPTransports())
	}
	ep, err := iroh.Bind(ctx, opts...)
	if err != nil {
		return nil, err
	}
	p := &pureGo{ep: ep, conns: make(chan net.Conn), pool: map[string]*iroh.Conn{}, event: cfg.OnEvent}
	p.ctx, p.stop = context.WithCancel(context.Background())
	cfg.OnAddress(toAddress(ep.Addr()))
	go func() {
		last := ""
		for p.ctx.Err() == nil {
			a := ep.Addr()
			if s := a.String(); s != last {
				last = s
				cfg.OnAddress(toAddress(a))
				cfg.OnEvent(map[string]interface{}{"event": "address", "addr": toAddress(a)})
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	go func() {
		for {
			c, err := ep.Accept(p.ctx)
			if err != nil {
				if p.ctx.Err() != nil {
					return
				}
				continue
			}
			go p.report(c)
			go p.serve(c)
		}
	}()
	return p, nil
}

func (p *pureGo) serve(c *iroh.Conn) {
	for {
		s, err := c.AcceptStream(p.ctx)
		if err != nil {
			return
		}
		p.conns <- Stream{streamConn{s, c}, c.RemoteID().String(), c.ALPN()}
	}
}

func (p *pureGo) report(c *iroh.Conn) {
	last := ""
	for p.ctx.Err() == nil && c.Context().Err() == nil {
		for _, path := range c.Paths() {
			if path.Selected && path.HasAddr && path.Addr.String() != last {
				last = path.Addr.String()
				kind := "direct"
				if path.Relayed {
					kind = "relay"
				}
				p.event(map[string]interface{}{"event": "path", "peer": c.RemoteID().String(), "kind": kind, "remote": last, "rtt_us": path.RTT.Microseconds()})
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (p *pureGo) Dial(ctx context.Context, a Address, alpn string) (net.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := a.ID + alpn
	if c := p.pool[k]; c != nil {
		if s, err := c.OpenStreamSync(ctx); err == nil {
			return streamConn{s, c}, nil
		}
		delete(p.pool, k)
	}
	id, err := key.ParseEndpointID(a.ID)
	if err != nil {
		return nil, err
	}
	var addrs []netaddr.TransportAddr
	for _, r := range a.Relays {
		u, err := netaddr.ParseRelayURL(r)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, netaddr.RelayAddr{URL: u})
	}
	for _, d := range a.Direct {
		ap, err := netip.ParseAddrPort(d)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, netaddr.IPAddr{Addr: ap})
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := p.ep.Connect(ctx, netaddr.NewEndpointAddr(id, addrs...), alpn)
	if err != nil {
		return nil, err
	}
	go p.report(c)
	s, err := c.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	p.pool[k] = c
	return streamConn{s, c}, nil
}

func (p *pureGo) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (p *pureGo) Close() error {
	p.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.ep.Shutdown(ctx)
}

func (p *pureGo) Addr() net.Addr { return net.UDPAddrFromAddrPort(p.ep.LocalAddr()) }
