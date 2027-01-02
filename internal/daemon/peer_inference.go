package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/store"
)

const peerInferencePrefix = "/peer-inference/"

var errInferenceLink = errors.New("inactive inference host link")

type inferenceLeaseKey struct{}

type inferenceLinkKey struct {
	id   string
	home bool
}

type inferenceLease struct {
	ctx      context.Context
	cancel   context.CancelFunc
	endpoint string
	remote   string // empty on the client side of the link
	deadline int64  // zero for ordinary host links
	grant    peerinference.GatewayClient
	client   http.Handler
}

type peerInference struct {
	db      *store.Store
	gateway *peerinference.Gateway
	home    http.Handler
	grants  peerinference.GatewayClients // static grants

	mu         sync.Mutex
	leases     map[inferenceLinkKey]*inferenceLease
	clients    *peerinference.GatewayClients // immutable snapshots
	identities map[string]string             // includes ended links for delayed reports
	closed     bool
}

func newPeerInference(db *store.Store, models map[string][]string) *peerInference {
	p := &peerInference{
		db: db, leases: make(map[inferenceLinkKey]*inferenceLease),
		grants: make(peerinference.GatewayClients, len(models)), identities: make(map[string]string, len(models)),
	}
	for link, allowed := range models {
		p.grants[link] = peerinference.GatewayClient{Token: rand.Text(), Models: allowed}
		p.identities[peerinference.UsageIdentity(link)] = link
	}
	p.clients = &p.grants
	return p
}

func (d *server) openPeerInference() *peerInference {
	p := newPeerInference(d.db, d.cfg.Inference.PeerModels)
	p.gateway = peerinference.NewGateway(peerinference.GatewayOptions{
		Directory: filepath.Join(d.cfg.Home, "peer-inference"), Command: d.cfg.Inference.OmpCommand,
		WrapBroker: usageBroker(d.db, p.usageLink),
	})
	p.home = peerinference.HomeHandler(p.scope)
	d.routes.prefix(peerInferencePrefix, func(w http.ResponseWriter, r *http.Request) {
		credential, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, ok := d.inferenceKeys.Authenticate(strings.TrimSpace(credential)); !ok {
			http.Error(w, "Missing or invalid Tandem inference key", http.StatusUnauthorized)
			return
		}
		linkID, _, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, peerInferencePrefix), "/")
		if !ok || linkID == "" {
			http.NotFound(w, r)
			return
		}
		lease, err := p.lease(linkID, "", func() http.Handler {
			return http.StripPrefix(peerInferencePrefix+linkID, peerinference.PeerHandler(linkID, func(ctx context.Context) (net.Conn, error) {
				return d.inviteService.DialHostInference(ctx, linkID)
			}))
		})
		if err != nil {
			refuseInference(w, linkID, err)
			return
		}
		serveWithLease(w, r, lease, lease.client)
	})
	d.onStop(p.close)
	return p
}

func (p *peerInference) minionModels(ctx context.Context, models []string) error {
	return p.gateway.ValidateModels(ctx, p.gatewayClients, models)
}

func (p *peerInference) gatewayClients() *peerinference.GatewayClients {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clients
}

func (p *peerInference) usageLink(identity string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.identities[identity]
}

func (p *peerInference) scope(r *http.Request) (peerinference.Scope, error) {
	id := r.Header.Get(peerinference.LinkHeader)
	lease := r.Context().Value(inferenceLeaseKey{}).(*inferenceLease)
	target, err := p.gateway.Configure(r.Context(), p.gatewayClients)
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("Iroh inference gateway unavailable", "link", id, "error", err)
		}
		return peerinference.Scope{}, err
	}
	if err := lease.ctx.Err(); err != nil {
		return peerinference.Scope{}, err
	}
	return peerinference.Scope{Target: target, Token: lease.grant.Token, LinkID: id}, nil
}

func (p *peerInference) serveHome(w http.ResponseWriter, r *http.Request, endpoint string) {
	id := r.Header.Get(peerinference.LinkHeader)
	if id == "" || endpoint == "" {
		refuseInference(w, id, errInferenceLink)
		return
	}
	lease, err := p.lease(id, endpoint, nil)
	if err != nil {
		refuseInference(w, id, err)
		return
	}
	serveWithLease(w, r, lease, p.home)
}

func refuseInference(w http.ResponseWriter, linkID string, err error) {
	if errors.Is(err, errInferenceLink) {
		http.Error(w, "No active inference grant", http.StatusForbidden)
		return
	}
	slog.Error("Iroh inference link lookup failed", "link", linkID, "error", err)
	http.Error(w, "Inference unavailable", http.StatusServiceUnavailable)
}

