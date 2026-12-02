package acpadapter

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// fakeSubagentRouter records what the adapter routes to subagent sessions.
type fakeSubagentRouter struct {
	mu      sync.Mutex
	updates []agentadapter.SubagentUpdate
	events  map[string][]map[string]any
	reject  map[string]bool
}

func (f *fakeSubagentRouter) SubagentUpdate(u agentadapter.SubagentUpdate) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reject[u.ExternalID] {
		return false
	}
	f.updates = append(f.updates, u)
	return true
}

func (f *fakeSubagentRouter) SubagentEvent(externalID string, ev eventlog.Event) bool {
	data, _ := ev.NormalizedJSON()
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events == nil {
		f.events = map[string][]map[string]any{}
	}
	f.events[externalID] = append(f.events[externalID], m)
	return true
}

func (f *fakeSubagentRouter) SubagentsDetached() {}

func (f *fakeSubagentRouter) eventsFor(id string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.events[id]...)
}

func newSubagentAdapter(router *fakeSubagentRouter) *Adapter {
	a := newUpdateAdapter(nil)
	a.sessionID = "root"
	a.permissions = map[string]pendingPermission{}
	a.cfg.Subagents = router
	return a
}

func mustUpdate(t *testing.T, a *Adapter, sessionID, update string) {
	t.Helper()
	if err := a.handleUpdate(json.RawMessage(`{"sessionId":"` + sessionID + `","update":` + update + `}`)); err != nil {
		t.Fatal(err)
	}
}

func TestClientAdvertisesSubagentsOnlyWithARouter(t *testing.T) {
	without, _ := json.Marshal(newUpdateAdapter(nil).clientCapabilities())
	if strings.Contains(string(without), "subagents") {
		t.Fatalf("capabilities without router = %s", without)
	}
	with, _ := json.Marshal(newSubagentAdapter(&fakeSubagentRouter{}).clientCapabilities())
	if !strings.Contains(string(with), `"subagents":{}`) {
		t.Fatalf("capabilities with router = %s", with)
	}
}

