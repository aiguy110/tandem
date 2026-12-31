package inference

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/modelcall"
)

// fakeEndpoint serves /v1/embeddings: each text's vector is [len(text), i],
// returned in reverse order to exercise index handling.
func fakeEndpoint(t *testing.T, wantModel string, calls *int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("Authorization = %q", got)
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.Model != wantModel {
			t.Errorf("endpoint model = %q, want %q", req.Model, wantModel)
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := []item{}
		for i := len(req.Input) - 1; i >= 0; i-- {
			data = append(data, item{Index: i, Embedding: []float32{float32(len(req.Input[i])), float32(i)}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	return server
}

// fleet routes Call to other in-process routers as if over federation, with
// the caller's stable ID as the origin.
type fleet struct {
	self      string
	hosts     []federation.Host
	routers   map[string]*Router
	ancestors map[string]bool
	mu        sync.Mutex
	calls     map[string]int
}

func (f *fleet) Hosts() []federation.Host  { return f.hosts }
func (f *fleet) IsAncestor(id string) bool { return f.ancestors[id] }
func (f *fleet) Call(ctx context.Context, hostID string, payload json.RawMessage) (json.RawMessage, error) {
	r := f.routers[hostID]
	if r == nil {
		return nil, errors.New("offline")
	}
	var m struct {
		T       string          `json:"t"`
		Model   string          `json:"model"`
		Texts   []string        `json:"texts"`
		Request json.RawMessage `json:"request"`

		TimeoutMS int64  `json:"timeoutMs"`
		Feature   string `json:"feature"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[hostID+"/"+m.T]++
	f.mu.Unlock()
	ctx = modelcall.ForHost(context.Background(), f.self, m.Feature, m.RequestID) // nothing else crosses hosts
	if m.T == "list_inference_models" {
		return json.Marshal(map[string]any{"models": r.SharedModels(f.self)})
	}
	if m.T == "inference_chat" || m.T == "inference_decide" {
		serve := r.ServeChat
		if m.T == "inference_decide" {
			serve = r.ServeDecide
			if m.TimeoutMS <= 0 || m.TimeoutMS > ChatRemoteTimeout.Milliseconds() {
				return nil, errors.New("the requester's deadline was not passed on")
			}
		}
		response, provider, err := serve(ctx, f.self, m.Request)
		var ee *EndpointError
		if errors.As(err, &ee) {
			return json.Marshal(map[string]any{"error": err.Error(), "status": ee.Status, "errorBody": string(ee.Body)})
		}
		if err != nil {
			return json.Marshal(map[string]any{"error": err.Error()})
		}
		return json.Marshal(map[string]any{"response": response, "provider": provider})
	}
	vectors, provider, err := r.ServeEmbed(ctx, f.self, m.Model, m.Texts)
	if err != nil {
		return json.Marshal(map[string]any{"error": err.Error()})
	}
	encoded := []string{}
	for _, v := range vectors {
		encoded = append(encoded, EncodeVector(v))
	}
	return json.Marshal(map[string]any{"vectors": encoded, "provider": provider})
}

func provider(model, endpoint string, share ...string) config.ModelProvider {
	return config.ModelProvider{Model: model, Endpoint: endpoint, APIKey: "key", ShareWith: share}
}

func TestLocalEmbedOrdersVectorsAndUsesEndpointModel(t *testing.T) {
	calls := 0
	server := fakeEndpoint(t, "gemma-q8", &calls)
	p := provider("embeddinggemma-300m", server.URL)
	p.EndpointModel = "gemma-q8"
	r := New(config.InferenceConfig{Embeddings: []config.ModelProvider{p}}, nil)
	vectors, _, err := r.Embed(context.Background(), "embeddinggemma-300m", []string{"a", "bbb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 2 || vectors[0][0] != 1 || vectors[1][0] != 3 || vectors[1][1] != 1 {
		t.Fatalf("vectors = %v", vectors)
	}
}

func TestEmbedRoutesToNearestHostSharingTheExactModel(t *testing.T) {
	nearCalls, farCalls := 0, 0
	near := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("gemma", fakeEndpoint(t, "gemma", &nearCalls).URL, "laptop-*")}}, nil)
	far := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("gemma", fakeEndpoint(t, "gemma", &farCalls).URL, "*")}}, nil)
	otherCalls := 0
	other := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("other-model", fakeEndpoint(t, "other-model", &otherCalls).URL, "*")}}, nil)
	f := &fleet{
		self: "laptop-1",
		hosts: []federation.Host{
			{ID: "local", Local: true, Status: "connected"},
			{ID: "far", Name: "far", Depth: 2, Status: "connected"},
			{ID: "near", Name: "near", Depth: 1, Status: "connected"},
			{ID: "other", Name: "other", Depth: 1, Status: "connected"},
		},
		routers: map[string]*Router{"near": near, "far": far, "other": other},
	}
	r := New(config.InferenceConfig{}, f)
	vectors, _, err := r.Embed(context.Background(), "gemma", []string{"hello"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 1 || vectors[0][0] != 5 {
		t.Fatalf("vectors = %v", vectors)
	}
	if nearCalls != 1 || farCalls != 0 || otherCalls != 0 {
		t.Fatalf("endpoint calls near=%d far=%d other=%d", nearCalls, farCalls, otherCalls)
	}
	// Discovery is cached across requests.
	if _, _, err := r.Embed(context.Background(), "gemma", []string{"again"}); err != nil {
		t.Fatal(err)
	}
	if got := f.calls["near/list_inference_models"]; got != 1 {
		t.Fatalf("near discovered %d times, want 1", got)
	}
	// A model nobody serves is never substituted.
	if _, _, err := r.Embed(context.Background(), "gemma-v2", []string{"x"}); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("err = %v, want ErrModelUnavailable", err)
	}
}

func TestServeEmbedHonorsShareWith(t *testing.T) {
	calls := 0
	url := fakeEndpoint(t, "gemma", &calls).URL
	f := &fleet{ancestors: map[string]bool{"root-1": true}}
	r := New(config.InferenceConfig{Embeddings: []config.ModelProvider{
		provider("gemma", url, federation.AncestorsSubject, "laptop-*"),
		provider("private", fakeEndpoint(t, "private", &calls).URL),
	}}, f)
	for _, tc := range []struct {
		origin, model string
		ok            bool
	}{
		{"", "gemma", true},
		{"", "private", true},
		{"root-1", "gemma", true},
		{"laptop-7", "gemma", true},
		{"desktop-2", "gemma", false},
		{"laptop-7", "private", false},
		{"laptop-7", "missing", false},
	} {
		_, _, err := r.ServeEmbed(context.Background(), tc.origin, tc.model, []string{"x"})
		if (err == nil) != tc.ok {
			t.Errorf("ServeEmbed(%q, %q) err = %v, want ok=%v", tc.origin, tc.model, err, tc.ok)
		}
	}
	if got := r.SharedModels("desktop-2"); len(got) != 0 {
		t.Errorf("SharedModels(desktop-2) = %v, want none", got)
	}
	if got := r.SharedModels("laptop-7"); len(got) != 1 || got[0].ID != "gemma" {
		t.Errorf("SharedModels(laptop-7) = %v", got)
	}
}

func TestEmbedRejectsOversizedBatches(t *testing.T) {
	r := New(config.InferenceConfig{}, nil)
	if _, _, err := r.Embed(context.Background(), "m", make([]string, MaxBatchTexts+1)); err == nil || !strings.Contains(err.Error(), "batch limit") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := r.Embed(context.Background(), "m", []string{strings.Repeat("x", MaxBatchBytes+1)}); err == nil || !strings.Contains(err.Error(), "batch limit") {
		t.Fatalf("err = %v", err)
	}
}

func TestVectorWireRoundTrip(t *testing.T) {
	in := []float32{0, -1.5, 3.25e-7, 42}
	out, err := DecodeVector(EncodeVector(in))
	if err != nil {
		t.Fatal(err)
	}
	for i := range in {
		if in[i] != out[i] {
			t.Fatalf("round trip = %v, want %v", out, in)
		}
	}
}

func TestEmbedFallsBackFromDownEndpointToHostsToBuiltin(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gpu busy", http.StatusServiceUnavailable)
	}))
	t.Cleanup(dead.Close)
	remoteCalls, builtinCalls := 0, 0
	remote := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("gemma", fakeEndpoint(t, "gemma", &remoteCalls).URL, "*")}}, nil)
	builtinEndpoint := newUpstream(provider("gemma", fakeEndpoint(t, "gemma", &builtinCalls).URL), KindEmbedding)
	builtinEndpoint.tag = "cpu"
	f := &fleet{
		self:    "laptop-1",
		hosts:   []federation.Host{{ID: "gpu", Name: "gpu", Depth: 1, Status: "connected"}},
		routers: map[string]*Router{"gpu": remote},
	}
	r := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("gemma", dead.URL)}}, f,
		&Builtin{e: builtinEndpoint, close: func() {}})

	_, used, err := r.Embed(context.Background(), "gemma", []string{"a"})
	if err != nil || used != "gpu/endpoint:"+strings.TrimPrefix(remoteURL(remote), "http://") {
		t.Fatalf("first embed used %q, err %v", used, err)
	}
	// The failed endpoint is skipped while marked down.
	if r.local["gemma"][0].up() {
		t.Fatal("failing endpoint not marked down")
	}

	// With the host gone, the builtin answers last.
	f.routers = map[string]*Router{}
	f.hosts = nil
	_, used, err = r.Embed(context.Background(), "gemma", []string{"b"})
	if err != nil || used != "cpu" || builtinCalls != 1 {
		t.Fatalf("second embed used %q, builtin calls %d, err %v", used, builtinCalls, err)
	}

	// The builtin serves only this host's own user, never other hosts.
	for _, m := range r.SharedModels("laptop-2") {
		t.Fatalf("builtin shared with another host: %+v", m)
	}
	if _, _, err := r.ServeEmbed(context.Background(), "laptop-2", "gemma", []string{"c"}); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("remote ServeEmbed err = %v, want ErrModelUnavailable", err)
	}
}

func remoteURL(r *Router) string { return r.local["gemma"][0].endpoint }

func TestProvidersListsTheOrderARequestTries(t *testing.T) {
	share := func() *Router {
		return New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("gemma", "http://gpu/v1/embeddings", "*")}}, nil)
	}
	f := &fleet{self: "laptop", hosts: []federation.Host{
		{ID: "local", Local: true, Status: "connected"},
		{ID: "far", Name: "Far", Depth: 2, Status: "connected"},
		{ID: "near", Name: "Near", Depth: 1, Status: "connected"},
		{ID: "gone", Name: "Gone", Depth: 1, Status: "connected"},
	}, routers: map[string]*Router{"near": share(), "far": share()}}
	first := provider("gemma", "https://user:pw@one.example/secret/path?key=q")
	first.EndpointModel = "gemma-q8"
	builtin := &Builtin{e: &upstream{model: "gemma", tag: "cpu"}}
	r := New(config.InferenceConfig{Embeddings: []config.ModelProvider{first, provider("gemma", "http://two:8080/v1/embeddings")}}, f, builtin)
	r.local["gemma"][1].markDown()
	want := []Provider{
		{Kind: ProviderEndpoint, Name: "https://one.example", Model: "gemma-q8"},
		{Kind: ProviderEndpoint, Name: "http://two:8080", Model: "gemma", Down: true},
		{Kind: ProviderHost, Name: "Near", HostID: "near", Model: "gemma"},
		{Kind: ProviderHost, Name: "Far", HostID: "far", Model: "gemma"},
		{Kind: ProviderBuiltin, Name: "cpu", Model: "gemma"},
	}
	if got := r.Providers(context.Background(), KindEmbedding, "gemma"); !reflect.DeepEqual(got, want) {
		t.Fatalf("Providers = %+v\nwant %+v", got, want)
	}
	if got := r.Providers(context.Background(), KindDecision, "gemma"); len(got) != 0 {
		t.Fatalf("an embedding model is listed for decisions: %+v", got)
	}
}