// The ordinary link supplies the authenticated endpoint and the dial target.
// A minion row takes precedence over any static grant for the same ID.
func (p *peerInference) inferenceLink(id, remote string) (*store.HostLink, *store.Minion, error) {
	link, err := p.db.HostLink(id)
	if err != nil {
		return nil, nil, err
	}
	if link == nil || link.State != store.PeerLinkActive || (remote != "" && remote != link.EndpointID) {
		return nil, nil, errInferenceLink
	}
	minion, err := p.db.Minion(id)
	if err != nil {
		return nil, nil, err
	}
	if minion != nil {
		role := store.PeerLinkImporter
		if remote != "" {
			role = store.PeerLinkIssuer
		}
		if minion.Role != role || minion.State != store.PeerLinkActive || minion.EndpointID != link.EndpointID ||
			minion.Deadline <= time.Now().UnixMilli() || len(minion.Models) == 0 {
			return nil, nil, errInferenceLink
		}
	} else if remote != "" {
		if _, ok := p.grants[id]; !ok {
			return nil, nil, errInferenceLink
		}
	}
	return link, minion, nil
}

func (p *peerInference) lease(id, remote string, client func() http.Handler) (*inferenceLease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errInferenceLink
	}
	link, minion, err := p.inferenceLink(id, remote)
	if err != nil {
		return nil, err
	}
	key := inferenceLinkKey{id: id, home: remote != ""}
	if lease := p.leases[key]; lease != nil {
		if lease.matches(link, minion, remote) {
			return lease, nil
		}
		p.endLease(key, lease)
	}
	lease := &inferenceLease{endpoint: link.EndpointID, remote: remote}
	if minion == nil {
		lease.ctx, lease.cancel = context.WithCancel(context.Background())
	} else {
		lease.deadline = minion.Deadline
		lease.ctx, lease.cancel = context.WithDeadline(context.Background(), time.UnixMilli(minion.Deadline))
		context.AfterFunc(lease.ctx, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.leases[key] == lease {
				p.endLease(key, lease)
			}
		})
	}
	if client != nil {
		lease.client = client()
	}
	if remote != "" {
		lease.grant = p.grants[id]
		if minion != nil {
			lease.grant = peerinference.GatewayClient{Token: rand.Text(), Models: minion.Models}
			p.identities[peerinference.UsageIdentity(id)] = id
		}
		p.setClient(id, lease.grant)
	}
	p.leases[key] = lease
	return lease, nil
}

func (l *inferenceLease) matches(link *store.HostLink, minion *store.Minion, remote string) bool {
	if l.ctx.Err() != nil || l.endpoint != link.EndpointID || l.remote != remote {
		return false
	}
	if minion == nil {
		return l.deadline == 0
	}
	return l.deadline == minion.Deadline && (remote == "" || slices.Equal(l.grant.Models, minion.Models))
}

// setClient publishes a new gateway snapshot only when a lease changes.
func (p *peerInference) setClient(id string, grant peerinference.GatewayClient) {
	if (*p.clients)[id].Token == grant.Token {
		return
	}
	clients := maps.Clone(*p.clients)
	if grant.Token == "" {
		delete(clients, id)
	} else {
		clients[id] = grant
	}
	p.clients = &clients
}

func (p *peerInference) endLease(key inferenceLinkKey, lease *inferenceLease) {
	delete(p.leases, key)
	lease.cancel()
	if lease.deadline != 0 && key.home {
		p.setClient(key.id, peerinference.GatewayClient{})
	}
}

func serveWithLease(w http.ResponseWriter, r *http.Request, lease *inferenceLease, next http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(lease.ctx, cancel)
	defer stop()
	defer cancel()
	if lease.ctx.Err() != nil {
		refuseInference(w, "", errInferenceLink)
		return
	}
	if lease.remote != "" {
		ctx = context.WithValue(ctx, inferenceLeaseKey{}, lease)
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (p *peerInference) linksChanged() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, lease := range p.leases {
		link, minion, err := p.inferenceLink(key.id, lease.remote)
		if err != nil && !errors.Is(err, errInferenceLink) {
			slog.Warn("Iroh inference lease check failed", "link", key.id, "error", err)
		}
		if err != nil || !lease.matches(link, minion, lease.remote) {
			p.endLease(key, lease)
			slog.Info("Iroh inference lease ended", "link", key.id)
		}
	}
}

func (p *peerInference) close() {
	p.mu.Lock()
	p.closed = true
	for _, lease := range p.leases {
		lease.cancel()
	}
	clear(p.leases)
	p.mu.Unlock()
	if p.gateway != nil {
		p.gateway.Close()
	}
}
