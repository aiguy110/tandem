package peerinference

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	ALPN       = "tandem-inference/1"
	LinkHeader = "X-Tandem-Inference-Link"

	modelsPath     = "/v1/pi/models"
	streamPath     = "/v1/pi/stream"
	tunnelPath     = "/v1/tunnel"
	tunnelProtocol = "omp-tunnel.v1"
	peerAuthority  = "tandem-inference"
	usageApp       = "tandem-peer-inference"
)

// Scope is the home daemon's authorization for a peer request. Target is the
// auth-gateway origin and Token is a gateway client token limited to this link.
type Scope struct {
	Target              *url.URL
	Token, LinkID, Name string
}

// UsageIdentity identifies a link in the gateway's usage reports without
// sending the link ID itself to the gateway.
func UsageIdentity(linkID string) string {
	sum := sha256.Sum256([]byte(usageApp + ":" + linkID))
	return hex.EncodeToString(sum[:])
}

type scopeKey struct{}
type dialContextKey struct{}

// HomeHandler admits only omp's native inference HTTP routes and delta tunnel.
// The caller must enforce grant ownership and end requests when a grant ends.
// resolve finds the gateway for an already authorized request.
func HomeHandler(resolve func(*http.Request) (Scope, error)) http.Handler {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		DisableCompression:  true,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        100,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	proxy := newProxy("gateway", transport, func(req *httputil.ProxyRequest) {
		scope := req.In.Context().Value(scopeKey{}).(Scope)
		rewrite(req, scope.Target.Scheme, scope.Target.Host)
		h := req.Out.Header
		h.Set("Authorization", "Bearer "+scope.Token)
		h.Set("X-Omp-Install-Id", UsageIdentity(scope.LinkID))
		h.Set("X-Omp-App", usageApp)
		if name := headerName(scope.Name); name != "" {
			h.Set("X-Omp-Hostname", name)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowRequest(w, r) {
			return
		}
		scope, err := resolve(r)
		if err != nil {
			http.Error(w, "inference gateway unavailable", http.StatusBadGateway)
			return
		}
		if !gatewayOrigin(scope.Target) || scope.Token == "" || scope.LinkID == "" {
			slog.Error("peer inference scope is incomplete", "route", r.URL.Path)
			http.Error(w, "inference gateway unavailable", http.StatusBadGateway)
			return
		}
		serveProxy(proxy, w, r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope)))
	})
}

// PeerHandler forwards locally authorized omp requests over one Iroh stream
// each. The local authorization token and caller-supplied identity stay local.
func PeerHandler(linkID string, dial func(context.Context) (net.Conn, error)) http.Handler {
	transport := &http.Transport{
		DisableKeepAlives:  true, // Iroh already reuses the QUIC connection.
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			// Transport detaches dial cancellation to support sharing connections,
			// but an Iroh stream here belongs to just the request that opened it.
			return dial(ctx.Value(dialContextKey{}).(context.Context))
		},
	}
	proxy := newProxy("peer", transport, func(req *httputil.ProxyRequest) {
		rewrite(req, "http", peerAuthority)
		req.Out.Header.Set(LinkHeader, linkID)
		req.Out = req.Out.WithContext(context.WithValue(req.Out.Context(), dialContextKey{}, req.In.Context()))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowRequest(w, r) {
			serveProxy(proxy, w, r)
		}
	})
}

func gatewayOrigin(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.Opaque == "" && (u.Path == "" || u.Path == "/") &&
		u.RawPath == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func allowRequest(w http.ResponseWriter, r *http.Request) bool {
	u := r.URL
	// Use URL.Path rather than RequestURI: the local handler may be mounted
	// under a prefix removed by http.StripPrefix.
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.RawPath != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		http.NotFound(w, r)
		return false
	}
	upgrade := hasHeaderToken(r.Header, "Connection", "upgrade", true)
	switch u.Path {
	case modelsPath:
		if r.Method == http.MethodGet && r.ContentLength == 0 && !upgrade {
			return true
		}
	case streamPath:
		if r.Method == http.MethodPost && !upgrade {
			return true
		}
	case tunnelPath:
		if r.Method == http.MethodGet && r.ContentLength == 0 {
			if upgrade && validWebSocket(r.Header) {
				return true
			}
			w.Header().Set("Upgrade", "websocket")
			w.Header().Set("Sec-WebSocket-Protocol", tunnelProtocol)
			http.Error(w, "omp-tunnel.v1 WebSocket upgrade required", http.StatusUpgradeRequired)
			return false
		}
	}
	http.NotFound(w, r)
	return false
}

