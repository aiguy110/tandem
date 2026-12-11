// Package identitymcp implements the internal MCP bridge (tandem-identities)
// that lets ACP agents propose identities and triggers, edit their identity's
// memory, and set their identity's timers and standing intents.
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

	ToolTriggersPropose = "triggers_propose"
	ToolTriggersList    = "triggers_list"
	ToolTimerSet        = "timer_set"
	ToolTimerList       = "timer_list"
	ToolTimerCancel     = "timer_cancel"
	ToolIntentCreate    = "intent_create"
	ToolIntentList      = "intent_list"
	ToolIntentCancel    = "intent_cancel"
)

// Path is the daemon route prefix the tools call.
const Path = "/internal/identities/"

// MemoryLimit is the byte cap on an identity's MEMORY.md.
const MemoryLimit = 12288

// endpoints maps a tool to its daemon operation.
var endpoints = map[string]string{
	ToolPropose: "propose", ToolMemoryAdd: "memory_add", ToolMemoryPatch: "memory_patch", ToolMemoryRemove: "memory_remove",
	ToolTriggersPropose: ToolTriggersPropose, ToolTriggersList: ToolTriggersList,
	ToolTimerSet: ToolTimerSet, ToolTimerList: ToolTimerList, ToolTimerCancel: ToolTimerCancel,
	ToolIntentCreate: ToolIntentCreate, ToolIntentList: ToolIntentList, ToolIntentCancel: ToolIntentCancel,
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

const matchDesc = "Which events match, with no model call: {kind, fields?, scope?, keywords?}. kind is one of session_idle, session_requires_action, turn_ended (fields sessionId, sessionName, repo, identity, plus title / stopReason), message_received (fields to, from, messageKind, threadId; keywords match the body only for messages your identity received), script_reported (fields repo, script, outcome, wake), timer_fired (fields identity, timerId). fields are exact string equality. scope is own (default for identity sessions: events about your identity or its sessions), any, session:<id>, identity:<slug> or repo:<absolute path>. keywords is an OR of groups, each group an AND of case-insensitive whole-word terms, e.g. [[\"embassy\",\"appointment\"],[\"visa\"]]."

func object(desc string) map[string]any { return map[string]any{"type": "object", "description": desc} }

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func toolDeclarations() []any {
	return []any{
		tool(ToolPropose, "Propose a standing Tandem identity: a long-lived role with a charter and memory that starts sessions to do its work. The draft waits for a human to review and approve it; this call returns at once with {proposalId, status: \"pending\"}. To change a pending draft (for example after the user asks for edits), call again with its proposalId and the complete new texts; the user sees the revision in place. identityMd is the identity.md file: YAML frontmatter between leading `---` lines followed by the markdown charter. Frontmatter fields: name, card (one line), profile (a saved launch profile id or unique name; omit for the repo's most recent), permissionMode (the harness's permission mode id, e.g. Claude's default, acceptEdits or bypassPermissions; omit for the profile's), workspaces, defaultRepo, session (per-wake, daily, or persistent; default persistent), and wake. wake declares how the identity wakes and goes live with the approval: schedules is a list of {name, cron (five-field cron or \"every <duration>\", at least 5 minutes apart), timezone?, note}; triggers is a list of {name, match, action?, debounceSec?, maxPerHour?} as in triggers_propose, where an omitted action wakes this identity. Polling external systems (Jira, CI) belongs in a scheduled repository script whose wake profile is identity:<slug>. The tandem skill (~/.agents/skills/tandem) has worked examples.",
			map[string]any{
				"slug":       str("Identifier: lowercase letters, digits and hyphens, at most 48 characters, e.g. release-manager."),
				"identityMd": str("Full identity.md text: frontmatter plus charter."),
				"memoryMd":   str(fmt.Sprintf("Initial MEMORY.md text: durable facts the role should start with (optional). MEMORY.md is capped at %d bytes, and later memory_add calls share that cap, so leave room.", MemoryLimit)),
				"home":       str("Absolute path of a repo to keep the identity in (<repo>/.tandem/identities/<slug>/); omit for the home-base."),
				"promote":    map[string]any{"type": "boolean", "description": "Make this session the identity's first primary session when approved (set when asked to make yourself a standing identity). The session keeps its own context and does not receive the charter; the session policy decides when a wake replaces it with a fresh primary (per-wake: next idle wake; daily: first wake on a later day; persistent: only when the user rotates it)."},
				"proposalId": str("Revise this pending proposal of yours instead of creating a new one. Pass the complete new slug, identityMd, memoryMd, home and promote."),
			}, "slug", "identityMd"),
		tool(ToolMemoryAdd, "Append an entry to your identity's MEMORY.md. Use it for durable facts, decisions, and preferences future sessions of this identity need; not for transient task state. The memory is capped: a write that would exceed the cap is rejected with the current contents, so consolidate with memory_patch or memory_remove first. Only available to sessions of an identity.",
			map[string]any{"text": str("Text to append (markdown)."), "reason": str(reason)}, "text", "reason"),
		tool(ToolMemoryPatch, "Replace text in your identity's MEMORY.md. `old` must match exactly once. Only available to sessions of an identity.",
			map[string]any{"old": str("Exact existing text to replace; must occur exactly once."), "new": str("Replacement text."), "reason": str(reason)}, "old", "new", "reason"),
		tool(ToolMemoryRemove, "Remove text from your identity's MEMORY.md. `text` must match exactly once. Only available to sessions of an identity.",
			map[string]any{"text": str("Exact existing text to remove; must occur exactly once."), "reason": str(reason)}, "text", "reason"),
		tool(ToolTriggersPropose, "Propose a trigger: when matching events happen, Tandem acts without anyone asking. The proposal waits for the user to review, edit, and approve it; this call returns at once with {triggerId, status: \"proposed\"} and nothing fires until approved. Matches inside the debounce window coalesce into one fire listing up to 20 events; a trigger that exceeds maxPerHour stops and escalates to the user. A trigger proposed by an identity session belongs to that identity and may only wake that identity.",
			map[string]any{
				"name":        str("Short name shown to the user (at most 80 characters)."),
				"match":       object(matchDesc),
				"action":      object("What to do on a fire: {type: \"wake_identity\", slug, prompt?} adds an item to the identity's inbox; {type: \"prompt_session\", sessionId, prompt} queues a prompt on a live session; {type: \"run_script\", repo, script, args?} runs a repository automation script with its own approvals; {type: \"notify\", title, message?} posts a short notification card (title at most 80 characters)."),
				"debounceSec": integer("Trailing debounce window in seconds, 0 to 3600 (default 30)."),
				"maxPerHour":  integer("Fire budget per hour, 1 to 60 (default 6)."),
				"reason":      str("Why this trigger helps; shown to the user with the proposal."),
			}, "name", "match", "action", "reason"),
		tool(ToolTriggersList, "List the triggers owned by your identity (or, outside an identity, the user's), with status, fire counts and pending matches.", map[string]any{}),
		tool(ToolTimerSet, "Set a timer on your identity: at the time, a timer_fired item with your note arrives in your identity's inbox and wakes it (even in a later session). Fires between 1 minute and 1 year from now; at most 50 armed timers. Only available to sessions of an identity.",
			map[string]any{
				"at":   str("When to fire, RFC 3339 (e.g. 2026-12-11T09:00:00-05:00). Give at or in."),
				"in":   str("Delay from now, e.g. 90m, 36h or 2d. Give at or in."),
				"note": str("What to do when it fires (at most 500 characters)."),
			}, "note"),
		tool(ToolTimerList, "List your identity's armed timers and those that fired or were cancelled in the last 7 days. Only available to sessions of an identity.", map[string]any{}),
		tool(ToolTimerCancel, "Cancel one of your identity's armed timers. Only available to sessions of an identity.", map[string]any{"id": str("Timer id from timer_set or timer_list.")}, "id"),
		tool(ToolIntentCreate, "Create a standing intent: an event-conditioned reminder for your identity. When a matching event happens, inject (default) adds a short hidden note to your identity's next prompt; wake puts an intent_fired item in its inbox. After a fire it cools down, and it ends after maxFires fires or when it expires. Only the user or your identity can cancel it. Only available to sessions of an identity.",
			map[string]any{
				"description": str("What to remember and why (at most 300 characters); it is the note's text."),
				"match":       object(matchDesc),
				"action":      str("inject (default) or wake."),
				"cooldown":    str("Quiet period after each fire, e.g. 24h (default) or 2d."),
				"maxFires":    integer("Fires before the intent is done, 1 to 100 (default 3)."),
				"expiresIn":   str("Lifetime, e.g. 30d (default 90d, at most 365d)."),
			}, "description", "match"),
		tool(ToolIntentList, "List your identity's live standing intents and those that finished in the last 7 days. Only available to sessions of an identity.", map[string]any{}),
		tool(ToolIntentCancel, "Cancel one of your identity's standing intents. Only available to sessions of an identity.", map[string]any{"id": str("Intent id from intent_create or intent_list.")}, "id"),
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