func TestSubagentUpdatesAndTrafficAreDemuxedByACPSession(t *testing.T) {
	router := &fakeSubagentRouter{reject: map[string]bool{"root/rejected": true}}
	a := newSubagentAdapter(router)

	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","title":"0-Task","description":"find the bug","state":{"state":"running"}}`)
	// A grandchild is announced on its parent child's stream.
	mustUpdate(t, a, "root/0-Task", `{"sessionUpdate":"subagent_update","sessionId":"root/1-Sub","title":"1-Sub","state":{"state":"running"}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","state":{"state":"idle","stopReason":"error"}}`)
	// Unknown parent streams and rejected children are not hosted.
	mustUpdate(t, a, "elsewhere", `{"sessionUpdate":"subagent_update","sessionId":"elsewhere/x","state":{"state":"running"}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/rejected","state":{"state":"running"}}`)

	router.mu.Lock()
	updates := append([]agentadapter.SubagentUpdate(nil), router.updates...)
	router.mu.Unlock()
	if len(updates) != 3 {
		t.Fatalf("updates = %+v", updates)
	}
	first := updates[0]
	if first.ExternalID != "root/0-Task" || first.ParentExternalID != "" || first.State != "running" || first.Title == nil || *first.Title != "0-Task" || first.Description == nil || *first.Description != "find the bug" {
		t.Fatalf("first announce = %+v", first)
	}
	if updates[1].ExternalID != "root/1-Sub" || updates[1].ParentExternalID != "root/0-Task" {
		t.Fatalf("grandchild announce = %+v", updates[1])
	}
	if updates[2].State != "idle" || updates[2].StopReason != "error" || updates[2].Title != nil {
		t.Fatalf("state patch = %+v", updates[2])
	}

	// Child traffic goes to the child, never into the root's own stream.
	mustUpdate(t, a, "root/0-Task", `{"sessionUpdate":"session_message","messageId":"assignment:root/0-Task:1","senderSessionId":"root","recipientSessionId":"root/0-Task","content":[{"type":"text","text":"Find it."}]}`)
	mustUpdate(t, a, "root/0-Task", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"looking"}}`)
	mustUpdate(t, a, "root/1-Sub", `{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read","status":"in_progress"}`)
	// The child's own mode is not the parent session's state.
	mustUpdate(t, a, "root/0-Task", `{"sessionUpdate":"current_mode_update","currentModeId":"plan"}`)
	// Unknown sessions are dropped.
	mustUpdate(t, a, "rejected-or-unknown", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"lost"}}`)
	mustUpdate(t, a, "root/rejected", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"lost"}}`)

	child := router.eventsFor("root/0-Task")
	if len(child) != 2 || child[0]["kind"] != "user_message" || child[0]["text"] != "Find it." || child[1]["kind"] != "message_chunk" || child[1]["text"] != "looking" {
		t.Fatalf("child events = %+v", child)
	}
	grandchild := router.eventsFor("root/1-Sub")
	if len(grandchild) != 1 || grandchild[0]["kind"] != "tool_call" || grandchild[0]["id"] != "t1" {
		t.Fatalf("grandchild events = %+v", grandchild)
	}
	if len(a.events) != 0 {
		t.Fatalf("root received %d subagent events, first %v", len(a.events), eventMap(t, <-a.events))
	}
	if _, live := a.liveTools["t1"]; live {
		t.Fatal("a subagent tool call must not be cancelled by interrupting the root turn")
	}

	// Root traffic still reaches the root.
	mustUpdate(t, a, "root", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}`)
	if got := waitEvent(t, a, "message_chunk", nil); got["text"] != "done" {
		t.Fatalf("root event = %v", got)
	}
}

func TestSubagentPermissionRequestIsShownInTheChild(t *testing.T) {
	router := &fakeSubagentRouter{}
	a := newSubagentAdapter(router)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","state":{"state":"running"}}`)
	a.handleRequest(acp.Request{ID: json.RawMessage(`7`), Method: "session/request_permission", Params: json.RawMessage(`{"sessionId":"root/0-Task","toolCall":{"toolCallId":"t9","title":"rm -rf build"},"options":[{"optionId":"allow","name":"Allow"}]}`)})
	events := router.eventsFor("root/0-Task")
	if len(events) != 1 || events[0]["kind"] != "permission_request" || events[0]["toolCallId"] != "t9" {
		t.Fatalf("child events = %+v", events)
	}
	if len(a.events) != 0 {
		t.Fatal("root received the subagent's permission request")
	}
	a.mu.RLock()
	pending := a.permissions[events[0]["reqId"].(string)]
	a.mu.RUnlock()
	if pending.sessionID != "root/0-Task" {
		t.Fatalf("pending permission session = %q", pending.sessionID)
	}
}

// drainEvents returns every event the adapter queued for its own session.
func drainEvents(t *testing.T, a *Adapter) []map[string]any {
	t.Helper()
	var out []map[string]any
	for {
		select {
		case ev := <-a.events:
			out = append(out, eventMap(t, ev))
		default:
			return out
		}
	}
}

