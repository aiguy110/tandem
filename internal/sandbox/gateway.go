// Package sandbox confines a session's agent to a container without a network
// and mediates everything it may reach outside it (docs/sandboxes.md).
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/messaging"
)

const (
	// MCPPath prefixes the sandbox's remote MCP servers on the gateway.
	MCPPath = "/sandbox/mcp/"
	// TargetSuffix marks a CONNECT authority as an access target alias.
	TargetSuffix = ".target.tandem"

	maxAPIBody = 1 << 20
	// maxArtifactBody fits the largest artifact with its JSON escaping.
	maxArtifactBody = 4 * artifacts.MaxBytes
	dialTimeout     = 20 * time.Second
)

// apiRoutes are the daemon routes a sandboxed session may call. The list is
// closed: a new daemon route is unreachable until it is judged safe here.
// Left out on purpose, because they act outside the sandbox: scripts, browser
// and secret tools, paddler proposals, and triggers and intents, which can
// prompt other sessions.
var apiRoutes = map[string]bool{
	"/internal/attention":             true,
	"/internal/messages/directory":    true,
	"/internal/messages/send":         true,
	"/internal/messages/request_link": true,
	"/internal/messages/set_card":     true,
}

// artifactRoutes are added for a sandbox with `artifacts: true`. The artifact
// service itself holds a sandboxed session to its own paddler's artifacts.
var artifactRoutes = map[string]bool{
	artifacts.Path + "publish":   true,
	artifacts.Path + "list":      true,
	artifacts.Path + "read":      true,
	artifacts.Path + "revisions": true,
}

var paddlerOps = []string{
	"memory_add", "memory_patch", "memory_remove", "note_read", "note_write",
	"timer_set", "timer_list", "timer_cancel",
	"collection_put", "collection_patch", "collection_get", "collection_delete",
	"collection_list", "collection_query", "collection_configure",
}

func init() {
	for _, op := range paddlerOps {
		apiRoutes["/internal/paddlers/"+op] = true
	}
}

// Dialer opens a connection to host:port.
type Dialer func(ctx context.Context, address string) (net.Conn, error)

// Gateway serves one session's private socket. Which socket a request arrived
// on is what identifies the session; nothing the sandbox sends does.
type Gateway struct {
	SessionID string
	// Token is the daemon's own token, added to permitted API calls here and
	// never revealed to the sandbox.
	Token string
	API   http.Handler
	// Inference serves /v1/ with InferenceKey, when set.
	Inference    http.Handler
	InferenceKey string
	// Allow lists permitted outbound destinations as host:port, where host
	// may start with "*.".
	Allow []string
	MCP   map[string]*MCPProxy
	// Target resolves an access target alias to a connection, refusing one
	// the session has not been granted.
	Target Dialer
	// AccessTools serves AccessPath when the sandbox has access groups.
	AccessTools *accessTools
	// Artifacts permits artifactRoutes.
	Artifacts bool

	// lookup and dial are replaced by tests.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	dial   Dialer
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		g.connect(w, r)
	case r.URL.IsAbs():
		g.refuse(w, "egress", r.URL.Host, "only HTTPS is available from this sandbox")
	case r.URL.Path == AccessPath && g.AccessTools != nil:
		g.AccessTools.serve(w, r)
	case strings.HasPrefix(r.URL.Path, MCPPath):
		name := strings.TrimPrefix(r.URL.Path, MCPPath)
		if proxy := g.MCP[name]; proxy != nil {
			proxy.serve(w, r, g.SessionID)
			return
		}
		g.refuse(w, "mcp", name, "no such MCP server in this sandbox")
	case g.Inference != nil && strings.HasPrefix(r.URL.Path, "/v1/"):
		out := r.Clone(r.Context())
		out.Header = http.Header{"Authorization": {"Bearer " + g.InferenceKey}, "Content-Type": {"application/json"}}
		g.Inference.ServeHTTP(w, out)
	case g.API != nil && apiRoutes[r.URL.Path] && r.Method == http.MethodPost:
		limit := int64(maxAPIBody)
		if r.URL.Path == messaging.Path+"send" {
			limit = messaging.MaxSendBytes // it can carry a file
		}
		g.api(w, r, limit)
	case g.API != nil && g.Artifacts && artifactRoutes[r.URL.Path] && r.Method == http.MethodPost:
		g.api(w, r, maxArtifactBody)
	default:
		g.refuse(w, "api", r.URL.Path, "not available in this sandbox")
	}
}

