package invites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/rendezvous"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

// fakeAgent records prompts. Its turns end at once unless hold is set.
type fakeAgent struct {
	events chan eventlog.Event
	done   chan struct{}
	gate   chan struct{}
	close  sync.Once

	mu    sync.Mutex
	hold  bool
	texts []string
}

func (f *fakeAgent) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Structured: true}
}
func (f *fakeAgent) Events() <-chan eventlog.Event { return f.events }
func (f *fakeAgent) Done() <-chan struct{}         { return f.done }
func (f *fakeAgent) Prompt(ctx context.Context, blocks []agentadapter.PromptBlock) (string, error) {
	f.mu.Lock()
	for _, b := range blocks {
		f.texts = append(f.texts, b.Text)
	}
	hold := f.hold
	f.mu.Unlock()
	if hold {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-f.gate:
		}
	}
	return "end_turn", nil
}
func (f *fakeAgent) SendInput([]byte) error                              { return nil }
func (f *fakeAgent) Resize(uint16, uint16) error                         { return nil }
func (f *fakeAgent) RespondPermission(string, string) error              { return nil }
func (f *fakeAgent) RespondElicitation(string, elicitation.Answer) error { return nil }
func (f *fakeAgent) Interrupt() error                                    { return nil }
func (f *fakeAgent) Close(context.Context) error {
	f.close.Do(func() { close(f.events); close(f.done) })
	return nil
}
func (f *fakeAgent) ExternalSessionID() string { return "ext" }
func (f *fakeAgent) PID() int                  { return 1 }

func (f *fakeAgent) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.texts, "\n---\n")
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// fabric stands in for the Iroh network.
type fabric struct {
	dht *fakeDHT
	mu  sync.Mutex
	eps map[string]*fakeTransport
}

type fakeTransport struct {
	f  *fabric
	id string
	in chan iroh.Stream

	mu      sync.Mutex
	started bool
	offline bool
	cut     int // cut the answer of the nth dial from now; 0 is off
	dials   int
	paths   map[string]string
	relays  []string
}

func (t *fakeTransport) ID() string    { return t.id }
func (t *fakeTransport) Relayed() bool { return true }
func (t *fakeTransport) Start(context.Context) error {
	t.mu.Lock()
	t.started = true
	t.mu.Unlock()
	return nil
}
func (t *fakeTransport) Stop() { t.mu.Lock(); t.started = false; t.mu.Unlock() }
func (t *fakeTransport) Online(ctx context.Context) (iroh.Address, error) {
	return t.Address(), t.Start(ctx)
}
func (t *fakeTransport) Address() iroh.Address {
	return iroh.Address{ID: t.id, Relays: []string{"https://relay.example/"}, Direct: []string{"192.168.1.2:1"}}
}
func (t *fakeTransport) set(offline bool) { t.mu.Lock(); t.offline = offline; t.mu.Unlock() }
func (t *fakeTransport) Path(peer string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.paths[peer]
}
func (t *fakeTransport) SetRelays(_ bool, custom []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.started, t.relays, t.paths = false, custom, nil
}
func (t *fakeTransport) Status() iroh.Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	return iroh.Status{Running: t.started, Custom: t.relays}
}
func (t *fakeTransport) state() (started, offline bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started, t.offline
}

func (t *fakeTransport) Dial(_ context.Context, a iroh.Address, alpn string) (net.Conn, error) {
	t.f.mu.Lock()
	peer := t.f.eps[a.ID]
	t.f.mu.Unlock()
	if peer == nil {
		return nil, errors.New("unknown endpoint")
	}
	if up, off := peer.state(); !up || off {
		return nil, errors.New("no route")
	}
	if _, off := t.state(); off {
		return nil, errors.New("offline")
	}
	t.mu.Lock()
	t.dials++
	t.paths = map[string]string{a.ID: iroh.PathDirect}
	cut := t.cut == 1
	if t.cut > 0 {
		t.cut--
	}
	t.mu.Unlock()
	here, there := net.Pipe()
	peer.in <- iroh.Stream{Conn: there, Peer: t.id, ALPN: alpn}
	if cut {
		return cutConn{here}, nil
	}
	return here, nil
}

