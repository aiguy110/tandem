package acpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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
	ctl     agentadapter.SubagentController
}

func (f *fakeSubagentRouter) BindSubagentController(ctl agentadapter.SubagentController) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctl = ctl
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

// lastUpdate is the latest update announced for the child id.
func (f *fakeSubagentRouter) lastUpdate(id string) (agentadapter.SubagentUpdate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.updates) - 1; i >= 0; i-- {
		if f.updates[i].ExternalID == id {
			return f.updates[i], true
		}
	}
	return agentadapter.SubagentUpdate{}, false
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
	announced := router.updates[0].Capabilities
	router.mu.Unlock()
	if strings.Join(states, ",") != "running/,requires_action/,/,idle/end_turn" {
		t.Fatalf("announced states = %v", states)
	}
	// The RFD's `capabilities.cancel` grants cancelling the child; Claude
	// takes no prompt for it and has no send-to-parent.
	if announced == nil || *announced != (agentadapter.SubagentCapabilities{Cancel: true}) {
		t.Fatalf("announced capabilities = %+v", announced)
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

// omp sends what the client may do with a child on every subagent_update
// (`_meta.omp`); send-to-parent comes from initialize. An update that says
// neither leaves the child's capabilities as they were.
func TestOmpSubagentCapabilitiesComeFromMetaAndInitialize(t *testing.T) {
	router := &fakeSubagentRouter{}
	a := newSubagentAdapter(router)
	a.subagentSendToParent = true
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","title":"0-Task","state":{"state":"running"},"_meta":{"omp":{"canPrompt":false,"canCancel":false}}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","_meta":{"omp":{"canPrompt":true,"canCancel":true}}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","state":{"state":"idle"}}`)
	router.mu.Lock()
	updates := append([]agentadapter.SubagentUpdate(nil), router.updates...)
	router.mu.Unlock()
	want := []*agentadapter.SubagentCapabilities{{}, {Prompt: true, Cancel: true}, nil}
	if len(updates) != len(want) {
		t.Fatalf("updates = %+v", updates)
	}
	for i, u := range updates {
		if !u.SendToParent {
			t.Fatalf("update %d omitted the connection's send-to-parent support", i)
		}
		if (u.Capabilities == nil) != (want[i] == nil) || u.Capabilities != nil && *u.Capabilities != *want[i] {
			t.Fatalf("update %d capabilities = %+v, want %+v", i, u.Capabilities, want[i])
		}
	}
}

// omp's `_meta.omp.spawnPrompt` (the child's per-spawn system prompt block)
// becomes one spawn_prompt event on the child's own transcript; the updates
// without it add nothing there.
func TestOmpSubagentSpawnPromptLandsOnChildTranscript(t *testing.T) {
	router := &fakeSubagentRouter{}
	a := newSubagentAdapter(router)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","title":"0-Task","state":{"state":"running"},"_meta":{"omp":{"canPrompt":false,"canCancel":true}}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","_meta":{"omp":{"canPrompt":false,"canCancel":true,"spawnPrompt":"⁂ Role\nScout\n\n⁂ Context\n# Goal\nFind flakes"}}}`)
	mustUpdate(t, a, "root", `{"sessionUpdate":"subagent_update","sessionId":"root/0-Task","state":{"state":"idle"},"_meta":{"omp":{"canPrompt":true,"canCancel":false}}}`)
	events := router.eventsFor("root/0-Task")
	if len(events) != 1 || events[0]["kind"] != "spawn_prompt" || events[0]["text"] != "⁂ Role\nScout\n\n⁂ Context\n# Goal\nFind flakes" {
		t.Fatalf("child events = %+v", events)
	}
	if len(router.eventsFor("root")) != 0 {
		t.Fatalf("parent got the spawn prompt: %+v", router.eventsFor("root"))
	}
}

const mockAlpha, mockBeta = "sess_mock/Alpha", "sess_mock/Beta"

type turnResult struct {
	stop string
	err  error
}

func textPrompt(text string) []agentadapter.PromptBlock {
	return []agentadapter.PromptBlock{{Type: "text", Text: text}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func eventIndex(events []map[string]any, match func(map[string]any) bool) int {
	for i, ev := range events {
		if match(ev) {
			return i
		}
	}
	return -1
}

// startSubagentMock starts the mock agent with subagent support and runs a
// root turn announcing its children Alpha (with a reply) and Beta (without),
// leaving the root's event stream drained.
func startSubagentMock(t *testing.T) (*Adapter, *fakeSubagentRouter) {
	t.Helper()
	router := &fakeSubagentRouter{}
	a := startMock(t, func(cfg *AdapterConfig) {
		cfg.Subagents = router
		cfg.Transport.Env = append(cfg.Transport.Env, "TANDEM_MOCK_HEARTBEAT=false")
	})
	router.mu.Lock()
	bound := router.ctl
	router.mu.Unlock()
	if bound != agentadapter.SubagentController(a) {
		t.Fatal("the adapter did not bind itself as its subagents' controller")
	}
	if stop, err := a.Prompt(context.Background(), []PromptBlock{{Type: "text", Text: "DERISK_SUBAGENT"}}); err != nil || stop != "end_turn" {
		t.Fatalf("spawning turn = %q, %v", stop, err)
	}
	waitFor(t, "children announced idle", func() bool {
		alpha, okA := router.lastUpdate(mockAlpha)
		beta, okB := router.lastUpdate(mockBeta)
		return okA && okB && alpha.State == "idle" && beta.State == "idle"
	})
	drainEvents(t, a)
	return a, router
}

// A turn the user sends a subagent runs on the child alone, alongside the
// parent's own turn: its output and status go to the child, the parent's
// turn is untouched, the parent's interrupt leaves the child's turn (and its
// permission request) alone, and cancelling the child stops only the child.
func TestSubagentTurnRunsAlongsideTheParentTurn(t *testing.T) {
	a, router := startSubagentMock(t)
	if u, _ := router.lastUpdate(mockAlpha); u.Capabilities == nil || *u.Capabilities != (agentadapter.SubagentCapabilities{Prompt: true}) || !u.SendToParent {
		t.Fatalf("idle child capabilities = %+v", u.Capabilities)
	}
	ctx := context.Background()
	parent := make(chan turnResult, 1)
	go func() {
		stop, err := a.Prompt(ctx, []PromptBlock{{Type: "text", Text: "DERISK_FORK_CANCEL"}})
		parent <- turnResult{stop, err}
	}()
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Working on it." })

	stop, err := a.PromptSubagent(ctx, mockAlpha, "api-1-Alpha", textPrompt("reply with the word PONG"))
	if err != nil || stop != "end_turn" {
		t.Fatalf("child turn = %q, %v", stop, err)
	}
	child := router.eventsFor(mockAlpha)
	working := eventIndex(child, func(e map[string]any) bool { return e["kind"] == "status" && e["status"] == "working" })
	reply := eventIndex(child, func(e map[string]any) bool { return e["kind"] == "message_chunk" && e["text"] == "Child reply: PONG" })
	if last := child[len(child)-1]; working < 0 || reply < working || last["kind"] != "status" || last["status"] != "idle" || last["stopReason"] != "end_turn" {
		t.Fatalf("child events = %+v", child)
	}
	select {
	case got := <-parent:
		t.Fatalf("the child's turn ended the parent's: %+v", got)
	default:
	}

	held := make(chan turnResult, 1)
	go func() {
		stop, err := a.PromptSubagent(ctx, mockAlpha, "api-1-Alpha", textPrompt("CHILD_HOLD"))
		held <- turnResult{stop, err}
	}()
	waitFor(t, "the child's permission request", func() bool {
		return eventIndex(router.eventsFor(mockAlpha), func(e map[string]any) bool { return e["kind"] == "permission_request" }) >= 0
	})
	if err := a.Interrupt(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-parent:
		if got.err != nil || got.stop != "cancelled" {
			t.Fatalf("parent turn = %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the parent's turn was not cancelled")
	}
	if pending := a.PendingApprovals(); len(pending) != 1 || pending[0].ToolCallID != "tc_child" {
		t.Fatalf("the parent's interrupt cancelled the child's permission request: %+v", pending)
	}
	select {
	case got := <-held:
		t.Fatalf("the parent's interrupt ended the child's turn: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	if err := a.CancelSubagent(mockAlpha); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-held:
		if got.err != nil || got.stop != "cancelled" {
			t.Fatalf("cancelled child turn = %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelling the child did not end its turn")
	}
	if pending := a.PendingApprovals(); len(pending) != 0 {
		t.Fatalf("the child's permission request outlived its cancel: %+v", pending)
	}
	for _, ev := range drainEvents(t, a) {
		if text, _ := ev["text"].(string); strings.HasPrefix(text, "Child") || text == "Holding." || ev["kind"] == "permission_request" {
			t.Fatalf("child traffic reached the parent: %+v", ev)
		}
	}
}

// A child the agent can no longer revive fails its turn with
// ErrSubagentUnavailable and settles idle. Sending a child's result to an
// idle root runs a root turn Tandem owns: working until it ends, the root's
// own prompts wait for it, and interrupting the root cancels it. A busy root
// takes the message into its running turn.
func TestSubagentUnavailableAndSendToParent(t *testing.T) {
	a, router := startSubagentMock(t)
	ctx := context.Background()
	if _, err := a.PromptSubagent(ctx, mockAlpha, "api-1-Alpha", textPrompt("CHILD_GONE")); !errors.Is(err, agentadapter.ErrSubagentUnavailable) || !strings.Contains(err.Error(), "it was released") {
		t.Fatalf("unavailable child = %v", err)
	}
	if child := router.eventsFor(mockAlpha); child[len(child)-1]["status"] != "idle" {
		t.Fatalf("unavailable child left at %+v", child[len(child)-1])
	}
	if _, err := a.PromptSubagent(ctx, "sess_mock/Nobody", "x", textPrompt("hi")); !errors.Is(err, agentadapter.ErrSubagentUnavailable) {
		t.Fatalf("unannounced child = %v", err)
	}

	if _, err := a.SendSubagentToParent(ctx, mockBeta, ""); err == nil || !strings.Contains(err.Error(), "no reply to send yet") {
		t.Fatalf("send without a result = %v", err)
	}
	drainEvents(t, a)

	delivery, err := a.SendSubagentToParent(ctx, mockAlpha, "")
	if err != nil || delivery.Delivery != "turn" {
		t.Fatalf("send to the idle root = %+v, %v", delivery, err)
	}
	if got := waitEvent(t, a, "status", nil); got["status"] != "working" {
		t.Fatalf("root status = %+v", got)
	}
	waitEvent(t, a, "session_message", func(e map[string]any) bool {
		return e["direction"] == "in" && e["peer"] == mockAlpha && e["text"] == "Alpha found it."
	})
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Parent got: Alpha found it." })
	if got := waitEvent(t, a, "status", func(e map[string]any) bool { return e["status"] == "idle" }); got["stopReason"] != "end_turn" {
		t.Fatalf("root stop reason = %+v", got)
	}

	// The call returns once the root's turn started, not when it ends.
	delivery, err = a.SendSubagentToParent(ctx, mockAlpha, "SEND_HOLD and wait")
	if err != nil || delivery.Delivery != "turn" || delivery.StopReason != "" {
		t.Fatalf("held send = %+v, %v", delivery, err)
	}
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Parent got: SEND_HOLD and wait" })
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := a.Prompt(short, []PromptBlock{{Type: "text", Text: "must wait"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a prompt overlapped the root's send-to-parent turn: %v", err)
	}
	if err := a.Interrupt(); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Cancelled." })
	if got := waitEvent(t, a, "status", func(e map[string]any) bool { return e["status"] == "idle" }); got["stopReason"] != "cancelled" {
		t.Fatalf("interrupted root stop reason = %+v", got)
	}

	busy := make(chan turnResult, 1)
	go func() {
		stop, err := a.Prompt(ctx, []PromptBlock{{Type: "text", Text: "DERISK_FORK_CANCEL"}})
		busy <- turnResult{stop, err}
	}()
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Working on it." })
	if delivery, err := a.SendSubagentToParent(ctx, mockAlpha, "hello"); err != nil || delivery.Delivery != "injected" {
		t.Fatalf("send to a busy root = %+v, %v", delivery, err)
	}
	waitEvent(t, a, "message_chunk", func(e map[string]any) bool { return e["text"] == "Injected: hello" })
	if err := a.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if got := <-busy; got.err != nil || got.stop != "cancelled" {
		t.Fatalf("busy root turn = %+v", got)
	}
}
