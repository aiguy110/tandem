package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// pairedPeers is one host's side of host links kept in memory.
type pairedPeers struct {
	service *Service
	mu      sync.Mutex
	links   []Peer
	remote  map[string]string // grant to the peer's tunnel URL
}

func (p *pairedPeers) Peers() ([]Peer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.links), nil
}
func (p *pairedPeers) DialPeer(ctx context.Context, grant string) (*websocket.Conn, error) {
	p.mu.Lock()
	url := p.remote[grant]
	p.mu.Unlock()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, url, nil)
	return conn, err
}
func (p *pairedPeers) PeerPath(string) string { return "direct" }
func (p *pairedPeers) NoteAccess(grant string, level Level) {
	p.set(grant, func(l *Peer) { l.Access = level })
}

// set changes the link of a grant as the store would, and applies it.
func (p *pairedPeers) set(grant string, change func(*Peer)) {
	p.mu.Lock()
	for i := range p.links {
		if p.links[i].GrantID == grant {
			change(&p.links[i])
		}
	}
	p.mu.Unlock()
	p.service.PeersChanged()
}
func (p *pairedPeers) unpair() {
	p.mu.Lock()
	p.links = nil
	p.mu.Unlock()
	p.service.PeersChanged()
}

// serveTunnels accepts any tunnel, as the authenticated end of one.
func (p *pairedPeers) serveTunnels(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		p.service.ServePeer(conn, "g")
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// pairWithAlpha pairs a new host, solo, with alpha of a fleet: alpha may do
// what onSolo says, and solo what onAlpha says. bridge is alpha's local end of
// solo's tunnel.
func pairWithAlpha(t *testing.T, f *upstreamFleet, onSolo, onAlpha Level) (solo *Service, alphaPeers, soloPeers *pairedPeers, bridges chan *routingLocal) {
	t.Helper()
	bridges = make(chan *routingLocal, 8)
	var err error
	solo, err = New(Options{Store: openStore(t), Name: "solo", NewPeerLocal: func() (Local, error) {
		return newRoutingLocal("solo", `{"t":"agents","agents":[{"id":"solo-agent"}]}`, func() *Service { return solo }), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.alpha.peers.newLocal = func() (Local, error) {
		l := newRoutingLocal("alpha", `{"t":"agents","agents":[{"id":"alpha-agent"},{"id":"fed~x~y","hostId":"x"}]}`, func() *Service { return f.alpha })
		bridges <- l
		return l, nil
	}
	alphaPeers = &pairedPeers{service: f.alpha, links: []Peer{{GrantID: "g", HostID: solo.selfID(), Name: "solo", EndpointID: "eps", Access: onSolo, Granted: onAlpha}}}
	soloPeers = &pairedPeers{service: solo, links: []Peer{{GrantID: "g", HostID: f.alpha.selfID(), Name: "alpha", EndpointID: "epa", Access: onAlpha, Granted: onSolo}}}
	alphaPeers.remote = map[string]string{"g": soloPeers.serveTunnels(t)}
	soloPeers.remote = map[string]string{"g": alphaPeers.serveTunnels(t)}
	for _, p := range []*pairedPeers{alphaPeers, soloPeers} {
		p.service.SetPeerTransport(p)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); p.service.RunPeerLinks(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	return solo, alphaPeers, soloPeers, bridges
}

func pairedHost(s *Service) Host {
	for _, h := range s.Hosts() {
		if h.Link == LinkIroh {
			return h
		}
	}
	return Host{}
}

func TestPairedHostsControlEachOtherAndNothingBehindThem(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelAdmin}}, nil, nil)
	solo, _, _, _ := pairWithAlpha(t, f, LevelOperate, LevelView)
	for _, s := range []*Service{solo, f.alpha} {
		eventuallyTest(t, "paired host online", func() bool { h := pairedHost(s); return h.Status == "connected" && len(h.Snapshot) != 0 })
	}
	onAlpha, onSolo := pairedHost(f.alpha), pairedHost(solo)
	if onAlpha.ID != solo.selfID() || onAlpha.Access != "operate" || onAlpha.Path != "direct" || onSolo.ID != f.alphaID || onSolo.Access != "view" {
		t.Fatalf("paired: %+v / %+v", onAlpha, onSolo)
	}
	// Solo hears of alpha's own sessions, and of no host behind it.
	if strings.Contains(string(onSolo.Snapshot), "fed~") || !strings.Contains(string(onSolo.Snapshot), "alpha-agent") || len(solo.Hosts()) != 1 {
		t.Fatalf("solo sees %+v", solo.Hosts())
	}

	// Each direction has its own level.
	if ack, err := callAck(t, f.alpha, solo.selfID(), "prompt"); err != nil || ack["owner"] != "solo" {
		t.Fatalf("alpha -> solo prompt: %v %v", ack, err)
	}
	if _, err := callAck(t, f.alpha, solo.selfID(), "spawn_agent"); err == nil || !strings.Contains(err.Error(), "needs admin access, has operate") {
		t.Fatalf("alpha -> solo spawn: %v", err)
	}
	if ack, err := callAck(t, solo, f.alphaID, "list_agents"); err != nil || ack["owner"] != "alpha" {
		t.Fatalf("solo -> alpha list: %v %v", ack, err)
	}
	if _, err := callAck(t, solo, f.alphaID, "prompt"); err == nil || !strings.Contains(err.Error(), "needs operate access, has view") {
		t.Fatalf("solo -> alpha prompt: %v", err)
	}

	// Alpha's parent neither sees solo nor reaches it through alpha.
	for _, h := range append(f.root.Hosts(), f.alpha.descendantHosts()...) {
		if h.Name == "solo" || h.NodeID == solo.selfID() {
			t.Fatalf("a paired host leaked into the tree: %+v", h)
		}
	}
	if _, err := f.alpha.Call(WithOrigin(context.Background(), f.rootID), solo.selfID(), json.RawMessage(`{"t":"list_agents"}`)); err == nil {
		t.Fatal("alpha relayed its parent's command to a paired host")
	}
	// The tree works as before.
	if ack, err := callAck(t, f.root, f.alphaID, "spawn_agent"); err != nil || ack["owner"] != "alpha" {
		t.Fatalf("root -> alpha: %v %v", ack, err)
	}
	if err := f.alpha.refusePaired(solo.selfID()); err == nil {
		t.Fatal("a paired host could join the tree as well")
	}
}

func TestPeerCommandsCannotSlipPastTheAccessCheck(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelAdmin}}, nil, nil)
	solo, _, _, bridges := pairWithAlpha(t, f, LevelNone, LevelView)
	eventuallyTest(t, "solo connected", func() bool { return pairedHost(solo).Status == "connected" })
	bridge := <-bridges
	solo.peers.mu.Lock()
	tunnel := solo.peers.out["g"].tunnel
	solo.peers.mu.Unlock()
	target := Host{ID: f.alphaID}
	for _, payload := range []string{
		`{"t":"list_agents","T":"spawn_agent"}`,
		`{"T":"spawn_agent"}`,
		`{"t":"list_agents","hostId":"` + f.betaID + `"}`,
		`{"t":"list_agents","HostID":"` + f.betaID + `"}`,
		`{"t":"list_agents","ho\u017ftId":"` + f.betaID + `"}`,
		`["t"]`,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		reply, err := solo.callTunnel(ctx, tunnel, target, solo.selfID(), "", json.RawMessage(payload))
		cancel()
		if err == nil {
			t.Errorf("%s was answered: %s", payload, reply)
		}
	}
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if len(bridge.received) != 0 {
		t.Fatalf("alpha executed %q", bridge.received)
	}
	if got, err := peerCommand(json.RawMessage(`{"t":"prompt","FederationOrigin":"root"}`)); err != nil || string(got) != `{"t":"prompt"}` {
		t.Fatalf("a peer named its own origin: %s %v", got, err)
	}
}

