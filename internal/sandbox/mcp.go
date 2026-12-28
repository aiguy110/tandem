package sandbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/aiguy110/tandem/internal/config"
)

const maxMCPBody = 8 << 20

// MCPProxy forwards a sandbox's calls to one remote MCP server, adding the
// credentials on the host and limiting which tools exist.
type MCPProxy struct {
	Name   string
	Server config.SandboxMCPServer
	Client *http.Client
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type toolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// serve handles one Streamable HTTP request. The upstream message is always
// re-encoded from the fields checked here, so the server cannot read a tool
// name out of the raw body that differs from the one that was permitted.
func (p *MCPProxy) serve(w http.ResponseWriter, r *http.Request, sessionID string) {
	log := slog.With("session_id", sessionID, "mcp_server", p.Name)
	if r.Method == http.MethodDelete {
		p.forward(w, r, nil, false, log)
		return
	}
	if r.Method != http.MethodPost {
		// The spec lets a server offer no standalone event stream.
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var msg rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMCPBody)).Decode(&msg); err != nil {
		writeError(w, http.StatusBadRequest, "body must be one JSON-RPC message")
		return
	}
	msg.JSONRPC = "2.0"
	switch {
	case msg.Method == "tools/call":
		var call toolCall
		if err := json.Unmarshal(msg.Params, &call); err != nil {
			rpcFail(w, msg.ID, -32602, "invalid tools/call params")
			return
		}
		if !slices.Contains(p.Server.Tools, call.Name) {
			log.Warn("sandbox MCP tool refused", "tool", call.Name)
			rpcFail(w, msg.ID, -32602, fmt.Sprintf("tool %q is not available in this sandbox", call.Name))
			return
		}
		msg.Params, _ = json.Marshal(call)
		log.Info("sandbox MCP tool called", "tool", call.Name)
	case msg.Method == "initialize", msg.Method == "ping", msg.Method == "tools/list", strings.HasPrefix(msg.Method, "notifications/"):
	default:
		// Resources and prompts are unfiltered reads of the server.
		rpcFail(w, msg.ID, -32601, "method not available in this sandbox: "+msg.Method)
		return
	}
	body, err := json.Marshal(msg)
	if err != nil {
		writeError(w, http.StatusBadRequest, "body must be one JSON-RPC message")
		return
	}
	p.forward(w, r, body, msg.Method == "tools/list", log)
}

func rpcFail(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (p *MCPProxy) forward(w http.ResponseWriter, r *http.Request, body []byte, filter bool, log *slog.Logger) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, p.Server.URL, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadGateway, "MCP server is misconfigured")
		return
	}
	for _, name := range []string{"Accept", "Mcp-Session-Id", "Mcp-Protocol-Version"} {
		if value := r.Header.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range p.Server.Headers {
		req.Header.Set(name, value)
	}
	// Read per request, so replacing the file rotates the credential.
	for name, secret := range p.Server.SecretHeaders {
		value, err := config.ReadSecretFile(secret.File)
		if err != nil {
			log.Error("sandbox MCP credential unavailable", "header", name, "error", err)
			writeError(w, http.StatusBadGateway, "the credential for this MCP server is not available on the host")
			return
		}
		req.Header.Set(name, secret.Prefix+value)
	}
	client := http.Client{}
	if p.Client != nil {
		client = *p.Client
	}
	// Following a redirect could carry the credential to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			log.Warn("sandbox MCP request failed", "error", err)
		}
		writeError(w, http.StatusBadGateway, "MCP server unreachable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Warn("sandbox MCP server returned an error", "status", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		writeError(w, http.StatusBadGateway, "MCP server answered with a redirect")
		return
	}
	for _, name := range []string{"Content-Type", "Mcp-Session-Id"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	if filter && resp.StatusCode < 300 {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPBody+1))
		if err == nil && len(raw) > maxMCPBody {
			err = errors.New("tool list is too large")
		}
		if err == nil {
			raw, err = p.filterList(raw, strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"))
		}
		if err != nil {
			log.Warn("sandbox MCP tool list unreadable", "error", err)
			writeError(w, http.StatusBadGateway, "MCP server returned an unreadable tool list")
			return
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}
	w.WriteHeader(resp.StatusCode)
	flush := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			_ = flush.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

// filterList removes unlisted tools from a tools/list response, either plain
// JSON or a server-sent event stream.
func (p *MCPProxy) filterList(raw []byte, events bool) ([]byte, error) {
	if !events {
		return p.filterMessage(raw)
	}
	var out bytes.Buffer
	var data []string
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		filtered, err := p.filterMessage([]byte(strings.Join(data, "\n")))
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "event: message\ndata: %s\n\n", filtered)
		data = nil
		return nil
	}
	scan := bufio.NewScanner(bytes.NewReader(raw))
	scan.Buffer(nil, maxMCPBody+1)
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			if err := flush(); err != nil {
				return nil, err
			}
		} else if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (p *MCPProxy) filterMessage(raw []byte) ([]byte, error) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, err
	}
	if msg["result"] == nil {
		return json.Marshal(msg)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(msg["result"], &result); err != nil {
		return nil, err
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(result["tools"], &tools); err != nil {
		return nil, err
	}
	kept := []json.RawMessage{}
	for _, tool := range tools {
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(tool, &named); err != nil {
			return nil, err
		}
		if slices.Contains(p.Server.Tools, named.Name) {
			kept = append(kept, tool)
		}
	}
	result["tools"], _ = json.Marshal(kept)
	msg["result"], _ = json.Marshal(result)
	return json.Marshal(msg)
}
