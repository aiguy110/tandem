// Package iroh reaches hosts outside the fleet by public key. The network part
// is a small Rust helper embedded in the daemon (iroh-helper/); this package
// runs it, restarts it and turns its streams into net.Conns. Who may do what
// over a stream is the caller's business.
package iroh

import (
	"context"
	"crypto/ed25519"
	"embed"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"
)

// bin holds tandem-iroh when scripts/stage-iroh-helper.sh built it.
//
//go:embed all:bin
var bin embed.FS

const helperPath = "bin/tandem-iroh"

var (
	// ErrNoHelper: the daemon was built without the helper.
	ErrNoHelper = errors.New("this Tandem build has no Iroh helper (see scripts/stage-iroh-helper.sh)")
	errStopped  = errors.New("the Iroh transport is stopped")
)

const (
	minRestart = time.Second
	maxRestart = time.Minute
	// steady is how long a helper must run for the next restart to be quick.
	steady = 5 * time.Minute
)

// Address is where an endpoint can be reached. ID is its public key in hex.
type Address struct {
	ID     string   `json:"id"`
	Relays []string `json:"relays,omitempty"`
	Direct []string `json:"direct,omitempty"`
}

// Stream is one bidirectional stream a peer opened. Peer is the endpoint ID it
// proved to hold the key of.
type Stream struct {
	net.Conn
	Peer string
	ALPN string
}

type Config struct {
	SecretKey    []byte
	ALPNs        []string
	PublicRelays bool     // use n0's public relays
	Relays       []string // more relay URLs
	// OnAddress is called when this endpoint's address changes. It must not block.
	OnAddress func(Address)
	// OnPath is called when Path(peer) changes. It must not block.
	OnPath func(peer string)
}

// How a connection to a peer runs at the moment.
const (
	PathDirect  = "direct"
	PathRelayed = "relayed"
)

type connPath struct {
	conn uint64
	kind string
}

// Status is the endpoint's state for people to see.
type Status struct {
	Public  bool     // relay settings
	Custom  []string // relay settings
	Running bool
	Relays  []string // relays peers can reach this endpoint through now
	Err     error    // why it is down although it was started
}

// Transport is one Iroh endpoint. It does nothing on the network until Start.
type Transport struct {
	cfg     Config
	id      string
	streams chan Stream

	mu      sync.Mutex
	cancel  context.CancelFunc // of the running supervisor; nil when stopped
	stopped chan struct{}      // closed when that supervisor has returned
	helper  *helper            // nil while the helper is down
	err     error              // why it is down
	addr    Address
	changed chan struct{}         // closed and replaced on each change of the above
	paths   map[string][]connPath // open connections by peer, oldest first
}

// EndpointID derives the public endpoint ID from a secret key.
func EndpointID(secret []byte) string {
	return hex.EncodeToString(ed25519.NewKeyFromSeed(secret).Public().(ed25519.PublicKey))
}

// Available reports whether this build can start a transport.
func Available() bool {
	_, err := fs.Stat(bin, helperPath)
	return err == nil && helperSupported
}

func New(cfg Config) *Transport {
	return &Transport{cfg: cfg, id: EndpointID(cfg.SecretKey), streams: make(chan Stream), changed: make(chan struct{}), paths: map[string][]connPath{}}
}

func (t *Transport) ID() string { return t.id }

// Relayed reports whether the endpoint may use a relay at all.
func (t *Transport) Relayed() bool {
	public, custom := t.relays()
	return public || len(custom) > 0
}

func (t *Transport) relays() (public bool, custom []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cfg.PublicRelays, t.cfg.Relays
}

// SetRelays changes the relays to use. It stops the endpoint, whose next Start
// applies them.
func (t *Transport) SetRelays(public bool, custom []string) {
	t.mu.Lock()
	t.cfg.PublicRelays, t.cfg.Relays = public, slices.Clone(custom)
	t.mu.Unlock()
	t.Stop()
	t.mu.Lock()
	if t.cancel == nil {
		t.addr = Address{} // it names the old relays
	}
	t.mu.Unlock()
	slog.Info("Iroh relays changed", "public", public, "custom", custom)
}

func (t *Transport) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := Status{Public: t.cfg.PublicRelays, Custom: slices.Clone(t.cfg.Relays), Running: t.helper != nil}
	switch {
	case s.Running:
		s.Relays = slices.Clone(t.addr.Relays)
	case t.cancel != nil:
		s.Err = t.err
	}
	return s
}

// Path says how the newest connection to peer runs, or "" without one.
func (t *Transport) Path(peer string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.path(peer)
}

func (t *Transport) path(peer string) string {
	if p := t.paths[peer]; len(p) > 0 {
		return p[len(p)-1].kind
	}
	return ""
}

// setPath records a connection's path; kind "" means it closed.
func (t *Transport) setPath(peer string, conn uint64, kind string) {
	t.mu.Lock()
	before := t.path(peer)
	list := t.paths[peer]
	i := slices.IndexFunc(list, func(p connPath) bool { return p.conn == conn })
	switch {
	case kind == "" && i >= 0:
		list = slices.Delete(list, i, i+1)
	case kind != "" && i >= 0:
		list[i].kind = kind
	case kind != "":
		list = append(list, connPath{conn, kind})
	}
	if len(list) == 0 {
		delete(t.paths, peer)
	} else {
		t.paths[peer] = list
	}
	changed := t.path(peer) != before
	t.mu.Unlock()
	if changed && t.cfg.OnPath != nil {
		t.cfg.OnPath(peer)
	}
}

