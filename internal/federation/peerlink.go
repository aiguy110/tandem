package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Host links pair this host with hosts outside its tree (docs/federation.md,
// "Host links"). Each direction has its own access level and its own tunnel,
// opened by the host that may use it. Neither host relays for the other: a
// paired host reaches this one and nothing behind it, and is not advertised to
// this daemon's parent or children.

// LinkIroh marks a paired host in Host.Link.
const LinkIroh = "iroh"

const (
	peerReadTimeout   = 45 * time.Second
	peerPingEvery     = 15 * time.Second
	peerWelcomeWait   = 15 * time.Second
	peerCommandLimit  = 11 * time.Minute // as for a child's commands
	peerRetryMin      = time.Second
	peerRetryMax      = time.Minute
	peerMaxMessage    = 128 << 20
	peerHostsChanged  = `{"t":"federation_hosts_changed"}`
	peerHostConnected = `{"t":"federation_host_connected"}`
)

// Peer is an active host link.
type Peer struct {
	GrantID    string
	HostID     string // the ID the peer had when the hosts were paired
	Name       string
	EndpointID string
	Access     Level // what this host may do on the peer
	Granted    Level // what the peer may do here
}

// PeerTransport keeps the host links and connects to the peers.
type PeerTransport interface {
	Peers() ([]Peer, error)
	DialPeer(ctx context.Context, grantID string) (*websocket.Conn, error)
	// PeerPath says how the connection to an endpoint runs, "" without one.
	PeerPath(endpointID string) string
	// NoteAccess is told the access the peer says this host has.
	NoteAccess(grantID string, level Level)
}

// peerLinks is the state of the host links. Its mutex is separate from the
// Service's and never held while calling out.
type peerLinks struct {
	transport PeerTransport
	newLocal  func() (Local, error)
	refreshMu sync.Mutex // one refresh at a time

	mu    sync.Mutex
	ctx   context.Context // set while RunPeerLinks runs
	peers []Peer          // what the store last said; nobody else has access
	out   map[string]*peerControl
	in    map[string]*peerSession
}

// peerControl is this host's use of a peer, by grant.
type peerControl struct {
	hostID string
	wake   chan struct{}
	cancel context.CancelFunc

	// Guarded by peerLinks.mu.
	tunnel          *tunnel // nil while there is no connection
	snapshot        json.RawMessage
	lastSeen        int64
	protocolVersion int
	buildVersion    string
}

// peerSession is a peer's use of this host, by grant.
type peerSession struct {
	tunnel  *tunnel
	granted Level
	cancel  context.CancelFunc
}

func (p *peerSession) end() {
	p.cancel()
	_ = p.tunnel.conn.Close()
}

// SetPeerTransport attaches the host links, before anything is served. Their
// tunnels start with RunPeerLinks.
func (s *Service) SetPeerTransport(t PeerTransport) {
	s.peers.transport = t
	s.PeersChanged()
}

// RunPeerLinks keeps a tunnel to every paired host this one may use.
func (s *Service) RunPeerLinks(ctx context.Context) {
	p := &s.peers
	p.mu.Lock()
	p.ctx = ctx
	p.mu.Unlock()
	s.PeersChanged()
	<-ctx.Done()
	p.mu.Lock()
	sessions := p.in
	p.in = map[string]*peerSession{}
	p.mu.Unlock()
	for _, session := range sessions {
		session.end()
	}
}

// PeersChanged applies the host links as they are stored now. Once it returns,
// a peer that lost access has no tunnel here and no command running for it.
func (s *Service) PeersChanged() {
	p := &s.peers
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	peers, err := p.transport.Peers()
	if err != nil {
		// Without the links nobody can be shown to have access.
		slog.Error("host links could not be read; paired hosts are cut off", "error", err)
		peers = nil
	}
	byGrant := make(map[string]Peer, len(peers))
	for _, peer := range peers {
		byGrant[peer.GrantID] = peer
	}
	var ended []*peerSession
	p.mu.Lock()
	changed := !samePeers(p.peers, peers)
	p.peers = peers
	for grant, session := range p.in {
		if byGrant[grant].Granted != session.granted {
			delete(p.in, grant)
			ended = append(ended, session)
		}
	}
	for grant, control := range p.out {
		if peer := byGrant[grant]; peer.Access == LevelNone || peer.HostID != control.hostID {
			delete(p.out, grant)
			control.cancel()
		}
	}
	if p.ctx != nil && p.ctx.Err() == nil {
		for _, peer := range peers {
			if control := p.out[peer.GrantID]; control != nil {
				select {
				case control.wake <- struct{}{}:
				default:
				}
			} else if peer.Access != LevelNone {
				ctx, cancel := context.WithCancel(p.ctx)
				control := &peerControl{hostID: peer.HostID, wake: make(chan struct{}, 1), cancel: cancel}
				p.out[peer.GrantID] = control
				go s.controlPeer(ctx, peer, control)
			}
		}
	}
	p.mu.Unlock()
	for _, session := range ended {
		session.end()
	}
	if changed {
		slog.Info("host links changed", "links", len(peers), "tunnels_ended", len(ended))
		s.publishLocal("", json.RawMessage(peerHostsChanged))
	}
}

func samePeers(a, b []Peer) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// peerWith returns the host link with hostID.
func (s *Service) peerWith(hostID string) (Peer, bool) {
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	for _, peer := range s.peers.peers {
		if peer.HostID == hostID {
			return peer, true
		}
	}
	return Peer{}, false
}

// Paired reports whether hostID is reached over a host link.
func (s *Service) Paired(hostID string) bool {
	_, paired := s.peerWith(hostID)
	return paired
}

// refusePaired refuses to take a paired host into the tree, where it would be
// reached twice under one ID and get other access.
func (s *Service) refusePaired(hostID string) error {
	if _, paired := s.peerWith(hostID); !paired {
		return nil
	}
	slog.Warn("federation refused a host that is paired with this one", "host_id", hostID)
	return fmt.Errorf("host %q is paired with this one; unpair the two in Fleet View first", hostID)
}

// pairedHosts lists the paired hosts as Hosts does.
func (s *Service) pairedHosts() []Host {
	p := &s.peers
	p.mu.Lock()
	out := make([]Host, 0, len(p.peers))
	endpoints := make([]string, 0, len(p.peers))
	for _, peer := range p.peers {
		h := Host{ID: peer.HostID, NodeID: peer.HostID, Route: []string{peer.HostID}, Depth: 1, Name: peer.Name, Status: "offline", Access: peer.Access.String(), Link: LinkIroh}
		if c := p.out[peer.GrantID]; c != nil {
			h.LastSeen, h.ProtocolVersion, h.BuildVersion = c.lastSeen, c.protocolVersion, c.buildVersion
			h.Snapshot = append(json.RawMessage(nil), c.snapshot...)
			if c.tunnel != nil {
				h.Status = "connected"
			}
		}
		out = append(out, h)
		endpoints = append(endpoints, peer.EndpointID)
	}
	p.mu.Unlock()
	for i := range out {
		out[i].Path = p.transport.PeerPath(endpoints[i])
	}
	return out
}

// controlPeer keeps the tunnel to one peer up until ctx ends.
func (s *Service) controlPeer(ctx context.Context, peer Peer, control *peerControl) {
	defer control.cancel()
	retry := peerRetryMin
	for ctx.Err() == nil {
		conn, err := s.peers.transport.DialPeer(ctx, peer.GrantID)
		if err == nil {
			var up bool
			if up, err = s.useTunnel(ctx, conn, peer, control); up {
				retry = peerRetryMin
			}
		}
		if ctx.Err() != nil {
			return
		}
		slog.Info("no tunnel to a paired host", "host_id", peer.HostID, "grant", peer.GrantID, "retry_in", retry, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-control.wake:
			retry = peerRetryMin
		case <-time.After(retry):
			retry = min(2*retry, peerRetryMax)
		}
	}
}

// useTunnel runs a tunnel this host opened, until it ends. It reports whether
// the peer accepted it.
func (s *Service) useTunnel(ctx context.Context, conn *websocket.Conn, peer Peer, control *peerControl) (bool, error) {
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	defer conn.Close()
	conn.SetReadLimit(peerMaxMessage)
	_ = conn.SetReadDeadline(time.Now().Add(peerWelcomeWait))
	var welcome tunnelMessage
	if err := conn.ReadJSON(&welcome); err != nil {
		return false, err
	}
	if welcome.T != "welcome" || welcome.HostID != peer.HostID {
		return false, fmt.Errorf("the host at %s is no longer %q; pair the hosts again", peer.EndpointID, peer.HostID)
	}
	access, err := ParseLevel(welcome.Access)
	if err != nil {
		return false, err
	}
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(peerReadTimeout)) }
	alive()
	conn.SetPingHandler(func(data string) error {
		alive()
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(10*time.Second))
	})
	t := &tunnel{conn: conn, closed: make(chan struct{})}
	defer close(t.closed)
	p := &s.peers
	p.mu.Lock()
	if ctx.Err() != nil {
		p.mu.Unlock()
		return false, ctx.Err()
	}
	control.tunnel, control.lastSeen = t, time.Now().UnixMilli()
	control.protocolVersion, control.buildVersion = welcome.ProtocolVersion, welcome.BuildVersion
	p.mu.Unlock()
	slog.Info("paired host connected", "host_id", peer.HostID, "grant", peer.GrantID, "access", access.String(), "protocol_version", welcome.ProtocolVersion, "build_version", welcome.BuildVersion)
	if welcome.ProtocolVersion != ProtocolVersion {
		slog.Warn("paired host speaks another federation protocol version", "host_id", peer.HostID, "theirs", welcome.ProtocolVersion, "ours", ProtocolVersion)
	}
	defer func() {
		p.mu.Lock()
		control.tunnel, control.snapshot, control.lastSeen = nil, nil, time.Now().UnixMilli()
		p.mu.Unlock()
		slog.Info("paired host disconnected", "host_id", peer.HostID, "grant", peer.GrantID)
		s.publishLocal(peer.HostID, json.RawMessage(peerHostsChanged))
	}()
	p.transport.NoteAccess(peer.GrantID, access)
	s.publishLocal(peer.HostID, json.RawMessage(peerHostsChanged))
	// The peer dropped the subscriptions of an earlier tunnel with it.
	s.publishLocal(peer.HostID, json.RawMessage(peerHostConnected))
	for {
		var msg tunnelMessage
		if err := conn.ReadJSON(&msg); err != nil {
			return true, err
		}
		alive()
		switch msg.T {
		case "response":
			s.deliver(result{ID: msg.ID, Payload: msg.Payload, Error: msg.Error})
		case "snapshot":
			p.mu.Lock()
			control.snapshot = msg.Snapshot
			p.mu.Unlock()
			s.publishLocal(peer.HostID, json.RawMessage(`{"t":"agents"}`))
		case "event":
			s.publishLocal(peer.HostID, msg.Payload)
		}
	}
}

