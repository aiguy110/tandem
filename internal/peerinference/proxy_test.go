package peerinference

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const testScopedToken = "scoped-gateway-token"

func TestInferenceProxyAttribution(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != modelsPath || r.Method != http.MethodGet {
			t.Errorf("gateway request: %s %s", r.Method, r.URL)
		}
		for name, want := range map[string]string{
			"Authorization":    "Bearer " + testScopedToken,
			"X-Omp-Install-Id": UsageIdentity("link-1"),
			"X-Omp-Hostname":   "Home-owned name",
			"X-Omp-App":        "tandem-peer-inference",
			"Accept":           "application/json",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("gateway %s = %q, want %q", name, got, want)
			}
		}
		for _, name := range []string{LinkHeader, "Cookie", "X-API-Key", "X-Custom", "Forwarded", "X-Forwarded-For"} {
			if r.Header.Get(name) != "" {
				t.Errorf("unexpected gateway header: %s", name)
			}
		}
		if _, err := io.WriteString(w, `[{"id":"allowed-model"}]`); err != nil {
			t.Error(err)
		}
	}))
	defer gateway.Close()
	scope := testScope(t, gateway.URL)
	peer := testPeer(t, HomeHandler(func(r *http.Request) (Scope, error) {
		if got := r.Header.Values(LinkHeader); len(got) != 1 || got[0] != scope.LinkID {
			t.Errorf("home link header: %q", got)
		}
		for _, name := range []string{"Authorization", "X-API-Key", "Cookie", "X-Omp-Install-Id", "X-Omp-App", "Forwarded", "X-Custom"} {
			if r.Header.Get(name) != "" {
				t.Errorf("unexpected home header: %s", name)
			}
		}
		// Defend at the home boundary even if a peer talks ALPN directly.
		setUntrustedHeaders(r.Header)
		return scope, nil
	}))
	defer peer.Close()

	req, err := http.NewRequest(http.MethodGet, peer.URL+"/local"+modelsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	setUntrustedHeaders(req.Header)
	res, err := peer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || string(body) != `[{"id":"allowed-model"}]` {
		t.Fatalf("models response = %d %q (%v)", res.StatusCode, body, err)
	}
	if UsageIdentity("link-1") == UsageIdentity("link-2") {
		t.Fatal("two grants share a usage identity")
	}
}

func TestInferenceProxyRejectsNonInferenceRequests(t *testing.T) {
	home := HomeHandler(func(*http.Request) (Scope, error) {
		t.Error("invalid request reached home authorization")
		return Scope{}, errors.New("secret authorization failure")
	})
	peer := PeerHandler("link-1", func(context.Context) (net.Conn, error) {
		t.Error("invalid request dialed the home")
		return nil, errors.New("secret dial failure")
	})
	for _, tc := range []struct {
		method, target string
		status         int
	}{
		{http.MethodGet, "/v1/usage", http.StatusNotFound},
		{http.MethodGet, "/v1/models", http.StatusNotFound},
		{http.MethodPost, "/v1/chat/completions", http.StatusNotFound},
		{http.MethodHead, modelsPath, http.StatusNotFound},
		{http.MethodPost, modelsPath, http.StatusNotFound},
		{http.MethodGet, streamPath, http.StatusNotFound},
		{http.MethodGet, modelsPath + "?", http.StatusNotFound},
		{http.MethodGet, modelsPath + "?x=1", http.StatusNotFound},
		{http.MethodGet, modelsPath + "/", http.StatusNotFound},
		{http.MethodGet, "/v1/pi/%6dodels", http.StatusNotFound},
		{http.MethodGet, "/v1/pi%2fmodels", http.StatusNotFound},
		{http.MethodGet, "/v1/pi/../pi/models", http.StatusNotFound},
		{http.MethodGet, "http://example.com" + modelsPath, http.StatusNotFound},
		{http.MethodGet, tunnelPath, http.StatusUpgradeRequired},
	} {
		t.Run(tc.method+"_"+tc.target, func(t *testing.T) {
			for _, handler := range []http.Handler{home, peer} {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
				if w.Code != tc.status {
					t.Errorf("got status %d, want %d", w.Code, tc.status)
				}
			}
		})
	}
}

func TestInferenceProxySanitizesAuthorizationAndDialErrors(t *testing.T) {
	const secret = "sensitive internal error"
	home := HomeHandler(func(*http.Request) (Scope, error) { return Scope{}, errors.New(secret) })
	peer := PeerHandler("link-1", func(context.Context) (net.Conn, error) { return nil, errors.New(secret) })
	for _, tc := range []struct {
		handler http.Handler
		status  int
	}{
		{home, http.StatusBadGateway},
		{peer, http.StatusBadGateway},
	} {
		w := httptest.NewRecorder()
		tc.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, modelsPath, nil))
		if w.Code != tc.status || strings.Contains(w.Body.String(), secret) {
			t.Errorf("unsanitized or unexpected response: %d %q", w.Code, w.Body.String())
		}
	}
}