func validWebSocket(h http.Header) bool {
	upgrades, versions, keys := h.Values("Upgrade"), h.Values("Sec-WebSocket-Version"), h.Values("Sec-WebSocket-Key")
	if len(upgrades) != 1 || !strings.EqualFold(upgrades[0], "websocket") ||
		len(versions) != 1 || versions[0] != "13" || len(keys) != 1 || len(keys[0]) != 24 ||
		!hasHeaderToken(h, "Sec-WebSocket-Protocol", tunnelProtocol, false) {
		return false
	}
	var nonce [18]byte // Max decoded size of the 24-byte key encoding.
	n, err := base64.StdEncoding.Strict().Decode(nonce[:], []byte(keys[0]))
	return err == nil && n == 16
}

func hasHeaderToken(h http.Header, name, want string, fold bool) bool {
	for _, value := range h.Values(name) {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			if token == want || (fold && strings.EqualFold(token, want)) {
				return true
			}
		}
	}
	return false
}

func headerName(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > 80 {
		return ""
	}
	for i := range len(name) {
		if name[i] < ' ' || name[i] > '~' {
			return ""
		}
	}
	return name
}

// Build headers from scratch. In particular, do not forward local or remote
// authorization, proxy/forwarding headers, caller identity, or request trailers.
func rewrite(req *httputil.ProxyRequest, scheme, authority string) {
	path := req.In.URL.Path
	*req.Out.URL = url.URL{Scheme: scheme, Host: authority, Path: path}
	req.Out.Host = authority
	req.Out.Trailer = nil
	h := req.Out.Header
	clear(h)
	h["User-Agent"] = nil // Suppress net/http's default header on both hops.
	switch path {
	case modelsPath:
		h.Set("Accept", "application/json")
	case streamPath:
		h.Set("Accept", "text/event-stream")
		h.Set("Content-Type", "application/json")
	case tunnelPath:
		h.Set("Connection", "Upgrade")
		h.Set("Upgrade", "websocket")
		h.Set("Sec-WebSocket-Version", "13")
		h.Set("Sec-WebSocket-Key", req.In.Header.Get("Sec-WebSocket-Key"))
		h.Set("Sec-WebSocket-Protocol", tunnelProtocol)
	}
}

func newProxy(hop string, transport http.RoundTripper, rewrite func(*httputil.ProxyRequest)) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     transport,
		Rewrite:       rewrite,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0), // Do not log raw URLs or upstream errors.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			if r.Context().Err() == nil {
				slog.Warn("peer inference upstream failed", "hop", hop, "route", r.URL.Path)
			}
			http.Error(w, "inference upstream unavailable", http.StatusBadGateway)
		},
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode == http.StatusSwitchingProtocols &&
				(res.Request.URL.Path != tunnelPath || res.Header.Get("Sec-WebSocket-Protocol") != tunnelProtocol) {
				return errors.New("unexpected inference upgrade")
			}
			return nil
		},
	}
}

func serveProxy(proxy *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != tunnelPath {
		proxy.ServeHTTP(w, r)
		return
	}
	upgraded := &tunnelWriter{ResponseWriter: w, ctx: r.Context()}
	defer func() {
		if upgraded.stop != nil {
			upgraded.stop()
		}
	}()
	proxy.ServeHTTP(upgraded, r)
}

type tunnelWriter struct {
	http.ResponseWriter
	ctx  context.Context
	stop func() bool
}

func (w *tunnelWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *tunnelWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, buf, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	// ReverseProxy closes the upstream on cancellation. Also close the client
	// side so a slow peer cannot leave a websocket write blocked after revocation.
	w.stop = context.AfterFunc(w.ctx, func() { c.Close() })
	return tunnelConn{Conn: c, reader: buf.Reader}, buf, nil
}

// The proxy copies from the hijacked connection, not the buffered reader.
// Deliver any bytes net/http read ahead, and don't half-close a WebSocket.
type tunnelConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c tunnelConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
