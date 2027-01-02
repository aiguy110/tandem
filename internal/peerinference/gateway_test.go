package peerinference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGatewayManagedBrokerAndReload(t *testing.T) {
	command, events := gatewayTestCommand(t)
	parent := t.TempDir()
	var brokerAddress, stopState string
	g := NewGateway(GatewayOptions{Command: command, Directory: parent, WrapBroker: func(upstream *url.URL) (*url.URL, func(), error) {
		brokerAddress = upstream.Host
		return upstream, func() { stopState = gatewayTestEvents(t, events) }, nil
	}})
	t.Cleanup(g.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	clients := GatewayClients{
		"link-a": {Token: "test-token-a", Models: []string{"cloud/a", "cloud/b"}},
		"link-b": {Token: "test-token-b"},
	}
	current := func() *GatewayClients { return &clients }
	u, err := g.Configure(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	if brokerAddress == "" || brokerAddress == u.Host {
		t.Fatal("gateway did not start a separate managed broker")
	}
	gatewayTestModels(t, u, "test-token-a", http.StatusOK, []string{"cloud/a", "cloud/b"})
	gatewayTestModels(t, u, "test-token-b", http.StatusOK, []string{})
	initial, err := os.ReadFile(gatewayClientsPath(g.dir))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(gatewayClientsPath(g.dir))
	if err != nil {
		t.Fatal(err)
	}
	di, err := os.Stat(g.dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(initial), "test-token-") || fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatal("gateway client leases are not hashed and private")
	}

	// Reordering an equivalent set must neither replace the client's file
	// nor restart either child, even when Configure calls overlap.
	reordered := maps.Clone(clients)
	reordered["link-a"] = GatewayClient{Token: "test-token-a", Models: []string{"cloud/b", "cloud/a", "cloud/a"}}
	current = func() *GatewayClients { return &reordered }
	done := make(chan error, 2)
	for range 2 {
		go func() {
			result, err := g.Configure(ctx, current)
			if err == nil && result.String() != u.String() {
				err = fmt.Errorf("gateway changed address on idempotent Configure")
			}
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(gatewayClientsPath(g.dir))
	if err != nil || !os.SameFile(fi, after) {
		t.Fatal("equivalent client sets replaced the private file")
	}

	replacement := GatewayClients{
		"link-a": {Token: "test-token-a", Models: []string{"cloud/b"}},
		"link-c": {Token: "test-token-c", Models: []string{"cloud/c"}},
	}
	current = func() *GatewayClients { return &replacement }
	updated, err := g.Configure(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	if updated.String() != u.String() {
		t.Fatal("changing leases restarted the gateway")
	}
	gatewayTestModels(t, u, "test-token-a", http.StatusOK, []string{"cloud/b"})
	gatewayTestModels(t, u, "test-token-b", http.StatusUnauthorized, nil)
	gatewayTestModels(t, u, "test-token-c", http.StatusOK, []string{"cloud/c"})

	gatewayTestKill(t, g.gateway)
	u, err = g.Configure(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	gatewayTestModels(t, u, "test-token-a", http.StatusOK, []string{"cloud/b"})
	if got := gatewayTestEvents(t, events); got != "broker start\ngateway start\ngateway start\n" {
		t.Fatalf("unexpected process lifecycle before Close: %q", got)
	}
	gatewayTestKill(t, g.broker)
	u, err = g.Configure(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	gatewayTestModels(t, u, "test-token-c", http.StatusOK, []string{"cloud/c"})
	g.Close()
	wantEvents := "broker start\ngateway start\ngateway start\ngateway stop\nbroker start\ngateway start\ngateway stop\n"
	if stopState != wantEvents || gatewayTestEvents(t, events) != wantEvents+"broker stop\n" {
		t.Fatal("wrapper did not close between the gateway and broker")
	}
	if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
		t.Fatal("runtime files survived gateway Close")
	}
	if _, err := g.Configure(ctx, current); err == nil {
		t.Fatal("Configure restarted a closed gateway")
	}
}

func TestGatewayKeepsConfiguredBrokerAuth(t *testing.T) {
	command, events := gatewayTestCommand(t)
	t.Setenv("TANDEM_GATEWAY_TEST_EXTERNAL", "https://configured.example/broker")
	t.Setenv("OMP_AUTH_BROKER_TOKEN", "configured-bearer")
	local := &url.URL{Scheme: "http", Host: "127.0.0.1:49123"}
	g := NewGateway(GatewayOptions{Command: command, Directory: t.TempDir(), WrapBroker: func(upstream *url.URL) (*url.URL, func(), error) {
		if upstream.String() != "https://configured.example/broker" {
			return nil, nil, fmt.Errorf("wrong configured broker")
		}
		return local, nil, nil
	}})
	t.Cleanup(g.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clients := GatewayClients{"a": {Token: "peer-bearer"}}
	u, err := g.Configure(ctx, func() *GatewayClients { return &clients })
	if err != nil {
		t.Fatal(err)
	}
	gatewayTestModels(t, u, "peer-bearer", http.StatusOK, []string{})
	if got := gatewayTestEvents(t, events); got != "gateway start\n" {
		t.Fatalf("configured broker unexpectedly replaced: %q", got)
	}
}

func TestGatewayValidatesExactChatModelsFromCatalog(t *testing.T) {
	command, events := gatewayTestCommand(t)
	g := NewGateway(GatewayOptions{Command: command, Directory: t.TempDir()})
	t.Cleanup(g.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clients := GatewayClients{}
	current := func() *GatewayClients { return &clients }
	if err := g.ValidateModels(ctx, current, []string{"cloud/*"}); err == nil {
		t.Fatal("accepted a wildcard minion grant")
	}
	if _, err := os.Stat(events); !os.IsNotExist(err) {
		t.Fatalf("invalid model selection started gateway processes: %v", err)
	}
	if err := g.ValidateModels(ctx, current, []string{"cloud/a", "cloud/org/b"}); err != nil {
		t.Fatal(err)
	}
	for _, unavailable := range []string{"other/a", "cloud/b", "cloud/embedding"} {
		if err := g.ValidateModels(ctx, current, []string{"cloud/a", unavailable}); err == nil || !strings.Contains(err.Error(), unavailable) {
			t.Errorf("selection including %s: %v", unavailable, err)
		}
	}
	if got := gatewayTestEvents(t, events); got != "broker start\ngateway start\n" {
		t.Fatalf("catalog lookup restarted a process: %q", got)
	}
}

func TestGatewayRejectsNonLoopbackReadiness(t *testing.T) {
	for _, raw := range []string{"http://0.0.0.0:4000", "http://127.0.0.1:0", "http://127.0.0.1:4/path", "http://user@127.0.0.1:4"} {
		ready := make(chan *url.URL, 1)
		w := &gatewayReadyOutput{kind: "auth-gateway", ready: ready}
		_, _ = io.WriteString(w, "auth-gateway listen")
		_, _ = io.WriteString(w, "ing on "+raw+"\n")
		select {
		case u := <-ready:
			if u != nil {
				t.Errorf("accepted invalid listener %s", raw)
			}
		default:
			t.Error("did not handle split readiness message")
		}
	}
}

func gatewayTestCommand(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("helper uses a POSIX launcher and signals")
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	command, events := filepath.Join(dir, "fake-omp"), filepath.Join(dir, "events")
	t.Setenv("TANDEM_GATEWAY_TEST_BIN", bin)
	t.Setenv("TANDEM_GATEWAY_TEST_EVENTS", events)
	t.Setenv("TANDEM_GATEWAY_TEST_EXTERNAL", "")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexec \"$TANDEM_GATEWAY_TEST_BIN\" -test.run='^TestGatewayHelperProcess$' -- \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return command, events
}

func gatewayTestEvents(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		// May be called from a cleanup after an earlier error.
		t.Error(err)
	}
	return string(b)
}

func gatewayTestKill(t *testing.T, p *gatewayProcess) {
	t.Helper()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("killed helper did not exit")
	}
}

func gatewayTestModels(t *testing.T, endpoint *url.URL, token string, status int, models []string) {
	t.Helper()
	u := endpoint.ResolveReference(&url.URL{Path: "/v1/models"})
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("got HTTP status %d, want %d", res.StatusCode, status)
	}
	if status == http.StatusOK {
		var got []string
		if err := json.NewDecoder(res.Body).Decode(&got); err != nil || !slices.Equal(got, models) {
			t.Fatalf("got models %v, want %v (%v)", got, models, err)
		}
	}
}

func TestGatewayHelperProcess(t *testing.T) {
	events := os.Getenv("TANDEM_GATEWAY_TEST_EVENTS")
	if events == "" {
		return
	}
	idx := slices.Index(os.Args, "--")
	if idx == -1 || len(os.Args) < idx+4 {
		t.Fatal("missing command arguments")
	}
	args := os.Args[idx+1:]
	external := os.Getenv("TANDEM_GATEWAY_TEST_EXTERNAL")
	switch args[1] {
	case "status":
		if external != "" {
			// A configured broker is still the broker even when status's
			// upstream health check exits nonzero.
			fmt.Printf("{\"url\":%q,\"ok\":false}\n", external)
			os.Exit(1)
		}
		fmt.Println(`{"reason":"not_configured"}`)
		os.Exit(0)
	case "token":
		if args[0] == "auth-gateway" {
			fmt.Println(`{"token":"catalog-bearer"}`)
		} else {
			fmt.Println(`{"token":"managed-bearer"}`)
		}
		os.Exit(0)
	case "serve":
	default:
		t.Fatal("unexpected command")
	}
	if args[2] != "--bind=127.0.0.1:0" {
		t.Fatal("not binding loopback on an OS-chosen port")
	}
	kind := strings.TrimPrefix(args[0], "auth-")
	event := func(text string) {
		f, err := os.OpenFile(events, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintln(f, kind+" "+text)
		_ = f.Close()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	defer signal.Stop(stop)
	event("start")
	if kind == "broker" {
		fmt.Printf("{\"message\":\"auth-broker listening\",\"url\":\"http://%s/\"}\n", listener.Addr())
	} else {
		broker := os.Getenv("OMP_AUTH_BROKER_URL")
		bearer := os.Getenv("OMP_AUTH_BROKER_TOKEN")
		if external != "" {
			if broker != "http://127.0.0.1:49123" || bearer != "configured-bearer" {
				t.Fatal("wrong configured broker environment")
			}
		} else if !isLoopbackGatewayURL(parseGatewayURL(broker)) || bearer != "managed-bearer" {
			t.Fatal("wrong managed broker environment")
		}
		path := strings.TrimPrefix(args[3], "--clients=")
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == modelsPath {
				if r.Header.Get("Authorization") != "Bearer catalog-bearer" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				io.WriteString(w, `{"models":[{"provider":"cloud","id":"a","kind":"chat"},{"provider":"cloud","id":"org/b"},{"provider":"cloud","id":"embedding","kind":"embedding"}]}`)
				return
			}
			if r.URL.Path != "/v1/models" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			b, err := os.ReadFile(path)
			var clients map[string]gatewayClientEntry
			if err != nil || json.Unmarshal(b, &clients) != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			hash := gatewayTokenHash(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			for _, entry := range clients {
				if entry.TokenSHA256 == hash {
					_ = json.NewEncoder(w).Encode(entry.Models)
					return
				}
			}
			w.WriteHeader(http.StatusUnauthorized)
		})}
		go func() { _ = server.Serve(listener) }()
		defer server.Close()
		fmt.Printf("auth-gateway listening on http://%s/\n", listener.Addr())
	}
	<-stop
	event("stop")
}
