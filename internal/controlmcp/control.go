// Package controlmcp implements Tandem's internal browser-control MCP server.
package controlmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/turnread"
)

const (
	ToolName              = "browser_request_takeover"
	SecretRequestTool     = "secret_request"
	SecretHTTPTool        = "secret_http_request"
	SecretFileRequestTool = "secret_file_request"
	SecretFileReadTool    = "secret_file_read"
	SecretFileWriteTool   = "secret_file_write"
	AttentionTool         = "request_attention"
	AttentionListTool     = "attention_list"
	QuotaStatusTool       = "quota_status"
	VaultListTool         = "vault_list"
	VaultRequestTool      = "vault_request"
	VaultCreateTool       = "vault_create"
	VaultCaptureTool      = "vault_capture"
	VaultFileTool         = "vault_file_request"
	TurnReadTool          = "turn_read"
	TurnHandledTool       = "turn_mark_handled"
	NotificationPostTool  = "notification_post"
	TurnCardSetTool       = "turn_card_set"
)

// QuotaPath is the daemon route quota_status reads.
const QuotaPath = "/internal/quota"

type Config struct {
	ControlURL, Token, SessionID string
	BrowserEnabled               bool
	// ScriptRun offers the tools only automation scripts have; SessionID is
	// then the run's ID.
	ScriptRun    bool
	HTTPClient   *http.Client
	PollInterval time.Duration
}

type server struct {
	cfg Config
	out io.Writer
	mu  sync.Mutex
	// calls cancels in-flight tools/call requests by JSON-RPC id, so a client
	// that abandons a call (a cancelled turn) stops its daemon-side polling.
	callsMu sync.Mutex
	calls   map[string]context.CancelFunc
}

// errDismissed reports that the human dismissed a takeover without doing it.
var errDismissed = errors.New("the human dismissed the takeover request without taking the wheel; do not retry it unless they ask")

// errTakeoverGone reports that the daemon no longer tracks the request.
var errTakeoverGone = errors.New("the takeover request expired (the Tandem daemon restarted); ask again if you still need the human")