func (t *fakeTransport) Accept(ctx context.Context) (iroh.Stream, error) {
	select {
	case <-ctx.Done():
		return iroh.Stream{}, ctx.Err()
	case s := <-t.in:
		return s, nil
	}
}

// cutConn loses the answer after the peer wrote it.
type cutConn struct{ net.Conn }

func (c cutConn) Read(b []byte) (int, error) {
	if _, err := c.Conn.Read(b); err != nil {
		return 0, err
	}
	return 0, io.ErrUnexpectedEOF
}

type sessions struct {
	mu sync.Mutex
	m  map[string]*session.Session
}

func (s *sessions) Get(id string) *session.Session { s.mu.Lock(); defer s.mu.Unlock(); return s.m[id] }
func (s *sessions) List() (out []*session.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.m {
		out = append(out, v)
	}
	return out
}
func (s *sessions) CWD(string) string { return "/work" }

// fleetView adds hosts to the fleet a host believes in.
type fleetView struct {
	*messaging.Service
	extra map[string]string
}

func (v fleetView) FleetHostNames() map[string]string {
	names := v.Service.FleetHostNames()
	for k, n := range v.extra {
		names[k] = n
	}
	return names
}

// fakeFederation accepts tunnels and echoes what comes over them, prefixed
// with their grant.
type fakeFederation struct {
	changes atomic.Int32

	mu    sync.Mutex
	tree  []federation.TreeLink
	peers map[string]*host // the other ends of the tree links
	self  string
	moved []string
	lose  bool // lose the answers to commands
}

func (f *fakeFederation) PeersChanged() { f.changes.Add(1) }
func (f *fakeFederation) TreeLinks() []federation.TreeLink {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]federation.TreeLink(nil), f.tree...)
}
func (f *fakeFederation) LinkMoved(hostID, side string) {
	f.PeersChanged()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moved = append(f.moved, side+" "+hostID)
	f.tree = slices.DeleteFunc(f.tree, func(l federation.TreeLink) bool { return l.HostID == hostID })
}

func (f *fakeFederation) RemoveChild(hostID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.ContainsFunc(f.tree, func(l federation.TreeLink) bool { return l.HostID == hostID && l.Side == store.TreeChild }) {
		return nil, errors.New("not a child")
	}
	f.tree = slices.DeleteFunc(f.tree, func(l federation.TreeLink) bool { return l.HostID == hostID })
	return []string{hostID, "behind"}, nil
}

// Call does what the peer's wsserver does with the command.
func (f *fakeFederation) Call(ctx context.Context, hostID string, payload json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	peer, lose := f.peers[hostID], f.lose
	f.mu.Unlock()
	var m struct {
		T, Ticket, HostLinkID string
		HostAccess
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	var state string
	var err error
	if m.T == "host_move_offer" {
		state, err = peer.inv.OfferMove(ctx, f.self, m.Ticket, m.HostAccess)
	} else {
		err = peer.inv.CancelMove(f.self, m.HostLinkID)
	}
	if lose {
		return nil, federation.ErrConnectionLost
	}
	if err != nil {
		return json.Marshal(map[string]string{"t": "ack", "error": err.Error()})
	}
	return json.Marshal(map[string]string{"t": m.T, "state": state})
}
func (f *fakeFederation) ServePeer(conn *websocket.Conn, grantID string) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil || conn.WriteMessage(websocket.TextMessage, append([]byte(grantID+" "), data...)) != nil {
			return
		}
	}
}

type host struct {
	t     *testing.T
	id    string
	db    *store.Store
	clock *clock
	tr    *fakeTransport
	sess  *sessions
	msg   *messaging.Service
	inv   *Service
	fleet map[string]string
	fed   *fakeFederation
	notes *notifications.Center

	changes atomic.Int32 // calls of OnChange
}

func newFabric() *fabric {
	return &fabric{eps: map[string]*fakeTransport{}, dht: &fakeDHT{items: map[string][]byte{}, nodes: 20}}
}

