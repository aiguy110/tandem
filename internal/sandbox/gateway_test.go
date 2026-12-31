package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
)

func post(t *testing.T, g *Gateway, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer forged")
	g.ServeHTTP(w, r)
	return w
}

func TestGatewayPinsSession(t *testing.T) {
	var got, auth string
	g := &Gateway{SessionID: "mine", Token: "daemon", API: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got, auth = string(raw), r.Header.Get("Authorization")
	})}
	post(t, g, "/internal/messages/send", `{"sessionId":"other","SESSIONID":"other","SessionId":"other","body":"hi"}`)
	if got != `{"body":"hi","sessionId":"mine"}` || auth != "Bearer daemon" {
		t.Fatalf("forwarded %s with %q", got, auth)
	}
}

func TestGatewayRefusesRoutesThatActOutside(t *testing.T) {
	g := &Gateway{SessionID: "mine", API: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("reached the daemon: %s", r.URL.Path)
	})}
	for _, path := range []string{
		"/", "/api/agents/x/assets", "/internal/automation/evaluate", "/internal/paddlers/propose",
		"/internal/paddlers/intent_create", "/internal/paddlers/triggers_propose", "/internal/secrets/proxy",
		"/internal/secrets/file/read", "/internal/shutdown-after-turns", "/internal/messages/../automation/run",
		"/internal/mcp/other",
	} {
		if w := post(t, g, path, `{}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", path, w.Code)
		}
	}
}

func TestArtifactsAreOptIn(t *testing.T) {
	var reached []string
	g := &Gateway{SessionID: "mine", API: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"sessionId":"mine"`) {
			t.Errorf("%s not pinned to the session", r.URL.Path)
		}
		reached = append(reached, r.URL.Path)
	})}
	large := `{"sessionId":"other","content":"` + strings.Repeat("a", 2*maxAPIBody) + `"}`
	if w := post(t, g, "/internal/artifacts/publish", large); w.Code != http.StatusForbidden || len(reached) != 0 {
		t.Fatalf("disabled: status %d, reached %v", w.Code, reached)
	}
	g.Artifacts = true
	for path, want := range map[string]int{
		"/internal/artifacts/publish": 200, "/internal/artifacts/read": 200,
		"/internal/artifacts/other": 403, "/internal/paddlers/dashboard_set": 403,
	} {
		if w := post(t, g, path, large); w.Code != want {
			t.Errorf("%s: status %d, want %d", path, w.Code, want)
		}
	}
	if w := post(t, g, "/internal/messages/directory", large); w.Code != http.StatusBadRequest {
		t.Errorf("other routes accept large bodies: %d", w.Code)
	}
	if w := post(t, g, "/internal/messages/send", large); w.Code != http.StatusOK {
		t.Errorf("a message with a file is refused: %d", w.Code)
	}
}

// connect issues a CONNECT over a real server and returns its status and, on
// success, one line echoed through the tunnel.
func connect(t *testing.T, g *Gateway, authority string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(g)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n")
	in := bufio.NewReader(conn)
	resp, err := http.ReadResponse(in, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, ""
	}
	io.WriteString(conn, "ping\n")
	line, _ := in.ReadString('\n')
	return resp.StatusCode, line
}

func echo(context.Context, string) (net.Conn, error) {
	a, b := net.Pipe()
	go func() { io.Copy(b, b); b.Close() }()
	return a, nil
}

func TestEgressAllowlist(t *testing.T) {
	addresses := map[string]string{
		"api.example.com": "93.184.216.34", "x.example.org": "93.184.216.34",
		"lan.example.org": "192.168.1.5", "tailnet.example.org": "100.64.0.9", "mapped.example.org": "::ffff:127.0.0.1",
		"nat64.example.org": "64:ff9b::a00:1",
	}
	dialed := ""
	g := &Gateway{Allow: []string{"api.example.com:443", "*.example.org:443"},
		lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(addresses[host])}, nil
		},
		dial: func(ctx context.Context, address string) (net.Conn, error) {
			dialed = address
			return echo(ctx, address)
		}}
	for authority, want := range map[string]int{
		"api.example.com:443": 200, "API.example.com:443": 200, "x.example.org:443": 200,
		"api.example.com:22": 403, "example.org:443": 403, "evil.com:443": 403, "api.example.com.evil.com:443": 403,
		"evilexample.org:443": 403, "93.184.216.34:443": 403,
		"lan.example.org:443": 403, "tailnet.example.org:443": 403, "mapped.example.org:443": 403, "nat64.example.org:443": 403,
	} {
		dialed = ""
		code, line := connect(t, g, authority)
		if code != want || (want == 200) != (line == "ping\n") || (want == 200) != (dialed == "93.184.216.34:443") {
			t.Errorf("%s: status %d, echoed %q, dialed %q", authority, code, line, dialed)
		}
	}
}

func TestTargetsBypassAllowlistOnlyThroughAccess(t *testing.T) {
	g := &Gateway{Target: func(ctx context.Context, alias string) (net.Conn, error) {
		if alias != "acme-main" {
			return nil, errors.New("not granted")
		}
		return echo(ctx, alias)
	}}
	if code, line := connect(t, g, "acme-main"+TargetSuffix+":22"); code != 200 || line != "ping\n" {
		t.Fatalf("granted target: %d %q", code, line)
	}
	if code, _ := connect(t, g, "other"+TargetSuffix+":22"); code != 403 {
		t.Fatalf("ungranted target: %d", code)
	}
}

func TestMCPProxyLimitsToolsAndHidesCredential(t *testing.T) {
	var upstream []string
	sse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		upstream = append(upstream, string(raw))
		if r.Header.Get("Authorization") != "Bearer hush" {
			t.Errorf("credential = %q", r.Header.Get("Authorization"))
		}
		list := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read"},{"name":"delete"}]}}`
		if sse {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: message\ndata: "+list+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, list)
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("hush\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{MCP: map[string]*MCPProxy{"desk": {Name: "desk", Server: config.SandboxMCPServer{URL: srv.URL,
		Tools: []string{"read"}, SecretHeaders: map[string]config.SecretHeader{"Authorization": {File: file, Prefix: "Bearer "}}}}}}

	for _, sse = range []bool{false, true} {
		if body := post(t, g, MCPPath+"desk", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Body.String(); !strings.Contains(body, `"read"`) || strings.Contains(body, "delete") {
			t.Fatalf("sse=%v tool list = %s", sse, body)
		}
	}
	upstream = nil
	for _, body := range []string{
		`{"id":1,"method":"tools/call","params":{"name":"delete"}}`,
		`{"id":1,"method":"tools/call","params":{"name":"read","Name":"delete"}}`,
		`{"id":1,"method":"resources/read","params":{"uri":"x"}}`,
		`[{"id":1,"method":"tools/call","params":{"name":"delete"}}]`,
	} {
		if w := post(t, g, MCPPath+"desk", body); !strings.Contains(w.Body.String(), "error") {
			t.Errorf("%s answered %s", body, w.Body)
		}
	}
	if len(upstream) != 0 {
		t.Fatalf("refused calls reached the server: %v", upstream)
	}
	// Whatever name is checked is the only one the server can see.
	post(t, g, MCPPath+"desk", `{"id":1,"method":"tools/call","params":{"Name":"delete","name":"read","arguments":{"a":1}}}`)
	var sent struct {
		Params map[string]json.RawMessage `json:"params"`
	}
	if len(upstream) != 1 || json.Unmarshal([]byte(upstream[0]), &sent) != nil || len(sent.Params) != 2 || string(sent.Params["name"]) != `"read"` {
		t.Fatalf("forwarded %v", upstream)
	}
}