// Run serves newline-delimited MCP JSON-RPC until input closes or ctx ends.
func Run(ctx context.Context, in io.Reader, out io.Writer, cfg Config) error {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	s := &server{cfg: cfg, out: out, calls: make(map[string]context.CancelFunc)}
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
	err := scan.Err()
	if err != nil {
		return err
	}
	calls.Wait()
	return nil
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (s *server) handle(ctx context.Context, line []byte) {
	var req request
	if json.Unmarshal(line, &req) != nil {
		return
	}
	switch req.Method {
	case "notifications/initialized":
		return
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil && len(p.RequestID) > 0 {
			s.callsMu.Lock()
			cancel := s.calls[string(p.RequestID)]
			s.callsMu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		return
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		s.result(req.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "tandem-control", "version": "0.1.0"}})
	case "ping":
		s.result(req.ID, map[string]any{})
	case "tools/list":
		tools := []any{attentionDeclaration(), attentionListDeclaration(), quotaStatusDeclaration(), turnHandledDeclaration(), secretRequestDeclaration(), secretHTTPDeclaration(), secretFileRequestDeclaration(), secretFileReadDeclaration(), secretFileWriteDeclaration()}
		if s.cfg.BrowserEnabled {
			tools = append([]any{toolDeclaration()}, tools...)
			tools = append(tools, vaultListDeclaration(), vaultRequestDeclaration(), vaultCreateDeclaration(), vaultCaptureDeclaration(), vaultFileDeclaration())
		}
		if s.cfg.ScriptRun {
			tools = append(tools, turnReadDeclaration(), notificationPostDeclaration(), turnCardSetDeclaration())
		}
		s.result(req.ID, map[string]any{"tools": tools})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil {
			s.rpcError(req.ID, -32602, "invalid tool call")
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		key := string(req.ID)
		s.callsMu.Lock()
		s.calls[key] = cancel
		s.callsMu.Unlock()
		defer func() {
			s.callsMu.Lock()
			delete(s.calls, key)
			s.callsMu.Unlock()
			cancel()
		}()
		switch p.Name {
		case ToolName:
			var args struct {
				Reason    string `json:"reason"`
				BrowserID string `json:"browserId"`
			}
			_ = json.Unmarshal(p.Arguments, &args)
			if args.Reason == "" {
				args.Reason = "the agent needs you"
			}
			if err := s.takeover(ctx, args.Reason, args.BrowserID); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText("The human took the wheel, completed the step, and handed control back. You may continue."))
		case AttentionTool:
			var args struct {
				Key      string `json:"key"`
				Title    string `json:"title"`
				Message  string `json:"message"`
				Withdraw bool   `json:"withdraw"`
				// Questions is no longer supported; an agent that still
				// sends it must hear that the user would not see them.
				Questions json.RawMessage `json:"questions"`
			}
			if json.Unmarshal(p.Arguments, &args) != nil || (strings.TrimSpace(args.Title) == "" && !args.Withdraw) {
				s.rpcError(req.ID, -32602, "request_attention needs a title (or withdraw: true to close a card)")
				return
			}
			var raised struct{} // the reply's notification ID means nothing to the agent
			if args.Withdraw {
				if err := s.daemonJSON(ctx, http.MethodPost, attention.Path, "", attention.Request{SessionID: s.cfg.SessionID, Key: args.Key, Withdraw: true}, &raised); err != nil {
					s.rpcError(req.ID, -32603, err.Error())
					return
				}
				s.result(req.ID, toolText("The request was withdrawn. The user no longer sees its card."))
				return
			}
			if len(args.Questions) > 0 {
				s.rpcError(req.ID, -32602, "request_attention no longer takes questions, and no card was raised. Ask with your own question tool (such as AskUserQuestion or ask), or put the question in message and end your turn: the user's answer arrives as their next prompt")
				return
			}
			if err := s.daemonJSON(ctx, http.MethodPost, attention.Path, "", attention.Request{SessionID: s.cfg.SessionID, Key: args.Key, Title: args.Title, Message: args.Message}, &raised); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText("The user was notified with a card linking to this session, and your message is shown in full at the bottom of this session. Do not wait for a reply here: continue any work that does not depend on them, or end your turn. Their next prompt to this session clears all of its cards; calling request_attention again with the same key replaces this card. If you no longer need them, close the card with withdraw: true and the same key."))
		case AttentionListTool:
			var args struct {
				Host     string `json:"host"`
				State    string `json:"state"`
				Since    *int64 `json:"since"`
				Blocking *bool  `json:"blocking"`
			}
			if len(p.Arguments) != 0 && json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid attention_list filters")
				return
			}
			query := url.Values{}
			switch args.State {
			case "":
			case "open", "resolved", "all":
				query.Set("state", args.State)
			default:
				s.rpcError(req.ID, -32602, "state must be open, resolved, or all")
				return
			}
			if args.Host != "" {
				query.Set("host", args.Host)
			}
			if args.Since != nil {
				query.Set("since", strconv.FormatInt(*args.Since, 10))
			}
			if args.Blocking != nil {
				query.Set("blocking", strconv.FormatBool(*args.Blocking))
			}
			suffix := query.Encode()
			if suffix != "" {
				suffix = "?" + suffix
			}
			var result json.RawMessage
			if err := s.daemonJSON(ctx, http.MethodGet, attention.ListPath, suffix, nil, &result); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText(string(result)))
		case QuotaStatusTool:
			var args struct {
				Agent   string `json:"agent"`
				Paddler string `json:"paddler"`
				Refresh bool   `json:"refresh"`
			}
			if len(p.Arguments) != 0 && json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "agent and paddler must be strings and refresh must be a boolean")
				return
			}
			query := url.Values{}
			switch {
			case args.Agent != "" && args.Paddler != "":
				s.rpcError(req.ID, -32602, "agent and paddler are mutually exclusive")
				return
			case args.Refresh && args.Paddler == "":
				s.rpcError(req.ID, -32602, "refresh requires a paddler")
				return
			case args.Paddler != "":
				query.Set("paddler", args.Paddler)
			case args.Agent != "":
				query.Set("agent", args.Agent)
			}
			if args.Refresh {
				query.Set("refresh", "true")
			}
			suffix := ""
			if len(query) != 0 {
				suffix = "?" + query.Encode()
			}
			var result json.RawMessage
			if err := s.daemonJSON(ctx, http.MethodGet, QuotaPath, suffix, nil, &result); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText(string(result)))
		case TurnReadTool:
			var args turnread.Request
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "turn_read needs sessionId and promptId strings, and toolChars must be an integer")
				return
			}
			args.RunID = s.cfg.SessionID
			var turn turnread.Turn
			if err := s.daemonJSON(ctx, http.MethodPost, turnread.Path, "", args, &turn); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			result := toolText(fmt.Sprintf("%d entries; the turn is in structuredContent.", len(turn.Entries)))
			result["structuredContent"] = turn
			s.result(req.ID, result)
		case NotificationPostTool:
			if !s.cfg.ScriptRun {
				s.rpcError(req.ID, -32602, "notification_post is only available to automation scripts")
				return
			}
			var args attention.ScriptNotificationRequest
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid notification_post arguments")
				return
			}
			args.RunID = s.cfg.SessionID
			var outcome attention.ScriptNotificationResult
			if err := s.daemonJSON(ctx, http.MethodPost, attention.ScriptNotificationPath, "", args, &outcome); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			result := toolText("Notification posted.")
			result["structuredContent"] = outcome
			s.result(req.ID, result)
		case TurnCardSetTool:
			if !s.cfg.ScriptRun {
				s.rpcError(req.ID, -32602, "turn_card_set is only available to automation scripts")
				return
			}
			var args attention.TurnCardRequest
			if err := json.Unmarshal(p.Arguments, &args); err != nil {
				s.rpcError(req.ID, -32602, "invalid turn_card_set arguments: "+err.Error())
				return
			}
			args.RunID = s.cfg.SessionID
			var outcome attention.TurnCardResult
			if err := s.daemonJSON(ctx, http.MethodPost, attention.TurnCardPath, "", args, &outcome); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			text := "The turn's card was updated."
			if !outcome.Updated {
				text = "Nothing was updated: " + outcome.Why + "."
			}
			result := toolText(text)
			result["structuredContent"] = outcome
			s.result(req.ID, result)
		case TurnHandledTool:
			var args attention.HandleRequest
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "turn_mark_handled needs sessionId, promptId and reason strings; coveredBy is an object")
				return
			}
			args.CallerID = s.cfg.SessionID
			var outcome attention.HandleResult
			if err := s.daemonJSON(ctx, http.MethodPost, attention.HandledPath, "", args, &outcome); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			text := "The turn's card is now in the Handled list."
			if !outcome.Handled {
				text = "Nothing was marked: " + outcome.Why + "."
			}
			result := toolText(text)
			result["structuredContent"] = outcome
			s.result(req.ID, result)
		case SecretRequestTool:
			var args secretRequestArgs
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid secret request")
				return
			}
			grantID, err := s.requestSecret(ctx, args)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText("Secret approved. Use secret_http_request with grantId "+grantID+". The secret value was not disclosed."))
		case SecretHTTPTool:
			var args secretHTTPArgs
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid secret HTTP request")
				return
			}
			result, err := s.secretHTTP(ctx, args)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			encoded, _ := json.Marshal(result)
			s.result(req.ID, toolText(string(encoded)))
		case SecretFileRequestTool:
			var args secretFileRequestArgs
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid secret file request")
				return
			}
			grantID, err := s.requestFileSecret(ctx, args)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText("Secret approved for "+args.Path+". Use marker {{TANDEM_SECRET:"+grantID+"}} with secret_file_write. The value was not disclosed."))
		case SecretFileReadTool:
			var args secretFileReadArgs
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid secret file read")
				return
			}
			result, err := s.secretFileRead(ctx, args)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			encoded, _ := json.Marshal(result)
			s.result(req.ID, toolText(string(encoded)))
		case SecretFileWriteTool:
			var args secretFileWriteArgs
			if json.Unmarshal(p.Arguments, &args) != nil {
				s.rpcError(req.ID, -32602, "invalid secret file write")
				return
			}
			if err := s.secretFileWrite(ctx, args); err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText("Secret file written. Its materialized contents were not returned."))
		case VaultListTool, VaultRequestTool:
			var args struct {
				Origin string `json:"origin"`
				ItemID string `json:"itemId"`
				Reason string `json:"reason"`
			}
			if json.Unmarshal(p.Arguments, &args) != nil || strings.TrimSpace(args.Origin) == "" || (p.Name == VaultRequestTool && args.ItemID == "") {
				s.rpcError(req.ID, -32602, "vault_list needs an origin; vault_request needs origin and itemId")
				return
			}
			body := map[string]any{"origin": args.Origin}
			if p.Name == VaultRequestTool {
				body["itemId"], body["reason"] = args.ItemID, args.Reason
			}
			text, err := s.vault(ctx, p.Name, body)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText(text))
		case VaultCreateTool:
			var args struct {
				Origin          string  `json:"origin"`
				Name            string  `json:"name"`
				Username        string  `json:"username"`
				Reason          string  `json:"reason"`
				PasswordLength  int     `json:"passwordLength"`
				PasswordSymbols *string `json:"passwordSymbols"`
			}
			if json.Unmarshal(p.Arguments, &args) != nil || args.Origin == "" || args.Name == "" || args.Username == "" || args.Reason == "" {
				s.rpcError(req.ID, -32602, "vault_create needs origin, name, username, and reason")
				return
			}
			body := map[string]any{"origin": args.Origin, "name": args.Name, "username": args.Username, "reason": args.Reason, "passwordLength": args.PasswordLength}
			if args.PasswordSymbols != nil {
				body["passwordSymbols"] = *args.PasswordSymbols
			}
			text, err := s.vault(ctx, p.Name, body)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText(text))
		case VaultCaptureTool, VaultFileTool:
			var args struct {
				Origin    string `json:"origin"`
				ItemID    string `json:"itemId"`
				Field     string `json:"field"`
				Reason    string `json:"reason"`
				Selector  string `json:"selector"`
				Copy      bool   `json:"copy"`
				BrowserID string `json:"browserId"`
				Path      string `json:"path"`
			}
			if json.Unmarshal(p.Arguments, &args) != nil || args.Origin == "" || args.ItemID == "" || args.Field == "" || args.Reason == "" ||
				(p.Name == VaultCaptureTool && args.Selector == "") || (p.Name == VaultFileTool && args.Path == "") {
				s.rpcError(req.ID, -32602, "vault_capture needs origin, itemId, field, selector, and reason; vault_file_request needs origin, itemId, field, path, and reason")
				return
			}
			body := map[string]any{"origin": args.Origin, "itemId": args.ItemID, "field": args.Field, "reason": args.Reason}
			if p.Name == VaultCaptureTool {
				body["selector"], body["copy"], body["browserId"] = args.Selector, args.Copy, args.BrowserID
			} else {
				body["path"] = args.Path
			}
			text, err := s.vault(ctx, p.Name, body)
			if err != nil {
				s.rpcError(req.ID, -32603, err.Error())
				return
			}
			s.result(req.ID, toolText(text))
		default:
			s.rpcError(req.ID, -32602, "unknown tool: "+p.Name)
		}
	default:
		if len(req.ID) > 0 {
			s.rpcError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

func toolText(value string) map[string]any {
	return map[string]any{"content": []any{map[string]string{"type": "text", "text": value}}}
}

func toolDeclaration() map[string]any {
	return map[string]any{
		"name":        ToolName,
		"description": "Ask the human to take control of one of your shared browsers to complete a step you cannot. Blocks until the human hands control back.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"reason":    map[string]string{"type": "string", "description": "Short reason shown to the human."},
			"browserId": map[string]string{"type": "string", "description": "Browser instance the human should take over; defaults to \"default\", the session's original browser."},
		}, "required": []string{"reason"}},
	}
}