// host runs one unfederated daemon's messaging and invites. endpoint is its
// Iroh ID.
func (f *fabric) host(t *testing.T, id, endpoint string) *host {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := &host{t: t, id: id, db: db, clock: &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		tr:   &fakeTransport{f: f, id: endpoint, in: make(chan iroh.Stream)},
		sess: &sessions{m: map[string]*session.Session{}}, fleet: map[string]string{}, fed: &fakeFederation{self: id, peers: map[string]*host{}}, notes: notifications.New()}
	h.msg, err = messaging.New(messaging.Options{
		Store: db, Sessions: h.sess, SelfID: id, LocalName: strings.ToUpper(id), Now: h.clock.Now, Token: "tok", Notifications: notifications.New(),
		FilesDir: t.TempDir(), Files: promptfiles.New(promptfiles.Options{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.inv = New(Options{Store: db, Messaging: fleetView{h.msg, h.fleet}, Transport: h.tr, Rendezvous: &rendezvous.Network{DHT: f.dht}, Federation: h.fed, Notifications: h.notes, HostName: strings.ToUpper(id), Now: h.clock.Now,
		SaveRelays: func(r config.RelayConfig) (config.RelayConfig, error) { return config.SaveRelays(t.TempDir(), r) },
		OnChange:   func() { h.changes.Add(1) }})
	h.msg.SetPeers(h.inv)
	f.mu.Lock()
	f.eps[endpoint] = h.tr
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.inv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		h.msg.Close()
		for _, s := range h.sess.List() {
			_ = s.Dispose(context.Background())
		}
		_ = db.Close()
	})
	return h
}

func (h *host) agent(id string) *fakeAgent {
	h.t.Helper()
	log, err := eventlog.New(h.id+"-"+id, h.db, 64)
	if err != nil {
		h.t.Fatal(err)
	}
	a := &fakeAgent{events: make(chan eventlog.Event, 64), done: make(chan struct{}), gate: make(chan struct{}, 8)}
	s, err := session.New(id, "Agent "+id, agentadapter.Spec{Agent: "claude"}, a, log)
	if err != nil {
		h.t.Fatal(err)
	}
	h.sess.mu.Lock()
	h.sess.m[id] = s
	h.sess.mu.Unlock()
	h.msg.Watch(s)
	return a
}

// closeAgent mimics Registry.Close.
func (h *host) closeAgent(id string) {
	h.sess.mu.Lock()
	s := h.sess.m[id]
	delete(h.sess.m, id)
	h.sess.mu.Unlock()
	_ = s.Dispose(context.Background())
	h.msg.SessionClosed(id)
}

func (h *host) create(agent string, sc Scope) (string, Info) {
	h.t.Helper()
	text, info, err := h.inv.Create(context.Background(), agent, sc)
	if err != nil {
		h.t.Fatal(err)
	}
	return text, info
}

func (h *host) redeem(text, agent string, sc Scope) Info {
	h.t.Helper()
	info, err := h.inv.Redeem(context.Background(), text, agent, "", sc)
	if err != nil {
		h.t.Fatal(err)
	}
	return info
}

func (h *host) send(from, ref, body string, ask bool) (messaging.SendResult, error) {
	return h.msg.SendMessage(context.Background(), from, ref, body, "", ask, false, 0)
}

// link returns the stored link id.
func (h *host) link(id string) store.PeerLink {
	h.t.Helper()
	l, err := h.db.PeerLink(id)
	if err != nil || l == nil {
		h.t.Fatalf("link %s: %v %v", id, l, err)
	}
	return *l
}

func code(err error) string {
	var r *messaging.Rejection
	if errors.As(err, &r) {
		return r.Code
	}
	if err != nil {
		return "unexpected: " + err.Error()
	}
	return ""
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// linked returns two hosts whose agents "a" and "b" share a link created on A.
func linked(t *testing.T, sc Scope) (a, b *host, agA, agB *fakeAgent, onA, onB Info) {
	t.Helper()
	f := newFabric()
	a, b = f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	agA, agB = a.agent("a"), b.agent("b")
	text, _ := a.create("a", sc)
	onB = b.redeem(text, "b", Scope{})
	// Not List: it dials the peer in the background, which would race with a
	// test that takes a host offline.
	onA, err := a.inv.describe(a.link(onB.ID))
	if err != nil {
		t.Fatal(err)
	}
	return a, b, agA, agB, onA, onB
}

func ptr(n int) *int { return &n }
