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
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/modelcall"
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

// ErrInvalidRequest wraps errors in a request itself, such as a missing
// model or an oversized batch. No provider is tried.
var ErrInvalidRequest = errors.New("inference: invalid request")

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

// Router serves embedding, chat and decision requests from local providers or
// federated hosts.
type Router struct {
	// Calls, when set before the first request, records every model call.
	Calls *modelcall.Recorder

	local     map[string][]*upstream // configured embedding endpoints per model, in config order
	builtin   map[string]*upstream   // this host's last-resort embedding providers
	order     []string               // embedding models with a configured endpoint, first declaration order
	builtins  []string
	chat      map[string][]*upstream // configured chat endpoints per model, in config order
	chatOrder []string
	decisions map[string][]*upstream // configured decision endpoints per model, in config order
	decOrder  []string
	fleet     Fleet

	mu    sync.Mutex
	cache map[string]discovery
}

type discovery struct {
	models  []Model
	fetched time.Time
	ttl     time.Duration
}

// New builds a router over cfg's providers and builtins. fleet may be nil on
// a daemon without federation.
func New(cfg config.InferenceConfig, fleet Fleet, builtins ...*Builtin) *Router {
	r := &Router{local: map[string][]*upstream{}, builtin: map[string]*upstream{}, chat: map[string][]*upstream{}, decisions: map[string][]*upstream{}, fleet: fleet, cache: map[string]discovery{}}
	for _, p := range cfg.Embeddings {
		if len(r.local[p.Model]) == 0 {
			r.order = append(r.order, p.Model)
		}
		r.local[p.Model] = append(r.local[p.Model], newUpstream(p, KindEmbedding))
		slog.Info("inference embedding provider configured", "model", p.Model, "endpoint", p.Endpoint, "shared_with", p.ShareWith)
	}
	for _, p := range cfg.Chat {
		if len(r.chat[p.Model]) == 0 {
			r.chatOrder = append(r.chatOrder, p.Model)
		}
		r.chat[p.Model] = append(r.chat[p.Model], newUpstream(p, KindChat))
		slog.Info("inference chat provider configured", "model", p.Model, "endpoint", p.Endpoint, "shared_with", p.ShareWith)
	}
	for _, p := range cfg.Decisions {
		if len(r.decisions[p.Model]) == 0 {
			r.decOrder = append(r.decOrder, p.Model)
		}
		r.decisions[p.Model] = append(r.decisions[p.Model], newUpstream(p, KindDecision))
		slog.Info("inference decision provider configured", "model", p.Model, "endpoint", p.Endpoint, "shared_with", p.ShareWith)
	}
	for _, b := range builtins {
		r.builtin[b.e.model] = b.e
		r.builtins = append(r.builtins, b.e.model)
		slog.Info("inference builtin embedding provider registered", "model", b.e.model, "provider", b.e.tag)
	}
	return r
}