func attentionDeclaration() map[string]any {
	return map[string]any{
		"name": AttentionTool,
		"description": "Raise a notification card asking the user to come to this session. Use it in two cases: " +
			"your work continues, but the user should know or do something now (e.g. renew an expired SSO login while you work on the rest); " +
			"or you are ending your turn blocked and not finished, on something only they can do or decide. " +
			"Do not use it for progress, for a finished task, or to repeat your final reply, which the user sees anyway. " +
			"To ask a question and wait for the answer, use your own question tool: Tandem shows its questions to the user as a card. If you have none, put the question in `message` and end your turn. " +
			"Withdraw a card with `withdraw: true` and its `key` as soon as it is no longer needed. " +
			"A call with the same key (or no key) replaces that card; different keys show separate cards, at most 5 per session. " +
			"The call returns immediately, and the user's next prompt to this session clears the card. Cards survive a Tandem daemon restart.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"key":      map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,39}$", "description": "Optional short slug naming this card, e.g. \"aws-sso\", so separate needs get separate cards. Omit it for a single card per session."},
			"withdraw": map[string]any{"type": "boolean", "description": "Close your open card with this key (or your card without a key) instead of raising one. The other fields are ignored."},
			"title":    map[string]any{"type": "string", "maxLength": 80, "description": "Required unless withdrawing. What you need, at most 80 characters, e.g. \"AWS SSO token expired\"."},
			"message":  map[string]any{"type": "string", "maxLength": 4000, "description": "Optional detail in markdown, at most 4000 characters: the question or the step you need, with enough context to answer it (e.g. who asked, the options). It is shown in full in a panel at the bottom of this session; the card itself shows only its first two sentences (200 characters)."},
		}},
	}
}

