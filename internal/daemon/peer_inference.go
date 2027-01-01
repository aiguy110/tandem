package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/store"
)

const peerInferencePrefix = "/peer-inference/"

var errInferenceLink = errors.New("inactive inference host link")

type inferenceLease struct {
	ctx      context.Context
	cancel   context.CancelFunc
	endpoint string
	client   http.Handler
}

type peerInference struct {
	db      *store.Store
	gateway *peerinference.Gateway
	home    http.Handler
	grants  map[string]peerinference.GatewayClient

	mu     sync.Mutex
	leases map[string]inferenceLease
	closed bool
}

func (d *server) openPeerInference() *peerInference {
	p := &peerInference{db: d.db, leases: make(map[string]inferenceLease)}
	if models := d.cfg.Inference.PeerModels; len(models) > 0 {
		p.grants = make(map[string]peerinference.GatewayClient, len(models))
		identities := make(map[string]string, len(models))
		for link, allowed := range models {
			p.grants[link] = peerinference.GatewayClient{Token: rand.Text(), Models: allowed}
			identities[peerinference.UsageIdentity(link)] = link
		}
		p.gateway = peerinference.NewGateway(peerinference.GatewayOptions{
			Directory: filepath.Join(d.cfg.Home, "peer-inference"), Command: d.cfg.Inference.OmpCommand,
			WrapBroker: usageBroker(d.db, identities),
		})
		p.home = peerinference.HomeHandler(p.scope)
	}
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

func (p *peerInference) scope(r *http.Request) (peerinference.Scope, error) {
	id := r.Header.Get(peerinference.LinkHeader)
	grant := p.grants[id] // serveHome has checked both the grant and the authenticated peer.
	target, err := p.gateway.Configure(r.Context(), p.grants)
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("Iroh inference gateway unavailable", "link", id, "error", err)
		}
		return peerinference.Scope{}, err
	}
	return peerinference.Scope{Target: target, Token: grant.Token, LinkID: id}, nil
}

func (p *peerInference) serveHome(w http.ResponseWriter, r *http.Request, endpoint string) {
	id := r.Header.Get(peerinference.LinkHeader)
	if _, ok := p.grants[id]; !ok || endpoint == "" {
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

func (p *peerInference) lease(id, endpoint string, client func() http.Handler) (inferenceLease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return inferenceLease{}, errInferenceLink
	}
	link, err := p.db.HostLink(id)
	if err != nil {
		return inferenceLease{}, err
	}
	if link == nil || link.State != store.PeerLinkActive || (endpoint != "" && endpoint != link.EndpointID) {
		return inferenceLease{}, errInferenceLink
	}
	lease, ok := p.leases[id]
	if lease.endpoint != link.EndpointID {
		if ok {
			lease.cancel()
		}
		ctx, cancel := context.WithCancel(context.Background())
		lease = inferenceLease{ctx: ctx, cancel: cancel, endpoint: link.EndpointID}
	}
	if client != nil && lease.client == nil {
		lease.client = client()
	}
	p.leases[id] = lease
	return lease, nil
}

func serveWithLease(w http.ResponseWriter, r *http.Request, lease inferenceLease, next http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(lease.ctx, cancel)
	defer stop()
	defer cancel()
	if lease.ctx.Err() != nil {
		refuseInference(w, "", errInferenceLink)
		return
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (p *peerInference) linksChanged() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, lease := range p.leases {
		link, err := p.db.HostLink(id)
		if err != nil {
			slog.Warn("Iroh inference lease check failed", "link", id, "error", err)
		}
		if err != nil || link == nil || link.State != store.PeerLinkActive || link.EndpointID != lease.endpoint {
			lease.cancel()
			delete(p.leases, id)
			slog.Info("Iroh inference lease ended", "link", id)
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