// callPeer sends a command to a paired host. A paired host serves its peer and
// no one behind it, so only this host's own commands go out.
func (s *Service) callPeer(ctx context.Context, target Host, origin string, payload json.RawMessage) (json.RawMessage, error) {
	commandType, _ := envelopeRoute(payload)
	if origin != s.selfID() {
		slog.Warn("federation refused to relay to a paired host", "host_id", target.ID, "origin", origin, "type", commandType)
		return nil, fmt.Errorf("federation: unknown host %q", target.ID)
	}
	payload, err := withEnvelopeField(payload, "hostId", nil)
	if err != nil {
		return nil, fmt.Errorf("federation: invalid routed command: %w", err)
	}
	var t *tunnel
	s.peers.mu.Lock()
	for _, control := range s.peers.out {
		if control.hostID == target.ID {
			t = control.tunnel
		}
	}
	s.peers.mu.Unlock()
	if t == nil {
		return nil, fmt.Errorf("federation: paired host %q is offline", target.ID)
	}
	return s.callTunnel(ctx, t, target, origin, commandType, payload)
}

// ServePeer runs this host's end of a tunnel the peer of a host link opened.
// The caller has authenticated the peer and closes conn.
func (s *Service) ServePeer(conn *websocket.Conn, grantID string) {
	p := &s.peers
	var peer Peer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &peerSession{tunnel: &tunnel{conn: conn, closed: make(chan struct{})}, cancel: cancel}
	t := session.tunnel
	defer close(t.closed)
	local, err := p.newLocal()
	if err != nil {
		slog.Error("paired host cannot be served", "grant", grantID, "error", err)
		return
	}
	if closer, ok := local.(io.Closer); ok {
		defer closer.Close()
	}
	p.mu.Lock()
	for _, candidate := range p.peers {
		if candidate.GrantID == grantID {
			peer = candidate
		}
	}
	if peer.Granted == LevelNone || p.ctx == nil || p.ctx.Err() != nil {
		p.mu.Unlock()
		slog.Warn("paired host has no access", "grant", grantID)
		return
	}
	session.granted = peer.Granted
	old := p.in[grantID]
	p.in[grantID] = session
	p.mu.Unlock()
	if old != nil {
		old.end()
	}
	defer func() {
		p.mu.Lock()
		if p.in[grantID] == session {
			delete(p.in, grantID)
		}
		p.mu.Unlock()
		slog.Info("paired host stopped using this one", "host_id", peer.HostID, "grant", grantID)
	}()
	slog.Info("paired host uses this one", "host_id", peer.HostID, "grant", grantID, "granted", peer.Granted.String())
	if err := t.send(tunnelMessage{T: "welcome", HostID: s.selfID(), Access: peer.Granted.String(), ProtocolVersion: ProtocolVersion, BuildVersion: s.buildVersion}); err != nil {
		return
	}
	go func() {
		if err := pumpPeer(ctx, t, local); err != nil && ctx.Err() == nil {
			slog.Warn("write to a paired host failed", "host_id", peer.HostID, "grant", grantID, "error", err)
			_ = conn.Close()
		}
	}()
	conn.SetReadLimit(peerMaxMessage)
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(peerReadTimeout)) }
	alive()
	conn.SetPongHandler(func(string) error { alive(); return nil })
	for {
		var msg tunnelMessage
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		alive()
		if msg.T == "command" {
			go s.executeForPeer(ctx, t, local, peer, msg)
		}
	}
}