func attentionListDeclaration() map[string]any {
	return map[string]any{
		"name":        AttentionListTool,
		"description": "Read the attention items of this host, or of another with host, for a briefing or follow-up. Returns summaries only; it does not resolve, dismiss, or approve anything. An open finished turn (kind turn_complete) has its session in subject and its promptId. One that turn triage has judged carries triage {bin, score, needsUser}: rank by score, and treat needsUser true as waiting on the user. handled {by, reason, coveredBy} means a script or paddler already dealt with the turn, so leave it out of a briefing. coveredByRequest names an open request_attention item from the same turn: report that item, not both. policy {bin, score, folded, summary, detail, clearOn} is what a script set on the card; its bin and score outrank triage unless triage.corrected is true. A session can have several open turns when clearOn is reply or dismiss.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"host":     map[string]string{"type": "string", "description": "Name of the host whose items to read; this one by default. That host must give this one view access."},
			"state":    map[string]any{"type": "string", "enum": []string{"open", "resolved", "all"}, "default": "open"},
			"since":    map[string]string{"type": "integer", "description": "Optional cutoff as a Unix timestamp in milliseconds."},
			"blocking": map[string]string{"type": "boolean", "description": "If supplied, select blocking (true) or non-blocking (false) items."},
		}},
	}
}

func quotaStatusDeclaration() map[string]any {
	return map[string]any{
		"name":        QuotaStatusTool,
		"description": "Read how much of the account usage limits (5-hour, weekly, credits) an agent's subscriptions have used. Returns {agent, readAt, pools: [{poolId, label, state, meters: [{meterId, usedPercent, window, resetsAt, status}]}]}; missing meter values are unknown, not zero. With paddler, also returns the harness and model for fresh sessions if known. Pools are not filtered by model.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"agent":   map[string]string{"type": "string", "description": "Agent ID, such as omp, claude or codex. Defaults to this host's default agent if neither field is given."},
			"paddler": map[string]string{"type": "string", "description": "Local paddler slug. Read quota for its fresh session launch instead of specifying an agent."},
			"refresh": map[string]string{"type": "boolean", "description": "With paddler, bypass cached quota and re-read the harness's default model."},
		}},
	}
}

func turnReadDeclaration() map[string]any {
	return map[string]any{
		"name":        TurnReadTool,
		"description": "Read one turn of any session on this host, or on another with host: the prompt, the agent's replies and its tool calls. sessionId and promptId are the fields of a turn_ended event, and host is the event's host. Returns in structuredContent {sessionId, sessionName, promptId, startedAt, endedAt, ended, finalReply, entries: [{type: prompt|reply|tool_call|error, at, text, from, threadId, request, id, title, kind, status, input, output, truncated}], triage?: {bin: blocked|needs_decision|next_steps|question_answered|task_done|waiting, score, needsUser, folded, corrected}, cardOpen}, entries oldest first. cardOpen is false once neither this turn nor a later one has an open card in the user's notifications: they read, answered or dismissed it. triage is Tandem's own judgement of a finished turn, with the user's correction; it is missing when turns are not judged here, and for the first seconds after a turn ends. A prompt has request: true if it asked this session for work; a message without it is an answer. Thoughts and subagents' own steps are left out.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"host":      map[string]string{"type": "string", "description": "Name or ID of the session's host; this one by default. That host must give this one view access."},
			"sessionId": map[string]string{"type": "string", "description": "The session the turn belongs to."},
			"promptId":  map[string]string{"type": "string", "description": "The prompt that started the turn."},
			"toolChars": map[string]any{"type": "integer", "minimum": 0, "maximum": turnread.MaxToolChars, "description": "Size limit in bytes for each tool input and output, 2000 by default. Longer text loses its middle; 0 leaves them out."},
		}, "required": []string{"sessionId", "promptId"}},
	}
}