func TestInferenceProxyStreamsAndCancels(t *testing.T) {
	upstreamCanceled, release := make(chan struct{}), make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != streamPath || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("gateway stream request: %s %s, MIME %q", r.Method, r.URL, r.Header.Get("Content-Type"))
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != `{"modelId":"provider/model"}` {
			t.Errorf("gateway stream body = %q (%v)", body, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, "data: first\n\n"); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(upstreamCanceled)
		case <-release:
		}
	}))
	defer gateway.Close()
	defer close(release)
	scope := testScope(t, gateway.URL)
	peer := testPeer(t, HomeHandler(func(*http.Request) (Scope, error) { return scope, nil }))
	defer peer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer.URL+"/local"+streamPath, strings.NewReader(`{"modelId":"provider/model"}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := peer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if got, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || got != "data: first\n" {
		t.Fatalf("SSE before upstream completion = %q (%v)", got, err)
	}
	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("canceling the local client did not cancel the gateway request")
	}
}

func TestInferenceProxyWebSocketAndRevocation(t *testing.T) {
	grant, revoke := context.WithCancel(t.Context())
	defer revoke()
	backendClosed := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tunnelPath || r.Header.Get("Authorization") != "Bearer "+testScopedToken ||
			r.Header.Get("X-Omp-Install-Id") != UsageIdentity("link-1") || r.Header.Get(LinkHeader) != "" {
			t.Error("incorrect gateway upgrade authorization or attribution")
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{tunnelProtocol}}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		kind, body, err := c.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		if err := c.WriteMessage(kind, body); err != nil {
			t.Error(err)
			return
		}
		if _, _, err := c.ReadMessage(); err != nil {
			close(backendClosed)
		}
	}))
	defer gateway.Close()
	scope := testScope(t, gateway.URL)
	home := HomeHandler(func(r *http.Request) (Scope, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get(LinkHeader) != scope.LinkID {
			t.Error("incorrect peer upgrade header isolation")
		}
		return scope, nil
	})
	peer := testPeer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(grant, cancel)
		defer stop()
		defer cancel()
		home.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer peer.Close()
	dialer := websocket.Dialer{Subprotocols: []string{tunnelProtocol}, HandshakeTimeout: 3 * time.Second}
	h := make(http.Header)
	setUntrustedHeaders(h)
	c, res, err := dialer.Dial("ws"+strings.TrimPrefix(peer.URL, "http")+"/local"+tunnelPath, h)
	if err != nil {
		if res != nil {
			res.Body.Close()
		}
		t.Fatal(err)
	}
	defer c.Close()
	if c.Subprotocol() != tunnelProtocol {
		t.Fatalf("negotiated subprotocol %q", c.Subprotocol())
	}
	if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteMessage(websocket.BinaryMessage, []byte("turn")); err != nil {
		t.Fatal(err)
	}
	if kind, body, err := c.ReadMessage(); err != nil || kind != websocket.BinaryMessage || string(body) != "turn" {
		t.Fatalf("WebSocket reply = %d %q (%v)", kind, body, err)
	}
	revoke()
	select {
	case <-backendClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("revocation did not close the gateway WebSocket")
	}
	if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("client received another message after revocation")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("revocation did not close the client WebSocket")
	}
}

func testScope(t *testing.T, target string) Scope {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	return Scope{Target: u, Token: testScopedToken, LinkID: "link-1", Name: "Home-owned name"}
}

func testPeer(t *testing.T, home http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(home)
	t.Cleanup(srv.Close)
	return httptest.NewServer(http.StripPrefix("/local", PeerHandler("link-1", func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	})))
}

func setUntrustedHeaders(h http.Header) {
	h.Set("Authorization", "Bearer local-only-token")
	h.Set("X-API-Key", "local-only-token")
	h.Set("Cookie", "local=private")
	h.Set("X-Custom", "not forwarded")
	h.Set("Forwarded", "for=attacker")
	h.Set("X-Forwarded-For", "attacker")
	h.Set("X-Omp-App", "forged-app")
	h.Set("X-Omp-Hostname", "forged-host")
	h.Set("X-Omp-Install-Id", "forged-id")
	h.Set(LinkHeader, "forged-link")
}
