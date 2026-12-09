// Package identitymcp implements the internal MCP bridge (tandem-identities)
// that lets ACP agents propose identities and edit their identity's memory.
// It is a thin stdio JSON-RPC server: each tool call is POSTed to the daemon's
// /internal/identities/<op> with the agent's session ID, and the daemon
// decides whether the session may do it.
package identitymcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Tool names exposed to agents.
const (
	ToolPropose      = "identities_propose"
	ToolMemoryAdd    = "memory_add"
	ToolMemoryPatch  = "memory_patch"
	ToolMemoryRemove = "memory_remove"
)

// Path is the daemon route prefix the tools call.
const Path = "/internal/identities/"

// endpoints maps a tool to its daemon operation.
var endpoints = map[string]string{
	ToolPropose: "propose", ToolMemoryAdd: "memory_add", ToolMemoryPatch: "memory_patch", ToolMemoryRemove: "memory_remove",
}

// Config identifies the calling agent and the daemon to call.
type Config struct {
	ControlURL string
	Token      string
	SessionID  string
	HTTPClient *http.Client
}

type server struct {
	cfg Config
	out io.Writer
	mu  sync.Mutex
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// Run serves newline-delimited MCP JSON-RPC until input closes or ctx ends.
func Run(ctx context.Context, in io.Reader, out io.Writer, cfg Config) error {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	s := &server{cfg: cfg, out: out}
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	var calls sync.WaitGroup
	for scan.Scan() {
		line := append([]byte(nil), scan.Bytes()...)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		calls.Add(1)
		go func() { defer calls.Done(); s.handle(ctx, line) }()
	}
	if err := scan.Err(); err != nil {
		return err
	}
	calls.Wait()
	return nil
}

func (s *server) handle(ctx context.Context, line []byte) {
	var req request
	if json.Unmarshal(line, &req) != nil {
		return
	}
	switch req.Method {
	case "notifications/initialized":
		return
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		s.result(req.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "tandem-identities", "version": "0.1.0"}})
	case "ping":
		s.result(req.ID, map[string]any{})
	case "tools/list":
		s.result(req.ID, map[string]any{"tools": toolDeclarations()})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil || endpoints[p.Name] == "" {
			s.rpcError(req.ID, -32602, "unknown tool: "+p.Name)
			return
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage(`{}`)
		}
		var args map[string]any
		if json.Unmarshal(p.Arguments, &args) != nil || args == nil {
			s.rpcError(req.ID, -32602, "tool arguments must be an object")
			return
		}
		value, err := s.call(ctx, p.Name, args)
		if err != nil {
			s.result(req.ID, toolError(err.Error()))
			return
		}
		s.result(req.ID, toolResult(value))
	default:
		if len(req.ID) > 0 {
			s.rpcError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

// call POSTs the tool arguments, plus the caller's sessionId, to the daemon.
// A non-2xx response carries {"error":"<detail>"}.
func (s *server) call(ctx context.Context, tool string, args map[string]any) (any, error) {
	if s.cfg.ControlURL == "" {
		return nil, errors.New("TANDEM_CONTROL_URL not set")
	}
	args["sessionId"] = s.cfg.SessionID
	data, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(s.cfg.ControlURL, "/") + Path + endpoints[tool]
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("identities request failed: %w", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read identities response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := strings.TrimSpace(string(responseBody))
		var problem struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(responseBody, &problem) == nil && problem.Error != "" {
			message = problem.Error
		}
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return nil, errors.New(message)
	}
	if len(bytes.TrimSpace(responseBody)) == 0 {
		return map[string]any{}, nil
	}
	var value any
	if err := json.Unmarshal(responseBody, &value); err != nil {
		return nil, errors.New("identities service returned invalid JSON")
	}
	return value, nil
}

func toolResult(value any) map[string]any {
	data, _ := json.Marshal(value)
	return map[string]any{"content": []any{map[string]string{"type": "text", "text": string(data)}}, "structuredContent": value}
}

func toolError(message string) map[string]any {
	return map[string]any{"content": []any{map[string]string{"type": "text", "text": message}}, "structuredContent": map[string]any{"error": message}, "isError": true}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func tool(name, desc string, props map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return map[string]any{"name": name, "description": desc, "inputSchema": schema}
}

const reason = "Why this belongs in memory (recorded in the commit and audit log)."

func toolDeclarations() []any {
	return []any{
		tool(ToolPropose, "Propose a standing Tandem identity: a long-lived role with a charter and memory that starts sessions to do its work. The draft waits for a human to review, edit, and approve it; this call returns at once with {proposalId, status: \"pending\"}. identityMd is the identity.md file: YAML frontmatter between leading `---` lines (name, card, profile, permissionMode, workspaces, defaultRepo, session: per-wake|daily|persistent) followed by the markdown charter.",
			map[string]any{
				"slug":       str("Identifier: lowercase letters, digits and hyphens, at most 48 characters, e.g. release-manager."),
				"identityMd": str("Full identity.md text: frontmatter plus charter."),
				"memoryMd":   str("Initial MEMORY.md text: durable facts the role should start with (optional)."),
				"home":       str("Absolute path of a repo to keep the identity in (<repo>/.tandem/identities/<slug>/); omit for the home-base."),
				"promote":    map[string]any{"type": "boolean", "description": "Make this session the identity's first primary session when approved (set when asked to make yourself a standing identity)."},
			}, "slug", "identityMd"),
		tool(ToolMemoryAdd, "Append an entry to your identity's MEMORY.md. Use it for durable facts, decisions, and preferences future sessions of this identity need; not for transient task state. The memory is capped: a write that would exceed the cap is rejected with the current contents, so consolidate with memory_patch or memory_remove first. Only available to sessions of an identity.",
			map[string]any{"text": str("Text to append (markdown)."), "reason": str(reason)}, "text", "reason"),
		tool(ToolMemoryPatch, "Replace text in your identity's MEMORY.md. `old` must match exactly once. Only available to sessions of an identity.",
			map[string]any{"old": str("Exact existing text to replace; must occur exactly once."), "new": str("Replacement text."), "reason": str(reason)}, "old", "new", "reason"),
		tool(ToolMemoryRemove, "Remove text from your identity's MEMORY.md. `text` must match exactly once. Only available to sessions of an identity.",
			map[string]any{"text": str("Exact existing text to remove; must occur exactly once."), "reason": str(reason)}, "text", "reason"),
	}
}

func (s *server) result(id json.RawMessage, value any) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": idValue(id), "result": value})
}
func (s *server) rpcError(id json.RawMessage, code int, message string) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": idValue(id), "error": map[string]any{"code": code, "message": message}})
}
func idValue(raw json.RawMessage) any { var v any; _ = json.Unmarshal(raw, &v); return v }
func (s *server) write(v any)         { s.mu.Lock(); defer s.mu.Unlock(); _ = json.NewEncoder(s.out).Encode(v) }