func notificationPostDeclaration() map[string]any {
	return map[string]any{
		"name":        NotificationPostTool,
		"description": "Post a non-blocking notification for the user. Reusing this script's key replaces its open card. Opening the link clears the card; the next post raises it again. Without a score the card sits below the judged turns in the user's notifications. Links are to a Tandem dashboard or session on this host only. Returns {id}.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"key":     map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,39}$"},
			"title":   map[string]any{"type": "string", "maxLength": 80},
			"message": map[string]any{"type": "string", "maxLength": 200},
			"score":   map[string]any{"type": "number", "minimum": 0, "maximum": 1, "description": "How much the card needs the user, on the scale of turn_read's triage.score: with 1 it comes before every turn, right after requests waiting for an answer. Only used when the user sorts notifications by need."},
			"link": map[string]any{"type": "object", "properties": map[string]any{
				"dashboard": map[string]string{"type": "string", "description": "Slug of the paddler whose pinned dashboard to open."},
				"params":    map[string]any{"type": "string", "maxLength": 2048, "description": "Optional URL query string, without the leading ?. Only allowed with dashboard."},
				"sessionId": map[string]string{"type": "string", "description": "ID of the session to open, instead of a dashboard."},
			}, "additionalProperties": false, "oneOf": []any{
				map[string]any{"required": []string{"dashboard"}},
				map[string]any{"required": []string{"sessionId"}},
			}},
		}, "required": []string{"key", "title", "link"}, "additionalProperties": false},
	}
}

func turnCardSetDeclaration() map[string]any {
	return map[string]any{
		"name":        TurnCardSetTool,
		"description": "Set how one finished turn's card looks in the user's notifications, and what clears it. Turns of sessions on this host only. Fields left out keep their value. A bin, score or folding the user corrected themselves stays as they set it. Returns in structuredContent {updated, why}: updated is false, without an error, when the turn has no open card, such as when the user already read it or a newer turn replaced it.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"sessionId": map[string]string{"type": "string", "description": "The session the turn belongs to, as in a turn_ended event."},
			"promptId":  map[string]string{"type": "string", "description": "The prompt that started the turn, as in a turn_ended event."},
			"bin":       map[string]any{"type": "string", "enum": []string{"blocked", "needs_decision", "next_steps", "question_answered", "task_done", "waiting"}, "description": "The group the card sorts into, instead of the one turn triage chose."},
			"score":     map[string]any{"type": "number", "minimum": 0, "maximum": 1, "description": "The card's order, on the scale of turn_read's triage.score. Higher comes first."},
			"folded":    map[string]any{"type": "boolean", "description": "Whether the card starts folded behind \"N more\", where it does not count in the badge."},
			"summary":   map[string]any{"type": "string", "maxLength": attention.TurnSummaryLimit, "description": "One line shown on the card. An empty string removes it."},
			"detail":    map[string]any{"type": "string", "maxLength": attention.TurnDetailLimit, "description": "A short paragraph the user can open under the summary. An empty string removes it."},
			"clearOn":   map[string]any{"type": "string", "enum": []string{attention.ClearOnRead, attention.ClearOnReply, attention.ClearOnDismiss}, "description": "What clears the card, besides dismissing it or closing the session. read, the default: the user reads the turn or replies. reply: the user replies to the session. dismiss: nothing else. With reply or dismiss the card also stays when a newer turn ends that the user did not start, and it moves back from the Handled list to the notifications."},
		}, "required": []string{"sessionId", "promptId"}, "additionalProperties": false},
	}
}

func turnHandledDeclaration() map[string]any {
	return map[string]any{
		"name":        TurnHandledTool,
		"description": "Mark one finished turn of a session on this host, or on another with host, handled: its card moves from the user's notifications to a Handled list that shows your name and the reason, and where they can undo it. The session stays unread. Use it only when the user will find what the turn said elsewhere, or does not need it. For automation scripts and paddlers only. Returns in structuredContent {handled, why}: handled is false, without an error, when there is no card to mark, such as when the user already read the turn, a newer one replaced it, or they undid an earlier mark.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"host":      map[string]string{"type": "string", "description": "Name or ID of the session's host, as in a turn_ended event; this one by default. That host must give this one operate access."},
			"sessionId": map[string]string{"type": "string", "description": "The session the turn belongs to, as in a turn_ended event."},
			"promptId":  map[string]string{"type": "string", "description": "The prompt that started the turn, as in a turn_ended event."},
			"reason":    map[string]any{"type": "string", "maxLength": attention.HandledReasonLimit, "description": "Why the user need not see the card, in one line."},
			"coveredBy": map[string]any{"type": "object", "description": "Where the user finds what the turn said: either dashboard, or sessionId and promptId of a turn in another session.", "properties": map[string]any{
				"dashboard": map[string]string{"type": "string", "description": "Slug of the paddler whose dashboard shows it."},
				"host":      map[string]string{"type": "string", "description": "The host that has it, if not this one, even when that is the turn's host. A dashboard can only be on this host or the turn's."},
				"sessionId": map[string]string{"type": "string", "description": "The other session."},
				"promptId":  map[string]string{"type": "string", "description": "The prompt that started the covering turn."},
			}},
		}, "required": []string{"sessionId", "promptId", "reason"}},
	}
}

func secretRequestDeclaration() map[string]any {
	return map[string]any{
		"name":        SecretRequestTool,
		"description": "Ask the human for an API credential without exposing its value to the model. Blocks until approved or denied, then returns only a scoped grant ID.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"service":    map[string]string{"type": "string", "description": "Short service name shown in trusted Tandem UI."},
			"reason":     map[string]string{"type": "string", "description": "Why the credential is needed; shown as untrusted agent text."},
			"origin":     map[string]string{"type": "string", "description": "Exact HTTPS origin where Tandem may inject the credential, for example https://api.example.com."},
			"headerName": map[string]string{"type": "string", "description": "Credential header; defaults to Authorization."},
			"prefix":     map[string]string{"type": "string", "description": "Optional header prefix, commonly 'Bearer '."},
		}, "required": []string{"service", "reason", "origin"}},
	}
}

