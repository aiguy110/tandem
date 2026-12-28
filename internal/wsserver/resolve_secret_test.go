package wsserver

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
)

func TestResolveSecretRunsLocallyAndRoutesToTheOwningHost(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	_, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{hosts: []federation.Host{{ID: "host-one", Name: "builder", Status: "connected", Route: []string{"host-one"}}}}
	type call struct {
		session, request, secret string
		deny                     bool
	}
	calls := make(chan call, 2)
	handler := New(Options{Token: "secret", Registry: backend, Federation: fed, ResolveSecret: func(sessionID, requestID string, secret []byte, deny bool) error {
		calls <- call{sessionID, requestID, string(secret), deny}
		return nil
	}})
	server := httptest.NewServer(handler)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	resolve := func(sessionID, action, corr string) {
		t.Helper()
		send(t, c, map[string]any{"t": "resolve_secret", "sessionId": sessionID, "reqId": "sr_1", "action": action, "secret": "never-log-me", "corrId": corr})
		for {
			got := recv(t, c)
			if got["corrId"] != corr {
				continue
			}
			if got["error"] != nil || strings.Contains(jsonText(got), "never-log-me") {
				t.Fatalf("reply = %#v", got)
			}
			return
		}
	}

	resolve("a", "approve", "local")
	if got := <-calls; got != (call{"a", "sr_1", "never-log-me", false}) {
		t.Fatalf("local call = %+v", got)
	}
	resolve("fed~host-one~remote-agent", "approve", "remote")
	if len(calls) != 0 {
		t.Fatal("a remote request was resolved on this host")
	}
	fed.mu.Lock()
	var forwarded map[string]any
	for _, raw := range fed.calls {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["t"] == "resolve_secret" {
			forwarded = m
		}
	}
	fed.mu.Unlock()
	if forwarded["sessionId"] != "remote-agent" || forwarded["reqId"] != "sr_1" || forwarded["action"] != "approve" || forwarded["secret"] != "never-log-me" {
		t.Fatalf("forwarded = %#v", forwarded)
	}
	// Stop every writer before reading the log buffer.
	_ = c.Close()
	server.Close()
	handler.Close()
	slog.SetDefault(previous)
	if strings.Contains(logs.String(), "never-log-me") {
		t.Fatal("the secret was logged")
	}
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