// dropPaths forgets the connections of a helper that is gone.
func (t *Transport) dropPaths() {
	t.mu.Lock()
	gone := t.paths
	t.paths = map[string][]connPath{}
	t.mu.Unlock()
	if t.cfg.OnPath != nil {
		for peer := range gone {
			t.cfg.OnPath(peer)
		}
	}
}

// notify wakes waiters. t.mu is held.
func (t *Transport) notify() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// Start brings the endpoint up and waits until it is, or until the first
// attempt fails; later attempts go on in the background.
func (t *Transport) Start(ctx context.Context) error {
	if !Available() {
		return ErrNoHelper
	}
	t.mu.Lock()
	if t.cancel == nil {
		run, cancel := context.WithCancel(context.Background())
		t.cancel, t.stopped, t.err = cancel, make(chan struct{}), nil
		go t.supervise(run, t.stopped)
	}
	t.mu.Unlock()
	return t.await(ctx, func() (bool, error) { return t.helper != nil, t.err })
}

// await blocks until ok reports true or an error. ok runs under t.mu.
func (t *Transport) await(ctx context.Context, ok func() (bool, error)) error {
	for {
		t.mu.Lock()
		if t.cancel == nil {
			t.mu.Unlock()
			return errStopped
		}
		done, err := ok()
		changed := t.changed
		t.mu.Unlock()
		if done {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Stop takes the endpoint off the network. Start may be called again.
func (t *Transport) Stop() {
	t.mu.Lock()
	cancel, stopped := t.cancel, t.stopped
	t.cancel = nil
	t.notify()
	t.mu.Unlock()
	if cancel != nil {
		cancel()
		<-stopped
	}
}

// Online starts the endpoint and returns its address once peers elsewhere can
// use it: with a relay if relays are configured, and otherwise with any direct
// address. When ctx ends first it returns what is known.
func (t *Transport) Online(ctx context.Context) (Address, error) {
	if err := t.Start(ctx); err != nil {
		return Address{}, err
	}
	relayed := t.Relayed()
	err := t.await(ctx, func() (bool, error) {
		if relayed {
			return len(t.addr.Relays) > 0, t.err
		}
		return len(t.addr.Direct) > 0, t.err
	})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return Address{}, err
	}
	return t.Address(), nil
}

// Address returns the last address the endpoint reported.
func (t *Transport) Address() Address {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addr
}

// Dial opens a stream to addr, starting the endpoint if needed.
func (t *Transport) Dial(ctx context.Context, addr Address, alpn string) (net.Conn, error) {
	h, err := t.running(ctx)
	if err != nil {
		return nil, err
	}
	return h.dial(ctx, addr, alpn)
}

// running returns the helper, starting the endpoint if needed.
func (t *Transport) running(ctx context.Context) (*helper, error) {
	if err := t.Start(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.helper == nil {
		return nil, errors.New("the Iroh helper is restarting")
	}
	return t.helper, nil
}

// DHTPut stores a signed BEP 44 item (signature, sequence number, value) under
// its public key on the BitTorrent Mainline DHT, and returns how many nodes
// took it. The helper does this, so the endpoint is started.
func (t *Transport) DHTPut(ctx context.Context, key, payload []byte) (int, error) {
	h, err := t.running(ctx)
	if err != nil {
		return 0, err
	}
	resp, err := h.dht(ctx, "put", key, payload)
	return resp.Nodes, err
}

// DHTGet returns the item stored under key, or nil when the DHT has none.
func (t *Transport) DHTGet(ctx context.Context, key []byte) ([]byte, error) {
	h, err := t.running(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := h.dht(ctx, "get", key, nil)
	if err != nil || resp.Payload == "" {
		return nil, err
	}
	return hex.DecodeString(resp.Payload)
}

// Accept returns the next stream a peer opened, across stops and restarts.
func (t *Transport) Accept(ctx context.Context) (Stream, error) {
	select {
	case s := <-t.streams:
		return s, nil
	case <-ctx.Done():
		return Stream{}, ctx.Err()
	}
}

func (t *Transport) supervise(ctx context.Context, stopped chan struct{}) {
	defer close(stopped)
	wait := minRestart
	for ctx.Err() == nil {
		began := time.Now()
		h, err := startHelper(ctx, t)
		if err == nil {
			slog.Info("Iroh endpoint started", "endpoint_id", t.id, "relays", t.Relayed())
			t.setHelper(h, nil)
			select {
			case <-ctx.Done():
			case <-h.done:
				err = errors.New("the Iroh helper exited")
			}
			t.setHelper(nil, err)
			h.close()
			t.dropPaths()
		}
		if ctx.Err() != nil {
			break
		}
		if time.Since(began) > steady {
			wait = minRestart
		}
		slog.Error("Iroh helper is down", "error", err, "retry_in", wait)
		t.setHelper(nil, err)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, maxRestart)
	}
	slog.Info("Iroh endpoint stopped", "endpoint_id", t.id)
}

func (t *Transport) setHelper(h *helper, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.helper, t.err = h, err
	t.notify()
}

func (t *Transport) setAddress(a Address) {
	t.mu.Lock()
	t.addr = a
	t.notify()
	t.mu.Unlock()
	if t.cfg.OnAddress != nil {
		t.cfg.OnAddress(a)
	}
}