func secretHTTPDeclaration() map[string]any {
	return map[string]any{
		"name":        SecretHTTPTool,
		"description": "Make an HTTP request using a secret grant. Tandem injects the credential only for its approved HTTPS origin; the credential is never returned.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"grantId": map[string]string{"type": "string"}, "method": map[string]string{"type": "string"}, "url": map[string]string{"type": "string"},
			"headers": map[string]any{"type": "object", "additionalProperties": map[string]string{"type": "string"}}, "body": map[string]string{"type": "string"},
		}, "required": []string{"grantId", "url"}},
	}
}

func secretFileRequestDeclaration() map[string]any {
	return map[string]any{"name": SecretFileRequestTool, "description": "Ask the human for a secret scoped to one workspace file without exposing its value to the model. Returns an opaque grant marker.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"service": map[string]string{"type": "string"}, "reason": map[string]string{"type": "string"}, "path": map[string]string{"type": "string", "description": "Workspace-relative file path, for example .env."},
	}, "required": []string{"service", "reason", "path"}}}
}
func secretFileReadDeclaration() map[string]any {
	return map[string]any{"name": SecretFileReadTool, "description": "Read a secret-bearing workspace file through Tandem. Active approved secret values are replaced with opaque {{TANDEM_SECRET:...}} markers.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]string{"type": "string"}}, "required": []string{"path"}}}
}
func secretFileWriteDeclaration() map[string]any {
	return map[string]any{"name": SecretFileWriteTool, "description": "Atomically write a redacted document returned by secret_file_read. Tandem materializes approved secret markers and returns no file content.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"path": map[string]string{"type": "string"}, "revision": map[string]string{"type": "string", "description": "Revision from secret_file_read; use missing for a new file."}, "content": map[string]string{"type": "string", "description": "Complete redacted file content containing opaque secret markers."},
	}, "required": []string{"path", "revision", "content"}}}
}

