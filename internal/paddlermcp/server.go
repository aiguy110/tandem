// Package paddlermcp implements the internal MCP bridge (tandem-paddlers)
// that lets ACP agents propose paddlers and triggers, edit their paddler's
// memory, and set their paddler's timers and standing intents.
// It is a thin stdio JSON-RPC server: each tool call is POSTed to the daemon's
// /internal/paddlers/<op> with the agent's session ID, and the daemon
// decides whether the session may do it.
package paddlermcp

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
	ToolPropose      = "paddlers_propose"
	ToolMemoryAdd    = "memory_add"
	ToolMemoryPatch  = "memory_patch"
	ToolMemoryRemove = "memory_remove"
	ToolNoteRead     = "note_read"
	ToolNoteWrite    = "note_write"

	ToolTriggersPropose = "triggers_propose"
	ToolTriggersList    = "triggers_list"
	ToolTimerSet        = "timer_set"
	ToolTimerList       = "timer_list"
	ToolTimerCancel     = "timer_cancel"
	ToolIntentCreate    = "intent_create"
	ToolIntentList      = "intent_list"
	ToolIntentCancel    = "intent_cancel"

	ToolCollectionPut       = "collection_put"
	ToolCollectionPatch     = "collection_patch"
	ToolCollectionGet       = "collection_get"
	ToolCollectionDelete    = "collection_delete"
	ToolCollectionList      = "collection_list"
	ToolCollectionQuery     = "collection_query"
	ToolCollectionConfigure = "collection_configure"
	ToolDashboardSet        = "dashboard_set"
)

// Path is the daemon route prefix the tools call.
const Path = "/internal/paddlers/"

// MemoryLimit is the byte cap on a paddler's MEMORY.md.
const MemoryLimit = 12288

// NoteLimit is the byte cap on one file under a paddler's notes/.
const NoteLimit = 64 << 10