func (g *Gateway) refuse(w http.ResponseWriter, kind, target, reason string) {
	slog.Warn("sandbox request refused", "session_id", g.SessionID, "kind", kind, "target", target, "reason", reason)
	writeError(w, http.StatusForbidden, reason)
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// api forwards a permitted call as this session. The body is rebuilt so its
// only session ID is the pinned one: Go's JSON decoder matches field names
// case-insensitively, so every spelling the sandbox sent is dropped.
func (g *Gateway) api(w http.ResponseWriter, r *http.Request, limit int64) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&body); err != nil || body == nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return
	}
	for key := range body {
		if strings.EqualFold(key, "sessionId") {
			delete(body, key)
		}
	}
	body["sessionId"], _ = json.Marshal(g.SessionID)
	raw, err := json.Marshal(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), http.MethodPost, r.URL.Path, bytes.NewReader(raw))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Authorization", "Bearer "+g.Token)
	g.API.ServeHTTP(w, out)
}

func (g *Gateway) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(strings.ToLower(r.Host))
	if err != nil {
		writeError(w, http.StatusBadRequest, "CONNECT needs host:port")
		return
	}
	address := net.JoinHostPort(strings.TrimSuffix(host, "."), port)
	kind := "egress"
	var conn net.Conn
	ctx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	defer cancel()
	if alias, ok := strings.CutSuffix(host, TargetSuffix); ok {
		kind, address = "target", alias
		if g.Target == nil {
			err = errors.New("this sandbox has no access targets")
		} else {
			conn, err = g.Target(ctx, alias)
		}
	} else if !allowed(g.Allow, address) {
		err = fmt.Errorf("%s is not on this sandbox's network allowlist", address)
	} else {
		conn, err = g.dialPublic(ctx, address)
	}
	if err != nil {
		g.refuse(w, kind, address, err.Error())
		return
	}
	defer conn.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot tunnel this connection")
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	started := time.Now()
	slog.Info("sandbox connection opened", "session_id", g.SessionID, "kind", kind, "target", address)
	sent, received := pipe(client, buffered, conn)
	slog.Info("sandbox connection closed", "session_id", g.SessionID, "kind", kind, "target", address,
		"bytes_sent", sent, "bytes_received", received, "duration_ms", time.Since(started).Milliseconds())
}

// pipe copies both ways until both directions end, passing half-closes on.
func pipe(client net.Conn, fromClient io.Reader, upstream net.Conn) (sent, received int64) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sent, _ = io.Copy(upstream, fromClient)
		closeWrite(upstream)
	}()
	received, _ = io.Copy(client, upstream)
	closeWrite(client)
	// The upstream is finished, so nothing more the client sends matters.
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	wg.Wait()
	return sent, received
}

func closeWrite(c net.Conn) {
	if half, ok := c.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
		return
	}
	_ = c.Close()
}

func allowed(allow []string, address string) bool {
	for _, entry := range allow {
		if entry == address {
			return true
		}
		if suffix, ok := strings.CutPrefix(entry, "*"); ok && strings.HasSuffix(address, suffix) && len(address) > len(suffix) {
			return true
		}
	}
	return false
}

// dialPublic connects to a permitted host by an address it resolved and
// checked itself, so a name cannot be pointed at the host's LAN or tailnet,
// including between the check and the dial.
func (g *Gateway) dialPublic(ctx context.Context, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	lookup, dial := g.lookup, g.dial
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if dial == nil {
		dial = func(ctx context.Context, address string) (net.Conn, error) {
			return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", address)
		}
	}
	addresses, err := lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, ip := range addresses {
		if !publicAddress(ip) {
			return nil, fmt.Errorf("%s resolves to %s, which is not a public address", host, ip)
		}
	}
	err = fmt.Errorf("%s has no addresses", host)
	for _, ip := range addresses {
		var conn net.Conn
		if conn, err = dial(ctx, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

var nonPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4",
		// IPv6 forms that carry an IPv4 destination.
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "2002::/16",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
