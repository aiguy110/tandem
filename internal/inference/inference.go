// Package inference routes model requests to whichever federated host serves
// the model: a local endpoint when this host has one, otherwise the nearest
// host that shares the exact model with this one (docs/inference.md).
package inference

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path"
	"sort"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
)

const (
	// KindEmbedding is an embeddings model.
	KindEmbedding = "embedding"

	// MaxBatchTexts and MaxBatchBytes bound one embedding request, local or
	// remote, so a batch fits comfortably in a federation command.
	MaxBatchTexts = 256
	MaxBatchBytes = 4 << 20

	remoteTimeout    = 2 * time.Minute
	discoveryTimeout = 10 * time.Second
	discoveryTTL     = time.Minute
	// failedDiscoveryTTL keeps an unreachable host from being asked on every
	// request while still noticing soon when it comes back.
	failedDiscoveryTTL = 15 * time.Second
)

// ErrModelUnavailable means neither this host nor any reachable host that
// shares it with this one serves the model.
var ErrModelUnavailable = errors.New("inference: model unavailable")

// Model is one model a host serves. HostID is the fleet address of the host
// serving it; empty means this host.
type Model struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	HostID string `json:"hostId,omitempty"`
}

// Fleet is the federation surface the router needs.
type Fleet interface {
	Hosts() []federation.Host
	Call(ctx context.Context, hostID string, payload json.RawMessage) (json.RawMessage, error)
	IsAncestor(hostID string) bool
}

// Router serves embedding requests from local providers or federated hosts.
type Router struct {
	local map[string]*embedder
	order []string
	fleet Fleet

	mu    sync.Mutex
	cache map[string]discovery
}

type discovery struct {
	models  []string
	fetched time.Time
	ttl     time.Duration
}

// New builds a router over cfg's providers. fleet may be nil on a daemon
// without federation.
func New(cfg config.InferenceConfig, fleet Fleet) *Router {
	r := &Router{local: map[string]*embedder{}, fleet: fleet, cache: map[string]discovery{}}
	for _, p := range cfg.Embeddings {
		r.local[p.Model] = newEmbedder(p)
		r.order = append(r.order, p.Model)
		slog.Info("inference embedding provider configured", "model", p.Model, "endpoint", p.Endpoint, "shared_with", p.ShareWith)
	}
	return r
}

