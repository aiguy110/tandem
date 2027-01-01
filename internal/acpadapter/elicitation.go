package acpadapter

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/wire"
)

const (
	elicitationMethod   = "elicitation/create"
	cancelRequestMethod = "$/cancel_request"
	// requestCancelled answers a request the agent itself withdrew.
	requestCancelled = -32800
	// maxCancelledRequests bounds the withdrawals kept for requests not seen
	// yet: the transport queues requests and notifications separately.
	maxCancelledRequests = 16
)

// mcpToolCall is a running tool call served by an MCP server.
type mcpToolCall struct{ sessionID, server string }

// ompServerPrefix is how omp names the MCP server in the message; it sends
// the name nowhere else.
var ompServerPrefix = regexp.MustCompile(`^([^\n]+) asks:\n\n`)

// handleElicitation raises a form the agent, or an MCP server through it,
// asks the user to fill in.
func (a *Adapter) handleElicitation(req acp.Request) {
	var p struct {
		Mode       string          `json:"mode"`
		SessionID  string          `json:"sessionId"`
		ToolCallID string          `json:"toolCallId"`
		Message    string          `json:"message"`
		Schema     json.RawMessage `json:"requestedSchema"`
	}
	refuse := func(reason string) {
		slog.Warn("acp elicitation refused", "session", a.cfg.SessionID, "acp_session", p.SessionID, "mode", p.Mode, "reason", reason)
		if err := a.tr.RespondError(req.ID, invalidParams, "elicitation/create: "+reason, nil); err != nil && a.ctx.Err() == nil {
			a.diagnostic(err)
		}
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		refuse("malformed: " + err.Error())
		return
	}
	switch {
	case p.Mode != "" && p.Mode != "form":
		refuse("only form mode is supported")
		return
	case p.SessionID == "":
		refuse("sessionId is required")
		return
	}
	fields, err := elicitation.ParseSchema(p.Schema)
	if err != nil {
		refuse(err.Error())
		return
	}
	route := a.routeOf(p.SessionID)
	if route == routeUnknown {
		slog.Warn("acp elicitation for unknown session cancelled", "session", a.cfg.SessionID, "acp_session", p.SessionID)
		_ = a.tr.Respond(req.ID, elicitation.Answer{Action: elicitation.ActionCancel}.Result())
		return
	}
	request := elicitation.Request{Message: p.Message, Fields: fields, RaisedAt: time.Now().UnixMilli()}
	a.nameAsker(&request, p.SessionID, p.ToolCallID)
	reqID := fmt.Sprintf("elicit_%d", permissionCounter.Add(1))
	toolCallID := p.ToolCallID
	if toolCallID == "" {
		toolCallID = reqID
	}
	approval := Approval{ReqID: reqID, ToolCallID: toolCallID, Title: request.Title(), Options: []ApprovalOption{}, Elicitation: &request}
	a.mu.Lock()
	a.permissions[reqID] = pendingPermission{wireID: cloneRaw(req.ID), sessionID: p.SessionID, approval: approval}
	a.mu.Unlock()
	slog.Info("elicitation raised", "session", a.cfg.SessionID, "acp_session", p.SessionID, "req_id", reqID, "server", request.Server, "inferred", request.Inferred, "agent", request.Agent, "fields", len(fields))
	ev := agentadapter.ElicitationRequestEvent{ReqID: reqID, ToolCallID: toolCallID, Title: approval.Title, Options: approval.Options, Elicitation: request}
	if route == routeChild {
		a.pushChild(p.SessionID, ev)
		return
	}
	a.emit(ev)
}

// nameAsker fills in who asks. ACP carries no server name, so it comes from
// omp's message prefix or from the tool call that is running.
func (a *Adapter) nameAsker(request *elicitation.Request, sessionID, toolCallID string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if toolCallID != "" {
		if call, ok := a.mcpTools[toolCallID]; ok {
			request.Server = call.server
		} else {
			request.Agent = true
		}
	} else if a.agentName == "omp" {
		if m := ompServerPrefix.FindStringSubmatch(request.Message); m != nil {
			request.Server = m[1]
			request.Message = strings.TrimPrefix(request.Message, m[0])
		} else {
			request.Agent = true
		}
	} else {
		for _, call := range a.mcpTools {
			if call.sessionID != sessionID || call.server == request.Server {
				continue
			}
			if request.Server != "" {
				// Two servers are busy: either may be asking.
				request.Server, request.Inferred = "", false
				return
			}
			request.Server, request.Inferred = call.server, true
		}
	}
	// A sandboxed agent controls everything it sends, names included.
	if a.cfg.Confined && request.Server != "" {
		request.Inferred = true
	}
}

