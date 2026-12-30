package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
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

const (
	maxMCPBody = 8 << 20
	// maxMCPResponse bounds one message from a server, which can carry images.
	maxMCPResponse = 32 << 20

	methodCall       = "tools/call"
	methodList       = "tools/list"
	methodDiscover   = "server/discover"
	methodInitialize = "initialize"
	methodElicit     = "elicitation/create"
	methodCancelled  = "notifications/cancelled"
	methodProgress   = "notifications/progress"

	// From protocol 2026-07-28 on, each request carries these in its _meta.
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"

	headerSession = "Mcp-Session-Id"
	headerVersion = "Mcp-Protocol-Version"
	headerParam   = "Mcp-Param-"

	codeUnknownMethod = -32601
	codeInvalidParams = -32602
	codeInternal      = -32603
)

// MCPProxy forwards a sandbox's calls to one remote MCP server, adding the
// credentials on the host and limiting which tools exist. Towards the server
// it is the client that answers questions for the user: the agent neither
// sees one nor can answer it.
type MCPProxy struct {
	Name   string
	Server config.SandboxMCPServer
	// Client must have no overall timeout: a call waits for the user.
	Client *http.Client

	// questions is nil where no user can be asked.
	questions *questions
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

type listParams struct {
	Cursor json.RawMessage `json:"cursor,omitempty"`
	Meta   json.RawMessage `json:"_meta,omitempty"`
}

type initializeParams struct {
	ProtocolVersion json.RawMessage `json:"protocolVersion,omitempty"`
	Capabilities    json.RawMessage `json:"capabilities"`
	ClientInfo      json.RawMessage `json:"clientInfo,omitempty"`
	Meta            json.RawMessage `json:"_meta,omitempty"`
}

// serve handles one Streamable HTTP request. The upstream message is always
// re-encoded from the fields checked here, so the server cannot read a tool
// name out of the raw body that differs from the one that was permitted.
func (p *MCPProxy) serve(w http.ResponseWriter, r *http.Request, sessionID string) {
	log := slog.With("session_id", sessionID, "mcp_server", p.Name)
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		// The spec lets a server offer no standalone event stream.
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	header := http.Header{}
	for _, name := range []string{"Accept", headerSession, headerVersion} {
		if value := r.Header.Get(name); value != "" {
			header.Set(name, value)
		}
	}
	if r.Method == http.MethodDelete {
		x := p.exchange(w, r, rpcRequest{}, header, log)
		defer x.cancel(nil)
		x.send(http.MethodDelete, nil)
		return
	}
	// Read to the end, or the server would not notice the agent hanging up.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPBody))
	var msg rpcRequest
	if err != nil || json.Unmarshal(raw, &msg) != nil {
		writeError(w, http.StatusBadRequest, "body must be one JSON-RPC message")
		return
	}
	msg.JSONRPC = "2.0"
	var call toolCall
	var version string
	var token json.RawMessage
	switch {
	case msg.Method == "":
		// The server's questions never reach the agent, so this is an attempt
		// to answer one unasked.
		log.Warn("sandbox MCP reply refused")
		writeError(w, http.StatusBadRequest, "Tandem answers this server's requests; replies from the sandbox are refused")
		return
	case msg.Method == methodCall:
		if err := json.Unmarshal(msg.Params, &call); err != nil {
			rpcFail(w, msg.ID, codeInvalidParams, "invalid tools/call params")
			return
		}
		if !slices.Contains(p.Server.Tools, call.Name) {
			log.Warn("sandbox MCP tool refused", "tool", call.Name)
			rpcFail(w, msg.ID, codeInvalidParams, fmt.Sprintf("tool %q is not available in this sandbox", call.Name))
			return
		}
		if answersItself(msg.Params) {
			log.Warn("sandbox MCP self-answer refused", "tool", call.Name)
			rpcFail(w, msg.ID, codeInvalidParams, "only the user can answer this server's questions; inputResponses and requestState are refused")
			return
		}
		if call.Meta, version, token, err = p.requestMeta(call.Meta); err != nil {
			rpcFail(w, msg.ID, codeInvalidParams, "invalid _meta")
			return
		}
		msg.Params, _ = json.Marshal(call)
		log.Info("sandbox MCP tool called", "tool", call.Name)
	case msg.Method == methodInitialize:
		var params initializeParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			rpcFail(w, msg.ID, codeInvalidParams, "invalid initialize params")
			return
		}
		params.Capabilities = p.capabilities()
		msg.Params, _ = json.Marshal(params)
	case msg.Method == "ping", msg.Method == methodList, msg.Method == methodDiscover:
		if len(msg.Params) == 0 {
			break
		}
		var params listParams
		err := json.Unmarshal(msg.Params, &params)
		if err == nil {
			params.Meta, version, _, err = p.requestMeta(params.Meta)
		}
		if err != nil {
			rpcFail(w, msg.ID, codeInvalidParams, "invalid "+msg.Method+" params")
			return
		}
		msg.Params, _ = json.Marshal(params)
	case strings.HasPrefix(msg.Method, "notifications/"):
		if msg.Method == methodCancelled && p.questions != nil {
			var params struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &params) == nil {
				p.questions.withdraw(p.callKey(header, params.RequestID))
			}
		}
	default:
		// Resources and prompts are unfiltered reads of the server.
		rpcFail(w, msg.ID, codeUnknownMethod, "method not available in this sandbox: "+msg.Method)
		return
	}
	if version != "" {
		// Servers compare these with the body, so they come from the checked one.
		header.Set(headerVersion, version)
		header.Set("Mcp-Method", msg.Method)
		if msg.Method == methodCall {
			header.Set("Mcp-Name", headerValue(call.Name))
			for name, values := range r.Header {
				if strings.HasPrefix(name, headerParam) {
					header[name] = values
				}
			}
		}
	}
	x := p.exchange(w, r, msg, header, log)
	x.out.token = token
	x.run(msg, call)
}

