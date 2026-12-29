package inference

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
)

// chatSeen is what a fake chat endpoint received.
type chatSeen struct {
	calls  int
	model  string
	stream bool
	extra  json.RawMessage // the request's "tools" field, to check passthrough
	opts   bool            // stream_options was present
}

// fakeChat serves /v1/chat/completions, answering with status (200 = a
// completion naming the endpoint model, or an SSE stream when asked).
func fakeChat(t *testing.T, status int, seen *chatSeen) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.calls++
		var req map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		_ = json.Unmarshal(req["model"], &seen.model)
		_ = json.Unmarshal(req["stream"], &seen.stream)
		seen.extra = req["tools"]
		_, seen.opts = req["stream_options"]
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"nope"}}`)
			return
		}
		if seen.stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object":  "chat.completion",
			"model":   seen.model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 1},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func chatBody(model string, stream bool) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": model, "stream": stream, "stream_options": map[string]any{"include_usage": true},
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}},
	})
	return b
}

func TestLocalChatStreamsAndForwardsTheRequest(t *testing.T) {
	seen := &chatSeen{}
	p := provider("qwen", fakeChat(t, http.StatusOK, seen).URL)
	p.EndpointModel = "qwen3-30b-q4"
	r := New(config.InferenceConfig{Chat: []config.ModelProvider{p}}, nil)

	reply, err := r.Chat(context.Background(), chatBody("qwen", true))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Stream == nil {
		t.Fatal("local streaming request returned no stream")
	}
	data, _ := io.ReadAll(reply.Stream)
	reply.Stream.Close()
	if !strings.Contains(string(data), "data: [DONE]") || seen.model != "qwen3-30b-q4" || !seen.stream || !seen.opts {
		t.Fatalf("stream = %q, seen = %+v", data, seen)
	}
	if !strings.Contains(string(seen.extra), `"name":"f"`) {
		t.Fatalf("tools not forwarded: %s", seen.extra)
	}

	reply, err = r.Chat(context.Background(), chatBody("qwen", false))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Stream != nil || !strings.Contains(string(reply.Body), `"content":"hi"`) || seen.stream || seen.opts {
		t.Fatalf("reply = %+v body %s, seen = %+v", reply, reply.Body, seen)
	}
	// An embedding model of the same name is a different model.
	if _, err := New(config.InferenceConfig{Embeddings: []config.ModelProvider{p}}, nil).Chat(context.Background(), chatBody("qwen", false)); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("chat on an embedding model: err = %v", err)
	}
}

func TestChatFailsOverOnlyOnProviderFaults(t *testing.T) {
	bad, broken, good := &chatSeen{}, &chatSeen{}, &chatSeen{}
	r := New(config.InferenceConfig{Chat: []config.ModelProvider{
		provider("m", fakeChat(t, http.StatusBadRequest, bad).URL),
		provider("m", fakeChat(t, http.StatusOK, good).URL),
	}}, nil)
	_, err := r.Chat(context.Background(), chatBody("m", false))
	var ee *EndpointError
	if !errors.As(err, &ee) || ee.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v, want the endpoint's 400", err)
	}
	if good.calls != 0 || !r.chat["m"][0].up() {
		t.Fatalf("a client error failed over (good calls %d) or marked the provider down", good.calls)
	}

	r = New(config.InferenceConfig{Chat: []config.ModelProvider{
		provider("m", fakeChat(t, http.StatusBadGateway, broken).URL),
		provider("m", fakeChat(t, http.StatusOK, good).URL),
	}}, nil)
	if _, err := r.Chat(context.Background(), chatBody("m", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Chat(context.Background(), chatBody("m", false)); err != nil {
		t.Fatal(err)
	}
	if broken.calls != 1 || good.calls != 2 {
		t.Fatalf("calls broken=%d good=%d; a failed provider should be skipped while down", broken.calls, good.calls)
	}
}

func TestChatRoutesToHostSharingTheChatModel(t *testing.T) {
	gpuSeen, privateSeen := &chatSeen{}, &chatSeen{}
	gpu := New(config.InferenceConfig{Chat: []config.ModelProvider{
		provider("qwen", fakeChat(t, http.StatusOK, gpuSeen).URL, "laptop-*"),
		provider("private", fakeChat(t, http.StatusOK, privateSeen).URL),
	}}, nil)
	// A host offering an embedding model with the same ID is not a chat host.
	embedCalls := 0
	embedHost := New(config.InferenceConfig{Embeddings: []config.ModelProvider{provider("qwen", fakeEndpoint(t, "qwen", &embedCalls).URL, "*")}}, nil)
	f := &fleet{
		self: "laptop-1",
		hosts: []federation.Host{
			{ID: "local", Local: true, Status: "connected"},
			{ID: "embed", Name: "embed", Depth: 1, Status: "connected"},
			{ID: "gpu", Name: "gpu", Depth: 2, Status: "connected"},
		},
		routers: map[string]*Router{"gpu": gpu, "embed": embedHost},
	}
	r := New(config.InferenceConfig{}, f)
	reply, err := r.Chat(context.Background(), chatBody("qwen", true))
	if err != nil {
		t.Fatal(err)
	}
	// Remote replies arrive complete even when the caller asked to stream.
	if reply.Stream != nil || !strings.Contains(string(reply.Body), `"content":"hi"`) || reply.Provider != "gpu/endpoint:"+strings.TrimPrefix(gpu.chat["qwen"][0].endpoint, "http://") {
		t.Fatalf("reply = %+v body %s", reply, reply.Body)
	}
	if gpuSeen.calls != 1 || gpuSeen.stream || gpuSeen.opts || embedCalls != 0 {
		t.Fatalf("gpu seen %+v, embed calls %d", gpuSeen, embedCalls)
	}
	var kinds []string
	for _, m := range r.Models(context.Background()) {
		kinds = append(kinds, m.HostID+"/"+m.Kind+"/"+m.ID)
	}
	if strings.Join(kinds, ",") != "embed/embedding/qwen,gpu/chat/qwen" {
		t.Fatalf("Models = %v", kinds)
	}
	// An unshared model is refused, never substituted.
	if _, err := r.Chat(context.Background(), chatBody("private", false)); !errors.Is(err, ErrModelUnavailable) || privateSeen.calls != 0 {
		t.Fatalf("err = %v, private calls %d", err, privateSeen.calls)
	}
}

func TestDecideRoutesToTheSharingHostWithoutChatFields(t *testing.T) {
	var got map[string]json.RawMessage
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"answers":{}}`)
	}))
	t.Cleanup(endpoint.Close)
	p := provider("elephant", endpoint.URL, "laptop-*")
	p.EndpointModel = "elephant-q5"
	gpu := New(config.InferenceConfig{Decisions: []config.ModelProvider{p}}, nil)
	f := &fleet{
		self:    "laptop-1",
		hosts:   []federation.Host{{ID: "gpu", Name: "gpu", Depth: 1, Status: "connected", Upstream: true}},
		routers: map[string]*Router{"gpu": gpu},
	}
	request := []byte(`{"model":"elephant","state":{"a":"b"},"questions":{"q":{"type":"noul"}}}`)
	reply, err := New(config.InferenceConfig{}, f).Decide(context.Background(), request)
	if err != nil || string(reply.Body) != `{"answers":{}}` || !strings.HasPrefix(reply.Provider, "gpu/endpoint:") {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	// Decision servers reject unknown fields, so nothing may be added.
	if len(got) != 3 || string(got["model"]) != `"elephant-q5"` || string(got["state"]) != `{"a":"b"}` {
		t.Fatalf("endpoint received %s", got)
	}
	// It is not a chat model, and a host it isn't shared with can't use it.
	if _, err := New(config.InferenceConfig{}, f).Chat(context.Background(), chatBody("elephant", false)); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("chat on a decision model: %v", err)
	}
	if _, _, err := gpu.ServeDecide(context.Background(), "desktop-2", request); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("unshared host: %v", err)
	}
	if _, err := gpu.Decide(context.Background(), []byte(`{"model":"elephant"}`)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("missing questions: %v", err)
	}
}

