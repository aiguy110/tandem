package inference

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
)

func serveV1(t *testing.T, h *HTTP, method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestKeysScopeAccessToOpenSessionsActiveRunsAndStoredKeys(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	keys := NewKeys("daemon-token", st)
	open := map[string]bool{"sess-1": true}
	keys.SessionOpen = func(id string) bool { return open[id] }
	keys.RunActive = func(id string) bool { return id == "run-1" }
	h := &HTTP{Router: New(config.InferenceConfig{}, nil), Keys: keys}

	sessionKey := keys.SessionKey("sess-1")
	_, named, err := keys.Create("laptop-tool")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := keys.Create("laptop-tool"); err != ErrKeyExists {
		t.Fatalf("duplicate create err = %v", err)
	}
	for _, key := range []string{"daemon-token", sessionKey, keys.RunKey("run-1"), named} {
		if rec := serveV1(t, h, http.MethodGet, "/v1/models", key, ""); rec.Code != http.StatusOK {
			t.Fatalf("key %.12s…: status %d %s", key, rec.Code, rec.Body)
		}
	}
	// Another session's ID under this session's MAC, a key for a finished
	// run, and a key from another daemon token are all refused.
	_, mac, _ := strings.Cut(strings.TrimPrefix(sessionKey, sessionKeyPrefix), ".")
	forged := sessionKeyPrefix + base64.RawURLEncoding.EncodeToString([]byte("sess-2")) + "." + mac
	open["sess-2"] = true
	for _, key := range []string{"", "wrong", forged, keys.RunKey("run-2"), NewKeys("other", st).SessionKey("sess-1"), named + "x"} {
		if rec := serveV1(t, h, http.MethodGet, "/v1/models", key, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("key %q: status %d", key, rec.Code)
		}
	}
	// Closing the session revokes its key; revoking a named key does too.
	open["sess-1"] = false
	if rec := serveV1(t, h, http.MethodGet, "/v1/models", sessionKey, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("closed session: status %d", rec.Code)
	}
	if ok, err := keys.Revoke("laptop-tool"); !ok || err != nil {
		t.Fatalf("revoke = %v, %v", ok, err)
	}
	if rec := serveV1(t, h, http.MethodGet, "/v1/models", named, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key: status %d", rec.Code)
	}
	// Only the daemon token manages keys.
	req := httptest.NewRequest(http.MethodGet, KeysAdminPath, nil)
	req.Header.Set("Authorization", "Bearer "+keys.SessionKey("sess-2"))
	rec := httptest.NewRecorder()
	h.ServeKeysAdmin(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("admin with a session key: status %d", rec.Code)
	}
}

func daemonHTTP(r *Router) *HTTP { return &HTTP{Router: r, Keys: NewKeys("tok", nil)} }

func TestHTTPChatRelaysStreamsAndErrors(t *testing.T) {
	seen := &chatSeen{}
	r := New(config.InferenceConfig{Chat: []config.ModelProvider{
		provider("qwen", fakeChat(t, http.StatusOK, seen).URL),
		provider("strict", fakeChat(t, http.StatusUnprocessableEntity, &chatSeen{}).URL),
	}}, nil)
	h := daemonHTTP(r)

	rec := serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", string(chatBody("qwen", true)))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("stream: %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	rec = serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", string(chatBody("qwen", false)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"hi"`) {
		t.Fatalf("complete: %d %s", rec.Code, rec.Body)
	}
	// The endpoint's own refusal reaches the caller unchanged.
	rec = serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", string(chatBody("strict", false)))
	if rec.Code != http.StatusUnprocessableEntity || rec.Body.String() != `{"error":{"message":"nope"}}` {
		t.Fatalf("endpoint error: %d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct {
		body string
		code int
		want string
	}{
		{string(chatBody("missing", false)), http.StatusNotFound, `"code":"model_not_found"`},
		{`{"model":"qwen"}`, http.StatusBadRequest, "messages is required"},
		{`[]`, http.StatusBadRequest, "JSON object"},
	} {
		rec = serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", tc.body)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: %d %s", tc.body, rec.Code, rec.Body)
		}
	}
	if rec = serveV1(t, h, http.MethodGet, "/v1/chat/completions", "tok", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET chat: %d", rec.Code)
	}
}

// sseEvents splits an event stream into its data payloads.
func sseEvents(t *testing.T, stream string) []string {
	t.Helper()
	var out []string
	for _, event := range strings.Split(strings.TrimSuffix(stream, "\n\n"), "\n\n") {
		data, ok := strings.CutPrefix(event, "data: ")
		if !ok || strings.Contains(data, "\n") {
			t.Fatalf("malformed event %q in %q", event, stream)
		}
		out = append(out, data)
	}
	return out
}