// Embed returns one vector per text from model and the provider that computed
// them. It tries this host's configured endpoints, then the nearest hosts
// sharing the model, then this host's builtin provider.
func (r *Router) Embed(ctx context.Context, model string, texts []string) ([][]float32, string, error) {
	if err := checkBatch(model, texts); err != nil {
		return nil, "", err
	}
	ctx = modelcall.WithRequest(ctx)
	var lastErr error
	for _, e := range r.local[model] {
		if !e.up() {
			continue
		}
		vectors, err := e.embed(ctx, r.Calls, texts)
		if err == nil {
			return vectors, e.tag, nil
		}
		if ctx.Err() != nil {
			return nil, "", err
		}
		e.markDown()
		lastErr = err
	}
	for _, host := range r.hostsServing(ctx, KindEmbedding, model) {
		vectors, provider, err := r.embedRemote(ctx, host, model, texts)
		if err == nil {
			return vectors, provider, nil
		}
		if ctx.Err() != nil {
			return nil, "", err
		}
		lastErr = err
	}
	if e := r.builtin[model]; e != nil {
		vectors, err := e.embed(ctx, r.Calls, texts)
		if err == nil {
			return vectors, e.tag, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return nil, "", fmt.Errorf("%w: %s", ErrModelUnavailable, model)
	}
	return nil, "", lastErr
}

// Models lists the models this host can use: its own, then those other hosts
// share with it.
func (r *Router) Models(ctx context.Context) []Model {
	out := r.ownModels()
	hosts := r.connectedHosts()
	shared := r.discoverAll(ctx, hosts)
	for i, h := range hosts {
		for _, m := range shared[i] {
			m.HostID = h.ID
			out = append(out, m)
		}
	}
	return out
}

func (r *Router) ownModels() []Model {
	out := []Model{}
	for _, id := range r.order {
		out = append(out, Model{Kind: KindEmbedding, ID: id})
	}
	for _, id := range r.builtins {
		if len(r.local[id]) == 0 {
			out = append(out, Model{Kind: KindEmbedding, ID: id})
		}
	}
	for _, id := range r.chatOrder {
		out = append(out, Model{Kind: KindChat, ID: id})
	}
	for _, id := range r.decOrder {
		out = append(out, Model{Kind: KindDecision, ID: id})
	}
	return out
}

// configured lists this host's configured endpoints for a kind of model.
func (r *Router) configured(kind, model string) []*upstream {
	switch kind {
	case KindChat:
		return r.chat[model]
	case KindDecision:
		return r.decisions[model]
	}
	return r.local[model]
}

// SharedModels lists the models this host serves to origin, a requesting
// host's stable ID; empty origin is this host's own user.
func (r *Router) SharedModels(origin string) []Model {
	out := []Model{}
	for _, m := range r.ownModels() {
		if len(r.servers(m.Kind, m.ID, origin)) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// servers lists this host's own providers of a kind of model that origin may
// use, in the order they are tried. Builtin providers serve only this host's
// user.
func (r *Router) servers(kind, model, origin string) []*upstream {
	out := []*upstream{}
	for _, e := range r.configured(kind, model) {
		if r.mayUse(e, origin) {
			out = append(out, e)
		}
	}
	if e := r.builtin[model]; e != nil && kind == KindEmbedding && origin == "" {
		out = append(out, e)
	}
	return out
}

// ServeEmbed answers another host's (or the local user's) embedding request
// from this host's own providers only; it never relays onward. It returns the
// vectors and the provider that computed them.
func (r *Router) ServeEmbed(ctx context.Context, origin, model string, texts []string) ([][]float32, string, error) {
	if err := checkBatch(model, texts); err != nil {
		return nil, "", err
	}
	servers := r.servers(KindEmbedding, model, origin)
	if len(servers) == 0 {
		if len(r.local[model]) > 0 {
			slog.Warn("inference request refused: model not shared with host", "origin", origin, "model", model)
		}
		return nil, "", fmt.Errorf("%w: %s is not served to this host here", ErrModelUnavailable, model)
	}
	slog.Info("serving inference request", "origin", origin, "model", model, "texts", len(texts))
	var lastErr error
	for _, e := range servers {
		if !e.up() {
			continue
		}
		vectors, err := e.embed(ctx, r.Calls, texts)
		if err == nil {
			return vectors, e.tag, nil
		}
		if ctx.Err() != nil {
			return nil, "", err
		}
		e.markDown()
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: %s: every provider recently failed", ErrModelUnavailable, model)
	}
	return nil, "", lastErr
}

func (r *Router) mayUse(e *upstream, origin string) bool {
	if origin == "" {
		return true
	}
	for _, pattern := range e.shareWith {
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
		return fmt.Errorf("%w: model is required", ErrInvalidRequest)
	}
	if len(texts) == 0 {
		return fmt.Errorf("%w: no input texts", ErrInvalidRequest)
	}
	if len(texts) > MaxBatchTexts {
		return fmt.Errorf("%w: %d texts exceeds the batch limit of %d", ErrInvalidRequest, len(texts), MaxBatchTexts)
	}
	size := 0
	for _, t := range texts {
		size += len(t)
	}
	if size > MaxBatchBytes {
		return fmt.Errorf("%w: %d bytes of input exceeds the batch limit of %d", ErrInvalidRequest, size, MaxBatchBytes)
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

// hostsServing lists connected hosts sharing a kind of model with this one,
// nearest first.
func (r *Router) hostsServing(ctx context.Context, kind, model string) []federation.Host {
	hosts := r.connectedHosts()
	out := []federation.Host{}
	for i, models := range r.discoverAll(ctx, hosts) {
		if slices.ContainsFunc(models, func(m Model) bool { return m.Kind == kind && m.ID == model }) {
			out = append(out, hosts[i])
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth < out[j].Depth
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// discoverAll returns the models each host shares with this one, asking all of
// them at once so one slow host delays the answer only by its own timeout.
func (r *Router) discoverAll(ctx context.Context, hosts []federation.Host) [][]Model {
	out := make([][]Model, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = r.discover(ctx, h.ID)
		}()
	}
	wg.Wait()
	return out
}

// discover returns the models hostID shares with this host, from a
// short-lived cache.
func (r *Router) discover(ctx context.Context, hostID string) []Model {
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
			if (m.Kind == KindEmbedding || m.Kind == KindChat || m.Kind == KindDecision) && m.ID != "" {
				entry.models = append(entry.models, Model{Kind: m.Kind, ID: m.ID})
			}
		}
		slog.Debug("inference models discovered", "host_id", hostID, "models", entry.models)
	}
	r.mu.Lock()
	r.cache[hostID] = entry
	r.mu.Unlock()
	return entry.models
}

func (r *Router) embedRemote(ctx context.Context, host federation.Host, model string, texts []string) (vectors [][]float32, provider string, err error) {
	feature, requestID := modelcall.Forwarded(ctx)
	payload, err := json.Marshal(map[string]any{"t": "inference_embed", "model": model, "texts": texts, "feature": feature, "requestId": requestID})
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	started := time.Now()
	call := r.Calls.Begin(ctx, modelcall.Target{Kind: KindEmbedding, Model: model, Provider: host.Name, ServedOn: host.ID})
	defer func() { call.Done(modelcall.Reply{}, err) }()
	raw, err := r.fleet.Call(ctx, host.ID, payload)
	if err != nil {
		slog.Warn("remote inference failed", "host_id", host.ID, "host_name", host.Name, "model", model, "texts", len(texts), "error", err)
		r.forget(host.ID)
		return nil, "", fmt.Errorf("inference on %s: %w", host.Name, err)
	}
	var response struct {
		Error    string   `json:"error"`
		Vectors  []string `json:"vectors"`
		Provider string   `json:"provider"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, "", fmt.Errorf("inference on %s: invalid response: %w", host.Name, err)
	}
	if response.Error != "" {
		slog.Warn("remote inference refused", "host_id", host.ID, "model", model, "error", response.Error)
		r.forget(host.ID)
		return nil, "", fmt.Errorf("inference on %s: %s", host.Name, response.Error)
	}
	if len(response.Vectors) != len(texts) {
		return nil, "", fmt.Errorf("inference on %s: got %d vectors for %d texts", host.Name, len(response.Vectors), len(texts))
	}
	vectors = make([][]float32, len(response.Vectors))
	for i, encoded := range response.Vectors {
		if vectors[i], err = DecodeVector(encoded); err != nil {
			return nil, "", fmt.Errorf("inference on %s: vector %d: %w", host.Name, i, err)
		}
	}
	slog.Info("remote inference completed", "host_id", host.ID, "model", model, "texts", len(texts), "duration_ms", time.Since(started).Milliseconds())
	provider = host.Name
	if response.Provider != "" {
		provider += "/" + response.Provider
	}
	call.Served(provider)
	return vectors, provider, nil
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