// pumpPeer sends a peer the state of this host and the events of what the
// peer subscribed to. Its bridge hears of this host only (see NewPeerLocal);
// every level a link can give includes view.
func pumpPeer(ctx context.Context, t *tunnel, local Local) error {
	snapshot := func(agents json.RawMessage) error {
		return t.sendState("snapshot", tunnelMessage{T: "snapshot", Snapshot: localOnlySnapshot(agents)})
	}
	agents, err := local.Snapshot(ctx)
	if err != nil {
		return err
	}
	if err := snapshot(agents); err != nil {
		return err
	}
	var events <-chan json.RawMessage
	if source, ok := local.(EventSource); ok {
		events = source.Events()
	}
	ticker := time.NewTicker(peerPingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			err = t.ping()
		case event := <-events:
			switch commandType, hostID := envelopeRoute(event); {
			case commandType == "agents":
				err = snapshot(event)
			case hostID != "" || commandType == "hosts":
			default:
				err = t.send(tunnelMessage{T: "event", Payload: event})
			}
		}
		if err != nil {
			return err
		}
	}
}

func (s *Service) executeForPeer(ctx context.Context, t *tunnel, local Local, peer Peer, msg tunnelMessage) {
	reply := tunnelMessage{T: "response", ID: msg.ID}
	payload, err := peerCommand(msg.Payload)
	commandType, _ := envelopeRoute(payload)
	if err == nil {
		err = s.authorize(peer.HostID, peer.Granted, payload)
	}
	if err == nil {
		slog.Info("executing command from a paired host", "host_id", peer.HostID, "grant", peer.GrantID, "type", commandType, "command_id", msg.ID)
		// The requester applies its own deadline, as in executeFromChild.
		callCtx, cancel := context.WithTimeout(WithOrigin(ctx, peer.HostID), peerCommandLimit)
		reply.Payload, err = local.Execute(callCtx, payload)
		cancel()
	}
	if err != nil {
		slog.Warn("command from a paired host failed", "host_id", peer.HostID, "grant", peer.GrantID, "type", commandType, "command_id", msg.ID, "error", err)
		reply.Payload, reply.Error = nil, err.Error()
	}
	if err := t.send(reply); err != nil && ctx.Err() == nil {
		slog.Warn("response to a paired host failed", "host_id", peer.HostID, "command_id", msg.ID, "error", err)
	}
}

// peerCommand checks a peer's command and returns it in a form that every
// later reader takes the same way: encoding/json matches field names in any
// case, so two spellings of one name would be read by their order. It also
// drops the field that would claim another origin.
func peerCommand(raw json.RawMessage) (json.RawMessage, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, errors.New("federation: invalid command")
	}
	seen := make(map[string]bool, len(in))
	for name := range in {
		key := strings.ToLower(name)
		if seen[key] || strings.ContainsFunc(name, func(r rune) bool { return r > 127 }) {
			return nil, errors.New("federation: invalid command")
		}
		seen[key] = true
		if key == strings.ToLower(OriginField) {
			delete(in, name)
		}
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	if _, hostID := envelopeRoute(payload); hostID != "" {
		return nil, errors.New("federation: a paired host does not relay to other hosts")
	}
	return payload, nil
}