func TestLostAccessStopsWhatIsRunning(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelAdmin}}, nil, nil)
	solo, alphaPeers, soloPeers, bridges := pairWithAlpha(t, f, LevelNone, LevelAdmin)
	eventuallyTest(t, "solo connected", func() bool { return pairedHost(solo).Status == "connected" })
	first := <-bridges
	heard := make(chan string, 16)
	defer solo.Subscribe(func(host string, event json.RawMessage) {
		if strings.Contains(string(event), "secret") {
			heard <- string(event)
		}
	})()
	first.events <- json.RawMessage(`{"t":"session_event","text":"secret 1"}`)
	select {
	case <-heard:
	case <-time.After(5 * time.Second):
		t.Fatal("solo hears nothing")
	}

	done := make(chan error, 1)
	go func() {
		_, err := solo.Call(context.Background(), f.alphaID, json.RawMessage(`{"t":"hang"}`))
		done <- err
	}()
	eventuallyTest(t, "command running", func() bool { first.mu.Lock(); defer first.mu.Unlock(); return len(first.received) == 1 })
	alphaPeers.set("g", func(l *Peer) { l.Granted = LevelView })
	if err := <-done; !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("the running command ended with %v", err)
	}
	// Solo comes back, with what is left.
	eventuallyTest(t, "solo to know its access", func() bool { h := pairedHost(solo); return h.Status == "connected" && h.Access == "view" })
	if _, err := callAck(t, solo, f.alphaID, "spawn_agent"); err == nil {
		t.Fatal("solo kept its old access")
	}

	second := <-bridges
	alphaPeers.unpair()
	second.events <- json.RawMessage(`{"t":"session_event","text":"secret 2"}`)
	eventuallyTest(t, "solo cut off", func() bool { return pairedHost(solo).Status == "offline" })
	select {
	case event := <-heard:
		t.Fatalf("solo still hears of alpha: %s", event)
	case <-time.After(100 * time.Millisecond):
	}
	soloPeers.unpair()
	if len(solo.Hosts()) != 0 || pairedHost(f.alpha).ID != "" {
		t.Fatal("the unpaired hosts are still listed")
	}
}