// Claude (claude-agent-acp, RFD form) announces an Agent/Task subagent with
// its agent id as the child session id, hides the launch call from the
// parent, and replaces it with session messages: the delegation (outgoing on
// the parent, incoming on the child) and the child's reply. The child's
// updates keep `_meta.claudeCode.parentToolUseId`, which names the launch.
func TestClaudeSubagentRFDTraffic(t *testing.T) {
	router := &fakeSubagentRouter{}
	a := newSubagentAdapter(router)
	a.parentPath = []string{"claudeCode", "parentToolUseId"}
	const launch = "toolu_01Launch"
	meta := `"_meta":{"claudeCode":{"parentToolUseId":"` + launch + `"}}`

	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"a4f2c9e1","title":"Find the flaky test","description":"Explore","capabilities":{"cancel":{}},"state":{"state":"running"}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"session_message","messageId":"`+launch+`","senderSessionId":"root","recipientSessionId":"a4f2c9e1","content":[{"type":"text","text":"Find it."}],"recipientMessageId":"`+launch+`"}`)
	mustUpdate(t, a, "a4f2c9e1", `{"sessionUpdate":"session_message","messageId":"`+launch+`","senderSessionId":"root","recipientSessionId":"a4f2c9e1","content":[{"type":"text","text":"Find it."}],"senderMessageId":"`+launch+`"}`)
	mustUpdate(t, a, "a4f2c9e1", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"looking"},`+meta+`}`)
	mustUpdate(t, a, "a4f2c9e1", `{"sessionUpdate":"tool_call","toolCallId":"toolu_02Read","title":"Read","kind":"read","status":"pending",`+meta+`}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"a4f2c9e1","state":{"state":"requires_action"}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"a4f2c9e1","state":{"state":"thinking-hard"}}`)
	// A launch a permission request already showed stays a parent tool call,
	// with the RFD session reference to the child it launched.
	mustUpdate(t, a, "root", `{"sessionUpdate":"tool_call_update","toolCallId":"`+launch+`","status":"completed","content":[{"type":"content","content":{"type":"text","text":"done"}},{"type":"session","sessionId":"a4f2c9e1"},{"type":"session","sessionId":"never-announced"}]}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"session_message","messageId":"`+launch+`:reply","senderSessionId":"a4f2c9e1","recipientSessionId":"root","content":[{"type":"text","text":"It was the clock."}]}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"a4f2c9e1","state":{"state":"idle","stopReason":"end_turn"}}`)

	router.mu.Lock()
	var states []string
	for _, u := range router.updates {
		states = append(states, u.State+"/"+u.StopReason)
	}
	router.mu.Unlock()
	if strings.Join(states, ",") != "running/,requires_action/,/,idle/end_turn" {
		t.Fatalf("announced states = %v", states)
	}

	child := router.eventsFor("a4f2c9e1")
	if len(child) != 3 || child[0]["kind"] != "user_message" || child[0]["text"] != "Find it." {
		t.Fatalf("child events = %+v", child)
	}
	for _, ev := range child[1:] {
		if _, nested := ev["parentId"]; nested {
			t.Fatalf("child event nests under its own launch: %+v", ev)
		}
	}

	root := drainEvents(t, a)
	if len(root) != 3 {
		t.Fatalf("root events = %+v", root)
	}
	if out := root[0]; out["kind"] != "session_message" || out["direction"] != "out" || out["peer"] != "a4f2c9e1" || out["text"] != "Find it." || out["messageId"] != launch {
		t.Fatalf("delegation = %+v", out)
	}
	if refs, _ := root[1]["subagents"].([]any); root[1]["kind"] != "tool_call_update" || len(refs) != 1 || refs[0] != "a4f2c9e1" {
		t.Fatalf("launch call = %+v", root[1])
	}
	if in := root[2]; in["kind"] != "session_message" || in["direction"] != "in" || in["peer"] != "a4f2c9e1" || in["text"] != "It was the clock." {
		t.Fatalf("reply = %+v", in)
	}
}

// Without the RFD (an agent or bridge that does not announce children), the
// legacy `_meta` parent id still nests subagent output in the parent.
func TestLegacyParentToolCallIDStillNestsOnTheMainStream(t *testing.T) {
	a := newSubagentAdapter(&fakeSubagentRouter{})
	a.parentPath = []string{"claudeCode", "parentToolUseId"}
	mustUpdate(t, a, "root", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"sub"},"_meta":{"claudeCode":{"parentToolUseId":"toolu_9"}}}`)
	if got := waitEvent(t, a, "message_chunk", nil); got["parentId"] != "toolu_9" {
		t.Fatalf("main-stream chunk = %+v", got)
	}
}

// omp's task tool reports its agents in rawOutput.details; their child
// sessions are `<root>/<agentId>`.
func TestOmpTaskToolLinksItsAnnouncedChildren(t *testing.T) {
	a := newSubagentAdapter(&fakeSubagentRouter{})
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Scout","title":"0-Scout","state":{"state":"running"}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"tool_call_update","toolCallId":"task-1","status":"in_progress","rawOutput":{"details":{"progress":[{"index":0,"id":"0-Scout","agent":"explore","status":"running"},{"index":1,"id":"1-Hidden","agent":"explore","status":"pending"}]}}}`)
	got := waitEvent(t, a, "tool_call_update", nil)
	if refs, _ := got["subagents"].([]any); len(refs) != 1 || refs[0] != "root/0-Scout" {
		t.Fatalf("task call = %+v", got)
	}
	if _, raw := got["rawOutput"]; raw {
		t.Fatalf("rawOutput leaked into the event: %+v", got)
	}
}
