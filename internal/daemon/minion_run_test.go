package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
)

func TestMinionSessionStartsStandaloneAndRejectsExtraSessions(t *testing.T) {
	home, cwd := filepath.Join(t.TempDir(), "home"), t.TempDir()
	t.Setenv("TANDEM_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "not-for-the-minion")
	omp := filepath.Join(t.TempDir(), "omp")
	// A self-contained ACP server, with no Bun or project dependencies. It
	// refuses the handshake if startup exposes host credentials, sources the
	// workspace's startup configuration, or fails to opt into tool consent.
	script := `#!/bin/sh
set -eu
[ "$#" -ge 4 ] && [ "$1 $2 $3 $4" = '--mode acp --approval-mode yolo' ] || exit 1
[ -z "${TANDEM_HOME-}${ANTHROPIC_API_KEY-}" ] || exit 2
[ "$PWD" = "$HOME" ] && [ "$OMP_UNTRUSTED_PROJECT" = 1 ] || exit 3
[ -r "$PI_CODING_AGENT_DIR/models.yml" ] && [ -n "$TANDEM_INFERENCE_KEY" ] || exit 5
IFS= read -r initialize
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
IFS= read -r session
case "$session" in
  *'"cwd":"` + cwd + `"'*'"tandem-messages"'*) ;;
  *) exit 4 ;;
esac
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"fixture"}}'
while IFS= read -r line; do :; done
`
	if err := os.WriteFile(omp, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"new", "restart"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d, err := newMinionServer(home, omp, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer d.stop()
			// No network is needed for this test: exercise the same local
			// services the runtime uses after it receives an approved grant.
			for _, step := range []func(context.Context) error{d.openStore, d.openAssets, d.listen, d.openInferenceKeys, d.openFederation} {
				if err := step(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.openMinionSessionServices(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.agents.DisposeAll(ctx) }()
			if err := writeMinionOMPConfig(d.minionHomeDir(), d.minionAgentDir(), d.origin, "grant", []string{"anthropic/test-model"}); err != nil {
				t.Fatal(err)
			}
			if err := d.openMinionClients(ctx); err != nil {
				t.Fatal(err)
			}
			if err := d.startMinionSession(ctx, cwd); err != nil {
				t.Fatal(err)
			}
			bridge, err := federation.NewLoopbackLocal(d.origin, d.token, federation.ScopeLocal)
			if err != nil {
				t.Fatal(err)
			}
			defer bridge.Close()
			for _, payload := range []string{
				`{"t":"spawn_agent","spec":{"name":"extra","adapter":"acp"}}`,
				`{"t":"resume_session","sessionId":"fixture"}`,
				`{"t":"fork_session","sessionId":"minion"}`,
			} {
				reply, err := bridge.Execute(ctx, json.RawMessage(payload))
				if err != nil || !strings.Contains(string(reply), "is not available on this daemon") {
					t.Fatalf("extra session command was not rejected: %s, %v", reply, err)
				}
			}
			rows, err := d.db.AllSessions()
			if err != nil || len(rows) != 1 || rows[0].ID != minionAgent || rows[0].CWD != cwd {
				t.Fatalf("minion did not keep the one workspace session: %v, %v", rows, err)
			}
			for _, path := range []string{"/", "/internal/federation/hello"} {
				w := httptest.NewRecorder()
				d.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusNotFound {
					t.Errorf("minion unexpectedly served %s: %d", path, w.Code)
				}
			}
		})
	}
}

func TestMinionOMPModelsUseGatewayProviderIDs(t *testing.T) {
	home, agent := filepath.Join(t.TempDir(), "home"), t.TempDir()
	models := []string{"anthropic/claude-test", "openrouter/vendor/test", "anthropic/other-test"}
	if err := writeMinionOMPConfig(home, agent, "http://127.0.0.1:7177", "grant", models); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(agent, "models.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Providers map[string]map[string]string }
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Providers) != 2 {
		t.Fatalf("expected two independently routed providers: %s", raw)
	}
	for _, name := range []string{"anthropic", "openrouter"} {
		p := got.Providers[name]
		if p["transport"] != "pi-native" || p["baseUrl"] != "http://127.0.0.1:7177/peer-inference/grant" || p["apiKey"] != "TANDEM_INFERENCE_KEY" {
			t.Errorf("provider %s is not routed via the scoped private gateway: %v", name, p)
		}
	}
}