func TestDecideThroughAProxySendsHeadersAndReportsWhoServed(t *testing.T) {
	var got http.Header
	var body string
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("X-Turnstile-Served-By", "cluster")
		w.Header().Set("X-Turnstile-Served-Model", "elephant-1-q5")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(endpoint.Close)
	p := provider("elephant", endpoint.URL)
	p.APIKey = "key"
	p.Headers = map[string]string{"x-turnstile-upstream": "allow", "Prefer": "wait=10", "authorization": "Bearer wrong"}
	r := New(config.InferenceConfig{Decisions: []config.ModelProvider{p}}, nil)
	request := []byte(`{"model":"elephant","questions":{}}`)
	for _, c := range []struct{ body, model string }{
		{`{"answers":{}}`, "elephant-1-q5"},
		{`{"model":null,"answers":{}}`, "elephant-1-q5"},
		{`{"model":"baseten/elephant-1","answers":{}}`, "baseten/elephant-1"},
	} {
		body = c.body
		reply, err := r.Decide(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Model   string          `json:"model"`
			Answers json.RawMessage `json:"answers"`
		}
		if err := json.Unmarshal(reply.Body, &out); err != nil || out.Model != c.model || string(out.Answers) != `{}` {
			t.Errorf("%s: body = %s, %v", c.body, reply.Body, err)
		}
		if !strings.HasPrefix(reply.Provider, "endpoint:") || !strings.HasSuffix(reply.Provider, "/cluster") {
			t.Errorf("provider = %q", reply.Provider)
		}
	}
	if got.Get("X-Turnstile-Upstream") != "allow" || got.Get("Prefer") != "wait=10" || got.Get("Authorization") != "Bearer key" {
		t.Errorf("headers = %v", got)
	}
}

func TestChatRejectsMalformedRequests(t *testing.T) {
	r := New(config.InferenceConfig{}, nil)
	for name, body := range map[string]string{
		"not an object":   `[]`,
		"missing model":   `{"messages":[]}`,
		"no messages":     `{"model":"m"}`,
		"stream not bool": `{"model":"m","messages":[],"stream":"yes"}`,
	} {
		if _, err := r.Chat(context.Background(), []byte(body)); err == nil || errors.Is(err, ErrModelUnavailable) {
			t.Errorf("%s: err = %v, want a request error", name, err)
		}
	}
}