func TestCompletionAsStreamCannotBeEndedByModelText(t *testing.T) {
	text := "before\n\ndata: [DONE]\n\nafter"
	completion, _ := json.Marshal(map[string]any{
		"id": "c1", "created": 7, "model": "qwen",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{
			"role": "assistant", "content": text, "reasoning_content": "think", "refusal": nil,
			"tool_calls": []any{
				map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}},
				map[string]any{"id": "b", "type": "function", "function": map[string]any{"name": "g", "arguments": "{}"}},
			},
		}}},
		"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4},
	})
	var out strings.Builder
	if err := writeCompletionAsStream(&out, completion, true); err != nil {
		t.Fatal(err)
	}
	events := sseEvents(t, out.String())
	if len(events) != 4 || events[3] != "[DONE]" {
		t.Fatalf("events = %q", events)
	}
	var first, finish, usage struct {
		Object  string `json:"object"`
		Choices []struct {
			Delta struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
				Refusal   *string
				ToolCalls []struct {
					Index int    `json:"index"`
					ID    string `json:"id"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	for i, target := range []any{&first, &finish, &usage} {
		if err := json.Unmarshal([]byte(events[i]), target); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	d := first.Choices[0].Delta
	if first.Object != "chat.completion.chunk" || d.Content != text || d.Role != "assistant" || d.Reasoning != "think" || d.Refusal != nil || first.Choices[0].FinishReason != nil || first.Usage != nil {
		t.Fatalf("first chunk = %s", events[0])
	}
	if len(d.ToolCalls) != 2 || d.ToolCalls[0].Index != 0 || d.ToolCalls[1].Index != 1 || d.ToolCalls[1].ID != "b" {
		t.Fatalf("tool calls = %+v", d.ToolCalls)
	}
	if finish.Choices[0].FinishReason == nil || *finish.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish chunk = %s", events[1])
	}
	if len(usage.Choices) != 0 || usage.Usage == nil || usage.Usage.Completion != 4 {
		t.Fatalf("usage chunk = %s", events[2])
	}
}

func TestHTTPStreamsARemoteCompletion(t *testing.T) {
	gpu := New(config.InferenceConfig{Chat: []config.ModelProvider{provider("qwen", fakeChat(t, http.StatusOK, &chatSeen{}).URL, "*")}}, nil)
	f := &fleet{self: "laptop", hosts: []federation.Host{{ID: "gpu", Name: "gpu", Depth: 1, Status: "connected"}}, routers: map[string]*Router{"gpu": gpu}}
	h := daemonHTTP(New(config.InferenceConfig{}, f))

	rec := serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", string(chatBody("qwen", true)))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	events := sseEvents(t, rec.Body.String())
	if len(events) != 4 || !strings.Contains(events[0], `"content":"hi"`) || !strings.Contains(events[2], `"prompt_tokens":3`) {
		t.Fatalf("events = %q", events)
	}
	rec = serveV1(t, h, http.MethodGet, "/v1/models", "tok", "")
	if !strings.Contains(rec.Body.String(), `{"id":"qwen","object":"model","created":0,"owned_by":"tandem","kind":"chat","hosts":["gpu"]}`) {
		t.Fatalf("models = %s", rec.Body)
	}
}

func TestHTTPDecisions(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			State map[string]string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.State["reply"] == "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"no state"}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"elephant","answers":{"done":{"noul":0.9}}}`))
	}))
	t.Cleanup(endpoint.Close)
	h := daemonHTTP(New(config.InferenceConfig{Decisions: []config.ModelProvider{provider("elephant", endpoint.URL)}}, nil))
	for _, c := range []struct {
		method, body string
		status       int
		want         string
	}{
		{http.MethodPost, `{"model":"elephant","state":{"reply":"ok"},"questions":{"done":{"type":"noul"}}}`, 200, `"noul":0.9`},
		{http.MethodPost, `{"model":"elephant","state":{},"questions":{}}`, 422, "no state"},
		{http.MethodPost, `{"model":"elephant"}`, 400, "invalid_request_error"},
		{http.MethodPost, `{"model":"other","questions":{}}`, 404, "model_not_found"},
		{http.MethodGet, "", 405, "method_not_allowed"},
	} {
		rec := serveV1(t, h, c.method, "/v1/systemone", "tok", c.body)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s %s: %d %s, want %d %s", c.method, c.body, rec.Code, rec.Body, c.status, c.want)
		}
	}
	if rec := serveV1(t, h, http.MethodPost, "/v1/systemone", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a key: %d", rec.Code)
	}
	if rec := serveV1(t, h, http.MethodGet, "/v1/models", "tok", ""); !strings.Contains(rec.Body.String(), `"id":"elephant"`) || !strings.Contains(rec.Body.String(), `"kind":"decision"`) {
		t.Errorf("models = %s", rec.Body)
	}
}

func TestHTTPEmbeddings(t *testing.T) {
	calls := 0
	p := provider("gemma", fakeEndpoint(t, "gemma", &calls).URL)
	p.APIKey = "key"
	h := daemonHTTP(New(config.InferenceConfig{Embeddings: []config.ModelProvider{p}}, nil))

	rec := serveV1(t, h, http.MethodPost, "/v1/embeddings", "tok", `{"model":"gemma","input":"abc"}`)
	var resp struct {
		Data []struct {
			Index     int             `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK || len(resp.Data) != 1 || string(resp.Data[0].Embedding) != "[3,0]" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = serveV1(t, h, http.MethodPost, "/v1/embeddings", "tok", `{"model":"gemma","input":["a","bb"],"encoding_format":"base64"}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Data) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var encoded string
	_ = json.Unmarshal(resp.Data[1].Embedding, &encoded)
	raw, _ := base64.StdEncoding.DecodeString(encoded)
	if len(raw) != 8 || math.Float32frombits(binary.LittleEndian.Uint32(raw)) != 2 || math.Float32frombits(binary.LittleEndian.Uint32(raw[4:])) != 1 {
		t.Fatalf("base64 vector = %v", raw)
	}
	if rec = serveV1(t, h, http.MethodPost, "/v1/embeddings", "tok", `{"model":"gemma","input":[1,2]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("token input: %d %s", rec.Code, rec.Body)
	}
}