type secretRequestArgs struct {
	Service    string `json:"service"`
	Reason     string `json:"reason"`
	Origin     string `json:"origin"`
	HeaderName string `json:"headerName"`
	Prefix     string `json:"prefix"`
}
type secretHTTPArgs struct {
	GrantID string            `json:"grantId"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Body    string            `json:"body"`
	Headers map[string]string `json:"headers"`
}
type secretFileRequestArgs struct {
	Service string `json:"service"`
	Reason  string `json:"reason"`
	Path    string `json:"path"`
}
type secretFileReadArgs struct {
	Path string `json:"path"`
}
type secretFileWriteArgs struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Content  string `json:"content"`
}

func (s *server) requestSecret(ctx context.Context, args secretRequestArgs) (string, error) {
	var registered struct {
		RequestID string `json:"requestId"`
	}
	if err := s.daemonJSON(ctx, http.MethodPost, "/internal/secrets/request", "", map[string]string{
		"sessionId": s.cfg.SessionID, "service": args.Service, "reason": args.Reason, "origin": args.Origin, "headerName": args.HeaderName, "prefix": args.Prefix,
	}, &registered); err != nil {
		return "", err
	}
	if registered.RequestID == "" {
		return "", errors.New("secret request returned no requestId")
	}
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
			var status struct {
				Done, Denied bool
				GrantID      string `json:"grantId"`
			}
			query := "?sessionId=" + url.QueryEscape(s.cfg.SessionID) + "&requestId=" + url.QueryEscape(registered.RequestID)
			if err := s.daemonJSON(ctx, http.MethodGet, "/internal/secrets/status", query, nil, &status); err != nil {
				continue
			}
			if status.Done {
				if status.Denied {
					return "", errors.New("human denied the secret request")
				}
				return status.GrantID, nil
			}
		}
	}
}

func (s *server) requestFileSecret(ctx context.Context, args secretFileRequestArgs) (string, error) {
	var registered struct {
		RequestID string `json:"requestId"`
	}
	if err := s.daemonJSON(ctx, http.MethodPost, "/internal/secrets/request", "", map[string]string{
		"sessionId": s.cfg.SessionID, "service": args.Service, "reason": args.Reason, "usage": "file", "path": args.Path,
	}, &registered); err != nil {
		return "", err
	}
	return s.waitForSecret(ctx, registered.RequestID)
}

type vaultReply struct {
	UnlockRequestID string          `json:"unlockRequestId"`
	Origin          string          `json:"origin"`
	Logins          json.RawMessage `json:"logins"`
	RequestID       string          `json:"requestId"`
	GrantID         string          `json:"grantId"`
	Bytes           int             `json:"bytes"`
	Login           struct {
		Name   string   `json:"name"`
		Fields []string `json:"fields"`
	} `json:"login"`
}

// vaultCall posts to a vault endpoint. A locked vault raises an unlock card;
// the call waits for the human, then retries once unlocked.
func (s *server) vaultCall(ctx context.Context, path string, body map[string]any) (vaultReply, error) {
	body["sessionId"] = s.cfg.SessionID
	for attempt := 0; ; attempt++ {
		var reply vaultReply
		if err := s.daemonJSON(ctx, http.MethodPost, path, "", body, &reply); err != nil {
			return vaultReply{}, err
		}
		if reply.UnlockRequestID == "" {
			return reply, nil
		}
		if attempt > 0 {
			return vaultReply{}, errors.New("Bitwarden is still locked")
		}
		if _, err := s.waitForSecret(ctx, reply.UnlockRequestID); err != nil {
			return vaultReply{}, fmt.Errorf("Bitwarden unlock: %w", err)
		}
	}
}

// vault runs one of the vault tools.
func (s *server) vault(ctx context.Context, tool string, body map[string]any) (string, error) {
	path := map[string]string{
		VaultListTool: "/internal/vault/list", VaultRequestTool: "/internal/vault/request", VaultCreateTool: "/internal/vault/create",
		VaultCaptureTool: "/internal/vault/capture", VaultFileTool: "/internal/vault/file",
	}[tool]
	reply, err := s.vaultCall(ctx, path, body)
	if err != nil {
		return "", err
	}
	if tool == VaultListTool {
		return "Bitwarden logins matching " + reply.Origin + " (metadata only): " + string(reply.Logins) + "\nUse vault_request with an itemId to ask the human for one.", nil
	}
	grantID := reply.GrantID
	if grantID == "" {
		if grantID, err = s.waitForSecret(ctx, reply.RequestID); err != nil {
			return "", err
		}
	}
	approved := "approved. "
	switch tool {
	case VaultCaptureTool:
		saved, err := s.vaultCall(ctx, "/internal/vault/capture/run", map[string]any{"grantId": grantID})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Saved a %d-byte value from the page as hidden field %q of login %q. You were not shown it, and later browser text output shows it as [REDACTED SECRET]; do not take screenshots while it is visible.", saved.Bytes, body["field"], reply.Login.Name), nil
	case VaultFileTool:
		return fmt.Sprintf("Approved for %v. Put the marker {{TANDEM_SECRET:%s}} where the value belongs and write the file with secret_file_write. The value was not disclosed.", body["path"], grantID), nil
	case VaultCreateTool:
		approved = "approved and saved in Bitwarden with a generated password. For a confirm-password input, click it and fill password again. "
	}
	return "Login \"" + reply.Login.Name + "\" " + approved + "Fill it with tandem-browser secret_browser_fill {grantId: \"" + grantID + "\", field} after clicking the target input. Fillable fields: " + strings.Join(reply.Login.Fields, ", ") + ". Values are never shown to you.", nil
}

func vaultListDeclaration() map[string]any {
	return map[string]any{"name": VaultListTool, "description": "List the user's Bitwarden logins that match a site, using each login's own URI match rules. Returns metadata only (itemId, name, username, hostnames, hasTotp, fields); there is no unscoped listing. If Bitwarden is locked this blocks until the human unlocks it.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"origin": map[string]string{"type": "string", "description": "Origin of the login page, for example https://github.com."},
	}, "required": []string{"origin"}}}
}

func vaultRequestDeclaration() map[string]any {
	return map[string]any{"name": VaultRequestTool, "description": "Ask the human to let this session use one Bitwarden login (from vault_list) on one origin. Blocks until approved or denied, then returns a grant ID for tandem-browser secret_browser_fill. Passwords, TOTP codes and hidden fields can only be filled into the page, never read.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"origin": map[string]string{"type": "string", "description": "Origin the login will be filled on; the login must match it."},
		"itemId": map[string]string{"type": "string", "description": "itemId from vault_list."},
		"reason": map[string]string{"type": "string", "description": "Why you need to sign in; shown to the human as untrusted agent text."},
	}, "required": []string{"origin", "itemId", "reason"}}}
}

func vaultCreateDeclaration() map[string]any {
	return map[string]any{"name": VaultCreateTool, "description": "Ask the human to let you create a new Bitwarden login for signing up to a site. After approval Tandem generates the password, saves the login, and returns a grant ID for tandem-browser secret_browser_fill; you never see the password. Check vault_list first for an existing login. If this call times out or is interrupted, the human may still approve it later, so check vault_list again before retrying. Set the password rules only when the site restricts passwords.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"origin":          map[string]string{"type": "string", "description": "Origin the signup form is on, for example https://signup.example.com. Saved as the login's URI and the only origin the grant can fill."},
		"name":            map[string]string{"type": "string", "description": "Name of the new Bitwarden item, for example \"eBay Developers\"."},
		"username":        map[string]string{"type": "string", "description": "Username or email to save and sign up with."},
		"reason":          map[string]string{"type": "string", "description": "Why you need the account; shown to the human as untrusted agent text."},
		"passwordLength":  map[string]any{"type": "integer", "minimum": 8, "maximum": 128, "description": "Password length (default 24)."},
		"passwordSymbols": map[string]string{"type": "string", "description": "Symbols the site allows, for example \"!@#-\"; empty for letters and digits only. Default !@#$%^*-_"},
	}, "required": []string{"origin", "name", "username", "reason"}}}
}

func vaultCaptureDeclaration() map[string]any {
	return map[string]any{"name": VaultCaptureTool, "description": "Ask the human to let Tandem save a secret shown on a page (an API key, a client secret) into one of their Bitwarden logins, without you seeing it. After approval Tandem reads the element, or with copy=true clicks it and takes what the page copies, and adds it to the login as a new hidden field; you get only its length. Do this before revealing the value: leave it masked, prefer the page's Copy button, and never print or screenshot it. If saving fails, call again with the same arguments; no new approval is needed.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"origin":    map[string]string{"type": "string", "description": "Origin of the page showing the secret; the login must match it."},
		"itemId":    map[string]string{"type": "string", "description": "itemId from vault_list."},
		"field":     map[string]string{"type": "string", "description": "Name for the new field, for example \"Production Cert ID\". Must not exist on the login yet."},
		"selector":  map[string]string{"type": "string", "description": "CSS selector matching exactly one element: the one holding the value, or with copy=true the Copy button. Not a snapshot ref."},
		"copy":      map[string]string{"type": "boolean", "description": "Click the element and take what the page copies, instead of reading the element (default false)."},
		"browserId": map[string]string{"type": "string", "description": "Browser instance showing the page (default \"default\")."},
		"reason":    map[string]string{"type": "string", "description": "Why you need this; shown to the human as untrusted agent text."},
	}, "required": []string{"origin", "itemId", "field", "selector", "reason"}}}
}

func vaultFileDeclaration() map[string]any {
	return map[string]any{"name": VaultFileTool, "description": "Ask the human to let you put one field of a Bitwarden login into one workspace file, such as .env, without seeing it. Like secret_file_request, but the value comes from Bitwarden instead of being pasted. Returns a marker for secret_file_write.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"origin": map[string]string{"type": "string", "description": "Origin the login is saved for."},
		"itemId": map[string]string{"type": "string", "description": "itemId from vault_list."},
		"field":  map[string]string{"type": "string", "description": "username, password, or a custom field name listed by vault_list. Not totp."},
		"path":   map[string]string{"type": "string", "description": "Workspace-relative file path."},
		"reason": map[string]string{"type": "string", "description": "Why you need this; shown to the human as untrusted agent text."},
	}, "required": []string{"origin", "itemId", "field", "path", "reason"}}}
}

func (s *server) waitForSecret(ctx context.Context, requestID string) (string, error) {
	if requestID == "" {
		return "", errors.New("secret request returned no requestId")
	}
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
			var status struct {
				Done, Denied bool
				GrantID      string `json:"grantId"`
			}
			query := "?sessionId=" + url.QueryEscape(s.cfg.SessionID) + "&requestId=" + url.QueryEscape(requestID)
			if err := s.daemonJSON(ctx, http.MethodGet, "/internal/secrets/status", query, nil, &status); err != nil {
				continue
			}
			if status.Done {
				if status.Denied {
					return "", errors.New("human denied the secret request")
				}
				return status.GrantID, nil
			}
		}
	}
}

func (s *server) secretFileRead(ctx context.Context, args secretFileReadArgs) (map[string]any, error) {
	var result map[string]any
	err := s.daemonJSON(ctx, http.MethodPost, "/internal/secrets/file/read", "", map[string]string{"sessionId": s.cfg.SessionID, "path": args.Path}, &result)
	return result, err
}
func (s *server) secretFileWrite(ctx context.Context, args secretFileWriteArgs) error {
	var result map[string]any
	return s.daemonJSON(ctx, http.MethodPost, "/internal/secrets/file/write", "", map[string]string{"sessionId": s.cfg.SessionID, "path": args.Path, "revision": args.Revision, "content": args.Content}, &result)
}

func (s *server) secretHTTP(ctx context.Context, args secretHTTPArgs) (map[string]any, error) {
	var result map[string]any
	err := s.daemonJSON(ctx, http.MethodPost, "/internal/secrets/proxy", "", map[string]any{"sessionId": s.cfg.SessionID, "grantId": args.GrantID, "method": args.Method, "url": args.URL, "headers": args.Headers, "body": args.Body}, &result)
	return result, err
}

func (s *server) daemonJSON(ctx context.Context, method, path, query string, body any, out any) error {
	if s.cfg.ControlURL == "" {
		return errors.New("TANDEM_CONTROL_URL not set")
	}
	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.cfg.ControlURL, "/")+path+query, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (s *server) takeover(ctx context.Context, reason, browserID string) error {
	if s.cfg.ControlURL == "" {
		return errors.New("TANDEM_CONTROL_URL not set")
	}
	base := strings.TrimRight(s.cfg.ControlURL, "/") + "/internal/browser/takeover"
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("sessionId", s.cfg.SessionID)
	u.RawQuery = q.Encode()
	body, _ := json.Marshal(map[string]string{"reason": reason, "browserId": browserID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("takeover register failed (%d)", resp.StatusCode)
	}
	var registered struct {
		ReqID string `json:"reqId"`
	}
	if json.NewDecoder(resp.Body).Decode(&registered) != nil || registered.ReqID == "" {
		return errors.New("takeover register returned no reqId")
	}

	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			resolved, err := s.poll(ctx, base, registered.ReqID)
			if errors.Is(err, errDismissed) || errors.Is(err, errTakeoverGone) {
				return err
			}
			if err == nil && resolved {
				return nil
			}
		}
	}
}

func (s *server) poll(ctx context.Context, base, reqID string) (bool, error) {
	u, err := url.Parse(base)
	if err != nil {
		return false, err
	}
	q := u.Query()
	q.Set("reqId", reqID)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// The daemon restarted and no longer knows the request; it has already
		// cleared the notification, so waiting longer would hang the turn.
		return false, errTakeoverGone
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("takeover status failed (%d)", resp.StatusCode)
	}
	var body struct {
		Resolved  bool `json:"resolved"`
		Dismissed bool `json:"dismissed"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, err
	}
	if body.Dismissed {
		return false, errDismissed
	}
	return body.Resolved, nil
}

func (s *server) result(id json.RawMessage, value any) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": idValue(id), "result": value})
}
func (s *server) rpcError(id json.RawMessage, code int, message string) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": idValue(id), "error": map[string]any{"code": code, "message": message}})
}
func idValue(raw json.RawMessage) any { var v any; _ = json.Unmarshal(raw, &v); return v }
func (s *server) write(v any)         { s.mu.Lock(); defer s.mu.Unlock(); _ = json.NewEncoder(s.out).Encode(v) }