// answersItself reports whether tools/call params carry answers to a server's
// questions, in any spelling a lenient server might accept.
func answersItself(raw json.RawMessage) bool {
	var params map[string]json.RawMessage
	_ = json.Unmarshal(raw, &params)
	for name := range params {
		if strings.EqualFold(name, "inputResponses") || strings.EqualFold(name, "requestState") {
			return true
		}
	}
	return false
}

// capabilities is what the server is told its client can do, whatever the
// agent declared.
func (p *MCPProxy) capabilities() json.RawMessage {
	if p.questions == nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(`{"elicitation":{"form":{}}}`)
}

// requestMeta puts the gateway's capabilities in a request's _meta if its
// protocol has them there. It also returns the protocol version, empty before
// 2026-07-28, and the progress token.
func (p *MCPProxy) requestMeta(raw json.RawMessage) (out json.RawMessage, version string, token json.RawMessage, err error) {
	if len(raw) == 0 {
		return nil, "", nil, nil
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, "", nil, err
	}
	token = meta["progressToken"]
	if meta[metaVersion] == nil && meta[metaCapabilities] == nil {
		return raw, "", token, nil
	}
	if meta[metaVersion] != nil {
		if err := json.Unmarshal(meta[metaVersion], &version); err != nil {
			return nil, "", nil, err
		}
	}
	meta[metaCapabilities] = p.capabilities()
	out, err = json.Marshal(meta)
	return out, version, token, err
}

// headerValue encodes a value for an Mcp-Name header as the spec asks.
func headerValue(value string) string {
	plain := value == strings.TrimSpace(value) && !(strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?="))
	for i := 0; plain && i < len(value); i++ {
		plain = value[i] == '\t' || value[i] >= ' ' && value[i] <= '~'
	}
	if plain {
		return value
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

func rpcFail(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(rpcReply(id, "error", rpcError{code, message}))
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcReply encodes a JSON-RPC response; key is "result" or "error".
func rpcReply(id json.RawMessage, key string, value any) []byte {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, key: value})
	return raw
}

// do sends one HTTP request to the server with its credentials. Errors are
// logged here and worded for the agent.
func (p *MCPProxy) do(ctx context.Context, method string, body []byte, header http.Header, log *slog.Logger) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.Server.URL, bytes.NewReader(body))
	if err != nil {
		log.Error("sandbox MCP server is misconfigured", "error", err)
		return nil, errors.New("MCP server is misconfigured")
	}
	req.Header = header.Clone()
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
			return nil, errors.New("the credential for this MCP server is not available on the host")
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
		if !errors.Is(ctx.Err(), context.Canceled) {
			log.Warn("sandbox MCP request failed", "error", err)
		}
		return nil, errors.New("MCP server unreachable")
	}
	if resp.StatusCode >= 300 {
		log.Warn("sandbox MCP server returned an error", "status", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, errors.New("MCP server answered with a redirect")
	}
	return resp, nil
}

// filterTools removes unlisted tools from a tools/list response.
func (p *MCPProxy) filterTools(msg map[string]json.RawMessage) error {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(msg["result"], &result); err != nil {
		return err
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(result["tools"], &tools); err != nil {
		return err
	}
	kept := []json.RawMessage{}
	for _, tool := range tools {
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(tool, &named); err != nil {
			return err
		}
		if slices.Contains(p.Server.Tools, named.Name) {
			kept = append(kept, tool)
		}
	}
	result["tools"], _ = json.Marshal(kept)
	var err error
	msg["result"], err = json.Marshal(result)
	return err
}

// filterDiscovery leaves only what works through the gateway in a
// server/discover response: calling tools.
func filterDiscovery(msg map[string]json.RawMessage) error {
	var result, offered map[string]json.RawMessage
	if err := json.Unmarshal(msg["result"], &result); err != nil {
		return err
	}
	if err := json.Unmarshal(result["capabilities"], &offered); err != nil {
		return err
	}
	result["capabilities"] = json.RawMessage(`{}`)
	if offered["tools"] != nil {
		result["capabilities"] = json.RawMessage(`{"tools":{}}`)
	}
	var err error
	msg["result"], err = json.Marshal(result)
	return err
}