// mcpServerOf returns the MCP server a tool call goes to, "" for other tools.
// Claude names the tool mcp__<server>__<tool>; Codex sends both parts as input.
func (a *Adapter) mcpServerOf(title string, rawInput, meta json.RawMessage) string {
	name := title
	var m struct {
		ClaudeCode struct {
			ToolName string `json:"toolName"`
		} `json:"claudeCode"`
	}
	if json.Unmarshal(meta, &m) == nil && m.ClaudeCode.ToolName != "" {
		name = m.ClaudeCode.ToolName
	}
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		server, _, ok := strings.Cut(rest, "__")
		if !ok {
			return ""
		}
		for _, configured := range a.cfg.MCPServers {
			if toolSafeName.ReplaceAllString(configured.Name, "_") == server {
				return configured.Name
			}
		}
		return server
	}
	var input struct{ Server, Tool string }
	if json.Unmarshal(rawInput, &input) == nil && input.Server != "" && title == input.Server+": "+input.Tool {
		return input.Server
	}
	return ""
}

var toolSafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// RespondElicitation answers a form. The answer is checked against it.
func (a *Adapter) RespondElicitation(reqID string, answer elicitation.Answer) error {
	a.mu.Lock()
	pending, ok := a.permissions[reqID]
	if !ok || pending.approval.Elicitation == nil {
		a.mu.Unlock()
		return fmt.Errorf("this question is no longer open: %s", reqID)
	}
	checked, err := pending.approval.Elicitation.Check(answer)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	delete(a.permissions, reqID)
	a.mu.Unlock()
	if err := a.tr.Respond(pending.wireID, checked.Result()); err != nil {
		return err
	}
	a.emitStatusAfter(pending.sessionID)
	return nil
}

// cancelPending answers a request the user will not decide any more, because
// its turn was stopped.
func (a *Adapter) cancelPending(pending pendingPermission) error {
	if pending.local != nil {
		// Its service request observes serviceStop and gives up.
		return nil
	}
	if pending.approval.Elicitation != nil {
		return a.tr.Respond(pending.wireID, elicitation.Answer{Action: elicitation.ActionCancel}.Result())
	}
	return a.tr.Respond(pending.wireID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
}

// handleCancelRequest withdraws a request the agent stopped waiting for.
func (a *Adapter) handleCancelRequest(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.RequestID) == 0 {
		slog.Warn("acp malformed cancel request ignored", "session", a.cfg.SessionID, "error", err)
		return
	}
	id := string(p.RequestID)
	a.mu.Lock()
	reqID, pending := "", pendingPermission{}
	for key, candidate := range a.permissions {
		if candidate.local == nil && string(candidate.wireID) == id {
			reqID, pending = key, candidate
			delete(a.permissions, key)
			break
		}
	}
	if reqID == "" {
		if a.cancelledRequests = append(a.cancelledRequests, id); len(a.cancelledRequests) > maxCancelledRequests {
			a.cancelledRequests = a.cancelledRequests[1:]
		}
	}
	a.mu.Unlock()
	if reqID == "" {
		return
	}
	var ev wire.Event = agentadapter.PermissionResolvedEvent{ReqID: reqID, Resolution: "expired"}
	waited := time.Duration(0)
	if e := pending.approval.Elicitation; e != nil {
		ev = agentadapter.ElicitationResolvedEvent{ReqID: reqID, Resolution: "expired"}
		waited = time.Since(time.UnixMilli(e.RaisedAt))
	}
	slog.Info("acp request withdrawn by the agent", "session", a.cfg.SessionID, "req_id", reqID, "kind", ev.EventKind(), "waited_ms", waited.Milliseconds())
	if err := a.tr.RespondError(pending.wireID, requestCancelled, "request cancelled", nil); err != nil && a.ctx.Err() == nil {
		a.diagnostic(err)
	}
	if a.routeOf(pending.sessionID) == routeChild {
		a.pushChild(pending.sessionID, ev)
	} else {
		a.emit(ev)
	}
	a.emitStatusAfter(pending.sessionID)
}

// withdrawn reports, once, that the agent cancelled a request before the
// adapter got to it.
func (a *Adapter) withdrawn(id json.RawMessage) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.Index(a.cancelledRequests, string(id))
	if i < 0 {
		return false
	}
	a.cancelledRequests = slices.Delete(a.cancelledRequests, i, i+1)
	return true
}

// emitStatusAfter reports what the session does once a request is settled:
// blocked while another one is open, working while its turn runs. After the
// turn its own end already set the status.
func (a *Adapter) emitStatusAfter(sessionID string) {
	child := a.routeOf(sessionID) == routeChild
	autonomous := !child && a.autonomousWorking()
	a.mu.RLock()
	status := agentadapter.StatusWorking
	running := autonomous || a.turnSessionID != ""
	if child {
		link, turn := a.children[sessionID], a.childTurns[sessionID]
		running = link != nil && (link.state == "running" || link.state == "requires_action") || turn != nil && turn.active > 0
	}
	for _, other := range a.permissions {
		if other.sessionID == sessionID {
			status, running = agentadapter.StatusBlocked, true
			break
		}
	}
	a.mu.RUnlock()
	if !running {
		return
	}
	ev := agentadapter.StatusEvent{Status: status}
	if child {
		a.pushChild(sessionID, ev)
		return
	}
	a.emit(ev)
}