// Embed returns one vector per text from model, computed here when this host
// serves model and otherwise by the nearest host sharing it.
func (r *Router) Embed(ctx context.Context, model string, texts []string) ([][]float32, error) {
	if err := checkBatch(model, texts); err != nil {
		return nil, err
	}
	if e := r.local[model]; e != nil {
		return e.embed(ctx, texts)
	}
	candidates := r.hostsServing(ctx, model)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrModelUnavailable, model)
	}
	var lastErr error
	for _, host := range candidates {
		vectors, err := r.embedRemote(ctx, host, model, texts)
		if err == nil {
			return vectors, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// Models lists the models this host can use: its own, then those other hosts
// share with it.
func (r *Router) Models(ctx context.Context) []Model {
	out := make([]Model, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, Model{Kind: KindEmbedding, ID: id})
	}
	for _, h := range r.connectedHosts() {
		for _, id := range r.discover(ctx, h.ID) {
			out = append(out, Model{Kind: KindEmbedding, ID: id, HostID: h.ID})
		}
	}
	return out
}

// SharedModels lists the models this host serves to origin, a requesting
// host's stable ID; empty origin is this host's own user.
func (r *Router) SharedModels(origin string) []Model {
	out := []Model{}
	for _, id := range r.order {
		if r.mayUse(r.local[id], origin) {
			out = append(out, Model{Kind: KindEmbedding, ID: id})
		}
	}
	return out
}

// ServeEmbed answers another host's (or the local user's) embedding request
// from this host's own providers only; it never relays onward.
func (r *Router) ServeEmbed(ctx context.Context, origin, model string, texts []string) ([][]float32, error) {
	if err := checkBatch(model, texts); err != nil {
		return nil, err
	}
	e := r.local[model]
	if e == nil || !r.mayUse(e, origin) {
		if e != nil {
			slog.Warn("inference request refused: model not shared with host", "origin", origin, "model", model)
		}
		return nil, fmt.Errorf("%w: %s is not served to this host here", ErrModelUnavailable, model)
	}
	slog.Info("serving inference request", "origin", origin, "model", model, "texts", len(texts))
	return e.embed(ctx, texts)
}

func (r *Router) mayUse(e *embedder, origin string) bool {
	if e == nil {
		return false
	}
	if origin == "" {
		return true
	}
	for _, pattern := range e.provider.ShareWith {
		switch pattern {
		case "*":
			return true
		case federation.AncestorsSubject:
			if r.fleet != nil && r.fleet.IsAncestor(origin) {
				return true
			}
		default:
			if ok, err := path.Match(pattern, origin); err == nil && ok {
				return true
			}
		}
	}
	return false
}

func checkBatch(model string, texts []string) error {
	if model == "" {
		return errors.New("inference: model is required")
	}
	if len(texts) == 0 {
		return errors.New("inference: no input texts")
	}
	if len(texts) > MaxBatchTexts {
		return fmt.Errorf("inference: %d texts exceeds the batch limit of %d", len(texts), MaxBatchTexts)
	}
	size := 0
	for _, t := range texts {
		size += len(t)
	}
	if size > MaxBatchBytes {
		return fmt.Errorf("inference: %d bytes of input exceeds the batch limit of %d", size, MaxBatchBytes)
	}
	return nil
}

func (r *Router) connectedHosts() []federation.Host {
	if r.fleet == nil {
		return nil
	}
	out := []federation.Host{}
	for _, h := range r.fleet.Hosts() {
		if !h.Local && h.Status == "connected" {
			out = append(out, h)
		}
	}
	return out
}

// hostsServing lists connected hosts sharing model with this one, nearest
// first.
func (r *Router) hostsServing(ctx context.Context, model string) []federation.Host {
	hosts := r.connectedHosts()
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := []federation.Host{}
	for _, h := range hosts {
		wg.Add(1)
		go func(h federation.Host) {
			defer wg.Done()
			for _, id := range r.discover(ctx, h.ID) {
				if id == model {
					mu.Lock()
					out = append(out, h)
					mu.Unlock()
					return
				}
			}
		}(h)
	}
	wg.Wait()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth < out[j].Depth
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// discover returns the embedding models hostID shares with this host, from
// a short-lived cache.
func (r *Router) discover(ctx context.Context, hostID string) []string {
	r.mu.Lock()
	cached, ok := r.cache[hostID]
	r.mu.Unlock()
	if ok && time.Since(cached.fetched) < cached.ttl {
		return cached.models
	}
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	entry := discovery{fetched: time.Now(), ttl: discoveryTTL}
	raw, err := r.fleet.Call(ctx, hostID, json.RawMessage(`{"t":"list_inference_models"}`))
	var response struct {
		Error  string  `json:"error"`
		Models []Model `json:"models"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &response)
	}
	if err == nil && response.Error != "" {
		err = errors.New(response.Error)
	}
	if err != nil {
		// An older host answers with an unknown-command error; either way it
		// serves nothing to us for now.
		slog.Debug("inference model discovery failed", "host_id", hostID, "error", err)
		entry.ttl = failedDiscoveryTTL
	} else {
		for _, m := range response.Models {
			if m.Kind == KindEmbedding && m.ID != "" {
				entry.models = append(entry.models, m.ID)
			}
		}
		slog.Debug("inference models discovered", "host_id", hostID, "models", entry.models)
	}
	r.mu.Lock()
	r.cache[hostID] = entry
	r.mu.Unlock()
	return entry.models
}

func (r *Router) embedRemote(ctx context.Context, host federation.Host, model string, texts []string) ([][]float32, error) {
	payload, err := json.Marshal(map[string]any{"t": "inference_embed", "model": model, "texts": texts})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	started := time.Now()
	raw, err := r.fleet.Call(ctx, host.ID, payload)
	if err != nil {
		slog.Warn("remote inference failed", "host_id", host.ID, "host_name", host.Name, "model", model, "texts", len(texts), "error", err)
		r.forget(host.ID)
		return nil, fmt.Errorf("inference on %s: %w", host.Name, err)
	}
	var response struct {
		Error   string   `json:"error"`
		Vectors []string `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("inference on %s: invalid response: %w", host.Name, err)
	}
	if response.Error != "" {
		slog.Warn("remote inference refused", "host_id", host.ID, "model", model, "error", response.Error)
		r.forget(host.ID)
		return nil, fmt.Errorf("inference on %s: %s", host.Name, response.Error)
	}
	if len(response.Vectors) != len(texts) {
		return nil, fmt.Errorf("inference on %s: got %d vectors for %d texts", host.Name, len(response.Vectors), len(texts))
	}
	vectors := make([][]float32, len(response.Vectors))
	for i, encoded := range response.Vectors {
		if vectors[i], err = DecodeVector(encoded); err != nil {
			return nil, fmt.Errorf("inference on %s: vector %d: %w", host.Name, i, err)
		}
	}
	slog.Info("remote inference completed", "host_id", host.ID, "model", model, "texts", len(texts), "duration_ms", time.Since(started).Milliseconds())
	return vectors, nil
}

func (r *Router) forget(hostID string) {
	r.mu.Lock()
	delete(r.cache, hostID)
	r.mu.Unlock()
}

// EncodeVector is a vector's wire form: base64 of little-endian float32s.
func EncodeVector(v []float32) string {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// DecodeVector reverses EncodeVector.
func DecodeVector(s string) ([]float32, error) {
	buf, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(buf) == 0 || len(buf)%4 != 0 {
		return nil, fmt.Errorf("invalid vector length %d bytes", len(buf))
	}
	v := make([]float32, len(buf)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[4*i:]))
	}
	return v, nil
}