// endpoints maps a tool to its daemon operation.
var endpoints = map[string]string{
	ToolPropose: "propose", ToolMemoryAdd: "memory_add", ToolMemoryPatch: "memory_patch", ToolMemoryRemove: "memory_remove",
	ToolNoteRead: ToolNoteRead, ToolNoteWrite: ToolNoteWrite,
	ToolTriggersPropose: ToolTriggersPropose, ToolTriggersList: ToolTriggersList,
	ToolTimerSet: ToolTimerSet, ToolTimerList: ToolTimerList, ToolTimerCancel: ToolTimerCancel,
	ToolIntentCreate: ToolIntentCreate, ToolIntentList: ToolIntentList, ToolIntentCancel: ToolIntentCancel,
	ToolCollectionPut: ToolCollectionPut, ToolCollectionPatch: ToolCollectionPatch, ToolCollectionGet: ToolCollectionGet,
	ToolCollectionDelete: ToolCollectionDelete, ToolCollectionList: ToolCollectionList, ToolCollectionQuery: ToolCollectionQuery,
	ToolCollectionConfigure: ToolCollectionConfigure,
	ToolDashboardSet:        ToolDashboardSet,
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
		s.result(req.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "tandem-paddlers", "version": "0.1.0"}})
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
		return nil, fmt.Errorf("paddlers request failed: %w", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read paddlers response: %w", err)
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
		return nil, errors.New("paddlers service returned invalid JSON")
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

const matchDesc = "Which events match, with no model call: {kind, fields?, scope?, keywords?}. kind is one of session_idle, session_requires_action, turn_ended (fields sessionId, sessionName, repo, paddler, plus title / promptId, stopReason and needsUser = true or false, whether a decision model judged that the finished turn needs the user; a match on needsUser fires seconds after the turn, and never on a host without turn triage), message_received (fields to, from, messageKind, threadId; keywords match the body only for messages your paddler received), script_reported (fields repo, script, outcome, wake, thread), timer_fired (fields paddler, timerId), collection_changed (fields paddler, collection, docId, op = created, updated or deleted), proposal_decided (the user approved or denied a proposal; fields proposal = paddler or trigger, proposalId, name, outcome = approved or denied, proposerSession, proposerPaddler, replaces = the trigger a replacement updated), rate_limited (a session hit a model rate limit; session fields plus harness, resetAt (RFC3339 UTC, empty if unknown), autoContinue), turn_card_changed (something happened to a finished turn's notification card; session fields plus promptId, change = read, replied, dismissed or replaced, cleared = true or false, whether the card is gone). fields are exact string equality. scope is own (default for paddler sessions: events about your paddler or its sessions), any, session:<id>, paddler:<slug> or repo:<absolute path>. keywords is an OR of groups, each group an AND of case-insensitive whole-word terms, e.g. [[\"embassy\",\"appointment\"],[\"visa\"]]."

func object(desc string) map[string]any { return map[string]any{"type": "object", "description": desc} }

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

const (
	collectionIntro     = "Collections are your paddler's durable JSON documents, kept between sessions and queryable by field (e.g. a work queue or tracked items). Available to sessions of a paddler and to scripts whose wake.agentProfile is paddler:<slug>. Any paddler can read another paddler's collections by passing paddler, unless the owner made the collection private; only the owner can change them. "
	collectionWriteNote = "Each write publishes a collection_changed event that triggers and intents can match. A paddler holds at most 10000 documents."
	collectionArg       = "Collection name: 1-64 letters, digits, '_', '.' or '-'. Collections exist while they hold documents."
	otherPaddlerDesc    = "Slug of another paddler whose collections to read (read-only). Omit for your own."
	ifRevisionDesc      = "Apply only if the document is at this revision (0: only if it does not exist yet); otherwise fail without writing."
)

func toolDeclarations() []any {
	return []any{
		tool(ToolPropose, "Propose a new standing Tandem paddler or, from a session that already belongs to one, propose a replacement of your own paddler.md using your current slug. A self-revision only updates paddler.md and must omit home, memoryMd and promote. A human reviews and approves the draft; this call returns at once with {proposalId, status: \"pending\"}. To change your pending draft, call again with its proposalId and the complete new draft; the user sees the revision in place. If the current paddler.md changed after a self-revision was submitted, read the updated file and submit a new proposal. paddlerMd is the paddler.md file: YAML frontmatter between leading `---` lines followed by the markdown charter. Frontmatter fields: name, card (one line), profile (a saved launch profile id or unique name; omit for the repo's most recent), permissionMode (the harness's permission mode id, e.g. Claude's default, acceptEdits or bypassPermissions; omit for the profile's), browser (a saved browser profile id or unique name; every session's default browser starts from a copy of it, logins and installed extensions included; omit for a fresh browser), workspaces, defaultRepo, session (per-wake, daily, per-thread, or persistent; default persistent), and wake. wake declares how the paddler wakes and goes live with the approval: schedules is a list of {name, cron (five-field cron or \"every <duration>\", at least 5 minutes apart), timezone?, note}; triggers is a list of {name, match, action?, debounceSec?, maxPerHour?} as in triggers_propose, where an omitted action wakes this paddler. Polling external systems (Jira, CI) belongs in a scheduled repository script whose wake profile is paddler:<slug>. The tandem skill (~/.agents/skills/tandem) has worked examples.",
			map[string]any{
				"slug":       str("Identifier: lowercase letters, digits and hyphens, at most 48 characters, e.g. release-manager."),
				"paddlerMd":  str("Full paddler.md text: frontmatter plus charter."),
				"memoryMd":   str(fmt.Sprintf("Initial MEMORY.md text: durable facts the role should start with (optional). MEMORY.md is capped at %d bytes, and later memory_add calls share that cap, so leave room.", MemoryLimit)),
				"home":       str("Absolute path of a repo to keep the paddler in (<repo>/.tandem/paddlers/<slug>/); omit for the home-base."),
				"promote":    map[string]any{"type": "boolean", "description": "Make this session the paddler's first primary session when approved (set when asked to make yourself a standing paddler). The session keeps its own context and does not receive the charter; the session policy decides when a wake replaces it with a fresh primary (per-wake: next idle wake; daily: first wake on a later day; persistent: only when the user rotates it; per-thread: it stays the primary while each thread gets its own session)."},
				"proposalId": str("Revise a pending proposal from this session. For a self-revision, pass the same slug and the full replacement paddlerMd. For a new paddler, pass the complete new draft including any optional fields you want to keep."),
			}, "slug", "paddlerMd"),
		tool(ToolMemoryAdd, "Append an entry to your paddler's MEMORY.md. Use it for durable facts, decisions, and preferences future sessions of this paddler need; not for transient task state. MEMORY.md is injected into every session and capped, so keep entries short: put long detail (designs, histories, procedures) in a note with note_write and leave a one-line pointer here. A write that would exceed the cap is rejected with the current contents; make room by moving still-useful detail into notes rather than deleting it. Only available to sessions of a paddler.",
			map[string]any{"text": str("Text to append (markdown)."), "reason": str(reason)}, "text", "reason"),
		tool(ToolMemoryPatch, "Replace text in your paddler's MEMORY.md. `old` must match exactly once. Only available to sessions of a paddler.",
			map[string]any{"old": str("Exact existing text to replace; must occur exactly once."), "new": str("Replacement text."), "reason": str(reason)}, "old", "new", "reason"),
		tool(ToolMemoryRemove, "Remove text from your paddler's MEMORY.md. `text` must match exactly once. Only available to sessions of a paddler.",
			map[string]any{"text": str("Exact existing text to remove; must occur exactly once."), "reason": str(reason)}, "text", "reason"),
		tool(ToolNoteRead, "Read one of your paddler's notes (files under notes/ in its home, committed to git alongside MEMORY.md). Notes are not injected into sessions; only their names are listed in the session context, so read the ones MEMORY.md points to when the work needs them. Omit path to list all notes. Only available to sessions of a paddler.",
			map[string]any{"path": str("Note path relative to notes/, e.g. vault-design.md or releases/v0.66.md. Omit to list notes.")}),
		tool(ToolNoteWrite, fmt.Sprintf("Create or replace one of your paddler's notes with the complete content (at most %d bytes); empty content deletes the note. Each change is a git commit with your reason. Use notes for durable detail too long for MEMORY.md, and point to them from MEMORY.md. Only available to sessions of a paddler.", NoteLimit),
			map[string]any{"path": str("Note path relative to notes/: up to 4 components of letters, digits, '.', '_' and '-', no leading dot; e.g. vault-design.md."), "content": str("Complete new content (markdown). Empty deletes the note."), "reason": str(reason)}, "path", "content", "reason"),
		tool(ToolTriggersPropose, "Propose a trigger: when matching events happen, Tandem acts without anyone asking. The proposal waits for the user to review, edit, and approve it; this call returns at once with {triggerId, status: \"proposed\"} and nothing fires until approved. Matches inside the debounce window coalesce into one fire listing up to 20 events; a trigger that exceeds maxPerHour stops and escalates to the user. A trigger proposed by a paddler session belongs to that paddler and may only wake that paddler. To change one of your active or paused triggers, propose the complete new definition with replaces set to its id: once approved it updates that trigger in place (same id, status and fire history), so nothing needs deleting. A newer replacement of the same trigger cancels the older pending one. Triggers declared in paddler.md change through a paddler.md revision instead.",
			map[string]any{
				"name":        str("Short name shown to the user (at most 80 characters)."),
				"match":       object(matchDesc),
				"action":      object("What to do on a fire: {type: \"wake_paddler\", slug, prompt?} adds an item to the paddler's inbox; {type: \"prompt_session\", sessionId, prompt} queues a prompt on a live session; {type: \"run_script\", repo, script, args?} runs a repository automation script with its own approvals; {type: \"notify\", title, message?} posts a short notification card (title at most 80 characters)."),
				"debounceSec": integer("Trailing debounce window in seconds, 0 to 3600 (default 30)."),
				"maxPerHour":  integer("Fire budget per hour, 1 to 60 (default 6)."),
				"reason":      str("Why this trigger helps; shown to the user with the proposal."),
				"replaces":    str("Optional id of your trigger (from triggers_list) that this proposal updates in place once approved."),
			}, "name", "match", "action", "reason"),
		tool(ToolTriggersList, "List the triggers owned by your paddler (or, outside a paddler, the user's), with status, fire counts and pending matches.", map[string]any{}),
		tool(ToolTimerSet, "Set a timer on your paddler: at the time, a timer_fired item with your note arrives in your paddler's inbox and wakes it (even in a later session). Fires between 1 minute and 1 year from now; at most 50 armed timers. Only available to sessions of a paddler.",
			map[string]any{
				"at":      str("When to fire, RFC 3339 (e.g. 2026-12-11T09:00:00-05:00). Give at or in."),
				"in":      str("Delay from now, e.g. 90m, 36h or 2d. Give at or in."),
				"note":    str("What to do when it fires (at most 500 characters). A fresh session sees only this note, your charter and your memory, so make it stand on its own."),
				"session": map[string]any{"type": "string", "enum": []string{"same", "fresh"}, "description": "For a per-thread paddler, which session the timer wakes. same: this one, with its context and message thread. fresh: a new one. Default: same when it fires within 1 hour, else fresh, because resuming an old context after its prompt cache expired is expensive. Pass same for a later follow-up that belongs in this conversation; pass fresh for recurring work. Under other session policies the policy decides."},
			}, "note"),
		tool(ToolTimerList, "List your paddler's armed timers and those that fired or were cancelled in the last 7 days. Only available to sessions of a paddler.", map[string]any{}),
		tool(ToolTimerCancel, "Cancel one of your paddler's armed timers. Only available to sessions of a paddler.", map[string]any{"id": str("Timer id from timer_set or timer_list.")}, "id"),
		tool(ToolIntentCreate, "Create a standing intent: an event-conditioned reminder for your paddler. When a matching event happens, inject (default) adds a short hidden note to your paddler's next prompt; wake puts an intent_fired item in its inbox. After a fire it cools down, and it ends after maxFires fires or when it expires. Only the user or your paddler can cancel it. Only available to sessions of a paddler.",
			map[string]any{
				"description": str("What to remember and why (at most 300 characters); it is the note's text."),
				"match":       object(matchDesc),
				"action":      str("inject (default) or wake."),
				"cooldown":    str("Quiet period after each fire, e.g. 24h (default) or 2d."),
				"maxFires":    integer("Fires before the intent is done, 1 to 100 (default 3)."),
				"expiresIn":   str("Lifetime, e.g. 30d (default 90d, at most 365d)."),
			}, "description", "match"),
		tool(ToolIntentList, "List your paddler's live standing intents and those that finished in the last 7 days. Only available to sessions of a paddler.", map[string]any{}),
		tool(ToolIntentCancel, "Cancel one of your paddler's standing intents. Only available to sessions of a paddler.", map[string]any{"id": str("Intent id from intent_create or intent_list.")}, "id"),
		tool(ToolDashboardSet, "Pin an artifact owned by your paddler as its dashboard, or pass an empty artifactId to unpin. Available to paddler sessions and scripts acting for the paddler. Dashboard HTML and any scripts it loads can read the paddler's private collections and change its own collections: pin only trusted code.",
			map[string]any{"artifactId": str("ID returned when your paddler published the artifact, or an empty string to unpin.")}, "artifactId"),
		tool(ToolCollectionPut, collectionIntro+"Create or replace a document. Returns {doc, created}; doc.revision starts at 1 and grows with each write. "+collectionWriteNote,
			map[string]any{"collection": str(collectionArg), "id": str("Document id, up to 200 characters, e.g. an issue key. Omit to generate one."),
				"data": object("The whole document: a JSON object, at most 64 KB."), "ifRevision": integer(ifRevisionDesc)}, "collection", "data"),
		tool(ToolCollectionPatch, collectionIntro+"Update top-level fields of an existing document: each field in merge replaces the stored one, and null removes it. Returns {doc}. "+collectionWriteNote,
			map[string]any{"collection": str(collectionArg), "id": str("Document id."), "merge": object("Top-level fields to set; null removes a field."), "ifRevision": integer(ifRevisionDesc)}, "collection", "id", "merge"),
		tool(ToolCollectionGet, collectionIntro+"Read one document. Returns {found: true, doc} or {found: false}.",
			map[string]any{"collection": str(collectionArg), "id": str("Document id."), "paddler": str(otherPaddlerDesc)}, "collection", "id"),
		tool(ToolCollectionDelete, collectionIntro+"Delete one document. "+collectionWriteNote,
			map[string]any{"collection": str(collectionArg), "id": str("Document id."), "ifRevision": integer(ifRevisionDesc)}, "collection", "id"),
		tool(ToolCollectionList, collectionIntro+"List your paddler's collections (or another paddler's shared ones, read-only) with their document counts, last update times and private flag.", map[string]any{"paddler": str(otherPaddlerDesc)}),
		tool(ToolCollectionConfigure, collectionIntro+"Set a collection of your own paddler private (other paddlers cannot list or read it) or shared (the default). The setting persists even while the collection is empty.",
			map[string]any{"collection": str(collectionArg), "private": map[string]any{"type": "boolean", "description": "true: hide from other paddlers; false: share read-only."}}, "collection", "private"),
		tool(ToolCollectionQuery, collectionIntro+"Find documents of one collection by field. Returns {docs, nextCursor?}; pass nextCursor back for the next page.",
			map[string]any{"collection": str(collectionArg),
				"where":   object("Conditions that must all hold: {field: value} for equality, or {field: {op: operand}} with op eq, ne, lt, lte, gt, gte, in (array), exists (true/false), contains (substring). Dotted fields reach nested objects, e.g. {\"status\": \"open\", \"priority\": {\"gte\": 2}, \"owner.name\": \"ana\"}. Values are strings, numbers, booleans or null."),
				"orderBy": str("Field to sort by, or _id, _createdAt, _updatedAt; prefix - for descending. Default _id."),
				"limit":   integer("Page size, 1-200, default 50."),
				"cursor":  str("nextCursor from the previous page."), "paddler": str(otherPaddlerDesc)}, "collection"),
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
