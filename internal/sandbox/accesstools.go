package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// AccessPath serves the access tools as an MCP server on the gateway.
	AccessPath = "/sandbox/access"
	// AccessServerName is the MCP server name agents see it under.
	AccessServerName = "tandem-sandbox"
)

// accessWait is how long access_request waits for the user before telling the
// agent it will hear later. MCP clients give up on calls after about a minute.
var accessWait = 45 * time.Second

// accessTools lets the agent list access groups and ask the user for one.
type accessTools struct {
	access *Access
	// ctx outlives the requesting call and ends with the session.
	ctx     context.Context
	decided func(sessionID, message string)
}

var accessToolList = []map[string]any{
	{
		"name":        "access_list",
		"description": "List the access groups this sandboxed session may ask for, the target host names in each, and which one is granted.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	},
	{
		"name": "access_request",
		"description": "Ask the user to let this session reach one access group's targets. A session can hold one group for its whole life; another group needs a new session, so ask only when you know which one the task needs. " +
			"Once granted, connect with `ssh <target>`. If the user has not answered yet the call says so: end your turn, you will be told the decision.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"group", "reason"}, "additionalProperties": false, "properties": map[string]any{
			"group":  map[string]any{"type": "string", "description": "Group name from access_list"},
			"reason": map[string]any{"type": "string", "description": "Why this task needs it, for the user to read"},
		}},
	},
}

func (t *accessTools) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var msg rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPIBody)).Decode(&msg); err != nil {
		writeError(w, http.StatusBadRequest, "body must be one JSON-RPC message")
		return
	}
	if len(msg.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		rpcResult(w, msg.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": AccessServerName, "version": "0.1.0"}})
	case "ping":
		rpcResult(w, msg.ID, map[string]any{})
	case "tools/list":
		rpcResult(w, msg.ID, map[string]any{"tools": accessToolList})
	case "tools/call":
		var call struct {
			Name      string `json:"name"`
			Arguments struct {
				Group  string `json:"group"`
				Reason string `json:"reason"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &call); err != nil {
			rpcFail(w, msg.ID, -32602, "invalid tools/call params")
			return
		}
		var text string
		var err error
		switch call.Name {
		case "access_list":
			var raw []byte
			raw, err = json.Marshal(map[string]any{"groups": t.access.List()})
			text = string(raw)
		case "access_request":
			text, err = t.request(r.Context(), call.Arguments.Group, call.Arguments.Reason)
		default:
			rpcFail(w, msg.ID, -32602, "unknown tool: "+call.Name)
			return
		}
		if err != nil {
			text = err.Error()
		}
		rpcResult(w, msg.ID, map[string]any{"content": []any{map[string]string{"type": "text", "text": text}}, "isError": err != nil})
	default:
		rpcFail(w, msg.ID, -32601, "method not found: "+msg.Method)
	}
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (t *accessTools) request(call context.Context, group, reason string) (string, error) {
	type answer struct {
		targets []string
		err     error
	}
	// Unbuffered: a send succeeds only while the call below still listens, so
	// exactly one of the call and the later notice carries the decision.
	answers, gone := make(chan answer), make(chan struct{})
	go func() {
		targets, err := t.access.Request(t.ctx, group, reason)
		select {
		case answers <- answer{targets, err}:
		case <-gone:
			if t.ctx.Err() == nil && t.decided != nil {
				t.decided(t.access.SessionID, accessMessage(group, targets, err))
			}
		}
	}()
	defer close(gone)
	timer := time.NewTimer(accessWait)
	defer timer.Stop()
	select {
	case a := <-answers:
		if a.err != nil {
			return "", a.err
		}
		return accessMessage(group, a.targets, nil), nil
	case <-timer.C:
		return "The user has not answered yet. End your turn; you will be sent the decision.", nil
	case <-call.Done():
		return "", errors.New("the call was cancelled; the request is still with the user")
	}
}

func accessMessage(group string, targets []string, err error) string {
	if err != nil {
		return "Access request for " + group + ": " + err.Error() + "."
	}
	return fmt.Sprintf("Access to %s is granted for this session. Targets: %s. Connect with `ssh <target>`.", group, strings.Join(targets, ", "))
}
