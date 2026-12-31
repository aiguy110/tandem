package acpadapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/elicitation"
)

func promptElicit(t *testing.T, a *Adapter, text string) chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := a.Prompt(context.Background(), []PromptBlock{{Type: "text", Text: text}})
		done <- err
	}()
	return done
}

func waitDone(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not finish")
	}
}

func TestElicitationAnswered(t *testing.T) {
	a := startMock(t, nil)
	done := promptElicit(t, a, "DERISK_ELICIT")
	raised := waitEvent(t, a, "elicitation_request", nil)
	reqID := raised["reqId"].(string)
	form := raised["elicitation"].(map[string]any)
	if form["server"] != "Mail" || form["inferred"] != true || form["message"] != "Send it?" {
		t.Fatalf("form = %v", form)
	}
	if err := a.RespondPermission(reqID, "yes"); err == nil {
		t.Fatal("a form was answered as a permission")
	}
	if err := a.RespondElicitation(reqID, elicitation.Answer{Action: "accept", Content: map[string]any{"ok": "maybe"}}); err == nil {
		t.Fatal("accepted a choice that was not offered")
	}
	if err := a.RespondElicitation(reqID, elicitation.Answer{Action: "accept", Content: map[string]any{"ok": "yes"}}); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool {
		return e["text"] == `ELICITED {"action":"accept","content":{"ok":"yes"}}`
	})
	waitDone(t, done)
	if err := a.RespondElicitation(reqID, elicitation.Answer{Action: "decline"}); err == nil {
		t.Fatal("answered twice")
	}
}

func TestElicitationWithdrawnByAgent(t *testing.T) {
	a := startMock(t, nil)
	done := promptElicit(t, a, "DERISK_ELICIT WITHDRAW")
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "ELICIT_ERROR -32800" })
	waitDone(t, done)
	if pending := a.PendingApprovals(); len(pending) != 0 {
		t.Fatalf("pending = %+v", pending)
	}
}

func TestElicitationCancelledByInterrupt(t *testing.T) {
	a := startMock(t, nil)
	done := promptElicit(t, a, "DERISK_ELICIT")
	waitEvent(t, a, "elicitation_request", nil)
	if err := a.Interrupt(); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool {
		text, _ := e["text"].(string)
		return strings.Contains(text, `"action":"cancel"`)
	})
	waitDone(t, done)
}

func TestNameAsker(t *testing.T) {
	running := map[string]mcpToolCall{"one": {"s", "Mail"}, "other": {"child", "Files"}}
	for name, tc := range map[string]struct {
		a          *Adapter
		message    string
		toolCallID string
		want       elicitation.Request
	}{
		"omp server":     {&Adapter{agentName: "omp"}, "Mail asks:\n\nSend it?", "", elicitation.Request{Server: "Mail", Message: "Send it?"}},
		"omp itself":     {&Adapter{agentName: "omp", mcpTools: running}, "Approve plan?", "", elicitation.Request{Agent: true, Message: "Approve plan?"}},
		"prefix ignored": {&Adapter{agentName: "claude"}, "Mail asks:\n\nSend it?", "", elicitation.Request{Message: "Mail asks:\n\nSend it?"}},
		"own tool":       {&Adapter{mcpTools: running}, "Which?", "ask", elicitation.Request{Agent: true, Message: "Which?"}},
		"named call":     {&Adapter{mcpTools: running}, "Send?", "one", elicitation.Request{Server: "Mail", Message: "Send?"}},
		"ambiguous":      {&Adapter{mcpTools: map[string]mcpToolCall{"a": {"s", "A"}, "b": {"s", "B"}, "c": {"s", "C"}}}, "Send?", "", elicitation.Request{Message: "Send?"}},
		"sandboxed":      {&Adapter{agentName: "omp", cfg: AdapterConfig{Confined: true}}, "Mail asks:\n\nSend?", "", elicitation.Request{Server: "Mail", Inferred: true, Message: "Send?"}},
	} {
		got := elicitation.Request{Message: tc.message}
		tc.a.nameAsker(&got, "s", tc.toolCallID)
		if got.Server != tc.want.Server || got.Inferred != tc.want.Inferred || got.Agent != tc.want.Agent || got.Message != tc.want.Message {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestMCPServerOf(t *testing.T) {
	a := &Adapter{cfg: AdapterConfig{MCPServers: []MCPServer{{Name: "my tools"}}}}
	for _, tc := range []struct{ title, input, meta, want string }{
		{"mcp__my_tools__echo", `{}`, `{}`, "my tools"},
		{"Echo", `{}`, `{"claudeCode":{"toolName":"mcp__Mail__send"}}`, "Mail"},
		{"files: read", `{"server":"files","tool":"read"}`, `{}`, "files"},
		{"Bash", `{"server":"files","tool":"read"}`, `{}`, ""},
	} {
		if got := a.mcpServerOf(tc.title, json.RawMessage(tc.input), json.RawMessage(tc.meta)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.title, got, tc.want)
		}
	}
}

// The transport delivers requests and notifications on separate channels, so
// a withdrawal can be seen before the request it names.
func TestWithdrawalBeforeRequest(t *testing.T) {
	a := &Adapter{}
	a.handleCancelRequest(json.RawMessage(`{"requestId":7}`))
	if !a.withdrawn(acp.Request{ID: json.RawMessage("7")}.ID) || a.withdrawn(json.RawMessage("7")) {
		t.Fatal("withdrawal was not matched exactly once")
	}
}

func TestPermissionRequestShowsTheServersQuestion(t *testing.T) {
	router := &fakeSubagentRouter{}
	a := newSubagentAdapter(router)
	a.handleRequest(acp.Request{ID: json.RawMessage(`7`), Method: "session/request_permission", Params: json.RawMessage(`{"sessionId":"root","toolCall":{"toolCallId":"q1","title":"Question from MCP server","rawInput":{"serverName":"deploy","description":"Ship it?"}},"options":[{"optionId":"accept","name":"Allow"}]}`)})
	if got := waitEvent(t, a, "permission_request", nil)["title"]; got != "Question from MCP server (deploy)\nShip it?" {
		t.Fatalf("title = %q", got)
	}
}
