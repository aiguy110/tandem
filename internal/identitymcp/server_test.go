package identitymcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func runMCP(t *testing.T, cfg Config, requests ...string) map[float64]map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := Run(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &out, cfg); err != nil {
		t.Fatal(err)
	}
	replies := map[float64]map[string]any{}
	dec := json.NewDecoder(&out)
	for {
		var m map[string]any
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		replies[m["id"].(float64)] = m
	}
	return replies
}

func TestToolCallPostsToIdentityOpWithSessionAndToken(t *testing.T) {
	type request struct {
		path, auth string
		body       map[string]any
	}
	seen := make(chan request, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen <- request{r.URL.Path, r.Header.Get("Authorization"), body}
		if body["text"] == "too much" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"memory is full"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"bytes":10,"limit":12288}`)
	}))
	defer srv.Close()
	cfg := Config{ControlURL: srv.URL, Token: "tok", SessionID: "sess-1"}
	replies := runMCP(t, cfg, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_add","arguments":{"text":"fact","reason":"why"}}}`)
	got := <-seen
	if got.path != "/internal/identities/memory_add" || got.auth != "Bearer tok" || got.body["sessionId"] != "sess-1" || got.body["text"] != "fact" {
		t.Fatalf("request = %+v", got)
	}
	if res := replies[1]["result"].(map[string]any); res["isError"] != nil || res["structuredContent"].(map[string]any)["ok"] != true {
		t.Fatalf("result = %+v", res)
	}
	replies = runMCP(t, cfg, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_add","arguments":{"text":"too much","reason":"why"}}}`)
	if res := replies[2]["result"].(map[string]any); res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "memory is full") {
		t.Fatalf("rejected result = %+v", res)
	}
}

func TestOrchestrationToolsRouteToTheirOperations(t *testing.T) {
	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		_, _ = io.WriteString(w, `{"id":"tmr-1"}`)
	}))
	defer srv.Close()
	replies := runMCP(t, Config{ControlURL: srv.URL, Token: "tok", SessionID: "sess-1"},
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"timer_set","arguments":{"in":"2d","note":"check"}}}`)
	if path := <-seen; path != "/internal/identities/timer_set" {
		t.Fatalf("path = %s", path)
	}
	names := map[string]bool{}
	for _, tool := range replies[1]["result"].(map[string]any)["tools"].([]any) {
		names[tool.(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{ToolTriggersPropose, ToolTriggersList, ToolTimerSet, ToolTimerList, ToolTimerCancel, ToolIntentCreate, ToolIntentList, ToolIntentCancel} {
		if !names[name] {
			t.Fatalf("tools/list lacks %s: %v", name, names)
		}
	}
}
