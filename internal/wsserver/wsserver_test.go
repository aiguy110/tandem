package wsserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/elicitation"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/voice"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/gorilla/websocket"
)

type testFederation struct {
	hosts         []federation.Host
	mu            sync.Mutex
	calls         []json.RawMessage
	subscriber    func(string, json.RawMessage)
	subscribeGate <-chan struct{}
	// subscribeTimeout makes a forwarded subscribe time out before the child
	// answers, as a slow child does while restoring its agents.
	subscribeTimeout bool
	subscribeError   error
	// notificationLists, when set, answers list_system_notifications per host.
	notificationLists map[string]string
}

func (f *testFederation) Hosts() []federation.Host {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hosts
}
func (f *testFederation) Subscribe(fn func(string, json.RawMessage)) func() {
	f.mu.Lock()
	f.subscriber = fn
	f.mu.Unlock()
	return func() {}
}
func (f *testFederation) Call(ctx context.Context, hostID string, payload json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append(json.RawMessage(nil), payload...))
	subscriber := f.subscriber
	f.mu.Unlock()
	var command struct {
		T string `json:"t"`
	}
	_ = json.Unmarshal(payload, &command)
	switch command.T {
	case "list_system_notifications":
		f.mu.Lock()
		list, ok := f.notificationLists[hostID]
		f.mu.Unlock()
		if ok {
			return json.RawMessage(`{"t":"system_notifications","notifications":` + list + `}`), nil
		}
		return json.RawMessage(`{"t":"system_notifications","notifications":[{"id":"tandem-update","severity":"attention","title":"Tandem update available","actions":[{"id":"install","label":"Update","primary":true}]}]}`), nil
	case "system_notification_action":
		return json.RawMessage(`{"t":"ack"}`), nil
	case "spawn_agent", "resume_session":
		return json.RawMessage(`{"t":"ack","agentId":"remote-agent"}`), nil
	case "close_agent":
		return json.RawMessage(`{"t":"ack","agentId":"remote-agent"}`), nil
	case "subagent_send_to_parent":
		return json.RawMessage(`{"t":"ack","sessionId":"root-0-Task","ok":true,"delivery":"injected"}`), nil
	case "add_annotation":
		return json.RawMessage(`{"t":"ack","agentId":"remote-agent","annotations":[{"id":"ann-remote","agentId":"remote-agent","seq":5,"role":"assistant","quote":"hello","comment":"clarify"}]}`), nil
	case "subscribe":
		if f.subscribeTimeout {
			return nil, context.DeadlineExceeded
		}
		if f.subscribeError != nil {
			return nil, f.subscribeError
		}
		if f.subscribeGate != nil {
			select {
			case <-f.subscribeGate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if subscriber != nil {
			subscriber(hostID, json.RawMessage(`{"t":"snapshot","agentId":"remote-agent","seq":0,"transcript":[],"status":"idle","pendingApprovals":[]}`))
		}
		return json.RawMessage(`{"t":"ack","agentId":"remote-agent"}`), nil
	case "search_sessions":
		return json.RawMessage(`{"t":"session_search","query":"work","results":[]}`), nil
	case "list_host_metrics":
		return json.RawMessage(`{"t":"host_metrics","metrics":[{"ts":123,"cpuPercent":42,"memoryUsed":10,"memoryTotal":20,"diskUsed":30,"diskTotal":40,"disks":[{"id":"root","used":50,"total":100},{"id":"home","used":30,"total":40}]}]}`), nil
	case "inference_usage":
		return json.RawMessage(`{"t":"inference_usage","usage":{"series":[],"rows":[],"truncated":false}}`), nil
	default:
		return json.RawMessage(`{"t":"ack"}`), nil
	}
}

type testBackend struct {
	mu       sync.RWMutex
	sessions map[string]*session.Session
	resume   struct {
		sessionID, agent, cwd, source string
	}
	annotations    map[string][]store.Annotation
	audioPositions map[string]store.AudioPosition
	now            func() int64
	// dirsGate, when set, holds ListDirs until closed; dirsCalls counts scans.
	dirsGate  chan struct{}
	dirsCalls atomic.Int32
	// spawnOptionsGate, when set, holds SpawnOptions until closed.
	spawnOptionsGate chan struct{}
	// closeGate, when set, holds Close until closed.
	closeGate chan struct{}
	// sentToParent records SubagentSendToParent calls ("<id> <text>");
	// sendToParentErr, when set, fails them.
	sentToParent    []string
	sendToParentErr error
}

type stalledBrowserDriver struct {
	started chan struct{}
}

func (d stalledBrowserDriver) Kind() string { return "stalled-test" }
func (d stalledBrowserDriver) Provision(ctx context.Context, _ string) (browser.ProvisionResult, error) {
	close(d.started)
	<-ctx.Done()
	return browser.ProvisionResult{}, ctx.Err()
}
func (stalledBrowserDriver) Teardown(context.Context, string) error { return nil }
func (stalledBrowserDriver) IsProvisioned(string) bool              { return false }
func (stalledBrowserDriver) PID(string) int                         { return 0 }

func TestPingContinuesWhileBrowserInputIsStalled(t *testing.T) {
	started := make(chan struct{})
	broker := browser.NewBroker(stalledBrowserDriver{started: started}, browser.BrokerConfig{})
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Browser = broker })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "browser_control", "sessionId": "a", "action": "grab", "corrId": "grab"})
	if got := recv(t, c); got["corrId"] != "grab" {
		t.Fatalf("grab ack=%v", got)
	}
	send(t, c, map[string]any{"t": "browser_input", "sessionId": "a", "event": map[string]any{"kind": "click"}, "corrId": "input"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("browser operation did not start")
	}
	send(t, c, map[string]any{"t": "ping", "corrId": "alive"})
	c.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	var got map[string]any
	if err := c.ReadJSON(&got); err != nil || got["t"] != "pong" || got["corrId"] != "alive" {
		t.Fatalf("ping blocked behind browser: reply=%v err=%v", got, err)
	}
}

func TestBrowserDialogAnswerIsNotQueuedBehindStalledInput(t *testing.T) {
	started := make(chan struct{})
	broker := browser.NewBroker(stalledBrowserDriver{started: started}, browser.BrokerConfig{})
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Browser = broker })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "browser_control", "sessionId": "a", "action": "grab", "corrId": "grab"})
	if got := recv(t, c); got["corrId"] != "grab" {
		t.Fatalf("grab ack=%v", got)
	}
	send(t, c, map[string]any{"t": "browser_input", "sessionId": "a", "event": map[string]any{"kind": "click"}, "corrId": "input"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("browser operation did not start")
	}
	send(t, c, map[string]any{"t": "browser_dialog", "sessionId": "a", "action": "maybe", "event": map[string]any{"targetId": "p"}, "corrId": "bad"})
	send(t, c, map[string]any{"t": "browser_dialog", "sessionId": "a", "action": "dismiss", "event": map[string]any{"targetId": "p"}, "corrId": "answer"})
	replies := map[string]string{}
	c.SetReadDeadline(time.Now().Add(time.Second))
	for len(replies) < 2 {
		var got map[string]any
		if err := c.ReadJSON(&got); err != nil {
			t.Fatalf("dialog answers blocked behind browser input: %v (got %v)", err, replies)
		}
		if corr, _ := got["corrId"].(string); corr == "bad" || corr == "answer" {
			replies[corr], _ = got["error"].(string)
		}
	}
	if !strings.Contains(replies["bad"], "accept or dismiss") || !strings.Contains(replies["answer"], "no JavaScript dialog") {
		t.Fatalf("replies=%v", replies)
	}
}

func TestPagedSnapshotPreservesUnicodeAndSurvivesSmallWriteQueue(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 2)
	text := strings.Repeat("🙂 browser \"state\"\n", 40000)
	payload, _ := json.Marshal(map[string]any{"kind": "message_chunk", "role": "assistant", "text": text})
	if _, err := backend.Get("a").Log.Append(eventlog.Event{Kind: "message_chunk", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "sessionId": "a", "pagedReplay": true})
	var assembled strings.Builder
	chunks := 0
	for {
		msg := recv(t, c)
		switch msg["t"] {
		case "snapshot_start":
		case "snapshot_chunk":
			chunk := msg["data"].(string)
			if len(chunk) > 128<<10 {
				t.Fatalf("unbounded snapshot chunk: %d", len(chunk))
			}
			assembled.WriteString(chunk)
			chunks++
		case "snapshot_end":
			var snapshot struct {
				Transcript []struct{ Event struct{ Text string } }
			}
			if err := json.Unmarshal([]byte(assembled.String()), &snapshot); err != nil {
				t.Fatal(err)
			}
			if chunks < 2 || len(snapshot.Transcript) != 1 || snapshot.Transcript[0].Event.Text != text {
				t.Fatal("snapshot lost history or corrupted Unicode")
			}
			if got := recv(t, c); got["t"] != "ack" {
				t.Fatalf("subscribe ack=%v", got)
			}
			send(t, c, map[string]any{"t": "ping", "corrId": "after-replay"})
			if got := recv(t, c); got["t"] != "pong" {
				t.Fatalf("connection did not survive replay: %v", got)
			}
			return
		default:
			t.Fatalf("unexpected replay message: %v", msg["t"])
		}
	}
}

func TestMouseMoveCoalescingPreservesButtonAndControlOrder(t *testing.T) {
	c := newConnection(&Handler{opts: Options{WriteQueue: 16}}, nil)
	defer c.close()
	for _, m := range []clientMessage{
		{T: "browser_input", SessionID: "a", Event: browser.BrowserInputEvent{Kind: "mousemove", X: 1}},
		{T: "browser_input", SessionID: "a", Event: browser.BrowserInputEvent{Kind: "mousemove", X: 2}},
		{T: "browser_input", SessionID: "a", Event: browser.BrowserInputEvent{Kind: "mousedown"}},
		{T: "browser_input", SessionID: "a", Event: browser.BrowserInputEvent{Kind: "mousemove", X: 3}},
		{T: "browser_input", SessionID: "a", Event: browser.BrowserInputEvent{Kind: "mouseup"}},
		{T: "browser_control", SessionID: "a", Action: "release"},
	} {
		c.enqueueBrowser(m)
	}
	if len(c.browserQueue) != 5 || c.browserQueue[0].Event.X != 2 || c.browserQueue[1].Event.Kind != "mousedown" || c.browserQueue[3].Event.Kind != "mouseup" || c.browserQueue[4].Action != "release" {
		t.Fatalf("input order lost: %#v", c.browserQueue)
	}
}

func TestPingOvertakesBackpressuredSnapshotReplay(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 2)
	payload, _ := json.Marshal(map[string]any{"kind": "message_chunk", "role": "assistant", "text": strings.Repeat("x", 16<<20)})
	if _, err := backend.Get("a").Log.Append(eventlog.Event{Kind: "message_chunk", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "sessionId": "a", "pagedReplay": true})
	// Preparing a 16 MiB fixture under the race detector is intentionally
	// expensive; the assertion below measures ping ordering once streaming starts.
	c.SetReadDeadline(time.Now().Add(15 * time.Second))
	var msg map[string]any
	if err := c.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if msg["t"] != "snapshot_start" {
		t.Fatalf("snapshot start=%v", msg["t"])
	}
	// Stop consuming briefly so the two-message queue and TCP send buffer fill.
	time.Sleep(50 * time.Millisecond)
	send(t, c, map[string]any{"t": "ping", "corrId": "during-replay"})
	for {
		msg := recv(t, c)
		if msg["t"] == "pong" && msg["corrId"] == "during-replay" {
			return
		}
		if msg["t"] == "snapshot_end" || msg["t"] == "ack" {
			t.Fatal("liveness probe waited for the entire replay")
		}
	}
}

func TestCommandRepliesAndLiveEventsOvertakeBackpressuredReplay(t *testing.T) {
	_, backend, a, _, url := setupWS(t, 64)
	payload, _ := json.Marshal(map[string]any{"kind": "message_chunk", "role": "assistant", "text": strings.Repeat("x", 16<<20)})
	if _, err := backend.Get("a").Log.Append(eventlog.Event{Kind: "message_chunk", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "sessionId": "a", "pagedReplay": true})
	c.SetReadDeadline(time.Now().Add(15 * time.Second))
	var msg map[string]any
	if err := c.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if msg["t"] != "snapshot_start" {
		t.Fatalf("snapshot start=%v", msg["t"])
	}
	time.Sleep(50 * time.Millisecond)
	send(t, c, map[string]any{"t": "list_agents"})
	a.events <- event("live")
	sawAgents, ended := false, false
	for {
		msg := recv(t, c)
		switch msg["t"] {
		case "agents":
			if ended {
				t.Fatal("command reply waited for the entire replay")
			}
			sawAgents = true
		case "snapshot_end":
			ended = true
		case "event":
			// The live event must never overtake the snapshot it follows.
			if !ended {
				t.Fatal("live event overtook its subscription's snapshot")
			}
			if seq, _ := msg["seq"].(float64); seq != 2 {
				t.Fatalf("live seq=%v want 2", msg["seq"])
			}
			if !sawAgents {
				t.Fatal("agents reply missing")
			}
			return
		}
	}
}

func TestLightSnapshotKeepsRequestsLatestStateAndTail(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 64)
	log := backend.Get("a").Log
	appendEvent := func(kind string, fields map[string]any) {
		fields["kind"] = kind
		payload, _ := json.Marshal(fields)
		if _, err := log.Append(eventlog.Event{Kind: kind, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("takeover_request", map[string]any{"reqId": "r1", "reason": "login"})
	appendEvent("usage", map[string]any{"used": 1, "size": 10})
	for i := 0; i < 20; i++ {
		appendEvent("tool_call", map[string]any{"toolCallId": fmt.Sprint(i), "title": "t"})
	}
	appendEvent("usage", map[string]any{"used": 2, "size": 10})
	for i := 0; i < 3; i++ {
		appendEvent("tool_call", map[string]any{"toolCallId": fmt.Sprint("tail", i), "title": "t"})
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "sessionId": "a", "transcriptTail": 3})
	msg := recv(t, c)
	if msg["t"] != "snapshot" || msg["partial"] != true {
		t.Fatalf("light snapshot=%v partial=%v", msg["t"], msg["partial"])
	}
	var kinds []string
	for _, entry := range msg["transcript"].([]any) {
		event := entry.(map[string]any)["event"].(map[string]any)
		kinds = append(kinds, event["kind"].(string))
	}
	want := []string{"takeover_request", "usage", "tool_call", "tool_call", "tool_call"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %v want %v", kinds, want)
	}

	full := dial(t, url)
	send(t, full, map[string]any{"t": "subscribe", "sessionId": "a"})
	msg = recv(t, full)
	if _, partial := msg["partial"]; partial || len(msg["transcript"].([]any)) != 26 {
		t.Fatalf("full snapshot partial=%v events=%d", msg["partial"], len(msg["transcript"].([]any)))
	}
}

func TestStateSnapshotKeepsOnlyRequestsAndLatestState(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 64)
	log := backend.Get("a").Log
	appendEvent := func(kind string, fields map[string]any) {
		fields["kind"] = kind
		payload, _ := json.Marshal(fields)
		if _, err := log.Append(eventlog.Event{Kind: kind, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("secret_request", map[string]any{"requestId": "s1", "service": "x"})
	appendEvent("session_config", map[string]any{"configOptions": []any{}})
	appendEvent("available_commands", map[string]any{"commands": []any{}})
	appendEvent("usage", map[string]any{"used": 1, "size": 10})
	for i := range 5 {
		appendEvent("tool_call", map[string]any{"toolCallId": fmt.Sprint(i), "title": "t"})
	}
	appendEvent("usage", map[string]any{"used": 2, "size": 10})
	appendEvent("message_chunk", map[string]any{"text": "latest"})
	c := dial(t, url)
	// transcriptTail is the fallback for older hosts; stateSnapshot overrides it.
	send(t, c, map[string]any{"t": "subscribe", "sessionId": "a", "transcriptTail": 30, "stateSnapshot": true})
	msg := recv(t, c)
	if msg["t"] != "snapshot" || msg["partial"] != true {
		t.Fatalf("state snapshot=%v partial=%v", msg["t"], msg["partial"])
	}
	var kept []string
	for _, entry := range msg["transcript"].([]any) {
		event := entry.(map[string]any)["event"].(map[string]any)
		kept = append(kept, fmt.Sprint(event["kind"], event["used"]))
	}
	want := []string{"secret_request<nil>", "usage2"}
	if strings.Join(kept, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %v want %v", kept, want)
	}
}

type inertBrowserDriver struct{}

func (inertBrowserDriver) Kind() string { return "test" }
func (inertBrowserDriver) Provision(context.Context, string) (browser.ProvisionResult, error) {
	return browser.ProvisionResult{}, errors.New("not provisioned by this test")
}
func (inertBrowserDriver) Teardown(context.Context, string) error { return nil }
func (inertBrowserDriver) IsProvisioned(string) bool              { return false }
func (inertBrowserDriver) PID(string) int                         { return 0 }

func (b *testBackend) Get(id string) *session.Session {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.sessions[id]
}
func (*testBackend) Summaries(context.Context) []registry.Summary {
	return []registry.Summary{{ID: "a", Name: "a", ControlMode: "transcript"}}
}
func (b *testBackend) ListDirs(context.Context) ([]workspace.RepoInfo, error) {
	b.dirsCalls.Add(1)
	if b.dirsGate != nil {
		<-b.dirsGate
	}
	return []workspace.RepoInfo{{Path: "/repo", Name: "repo"}}, nil
}
func (*testBackend) ListWorkspaceEntries(context.Context, string, string) ([]registry.WorkspaceEntry, error) {
	return []registry.WorkspaceEntry{{Path: "src", IsDir: true}, {Path: "README.md"}}, nil
}
func (*testBackend) ListGitRefs(context.Context, string) ([]workspace.GitRefInfo, error) {
	return []workspace.GitRefInfo{{Ref: "refs/heads/main", DisplayName: "main", Kind: workspace.RefLocalBranch, Commit: "abc", IsCurrent: true, IsDefault: true}}, nil
}
func (*testBackend) ClosePreview(context.Context, string) (*workspace.ClosePreview, error) {
	ahead, behind := 1, 0
	return &workspace.ClosePreview{Kind: workspace.KindWorktree, Uncommitted: "?? dirty", Unmerged: "abc work", TargetRef: "refs/heads/main", Ahead: &ahead, Behind: &behind}, nil
}
func (*testBackend) Diff(context.Context, string) (*workspace.Diff, error) {
	return &workspace.Diff{Uncommitted: "diff --git a/a b/a", Committed: "diff --git a/b b/b", TargetRef: "refs/heads/main"}, nil
}
func (*testBackend) AgentCatalog() registry.Catalog {
	return registry.Catalog{DefaultAgent: "codex", Agents: []registry.CatalogAgent{}}
}
func (b *testBackend) Spawn(context.Context, agentadapter.Spec) (*session.Session, error) {
	return b.Get("a"), nil
}
func (b *testBackend) SpawnOptions(context.Context, string, string, []string, string) (registry.SpawnOptions, error) {
	if b.spawnOptionsGate != nil {
		<-b.spawnOptionsGate
	}
	return registry.SpawnOptions{Modes: json.RawMessage(`null`), ConfigOptions: []json.RawMessage{}}, nil
}
func (b *testBackend) Close(_ context.Context, id string, _, _, _ bool) (bool, error) {
	if b.closeGate != nil {
		<-b.closeGate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[id] == nil {
		return false, nil
	}
	delete(b.sessions, id)
	return true, nil
}
func (*testBackend) SubagentIDs(string) []string { return nil }
func (b *testBackend) SubagentSendToParent(_ context.Context, id, text string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sentToParent = append(b.sentToParent, id+" "+text)
	if b.sendToParentErr != nil {
		return "", b.sendToParentErr
	}
	return "turn", nil
}
func (*testBackend) Rename(string, string) error                          { return nil }
func (*testBackend) ResolveNameSuggestion(string, bool) error             { return nil }
func (*testBackend) GenerateName(context.Context, string) (string, error) { return "", nil }
func (*testBackend) MarkRead(string, int64) (bool, error)                 { return false, nil }
func (*testBackend) Reorder(string, string, bool) error                   { return nil }
func (b *testBackend) SetMode(ctx context.Context, id, mode string) error {
	s := b.Get(id)
	if s == nil {
		return errors.New("no such agent")
	}
	return s.SetMode(ctx, mode)
}
func (b *testBackend) SetConfigOption(ctx context.Context, id, configID string, value any) error {
	s := b.Get(id)
	if s == nil {
		return errors.New("no such agent")
	}
	return s.SetConfigOption(ctx, configID, value)
}
func (*testBackend) SetAudioEnabled(string, bool) error       { return nil }
func (*testBackend) SetAudioFocus(string, string, bool) error { return nil }

// SetAudioPosition and AudioPosition are an in-memory stand-in for the store,
// mirroring the ListAnnotations/UpsertAnnotation pattern above, so WS tests
// can exercise set_audio_position + the snapshot's audioPosition field
// without a real database.
func (b *testBackend) SetAudioPosition(sessionID string, seq, positionMs int64) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	updatedAt := int64(0)
	if b.now != nil {
		updatedAt = b.now()
	}
	if b.audioPositions == nil {
		b.audioPositions = map[string]store.AudioPosition{}
	}
	if seq == 0 {
		delete(b.audioPositions, sessionID)
		return updatedAt, nil
	}
	b.audioPositions[sessionID] = store.AudioPosition{SessionID: sessionID, Seq: seq, PositionMs: positionMs, UpdatedAt: updatedAt}
	return updatedAt, nil
}
func (b *testBackend) CleanupList(context.Context, time.Duration) (*registry.CleanupReport, error) {
	return &registry.CleanupReport{}, nil
}
func (b *testBackend) CleanupDiskUsage(context.Context, string) (registry.DiskUsage, error) {
	return registry.DiskUsage{}, nil
}
func (b *testBackend) CleanupApply(context.Context, registry.CleanupAction) error { return nil }
func (b *testBackend) AudioPosition(sessionID string) (*store.AudioPosition, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	pos, ok := b.audioPositions[sessionID]
	if !ok {
		return nil, nil
	}
	return &pos, nil
}

func (b *testBackend) CaptureSnapshot(context.Context, string, string, string) (store.BrowserSnapshot, error) {
	return store.BrowserSnapshot{}, nil
}
func (b *testBackend) ListSnapshots() ([]store.BrowserSnapshot, error)              { return nil, nil }
func (b *testBackend) DeleteSnapshot(string) error                                  { return nil }
func (b *testBackend) RestartBrowser(context.Context, string, string, string) error { return nil }
func (b *testBackend) SetBrowserWindow(context.Context, string, string, string) error {
	return nil
}
func (b *testBackend) SetBrowserGrant(string, string, bool) error { return nil }
func (b *testBackend) HasBrowserInstance(sessionID, browserID string) bool {
	return browserID == "default" && b.Get(sessionID) != nil
}
func (b *testBackend) CloseInstance(context.Context, string, string) error    { return nil }
func (b *testBackend) RestartHarness(context.Context, string) error           { return nil }
func (b *testBackend) ListProfiles(string) ([]store.Profile, []string, error) { return nil, nil, nil }
func (b *testBackend) ListAllProfiles() ([]store.Profile, map[string][]string, error) {
	return []store.Profile{{ID: "p1", Name: "one"}}, map[string][]string{"/repo": {"p1"}}, nil
}
func (b *testBackend) RenameProfile(string, string) error { return nil }
func (b *testBackend) DeleteProfile(string) error         { return nil }
func (b *testBackend) ForgetProfile(string, string) error { return nil }
func (*testBackend) ResumeCatalog(context.Context) (registry.ResumeCatalog, error) {
	return registry.ResumeCatalog{Sessions: []registry.ResumableSession{{
		SessionID: "vendor-session", Source: "history", Agent: "codex",
		Adapter: "pty", CWD: "/repo", Resumable: true,
	}}}, nil
}
func (b *testBackend) SearchSessions(ctx context.Context, q registry.SessionSearchQuery) (registry.SessionSearchResponse, error) {
	if q.Query == "blocks until canceled" {
		<-ctx.Done()
		return registry.SessionSearchResponse{}, ctx.Err()
	}
	query := q.Query
	return registry.SessionSearchResponse{SemanticPending: q.TextOnly, Results: []registry.SessionSearchResult{{
		Session: registry.ResumableSession{
			SessionID: "vendor-session", Source: "history", Agent: "codex",
			Adapter: "pty", CWD: "/repo", Resumable: true,
		},
		Score: -1,
		Hits: []registry.SessionSearchHit{{
			EntryID: "entry-1", Role: "assistant",
			Match: store.HistoryExcerpt{Text: "matched " + query, Highlights: []store.Highlight{{Start: 8, End: 8 + len([]rune(query))}}},
		}},
	}}}, nil
}
func (b *testBackend) Resume(_ context.Context, sessionID, agent, cwd, source string) (*session.Session, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resume.sessionID, b.resume.agent, b.resume.cwd, b.resume.source = sessionID, agent, cwd, source
	return b.sessions["a"], nil
}

// ListAnnotations, UpsertAnnotation, DeleteAnnotation, and ClearAnnotations are
// an in-memory stand-in for the store, exercising the wsserver protocol
// (add/update/delete/clear + snapshot + broadcast) without a real database.
func (b *testBackend) ListAnnotations(sessionID string) ([]store.Annotation, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]store.Annotation, len(b.annotations[sessionID]))
	copy(out, b.annotations[sessionID])
	return out, nil
}
func (b *testBackend) UpsertAnnotation(a store.Annotation) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.annotations == nil {
		b.annotations = map[string][]store.Annotation{}
	}
	list := b.annotations[a.SessionID]
	for i := range list {
		if list[i].ID == a.ID {
			list[i] = a
			return nil
		}
	}
	b.annotations[a.SessionID] = append(list, a)
	return nil
}
func (b *testBackend) DeleteAnnotation(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sessionID, list := range b.annotations {
		for i := range list {
			if list[i].ID == id {
				b.annotations[sessionID] = append(list[:i], list[i+1:]...)
				return nil
			}
		}
	}
	return nil
}
func (b *testBackend) ClearAnnotations(sessionID string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.annotations[sessionID])
	delete(b.annotations, sessionID)
	return n, nil
}

type testAdapter struct {
	events        chan eventlog.Event
	done          chan struct{}
	mu            sync.Mutex
	prompts       [][]agentadapter.PromptBlock
	inputs        [][]byte
	cols, rows    uint16
	permissions   [][2]string
	modes         []string
	configOptions []struct {
		id    string
		value any
	}
	interrupts, closes int
	promptGate         chan struct{}
}

func (a *testAdapter) Capabilities() agentadapter.Capabilities { return agentadapter.Capabilities{} }
func (a *testAdapter) Events() <-chan eventlog.Event           { return a.events }
func (a *testAdapter) Done() <-chan struct{}                   { return a.done }
func (a *testAdapter) Prompt(ctx context.Context, blocks []agentadapter.PromptBlock) (string, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, blocks)
	gate := a.promptGate
	a.mu.Unlock()
	if gate != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-gate:
		}
	}
	return "", nil
}
func (a *testAdapter) SendInput(v []byte) error {
	a.mu.Lock()
	a.inputs = append(a.inputs, append([]byte{}, v...))
	a.mu.Unlock()
	return nil
}
func (a *testAdapter) Resize(cols, rows uint16) error {
	a.mu.Lock()
	a.cols, a.rows = cols, rows
	a.mu.Unlock()
	return nil
}
func (*testAdapter) RespondElicitation(string, elicitation.Answer) error { return nil }
func (a *testAdapter) RespondPermission(req, option string) error {
	a.mu.Lock()
	a.permissions = append(a.permissions, [2]string{req, option})
	a.mu.Unlock()
	return nil
}
func (a *testAdapter) Interrupt() error { a.mu.Lock(); a.interrupts++; a.mu.Unlock(); return nil }
func (a *testAdapter) SetMode(_ context.Context, mode string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.modes = append(a.modes, mode)
	return nil
}
func (a *testAdapter) SetConfigOption(_ context.Context, id string, value any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.configOptions = append(a.configOptions, struct {
		id    string
		value any
	}{id, value})
	return nil
}
func (a *testAdapter) Close(context.Context) error {
	a.mu.Lock()
	a.closes++
	a.mu.Unlock()
	return nil
}
func (*testAdapter) ExternalSessionID() string { return "" }
func (*testAdapter) PID() int                  { return 0 }

func setupWS(t *testing.T, queue int) (*store.Store, *testBackend, *testAdapter, *httptest.Server, string) {
	return setupWSHistory(t, queue, nil)
}

func TestRemoteSubscriptionDoesNotBlockLocalWakeup(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	f := &testFederation{subscribeGate: gate}
	_, backend, _, _, url := setupWSOptions(t, 64, nil, func(o *Options) { o.Federation = f })
	backend.Get("a").Spec.Harness = "claude"
	backend.Get("a").PushEvent(eventlog.Event{Kind: "message_chunk", Payload: json.RawMessage(`{"kind":"message_chunk","text":"Usage limit reached; try again in 2 hours"}`)})
	backend.Get("a").PushEvent(eventlog.Event{Kind: "error", Payload: json.RawMessage(`{"kind":"error","message":"Internal error"}`)})
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "hostId": "offline", "sessionId": "remote", "corrId": "remote-sub"})
	send(t, c, map[string]any{"t": "set_rate_limit_auto_continue", "sessionId": "a", "enabled": true, "message": "First line.\nSecond line.", "corrId": "wake"})
	got := recv(t, c)
	if got["t"] != "ack" || got["corrId"] != "wake" || got["error"] != nil {
		t.Fatalf("wake-up blocked by remote subscription: %#v", got)
	}
	latest, ok, err := backend.Get("a").Log.LatestOfKind("rate_limit")
	if err != nil || !ok || !strings.Contains(string(latest.Event.Payload), `"enabled":true`) || !strings.Contains(string(latest.Event.Payload), `First line.\nSecond line.`) {
		t.Fatalf("wake-up was not persisted: %s, %v", latest.Event.Payload, err)
	}
}

func setupWSHistory(t *testing.T, queue int, history HistoryLifecycle) (*store.Store, *testBackend, *testAdapter, *httptest.Server, string) {
	return setupWSOptions(t, queue, history, nil)
}

func setupWSOptions(t *testing.T, queue int, history HistoryLifecycle, tweak func(*Options)) (*store.Store, *testBackend, *testAdapter, *httptest.Server, string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	log, err := eventlog.New("a", db, 2)
	if err != nil {
		t.Fatal(err)
	}
	a := &testAdapter{events: make(chan eventlog.Event, 10000), done: make(chan struct{})}
	s, err := session.New("a", "a", agentadapter.Spec{}, a, log)
	if err != nil {
		t.Fatal(err)
	}
	b := &testBackend{sessions: map[string]*session.Session{"a": s}}
	opts := Options{PromptRequests: db, Token: "secret", Registry: b, WriteQueue: queue, History: history, Automation: &automation.Service{Store: db}}
	if tweak != nil {
		tweak(&opts)
	}
	server := httptest.NewServer(New(opts))
	t.Cleanup(func() { server.Close(); db.Close() })
	return db, b, a, server, "ws" + strings.TrimPrefix(server.URL, "http")
}

func TestAutomationListAndEnableToggle(t *testing.T) {
	db, _, _, _, url := setupWS(t, 0)
	if err := db.UpsertAutomationJob(store.AutomationJob{ID: "job-1", RepositoryID: "/repo/.git", ScriptPath: ".tandem/scripts/check.ts", Name: "check", Cron: "every 5m", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_automation", "corrId": "auto-1"})
	got := recv(t, c)
	if got["t"] != "automation" || got["corrId"] != "auto-1" || len(got["jobs"].([]any)) != 1 {
		t.Fatalf("automation=%#v", got)
	}
	if next, _ := got["jobs"].([]any)[0].(map[string]any)["nextAt"].(float64); next <= float64(time.Now().UnixMilli()) {
		t.Fatalf("enabled job nextAt=%v, want a future run", next)
	}
	send(t, c, map[string]any{"t": "set_automation_enabled", "id": "job-1", "enabled": false, "corrId": "auto-2"})
	got = recv(t, c)
	jobs := got["jobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["enabled"] != false {
		t.Fatalf("toggled=%#v", got)
	}
	if _, ok := jobs[0].(map[string]any)["nextAt"]; ok {
		t.Fatalf("paused job has nextAt: %#v", jobs[0])
	}
	send(t, c, map[string]any{"t": "sync_automation_job", "id": "job-1", "corrId": "auto-3"})
	if got = recv(t, c); got["corrId"] != "auto-3" || got["error"] == nil {
		t.Fatalf("sync of a job whose repository is gone=%#v, want an error", got)
	}
	send(t, c, map[string]any{"t": "delete_automation_job", "id": "job-1", "corrId": "auto-4"})
	if got = recv(t, c); got["corrId"] != "auto-4" || got["error"] != nil || len(got["jobs"].([]any)) != 0 {
		t.Fatalf("after delete=%#v", got)
	}
}

func TestSystemNotificationsSnapshotBroadcastAndAction(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	center := notifications.New()
	center.Upsert(notifications.Notification{ID: "update", Severity: "attention", Title: "Update available"})
	var actedID, actedAction string
	handler := New(Options{
		Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: center,
		NotificationAction: func(_ context.Context, id, action string) (string, error) {
			actedID, actedAction = id, action
			return "a", nil
		},
	})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	send(t, c, map[string]any{"t": "list_system_notifications", "corrId": "list"})
	got := recv(t, c)
	if got["t"] != "system_notifications" || got["corrId"] != "list" || len(got["notifications"].([]any)) != 1 {
		t.Fatalf("snapshot = %#v", got)
	}
	center.Upsert(notifications.Notification{ID: "update", Severity: "success", Title: "Ready"})
	if got = recv(t, c); got["t"] != "system_notifications" || got["notifications"].([]any)[0].(map[string]any)["title"] != "Ready" {
		t.Fatalf("broadcast = %#v", got)
	}
	send(t, c, map[string]any{"t": "system_notification_action", "notificationId": "update", "action": "configure", "corrId": "act"})
	// An action that spawned a session must refresh every client's agent list
	// (and with it a federation parent's snapshot) before acknowledging.
	if got = recv(t, c); got["t"] != "agents" {
		t.Fatalf("expected agents broadcast before ack, got %#v", got)
	}
	if got = recv(t, c); got["t"] != "ack" || got["agentId"] != "a" || got["corrId"] != "act" {
		t.Fatalf("action ack = %#v", got)
	}
	if actedID != "update" || actedAction != "configure" {
		t.Fatalf("action = %q %q", actedID, actedAction)
	}
}

// A host's own update prompt must reach the parent's notification panel
// labelled with its host, and acting on it must run on that host rather than
// against the parent's local update service.
func TestRemoteSystemNotificationsAreNamespacedAndRouted(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{hosts: []federation.Host{{ID: "host-one", Name: "builder", Status: "connected"}}}
	center := notifications.New()
	handler := New(Options{
		Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: center, Federation: fed,
		NotificationAction: func(context.Context, string, string) (string, error) {
			t.Error("remote notification action was handled locally")
			return "", nil
		},
	})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	// The correlated reply and the broadcast that follows the host fetch race
	// each other, and either may be the empty pre-fetch snapshot, so read
	// until a list containing the relayed notification arrives.
	var remote map[string]any
	send(t, c, map[string]any{"t": "list_system_notifications", "corrId": "list"})
	for remote == nil {
		got := recv(t, c)
		if got["t"] != "system_notifications" {
			t.Fatalf("unexpected message = %#v", got)
		}
		for _, item := range got["notifications"].([]any) {
			remote = item.(map[string]any)
		}
	}
	if remote["hostId"] != "host-one" || remote["hostName"] != "builder" || remote["title"] != "Tandem update available" {
		t.Fatalf("relayed notification = %#v", remote)
	}
	id, _ := remote["id"].(string)
	if id == "tandem-update" {
		t.Fatal("remote notification kept the host's unqualified ID")
	}

	send(t, c, map[string]any{"t": "system_notification_action", "notificationId": id, "action": "install", "corrId": "act"})
	for {
		// A late snapshot broadcast may still be queued ahead of the ack.
		got := recv(t, c)
		if got["t"] == "system_notifications" {
			continue
		}
		if got["t"] != "ack" || got["corrId"] != "act" || got["hostId"] != "host-one" {
			t.Fatalf("action ack = %#v", got)
		}
		break
	}
	// The action is followed by a re-read of the host's list; find the action.
	last := ""
	fed.mu.Lock()
	for _, call := range fed.calls {
		if strings.Contains(string(call), "system_notification_action") {
			last = string(call)
		}
	}
	fed.mu.Unlock()
	if !strings.Contains(last, `"notificationId":"tandem-update"`) || strings.Contains(last, "host-one") {
		t.Fatalf("forwarded action payload = %s", last)
	}

	// The host follows a handled action with its own view of the fleet. That
	// must not replace the parent's host list, which would render the host
	// itself offline while its tunnel is still live.
	fed.mu.Lock()
	subscriber := fed.subscriber
	fed.mu.Unlock()
	subscriber("host-one", json.RawMessage(`{"t":"hosts","hosts":[{"id":"local","local":true,"status":"connected"}]}`))
	for {
		got := recv(t, c)
		if got["t"] != "hosts" {
			continue
		}
		hosts, _ := json.Marshal(got["hosts"])
		if got["hostId"] != nil || !strings.Contains(string(hosts), `"id":"host-one"`) {
			t.Fatalf("relayed remote hosts list reached the browser: %#v", got)
		}
		break
	}

	// A host that drops off takes its notifications with it.
	fed.mu.Lock()
	fed.hosts = []federation.Host{{ID: "host-one", Name: "builder", Status: "offline"}}
	fed.mu.Unlock()
	subscriber("host-one", json.RawMessage(`{"t":"federation_hosts_changed"}`))
	for {
		got := recv(t, c)
		if got["t"] == "system_notifications" && len(got["notifications"].([]any)) == 0 {
			break
		}
	}
}

func TestFederationRoutesNamespacesAndRelaysRemoteProtocol(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{hosts: []federation.Host{{
		ID: "host-one", Name: "builder", Status: "connected",
		Snapshot: json.RawMessage(`{"t":"agents","agents":[{"id":"remote-agent","name":"Remote","adapter":"acp","canHandoff":true,"status":"idle","controlMode":"transcript"}]}`),
	}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	send(t, c, map[string]any{"t": "list_agents", "corrId": "agents"})
	got := recv(t, c)
	agents := got["agents"].([]any)
	if len(agents) != 2 {
		t.Fatalf("agents = %#v", got)
	}
	remote := agents[1].(map[string]any)
	remoteID, _ := remote["id"].(string)
	if remote["hostId"] != "host-one" || remote["hostName"] != "builder" || remoteID != "fed~host-one~remote-agent" {
		t.Fatalf("remote summary = %#v", remote)
	}

	send(t, c, map[string]any{"t": "spawn_agent", "spec": map[string]any{"hostId": "host-one", "adapter": "acp", "handoffFrom": remoteID, "workspace": map[string]any{"kind": "existing", "cwd": "/repo"}}, "corrId": "spawn"})
	got = recv(t, c)
	if got["t"] != "ack" || got["agentId"] != remoteID || got["hostId"] != "host-one" {
		t.Fatalf("spawn ack = %#v", got)
	}
	fed.mu.Lock()
	spawnPayload := append(json.RawMessage(nil), fed.calls[len(fed.calls)-1]...)
	fed.mu.Unlock()
	if strings.Contains(string(spawnPayload), "host-one") {
		t.Fatalf("child payload retained federation route: %s", spawnPayload)
	}
	if !strings.Contains(string(spawnPayload), `"handoffFrom":"remote-agent"`) {
		t.Fatalf("child payload did not localize hand-off source: %s", spawnPayload)
	}

	send(t, c, map[string]any{"t": "close_agent", "agentId": remoteID, "force": true, "deleteWorktree": true, "corrId": "close"})
	if got = recv(t, c); got["t"] != "ack" || got["agentId"] != remoteID || got["corrId"] != "close" {
		t.Fatalf("remote close ack = %#v", got)
	}
	fed.mu.Lock()
	closePayload := append(json.RawMessage(nil), fed.calls[len(fed.calls)-1]...)
	fed.mu.Unlock()
	var forwardedClose struct {
		AgentID        string `json:"agentId"`
		Force          bool   `json:"force"`
		DeleteWorktree *bool  `json:"deleteWorktree"`
	}
	if err := json.Unmarshal(closePayload, &forwardedClose); err != nil {
		t.Fatalf("decode forwarded close: %v", err)
	}
	if forwardedClose.AgentID != "remote-agent" || !forwardedClose.Force || forwardedClose.DeleteWorktree == nil || !*forwardedClose.DeleteWorktree {
		t.Fatalf("remote close flags were not preserved: %s", closePayload)
	}

	send(t, c, map[string]any{"t": "subscribe", "agentId": remoteID, "channels": []string{"transcript", "browser"}, "corrId": "sub"})
	got = recv(t, c)
	if got["t"] != "snapshot" || got["agentId"] != remoteID || got["hostId"] != "host-one" {
		t.Fatalf("remote snapshot = %#v", got)
	}
	if got = recv(t, c); got["t"] != "ack" || got["agentId"] != remoteID || got["corrId"] != "sub" {
		t.Fatalf("subscribe ack = %#v", got)
	}

	// Mutation results carry an authoritative annotation snapshot. This keeps
	// the parent UI current even if the child's uncorrelated live broadcast is
	// delayed or lost on the independent federation event path.
	send(t, c, map[string]any{"t": "add_annotation", "agentId": remoteID, "seq": 5, "role": "assistant", "quote": "hello", "comment": "clarify", "corrId": "annotation"})
	if got = recv(t, c); got["t"] != "annotations" || got["agentId"] != remoteID || got["hostId"] != "host-one" {
		t.Fatalf("remote annotation projection = %#v", got)
	}
	annotations, _ := got["annotations"].([]any)
	if len(annotations) != 1 || annotations[0].(map[string]any)["comment"] != "clarify" {
		t.Fatalf("remote annotations = %#v", got)
	}
	if got = recv(t, c); got["t"] != "ack" || got["agentId"] != remoteID || got["corrId"] != "annotation" {
		t.Fatalf("remote annotation ack = %#v", got)
	}

	send(t, c, map[string]any{"t": "search_sessions", "hostId": "host-one", "query": "work", "corrId": "search"})
	if got = recv(t, c); got["t"] != "session_search" || got["hostId"] != "host-one" || got["corrId"] != "search" {
		t.Fatalf("remote history = %#v", got)
	}

	// Host metrics must cross the federation tunnel. Handling this command
	// before the generic hostId dispatcher would accidentally return the
	// parent's own resource history for every remote host.
	send(t, c, map[string]any{"t": "list_host_metrics", "hostId": "host-one", "sinceSeq": 100, "corrId": "metrics"})
	if got = recv(t, c); got["t"] != "host_metrics" || got["hostId"] != "host-one" || got["corrId"] != "metrics" {
		t.Fatalf("remote host metrics = %#v", got)
	}
	metrics := got["metrics"].([]any)
	if len(metrics) != 1 || metrics[0].(map[string]any)["cpuPercent"] != float64(42) {
		t.Fatalf("remote host metric payload = %#v", got)
	}
	disks, _ := metrics[0].(map[string]any)["disks"].([]any)
	if len(disks) != 2 || disks[0].(map[string]any)["id"] != "root" || disks[1].(map[string]any)["id"] != "home" {
		t.Fatalf("remote disk metrics = %#v", disks)
	}
}

// Sessions on a host reached through a relay live only in the relay's
// topology; a topology change must refresh browsers' agent lists, or a
// session closed there lingers and fails every later action.
func TestRoutedHostTopologyChangeRefreshesAgents(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	routed := federation.Host{ID: "route@relay,leaf", Name: "leaf", Status: "connected", Snapshot: json.RawMessage(`{"t":"agents","agents":[{"id":"gone","name":"Gone","adapter":"acp","status":"blocked"}]}`)}
	fed := &testFederation{hosts: []federation.Host{routed}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	send(t, c, map[string]any{"t": "list_agents", "corrId": "agents"})
	recv(t, c)

	routed.Snapshot = json.RawMessage(`{"t":"agents","agents":[]}`)
	fed.mu.Lock()
	fed.hosts = []federation.Host{routed}
	subscriber := fed.subscriber
	fed.mu.Unlock()
	subscriber("relay", json.RawMessage(`{"t":"federation_hosts_changed"}`))
	for {
		got := recv(t, c)
		if got["t"] != "agents" {
			continue
		}
		agents, _ := json.Marshal(got["agents"])
		if strings.Contains(string(agents), "gone") {
			t.Fatalf("closed routed session still listed: %s", agents)
		}
		break
	}
}

func TestServiceWebSocketUpgradeUsesFallbackRouter(t *testing.T) {
	_, backend, _, _, _ := setupWS(t, 0)
	fallback := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "service route", http.StatusTeapot)
	})
	handler := New(Options{Token: "browser-secret", Registry: backend, Fallback: fallback})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for _, path := range []string{"/internal/federation/tunnel", "/peer-inference/test-link/v1/tunnel"} {
		t.Run(path, func(t *testing.T) {
			url := "ws" + strings.TrimPrefix(server.URL, "http") + path
			conn, response, err := websocket.DefaultDialer.Dial(url, nil)
			if conn != nil {
				conn.Close()
			}
			if response != nil {
				defer response.Body.Close()
			}
			if err == nil || response == nil || response.StatusCode != http.StatusTeapot {
				t.Fatalf("dial err=%v response=%#v", err, response)
			}
		})
	}
}

type testHistoryLifecycle struct {
	mu       sync.Mutex
	triggers int
	refresh  int
	reindex  bool
	updated  func(string)
}

func (h *testHistoryLifecycle) Subscribe(fn func(string)) func() {
	h.mu.Lock()
	h.updated = fn
	h.mu.Unlock()
	return func() {}
}

func (h *testHistoryLifecycle) TriggerStale(string) {
	h.mu.Lock()
	h.triggers++
	h.mu.Unlock()
}
func (h *testHistoryLifecycle) Refresh(_ string, reindex bool) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refresh++
	h.reindex = reindex
	return true, nil
}
func (*testHistoryLifecycle) Status(agent string) ([]historyimport.AgentStatus, error) {
	return []historyimport.AgentStatus{{Agent: agent}}, nil
}
func event(text string) eventlog.Event {
	b, _ := json.Marshal(map[string]any{"kind": "message_chunk", "text": text})
	return eventlog.Event{Kind: "message_chunk", Payload: b}
}

// Streaming chunks of the same block are coalesced into one log entry, so a
// test that wants one entry per event gives every chunk its own parent block.
func chunkOfOwnBlock(parent, text string) eventlog.Event {
	b, _ := json.Marshal(map[string]any{"kind": "message_chunk", "text": text, "parentId": parent})
	return eventlog.Event{Kind: "message_chunk", Payload: b}
}
func status() eventlog.Event {
	b, _ := json.Marshal(map[string]any{"kind": "status", "status": "working"})
	return eventlog.Event{Kind: "status", Payload: b}
}
func dial(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(url+"/?token=secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}
func send(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	if err := c.WriteJSON(v); err != nil {
		t.Fatal(err)
	}
}
func recv(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var v map[string]any
	if err := c.ReadJSON(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFederationUploadStorageCommandsUseOwningHostStores(t *testing.T) {
	var savedName, savedData, assetMIME, assetData string
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) {
		opts.HasUploadDirectory = func(id string) (bool, error) { return id == "remote-1", nil }
		opts.SaveUpload = func(id, name string, data []byte) (string, error) {
			if id != "remote-1" {
				t.Fatalf("save session=%q", id)
			}
			savedName, savedData = name, string(data)
			return ".tandem/uploads/" + name, nil
		}
		opts.PutAsset = func(id string, data []byte, mime string) (assets.Stored, error) {
			if id != "remote-1" {
				t.Fatalf("asset session=%q", id)
			}
			assetMIME, assetData = mime, string(data)
			return assets.Stored{AssetID: "img-9", MIMEType: mime, Size: int64(len(data))}, nil
		}
	})
	c := dial(t, url)

	send(t, c, map[string]any{"t": "has_upload_directory", "sessionId": "remote-1", "corrId": "u1"})
	if got := recv(t, c); got["configured"] != true || got["corrId"] != "u1" {
		t.Fatalf("configured=%#v", got)
	}
	send(t, c, map[string]any{"t": "save_upload", "sessionId": "remote-1", "name": "photo.png", "bytesB64": base64.StdEncoding.EncodeToString([]byte("workspace-data")), "corrId": "u2"})
	if got := recv(t, c); got["path"] != ".tandem/uploads/photo.png" || savedName != "photo.png" || savedData != "workspace-data" {
		t.Fatalf("save response=%#v name=%q data=%q", got, savedName, savedData)
	}
	send(t, c, map[string]any{"t": "put_asset", "sessionId": "remote-1", "mimeType": "image/png", "bytesB64": base64.StdEncoding.EncodeToString([]byte("image-data")), "corrId": "u3"})
	if got := recv(t, c); got["assetId"] != "img-9" || assetMIME != "image/png" || assetData != "image-data" {
		t.Fatalf("asset response=%#v mime=%q data=%q", got, assetMIME, assetData)
	}
}
func waitHead(t *testing.T, s *session.Session, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.Log.Head() < n && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s.Log.Head() != n {
		t.Fatalf("head=%d want %d", s.Log.Head(), n)
	}
}

func TestAuthReadOperationsAndCorrelation(t *testing.T) {
	_, _, _, server, url := setupWS(t, 0)
	bad, _, err := websocket.DefaultDialer.Dial(url+"/?token=bad", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = bad.ReadMessage()
	ce, ok := err.(*websocket.CloseError)
	if !ok || ce.Code != 4401 {
		t.Fatalf("close=%v", err)
	}
	c := dial(t, url)
	for _, req := range []map[string]any{{"t": "list_agents", "corrId": "1"}, {"t": "list_dirs", "corrId": "2"}, {"t": "list_workspace_entries", "agentId": "a", "path": "", "corrId": "entries"}, {"t": "list_agent_catalog", "corrId": "3"}, {"t": "list_git_refs", "repo": "/repo", "corrId": "4"}, {"t": "get_close_preview", "agentId": "a", "corrId": "5"}, {"t": "get_diff", "agentId": "a", "corrId": "6"}} {
		send(t, c, req)
		got := recv(t, c)
		if got["corrId"] != req["corrId"] {
			t.Fatalf("corr %#v", got)
		}
		if req["t"] == "list_git_refs" && (got["t"] != "git_refs" || len(got["refs"].([]any)) != 1) {
			t.Fatalf("refs %#v", got)
		}
		if req["t"] == "list_workspace_entries" && (got["t"] != "workspace_entries" || len(got["entries"].([]any)) != 2) {
			t.Fatalf("workspace entries %#v", got)
		}
		if req["t"] == "get_close_preview" && (got["t"] != "close_preview" || got["preview"] == nil) {
			t.Fatalf("preview %#v", got)
		}
		if req["t"] == "get_diff" && (got["t"] != "diff" || got["diff"] == nil) {
			t.Fatalf("diff %#v", got)
		}
	}
	server.CloseClientConnections()
}

func TestResumeProtocolPreservesAgentIdentityAndSource(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 0)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_sessions", "corrId": "list"})
	got := recv(t, c)
	if got["t"] != "sessions" || got["corrId"] != "list" {
		t.Fatalf("catalog response %#v", got)
	}
	send(t, c, map[string]any{
		"t": "resume_session", "sessionId": "vendor-session", "agent": "codex",
		"cwd": "/repo", "source": "history", "corrId": "resume",
	})
	for {
		got = recv(t, c)
		if got["corrId"] == "resume" {
			break
		}
	}
	if got["t"] != "ack" || got["corrId"] != "resume" || got["agentId"] != "a" {
		t.Fatalf("resume response %#v", got)
	}
	backend.mu.RLock()
	call := backend.resume
	backend.mu.RUnlock()
	if call.sessionID != "vendor-session" || call.agent != "codex" ||
		call.cwd != "/repo" || call.source != "history" {
		t.Fatalf("resume call %#v", call)
	}
}

func TestSessionSearchProtocolPreservesCorrelationAndStructuredHighlights(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	c := dial(t, url)
	send(t, c, map[string]any{
		"t": "search_sessions", "query": "東京", "limit": 12,
		"maxHitsPerSession": 3, "corrId": "search-2",
	})
	got := recv(t, c)
	if got["t"] != "session_search" || got["corrId"] != "search-2" || got["query"] != "東京" {
		t.Fatalf("search response %#v", got)
	}
	results, ok := got["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("results %#v", got["results"])
	}
	result := results[0].(map[string]any)
	hits := result["hits"].([]any)
	match := hits[0].(map[string]any)["match"].(map[string]any)
	if match["text"] != "matched 東京" {
		t.Fatalf("match %#v", match)
	}
	highlight := match["highlights"].([]any)[0].(map[string]any)
	if highlight["start"] != float64(8) || highlight["end"] != float64(10) {
		t.Fatalf("highlight %#v", highlight)
	}
}

func TestSearchDoesNotHoldUpLaterCommandsAndCanBeCanceled(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	c, other := dial(t, url), dial(t, url)
	send(t, c, map[string]any{"t": "search_sessions", "query": "blocks until canceled", "searchId": "s1", "corrId": "slow"})
	send(t, c, map[string]any{"t": "search_sessions", "query": "quick", "textOnly": true, "corrId": "quick"})
	if got := recv(t, c); got["corrId"] != "quick" || got["semanticPending"] != true {
		t.Fatalf("second search = %#v", got)
	}
	// A federated cancellation may arrive on another connection.
	send(t, other, map[string]any{"t": "cancel_search", "searchId": "s1", "corrId": "cancel"})
	if got := recv(t, other); got["t"] != "ack" || got["error"] != nil {
		t.Fatalf("cancel = %#v", got)
	}
	if got := recv(t, c); got["corrId"] != "slow" || got["error"] == nil {
		t.Fatalf("canceled search = %#v", got)
	}
}

func TestHistoryLifecycleProtocolTriggersNonblockingRefresh(t *testing.T) {
	history := &testHistoryLifecycle{}
	_, _, _, _, url := setupWSHistory(t, 0, history)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_sessions", "corrId": "list"})
	if got := recv(t, c); got["t"] != "sessions" {
		t.Fatalf("list response %#v", got)
	}
	send(t, c, map[string]any{"t": "search_sessions", "query": "needle", "corrId": "search"})
	if got := recv(t, c); got["t"] != "session_search" {
		t.Fatalf("search response %#v", got)
	}
	send(t, c, map[string]any{
		"t": "refresh_history", "agent": "codex", "reindex": true, "corrId": "refresh",
	})
	if got := recv(t, c); got["t"] != "history_refresh" || got["scheduled"] != true {
		t.Fatalf("refresh response %#v", got)
	}
	send(t, c, map[string]any{"t": "history_status", "agent": "codex", "corrId": "status"})
	if got := recv(t, c); got["t"] != "history_status" {
		t.Fatalf("status response %#v", got)
	}
	history.mu.Lock()
	defer history.mu.Unlock()
	if history.triggers != 2 || history.refresh != 1 || !history.reindex {
		t.Fatalf("history lifecycle calls=%+v", history)
	}
}

func TestInferenceUsageWebSocket(t *testing.T) {
	db, _, _, _, url := setupWS(t, 0)
	if err := db.SaveInferenceCalls([]store.InferenceCall{{
		StartedAt: time.Now().UnixMilli(), Feature: "titles", Kind: "chat",
		RequestedModel: "m", Provider: "p", Outcome: store.InferenceOK,
	}}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "inference_usage", "days": 7, "groupBy": "feature", "corrId": "usage"})
	got := recv(t, c)
	if got["t"] != "inference_usage" || got["corrId"] != "usage" {
		t.Fatalf("usage response: %#v", got)
	}
	usage := got["usage"].(map[string]any)
	series := usage["series"].([]any)
	if len(series) != 1 || series[0].(map[string]any)["billing"] != "" || series[0].(map[string]any)["calls"] != float64(1) {
		t.Fatalf("unclassified trend: %#v", series)
	}
	for _, invalid := range []struct {
		days  int
		group string
		field string
	}{{14, "feature", "days"}, {7, "", "groupBy"}, {7, "provider", "groupBy"}} {
		send(t, c, map[string]any{"t": "inference_usage", "days": invalid.days, "groupBy": invalid.group, "corrId": "invalid"})
		got := recv(t, c)
		message, _ := got["error"].(string)
		if got["t"] != "ack" || got["corrId"] != "invalid" || !strings.Contains(message, invalid.field) {
			t.Errorf("invalid %v response: %#v", invalid, got)
		}
	}
}

func TestInferenceUsageWebSocketRoutesToNamedHost(t *testing.T) {
	f := &testFederation{}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Federation = f })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "inference_usage", "hostId": "remote", "days": 90, "groupBy": "session", "corrId": "remote-usage"})
	got := recv(t, c)
	if got["t"] != "inference_usage" || got["corrId"] != "remote-usage" {
		t.Fatalf("remote usage response: %#v", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		var payload clientMessage
		if err := json.Unmarshal(call, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.T != "inference_usage" {
			continue
		}
		if payload.HostID != "" || payload.Days != 90 || payload.GroupBy != "session" {
			t.Fatalf("bad forwarded usage request: %s", call)
		}
		return
	}
	t.Fatal("usage request never reached federation")
}

func TestHistoryUpdateIsBroadcastToConnections(t *testing.T) {
	history := &testHistoryLifecycle{}
	_, _, _, _, url := setupWSHistory(t, 0, history)
	c := dial(t, url)
	// A round trip guarantees the connection is registered for broadcasts.
	send(t, c, map[string]any{"t": "history_status", "agent": "omp", "corrId": "status"})
	if got := recv(t, c); got["t"] != "history_status" {
		t.Fatalf("status response %#v", got)
	}
	history.mu.Lock()
	updated := history.updated
	history.mu.Unlock()
	if updated == nil {
		t.Fatal("handler did not subscribe to history updates")
	}
	updated("omp")
	if got := recv(t, c); got["t"] != "history_updated" || got["agent"] != "omp" {
		t.Fatalf("history update %#v", got)
	}
}

func TestCoreCommandsAndDisconnectDoesNotDisposeAgent(t *testing.T) {
	_, _, a, _, url := setupWS(t, 0)
	c := dial(t, url)
	commands := []map[string]any{
		{"t": "prompt", "agentId": "a", "text": "hello", "corrId": "prompt"},
		{"t": "input", "agentId": "a", "bytesB64": "aGk=", "corrId": "input"},
		{"t": "resize", "agentId": "a", "cols": 120, "rows": 40, "corrId": "resize"},
		{"t": "permission_response", "agentId": "a", "reqId": "r1", "optionId": "allow", "corrId": "permission"},
		{"t": "interrupt", "agentId": "a", "corrId": "interrupt"},
		{"t": "set_mode", "agentId": "a", "modeId": "full-access", "corrId": "mode"},
		{"t": "set_config_option", "agentId": "a", "configId": "model", "value": "gpt-5", "corrId": "model"},
		{"t": "set_config_option", "agentId": "a", "configId": "reasoning", "value": true, "corrId": "reasoning"},
		{"t": "spawn_agent", "spec": map[string]any{}, "corrId": "spawn"},
	}
	for _, command := range commands {
		send(t, c, command)
		got := recv(t, c)
		if got["t"] != "ack" || got["corrId"] != command["corrId"] || got["error"] != nil {
			t.Fatalf("command %#v: %#v", command, got)
		}
	}
	// A spawn records a profile use, so every client gets the fresh profiles.
	if got := recv(t, c); got["t"] != "profiles" || got["recentByProject"] == nil {
		t.Fatalf("post-spawn profiles broadcast %#v", got)
	}
	send(t, c, map[string]any{"t": "get_spawn_options", "agent": "codex", "cwd": "/repo", "corrId": "options"})
	if got := recv(t, c); got["t"] != "spawn_options" || got["corrId"] != "options" || got["options"] == nil {
		t.Fatalf("spawn options %#v", got)
	}
	send(t, c, map[string]any{"t": "merge_back", "agentId": "a", "mode": "merge", "corrId": "merge"})
	if got := recv(t, c); got["error"] != "merge_back not implemented yet" || got["agentId"] != "a" {
		t.Fatalf("merge %#v", got)
	}
	deadline := time.Now().Add(time.Second)
	for {
		a.mu.Lock()
		ready := len(a.prompts) == 1
		if ready {
			if a.prompts[0][0].Text != "hello" || string(a.inputs[0]) != "hi" || a.cols != 120 || a.rows != 40 || a.permissions[0] != [2]string{"r1", "allow"} || a.interrupts != 1 || len(a.modes) != 1 || a.modes[0] != "full-access" || len(a.configOptions) != 2 || a.configOptions[0].id != "model" || a.configOptions[0].value != "gpt-5" || a.configOptions[1].value != true {
				t.Fatalf("adapter calls: %#v %#v %dx%d %#v interrupts=%d", a.prompts, a.inputs, a.cols, a.rows, a.permissions, a.interrupts)
			}
		}
		a.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prompt was not dispatched")
		}
		time.Sleep(time.Millisecond)
	}
	c.Close()
	time.Sleep(20 * time.Millisecond)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closes != 0 {
		t.Fatalf("disconnect disposed adapter %d times", a.closes)
	}
}

// Pasted logs and HAR dumps ride inline in the prompt frame; a frame over the
// old 1 MiB read limit closed the socket and the UI's reconnect replay looped.
func TestPromptAcceptsMultiMegabyteText(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "prompt", "agentId": "a", "text": strings.Repeat("x", 8<<20), "corrId": "big"})
	if got := recv(t, c); got["corrId"] != "big" || got["error"] != nil {
		t.Fatalf("ack=%#v", got)
	}
}

func TestPromptQueueAcknowledgementSnapshotAndRemoval(t *testing.T) {
	_, b, a, _, url := setupWS(t, 0)
	a.promptGate = make(chan struct{}, 1)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "prompt", "agentId": "a", "text": "first", "corrId": "first"})
	first := recv(t, c)
	if first["disposition"] != "started" || first["position"] != float64(0) || first["promptId"] == nil {
		t.Fatalf("first ack=%#v", first)
	}
	deadline := time.Now().Add(time.Second)
	for {
		a.mu.Lock()
		started := len(a.prompts) == 1
		a.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first prompt did not start")
		}
		time.Sleep(time.Millisecond)
	}
	send(t, c, map[string]any{"t": "prompt", "agentId": "a", "text": "second", "corrId": "second"})
	second := recv(t, c)
	if second["disposition"] != "queued" || second["position"] != float64(1) {
		t.Fatalf("second ack=%#v", second)
	}
	promptID, _ := second["promptId"].(string)
	send(t, c, map[string]any{"t": "subscribe", "agentId": "a", "corrId": "sub"})
	snapshot := recv(t, c)
	queued, _ := snapshot["queuedPrompts"].([]any)
	if snapshot["t"] != "snapshot" || len(queued) != 1 {
		t.Fatalf("snapshot=%#v", snapshot)
	}
	if state := recv(t, c); state["t"] != "prompt_queue" || len(state["queuedPrompts"].([]any)) != 1 {
		t.Fatalf("queue state=%#v", state)
	}
	recv(t, c) // subscribe ack
	send(t, c, map[string]any{"t": "remove_queued_prompt", "agentId": "a", "promptId": promptID, "corrId": "remove"})
	for {
		message := recv(t, c)
		if message["t"] == "ack" && message["corrId"] == "remove" {
			break
		}
	}
	if len(b.Get("a").QueuedPrompts()) != 0 {
		t.Fatal("queued prompt remained after removal")
	}
	a.promptGate <- struct{}{}
}

func TestAnnotationsAddUpdateDeleteClearAndBroadcast(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	one, two := dial(t, url), dial(t, url)
	for _, c := range []*websocket.Conn{one, two} {
		send(t, c, map[string]any{"t": "subscribe", "agentId": "a"})
		snap := recv(t, c)
		if snap["t"] != "snapshot" {
			t.Fatalf("snapshot=%#v", snap)
		}
		if anns, ok := snap["annotations"].([]any); !ok || len(anns) != 0 {
			t.Fatalf("expected empty annotations in snapshot, got %#v", snap["annotations"])
		}
		if ack := recv(t, c); ack["t"] != "ack" {
			t.Fatalf("subscribe ack=%#v", ack)
		}
	}

	// add_annotation: the daemon broadcasts the full list to every subscriber —
	// including the sender, ahead of the sender's own command ack — then ack's.
	send(t, one, map[string]any{"t": "add_annotation", "agentId": "a", "seq": float64(5), "role": "assistant", "quote": "hello world", "comment": "please clarify", "corrId": "add"})
	var annID string
	if msg := recv(t, one); msg["t"] != "annotations" {
		t.Fatalf("broadcast to sender=%#v", msg)
	} else {
		row := msg["annotations"].([]any)[0].(map[string]any)
		annID, _ = row["id"].(string)
		if row["quote"] != "hello world" || row["comment"] != "please clarify" || row["role"] != "assistant" || row["seq"] != float64(5) || annID == "" {
			t.Fatalf("annotation row=%#v", row)
		}
	}
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "add" || ack["error"] != nil {
		t.Fatalf("add ack=%#v", ack)
	}
	if msg := recv(t, two); msg["t"] != "annotations" || msg["agentId"] != "a" || len(msg["annotations"].([]any)) != 1 {
		t.Fatalf("broadcast to peer=%#v", msg)
	}
	if got, _ := b.ListAnnotations("a"); len(got) != 1 || got[0].ID != annID {
		t.Fatalf("store after add=%#v", got)
	}

	// update_annotation edits only the comment, preserving quote/seq/role.
	send(t, one, map[string]any{"t": "update_annotation", "agentId": "a", "id": annID, "comment": "actually nvm", "corrId": "update"})
	if msg := recv(t, one); msg["t"] != "annotations" {
		t.Fatalf("broadcast to sender=%#v", msg)
	} else {
		row := msg["annotations"].([]any)[0].(map[string]any)
		if row["comment"] != "actually nvm" || row["quote"] != "hello world" || row["seq"] != float64(5) {
			t.Fatalf("updated annotation=%#v", row)
		}
	}
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "update" || ack["error"] != nil {
		t.Fatalf("update ack=%#v", ack)
	}
	recv(t, two) // broadcast to peer

	// update_annotation on an unknown id is a structured command error.
	send(t, one, map[string]any{"t": "update_annotation", "agentId": "a", "id": "missing", "comment": "x", "corrId": "update-missing"})
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "update-missing" || ack["error"] == nil {
		t.Fatalf("update-missing ack=%#v", ack)
	}

	// delete_annotation removes just the targeted row.
	send(t, one, map[string]any{"t": "delete_annotation", "agentId": "a", "id": annID, "corrId": "del"})
	if msg := recv(t, one); msg["t"] != "annotations" || len(msg["annotations"].([]any)) != 0 {
		t.Fatalf("broadcast after delete=%#v", msg)
	}
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "del" || ack["error"] != nil {
		t.Fatalf("delete ack=%#v", ack)
	}
	recv(t, two) // broadcast to peer

	// clear_annotations empties the tray for everyone; add two rows first.
	send(t, one, map[string]any{"t": "add_annotation", "agentId": "a", "seq": float64(1), "role": "user", "quote": "x", "corrId": "add2"})
	recv(t, one) // broadcast
	recv(t, one) // ack
	recv(t, two) // broadcast
	send(t, one, map[string]any{"t": "add_annotation", "agentId": "a", "seq": float64(2), "role": "user", "quote": "y", "corrId": "add3"})
	recv(t, one) // broadcast
	recv(t, one) // ack
	recv(t, two) // broadcast

	send(t, one, map[string]any{"t": "clear_annotations", "agentId": "a", "corrId": "clear"})
	if msg := recv(t, one); msg["t"] != "annotations" || len(msg["annotations"].([]any)) != 0 {
		t.Fatalf("broadcast after clear=%#v", msg)
	}
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "clear" || ack["error"] != nil {
		t.Fatalf("clear ack=%#v", ack)
	}
	recv(t, two) // broadcast to peer
	if got, _ := b.ListAnnotations("a"); len(got) != 0 {
		t.Fatalf("store not cleared: %#v", got)
	}
}

func TestSetAudioPositionPersistsAndBroadcastsWithoutEchoingSender(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	var clock int64 = 1000
	b.now = func() int64 { return clock }

	one, two := dial(t, url), dial(t, url)
	for _, c := range []*websocket.Conn{one, two} {
		send(t, c, map[string]any{"t": "subscribe", "agentId": "a"})
		snap := recv(t, c)
		if snap["t"] != "snapshot" {
			t.Fatalf("snapshot=%#v", snap)
		}
		if _, has := snap["audioPosition"]; has {
			t.Fatalf("expected no audioPosition before any write, got %#v", snap["audioPosition"])
		}
		if ack := recv(t, c); ack["t"] != "ack" {
			t.Fatalf("subscribe ack=%#v", ack)
		}
	}

	send(t, one, map[string]any{"t": "set_audio_position", "agentId": "a", "seq": float64(4), "positionMs": float64(12500), "corrId": "pos1"})

	// The sender gets its own ack but must NOT receive a broadcast echo of
	// the position it just sent — that would fight its own playback clock.
	// Proven without a read-deadline probe (which can leave the connection's
	// read side unusable in gorilla/websocket): send a distinguishable
	// follow-up command and require its reply to be the very next message,
	// meaning nothing else was queued in between.
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "pos1" || ack["error"] != nil {
		t.Fatalf("set_audio_position ack=%#v", ack)
	}
	send(t, one, map[string]any{"t": "list_profiles", "corrId": "probe"})
	if msg := recv(t, one); msg["t"] != "profiles" || msg["corrId"] != "probe" {
		t.Fatalf("expected the probe's own reply next (no echoed broadcast in between): %#v", msg)
	}

	// A different connection subscribed to the same agent does hear about it,
	// so a second device can follow along.
	if msg := recv(t, two); msg["t"] != "audio_position" || msg["agentId"] != "a" || msg["seq"] != float64(4) || msg["positionMs"] != float64(12500) || msg["updatedAt"] != float64(1000) {
		t.Fatalf("peer broadcast=%#v", msg)
	}

	if got, err := b.AudioPosition("a"); err != nil || got == nil || got.Seq != 4 || got.PositionMs != 12500 || got.UpdatedAt != 1000 {
		t.Fatalf("store after set=%#v err=%v", got, err)
	}

	// A fresh snapshot now carries audioPosition.
	three := dial(t, url)
	send(t, three, map[string]any{"t": "subscribe", "agentId": "a"})
	snap := recv(t, three)
	pos, _ := snap["audioPosition"].(map[string]any)
	if pos == nil || pos["seq"] != float64(4) || pos["positionMs"] != float64(12500) || pos["updatedAt"] != float64(1000) {
		t.Fatalf("snapshot audioPosition=%#v", snap["audioPosition"])
	}
	recv(t, three) // subscribe ack

	// seq: 0 clears the stored position; a later snapshot omits the field.
	clock = 2000
	send(t, one, map[string]any{"t": "set_audio_position", "agentId": "a", "seq": float64(0), "positionMs": float64(0), "corrId": "pos2"})
	if ack := recv(t, one); ack["t"] != "ack" || ack["corrId"] != "pos2" || ack["error"] != nil {
		t.Fatalf("clear ack=%#v", ack)
	}
	if msg := recv(t, two); msg["t"] != "audio_position" || msg["seq"] != float64(0) {
		t.Fatalf("peer clear broadcast=%#v", msg)
	}
	if got, err := b.AudioPosition("a"); err != nil || got != nil {
		t.Fatalf("expected cleared position, got %#v err=%v", got, err)
	}
	four := dial(t, url)
	send(t, four, map[string]any{"t": "subscribe", "agentId": "a"})
	snap = recv(t, four)
	if _, has := snap["audioPosition"]; has {
		t.Fatalf("expected omitted audioPosition after clear, got %#v", snap["audioPosition"])
	}
}

func TestCloseBroadcastsSubscribersAndErrorsAreStructured(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	one, two, closer := dial(t, url), dial(t, url), dial(t, url)
	for _, c := range []*websocket.Conn{one, two} {
		send(t, c, map[string]any{"t": "subscribe", "agentId": "a"})
		recv(t, c) // snapshot
		recv(t, c) // ack
	}
	send(t, closer, map[string]any{"t": "resize", "agentId": "missing", "cols": 1, "rows": 1, "corrId": "missing"})
	if got := recv(t, closer); got["error"] != "no such agent: missing" || got["agentId"] != "missing" {
		t.Fatalf("missing agent %#v", got)
	}
	send(t, closer, map[string]any{"t": "close_agent", "agentId": "a", "corrId": "close"})
	if got := recv(t, closer); got["t"] != "ack" || got["error"] != nil {
		t.Fatalf("close ack %#v", got)
	}
	for _, c := range []*websocket.Conn{one, two} {
		if got := recv(t, c); got["t"] != "agent_closed" || got["agentId"] != "a" {
			t.Fatalf("closed %#v", got)
		}
	}
}

// A stale list (another client, or a relay's cached topology) can offer to
// delete a session the host already closed; that delete must succeed.
func TestDeletingAlreadyClosedSessionSucceeds(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	c := dial(t, url)
	for _, corr := range []string{"first", "again"} {
		send(t, c, map[string]any{"t": "close_agent", "agentId": "a", "corrId": corr})
		for {
			got := recv(t, c)
			if got["corrId"] != corr {
				continue
			}
			if got["t"] != "ack" || got["error"] != nil {
				t.Fatalf("close %s %#v", corr, got)
			}
			break
		}
	}
}

func TestSnapshotReplayChannelsMultipleClientsAndUnsubscribe(t *testing.T) {
	_, b, a, _, url := setupWS(t, 0)
	a.events <- event("one")
	a.events <- status()
	waitHead(t, b.Get("a"), 2)
	b.Get("a").SetControlMode("terminal")
	one, two := dial(t, url), dial(t, url)
	send(t, one, map[string]any{"t": "subscribe", "agentId": "a", "channels": []string{"transcript"}, "corrId": "s"})
	snap := recv(t, one)
	if snap["t"] != "snapshot" || snap["seq"] != float64(3) || snap["controlMode"] != "terminal" || len(snap["transcript"].([]any)) != 2 {
		t.Fatalf("snapshot %#v", snap)
	}
	if recv(t, one)["t"] != "ack" {
		t.Fatal("missing ack")
	}
	send(t, two, map[string]any{"t": "subscribe", "agentId": "a", "sinceSeq": 1})
	replayed := recv(t, two)
	if replayed["t"] != "event" || replayed["seq"] != float64(2) {
		t.Fatalf("replay %#v", replayed)
	}
	if control := recv(t, two); control["t"] != "event" || control["seq"] != float64(3) {
		t.Fatalf("control replay %#v", control)
	}
	recv(t, two)
	a.events <- event("live")
	waitHead(t, b.Get("a"), 4)
	if recv(t, one)["seq"] != float64(4) || recv(t, two)["seq"] != float64(4) {
		t.Fatal("live fanout")
	}
	send(t, one, map[string]any{"t": "unsubscribe", "agentId": "a", "channels": []string{"transcript"}})
	recv(t, one)
	a.events <- event("gone")
	waitHead(t, b.Get("a"), 5)
	one.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if err := one.ReadJSON(&map[string]any{}); err == nil {
		t.Fatal("event after unsubscribe")
	}
}

func TestPTYChannelKeepsAgentCLIAndUserShellEventsTagged(t *testing.T) {
	_, b, a, _, url := setupWS(t, 0)
	a.events <- eventlog.RawPTY([]byte("agent-cli"))
	a.events <- eventlog.ShellPTY([]byte("user-shell"))
	a.events <- eventlog.ShellExit("exited (code 0)")
	a.events <- event("transcript")
	waitHead(t, b.Get("a"), 4)

	pty := dial(t, url)
	send(t, pty, map[string]any{"t": "subscribe", "agentId": "a", "channels": []string{"pty"}})
	snap := recv(t, pty)
	events := snap["transcript"].([]any)
	if snap["t"] != "snapshot" || len(events) != 3 {
		t.Fatalf("pty snapshot %#v", snap)
	}
	want := []string{"raw_pty", "shell_pty", "shell_exit"}
	for i, entry := range events {
		event := entry.(map[string]any)["event"].(map[string]any)
		if event["kind"] != want[i] {
			t.Fatalf("event %d = %#v, want kind %s", i, event, want[i])
		}
	}
	if recv(t, pty)["t"] != "ack" {
		t.Fatal("missing pty subscribe ack")
	}

	transcript := dial(t, url)
	send(t, transcript, map[string]any{"t": "subscribe", "agentId": "a", "channels": []string{"transcript"}})
	transcriptSnap := recv(t, transcript)
	transcriptEvents := transcriptSnap["transcript"].([]any)
	if len(transcriptEvents) != 1 {
		t.Fatalf("transcript snapshot %#v", transcriptSnap)
	}
	event := transcriptEvents[0].(map[string]any)["event"].(map[string]any)
	if event["kind"] != "message_chunk" {
		t.Fatalf("transcript event %#v", event)
	}
}

func TestBrowserSubscriptionControlAndInput(t *testing.T) {
	_, backend, _, old, _ := setupWS(t, 0)
	old.Close()
	broker := browser.NewBroker(inertBrowserDriver{}, browser.BrokerConfig{})
	server := httptest.NewServer(New(Options{Token: "secret", Registry: backend, Browser: broker}))
	defer server.Close()
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	send(t, c, map[string]any{"t": "subscribe", "agentId": "a", "channels": []string{"browser"}})
	// The cold browser state is pushed by the broker independently of the
	// snapshot, so it may arrive on either side of it.
	subscribed := map[string]map[string]any{}
	for range 3 {
		got := recv(t, c)
		subscribed[got["t"].(string)] = got
	}
	if _, ok := subscribed["snapshot"]; !ok {
		t.Fatalf("subscribe replies = %#v", subscribed)
	}
	if got := subscribed["browser_state"]; got == nil || got["active"] != false || got["controlOwner"] != "agent" {
		t.Fatalf("cold browser state = %#v", got)
	}
	if _, ok := subscribed["ack"]; !ok {
		t.Fatalf("subscribe replies = %#v", subscribed)
	}
	send(t, c, map[string]any{"t": "browser_control", "agentId": "a", "action": "grab", "corrId": "grab"})
	if got := recv(t, c); got["t"] != "browser_state" || got["controlOwner"] != "user" {
		t.Fatalf("grab state = %#v", got)
	}
	if got := recv(t, c); got["t"] != "ack" || got["corrId"] != "grab" {
		t.Fatalf("grab ack = %#v", got)
	}
	send(t, c, map[string]any{"t": "browser_input", "agentId": "a", "event": map[string]any{"kind": "keydown", "key": "Enter"}, "corrId": "input"})
	if got := recv(t, c); got["t"] != "ack" || got["corrId"] != "input" {
		t.Fatalf("input ack = %#v", got)
	}
	send(t, c, map[string]any{"t": "browser_control", "agentId": "a", "action": "release", "corrId": "release"})
	if got := recv(t, c); got["t"] != "browser_state" || got["controlOwner"] != "agent" {
		t.Fatalf("release state = %#v", got)
	}
}

// A base subscription (no 'browser' channel, so no screencast) must still get
// browser_state, so the Browser tab enables the moment the agent provisions a
// browser — and after a page refresh — without the pane being opened first.
func TestBrowserStateFlowsOnBaseSubscription(t *testing.T) {
	_, backend, _, old, _ := setupWS(t, 0)
	old.Close()
	broker := browser.NewBroker(inertBrowserDriver{}, browser.BrokerConfig{})
	server := httptest.NewServer(New(Options{Token: "secret", Registry: backend, Browser: broker}))
	defer server.Close()
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	send(t, c, map[string]any{"t": "subscribe", "agentId": "a", "channels": []string{"transcript", "status"}})
	if got := recv(t, c); got["t"] != "snapshot" {
		t.Fatalf("snapshot = %#v", got)
	}
	if got := recv(t, c); got["t"] != "browser_state" || got["active"] != false || got["controlOwner"] != "agent" {
		t.Fatalf("base browser state = %#v", got)
	}
	if got := recv(t, c); got["t"] != "ack" {
		t.Fatalf("subscribe ack = %#v", got)
	}
	// A later state change (grab) reaches the base subscriber even though it never
	// subscribed to the browser channel.
	broker.Grab("a")
	if got := recv(t, c); got["t"] != "browser_state" || got["controlOwner"] != "user" {
		t.Fatalf("grab state on base sub = %#v", got)
	}
}

func TestSendFrameKeepsOnlyLatestPendingFramePerAgent(t *testing.T) {
	c := newConnection(New(Options{WriteQueue: 4}), nil)
	if !c.sendFrame(browserFrameMessage{sessionRef: sessionRef{"a"}, DataB64: "old"}) {
		t.Fatal("first frame was rejected")
	}
	if !c.sendFrame(browserFrameMessage{sessionRef: sessionRef{"a"}, DataB64: "latest"}) {
		t.Fatal("replacement frame was rejected")
	}
	if got := len(c.frameReady); got != 1 {
		t.Fatalf("frame notifications=%d, want 1", got)
	}
	c.frameMu.Lock()
	data := append([]byte(nil), c.latestFrames["a"]...)
	c.frameMu.Unlock()
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatal(err)
	}
	if frame["dataB64"] != "latest" {
		t.Fatalf("pending frame=%v", frame)
	}
}

func TestColdReplayAfterRestartAndSlowClientDoesNotBlockIngestion(t *testing.T) {
	db, b, a, _, url := setupWS(t, 4)
	for i := 0; i < 5; i++ {
		a.events <- chunkOfOwnBlock(fmt.Sprintf("old-%d", i), "old")
	}
	waitHead(t, b.Get("a"), 5)
	log, err := eventlog.New("a", db, 2)
	if err != nil {
		t.Fatal(err)
	}
	next := &testAdapter{events: make(chan eventlog.Event, 10000), done: make(chan struct{})}
	restored, err := session.New("a", "a", agentadapter.Spec{}, next, log)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.sessions["a"] = restored
	b.mu.Unlock()
	c := dial(t, url)
	send(t, c, map[string]any{"t": "subscribe", "agentId": "a", "sinceSeq": 1})
	for seq := 2; seq <= 5; seq++ {
		got := recv(t, c)
		if got["seq"] != float64(seq) {
			t.Fatalf("cold order %#v", got)
		}
	}
	recv(t, c)
	slow := dial(t, url)
	send(t, slow, map[string]any{"t": "subscribe", "agentId": "a", "sinceSeq": 5})
	time.Sleep(20 * time.Millisecond)
	payload := strings.Repeat("x", 128*1024)
	start := time.Now()
	for i := 0; i < 100; i++ {
		next.events <- chunkOfOwnBlock(fmt.Sprintf("flood-%d", i), payload)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("slow websocket blocked event producer")
	}
	waitHead(t, restored, 105)
}

func TestRenderMessageAudioReturnsInlineClipAndSurfacesFailures(t *testing.T) {
	var gotAgent string
	var gotSeq int64
	fail := false
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) {
		o.RenderMessageAudio = func(_ context.Context, sessionID string, seq int64) (voice.Audio, error) {
			gotAgent, gotSeq = sessionID, seq
			if fail {
				return voice.Audio{}, errors.New("provider is down")
			}
			return voice.Audio{Data: []byte("mp3-bytes"), MIMEType: "audio/mpeg"}, nil
		}
	})
	c := dial(t, url)

	send(t, c, map[string]any{"t": "render_message_audio", "agentId": "a", "seq": float64(7), "corrId": "audio-1"})
	got := recv(t, c)
	if got["t"] != "message_audio" || got["corrId"] != "audio-1" || got["agentId"] != "a" || got["seq"] != float64(7) {
		t.Fatalf("envelope=%#v", got)
	}
	if got["mimeType"] != "audio/mpeg" {
		t.Fatalf("mimeType=%#v", got["mimeType"])
	}
	data, err := base64.StdEncoding.DecodeString(got["data"].(string))
	if err != nil || string(data) != "mp3-bytes" {
		t.Fatalf("data=%#v err=%v", got["data"], err)
	}
	if gotAgent != "a" || gotSeq != 7 {
		t.Fatalf("renderer called with %q/%d", gotAgent, gotSeq)
	}

	fail = true
	send(t, c, map[string]any{"t": "render_message_audio", "agentId": "a", "seq": float64(7), "corrId": "audio-2"})
	if got := recv(t, c); got["t"] != "message_audio" || got["corrId"] != "audio-2" || got["error"] != "provider is down" {
		t.Fatalf("failure envelope=%#v", got)
	}

	send(t, c, map[string]any{"t": "render_message_audio", "agentId": "a", "corrId": "audio-3"})
	if got := recv(t, c); got["error"] != "sessionId and seq are required" {
		t.Fatalf("missing seq envelope=%#v", got)
	}
}

func TestGetAssetReturnsInlineImageAndHidesLookupErrors(t *testing.T) {
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) {
		o.Asset = func(sessionID, assetID string) (assets.Stored, error) {
			if sessionID != "a" || assetID != "img-1" {
				return assets.Stored{}, errors.New("sqlite: no rows in /secret/path")
			}
			return assets.Stored{AssetID: assetID, MIMEType: "image/png", Size: 3, Data: []byte("png")}, nil
		}
	})
	c := dial(t, url)

	send(t, c, map[string]any{"t": "get_asset", "sessionId": "a", "assetId": "img-1", "corrId": "asset-1"})
	got := recv(t, c)
	if got["t"] != "asset" || got["corrId"] != "asset-1" || got["assetId"] != "img-1" || got["mimeType"] != "image/png" {
		t.Fatalf("envelope=%#v", got)
	}
	if data, err := base64.StdEncoding.DecodeString(got["data"].(string)); err != nil || string(data) != "png" {
		t.Fatalf("data=%#v err=%v", got["data"], err)
	}

	send(t, c, map[string]any{"t": "get_asset", "sessionId": "a", "assetId": "missing", "corrId": "asset-2"})
	if got := recv(t, c); got["error"] != "asset not found" {
		t.Fatalf("missing envelope=%#v", got)
	}

	send(t, c, map[string]any{"t": "get_asset", "sessionId": "a", "corrId": "asset-3"})
	if got := recv(t, c); got["error"] != "sessionId and assetId are required" {
		t.Fatalf("invalid envelope=%#v", got)
	}
}

func TestRenderMessageAudioWithoutRendererReportsConfiguration(t *testing.T) {
	_, _, _, _, url := setupWS(t, 0)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "render_message_audio", "agentId": "a", "seq": float64(2), "corrId": "audio-1"})
	got := recv(t, c)
	if got["t"] != "message_audio" || got["error"] != "voice rendering is not configured; run tandem setup" {
		t.Fatalf("envelope=%#v", got)
	}
}

func TestRemoteSessionIDRoundTrip(t *testing.T) {
	id := remoteSessionID("boremox-3f9a1c", "einstein-401")
	if id != "fed~boremox-3f9a1c~einstein-401" {
		t.Fatalf("remoteSessionID = %q", id)
	}
	host, agent, ok := SplitRemoteSessionID(id)
	if !ok || host != "boremox-3f9a1c" || agent != "einstein-401" {
		t.Fatalf("split = %q/%q/%v", host, agent, ok)
	}
	// An agent name may contain the separator; the host ID never can.
	host, agent, ok = SplitRemoteSessionID(remoteSessionID("h1", "odd~name"))
	if !ok || host != "h1" || agent != "odd~name" {
		t.Fatalf("split with separator in agent = %q/%q/%v", host, agent, ok)
	}
	// IDs minted by the previous base64 encoding still route, so a browser
	// tab or queued notification action survives the upgrade.
	host, agent, ok = SplitRemoteSessionID("federation~" + base64.RawURLEncoding.EncodeToString([]byte("h1")) + "~" + base64.RawURLEncoding.EncodeToString([]byte("dirac-7")))
	if !ok || host != "h1" || agent != "dirac-7" {
		t.Fatalf("legacy split = %q/%q/%v", host, agent, ok)
	}
	for _, bad := range []string{"", "einstein-401", "fed~h1", "fed~~a", "fed~h1~", "federation~h1~a"} {
		if _, _, ok := SplitRemoteSessionID(bad); ok {
			t.Fatalf("%q parsed as a federated ID", bad)
		}
	}
}

func TestListDirsScanDoesNotBlockConnection(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	b.dirsGate = make(chan struct{})
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_dirs", "corrId": "dirs"})
	// A slow scan must not queue the connection's other commands behind it.
	send(t, c, map[string]any{"t": "list_profiles", "all": true, "corrId": "profiles"})
	got := recv(t, c)
	if got["t"] != "profiles" || got["corrId"] != "profiles" {
		t.Fatalf("expected profiles before the gated scan finished, got %#v", got)
	}
	recent, _ := got["recentByProject"].(map[string]any)
	if ids, _ := recent["/repo"].([]any); len(ids) != 1 || ids[0] != "p1" {
		t.Fatalf("recentByProject=%#v", got["recentByProject"])
	}
	close(b.dirsGate)
	if got := recv(t, c); got["t"] != "dirs" || got["corrId"] != "dirs" || got["refreshing"] != nil {
		t.Fatalf("dirs=%#v", got)
	}
	// Within the freshness window the cached scan answers without rescanning.
	send(t, c, map[string]any{"t": "list_dirs", "corrId": "again"})
	if got := recv(t, c); got["t"] != "dirs" || got["corrId"] != "again" || got["refreshing"] != nil {
		t.Fatalf("cached dirs=%#v", got)
	}
	if n := b.dirsCalls.Load(); n != 1 {
		t.Fatalf("scans=%d, want 1", n)
	}
}

func TestPingAnsweredWhileSpawnOptionsWaits(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	b.spawnOptionsGate = make(chan struct{})
	c := dial(t, url)
	// Spawn options may wait minutes for a distribution to be provisioned; the
	// link probe must still be answered meanwhile.
	send(t, c, map[string]any{"t": "get_spawn_options", "agent": "claude", "corrId": "opts"})
	send(t, c, map[string]any{"t": "ping", "corrId": "alive"})
	c.SetReadDeadline(time.Now().Add(time.Second))
	var got map[string]any
	if err := c.ReadJSON(&got); err != nil || got["t"] != "pong" || got["corrId"] != "alive" {
		close(b.spawnOptionsGate)
		t.Fatalf("ping blocked behind spawn options: reply=%v err=%v", got, err)
	}
	close(b.spawnOptionsGate)
	if got := recv(t, c); got["t"] != "spawn_options" || got["corrId"] != "opts" {
		t.Fatalf("spawn options=%#v", got)
	}
}

func TestStaleDirsAnswerFromCacheThenBroadcastRefresh(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	c, peer := dial(t, url), dial(t, url)
	// A completed handshake does not mean the server has registered the
	// connection for broadcasts yet; a round trip on each guarantees it.
	for _, conn := range []*websocket.Conn{c, peer} {
		send(t, conn, map[string]any{"t": "list_profiles", "all": true, "corrId": "ready"})
		if got := recv(t, conn); got["corrId"] != "ready" {
			t.Fatalf("ready=%#v", got)
		}
	}
	send(t, c, map[string]any{"t": "list_dirs", "corrId": "first"})
	if got := recv(t, c); got["t"] != "dirs" || got["corrId"] != "first" {
		t.Fatalf("first=%#v", got)
	}
	// The first scan is broadcast to other clients so they need not ask.
	if got := recv(t, peer); got["t"] != "dirs" || got["corrId"] != nil {
		t.Fatalf("peer broadcast=%#v", got)
	}
	// Treat every completed scan as stale from here on.
	saved := dirsFreshFor
	dirsFreshFor = 0
	t.Cleanup(func() { dirsFreshFor = saved })
	send(t, c, map[string]any{"t": "list_dirs", "corrId": "stale"})
	if got := recv(t, c); got["t"] != "dirs" || got["corrId"] != "stale" || got["refreshing"] != true {
		t.Fatalf("stale=%#v", got)
	}
	if got := recv(t, c); got["t"] != "dirs" || got["corrId"] != nil || got["refreshing"] != nil {
		t.Fatalf("refresh broadcast=%#v", got)
	}
	if n := b.dirsCalls.Load(); n != 2 {
		t.Fatalf("scans=%d, want 2", n)
	}
}

func TestRemoteSubscribeTimeoutKeepsLiveEvents(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{subscribeTimeout: true, hosts: []federation.Host{{
		ID: "host-one", Name: "builder", Status: "connected",
		Snapshot: json.RawMessage(`{"t":"agents","agents":[{"id":"remote-agent","name":"Remote","adapter":"acp","status":"idle","controlMode":"transcript"}]}`),
	}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	remoteID := "fed~host-one~remote-agent"
	send(t, c, map[string]any{"t": "subscribe", "agentId": remoteID, "channels": []string{"transcript"}})
	// Wait until the forwarded subscribe has finished (timed out).
	deadline := time.Now().Add(5 * time.Second)
	for {
		handler.mu.Lock()
		pending := 0
		for conn := range handler.connections {
			conn.mu.Lock()
			pending += len(conn.remoteSubscriptionTails)
			conn.mu.Unlock()
		}
		handler.mu.Unlock()
		fed.mu.Lock()
		called := len(fed.calls) > 0
		fed.mu.Unlock()
		if called && pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("forwarded subscribe never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The child finishes the queued subscribe after the parent gave up; its
	// replay and live events must still reach the browser.
	fed.mu.Lock()
	publish := fed.subscriber
	fed.mu.Unlock()
	publish("host-one", json.RawMessage(`{"t":"event","agentId":"remote-agent","seq":7,"event":{"kind":"status","status":"idle"}}`))
	got := recv(t, c)
	if got["t"] != "event" || got["sessionId"] != remoteID {
		t.Fatalf("late remote event = %#v", got)
	}
}

func TestRemoteHostReconnectRequestsResubscribe(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{hosts: []federation.Host{{
		ID: "host-one", Name: "builder", Status: "connected",
		Snapshot: json.RawMessage(`{"t":"agents","agents":[{"id":"remote-agent","name":"Remote","adapter":"acp","status":"idle","controlMode":"transcript"}]}`),
	}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	remoteID := "fed~host-one~remote-agent"
	send(t, c, map[string]any{"t": "subscribe", "agentId": remoteID, "channels": []string{"transcript"}, "corrId": "sub"})
	if got := recv(t, c); got["t"] != "snapshot" {
		t.Fatalf("remote snapshot = %#v", got)
	}
	if got := recv(t, c); got["t"] != "ack" || got["corrId"] != "sub" {
		t.Fatalf("subscribe ack = %#v", got)
	}

	// The child drops its subscriptions with a superseded tunnel; the browser
	// must be told which sessions to subscribe to again.
	fed.mu.Lock()
	publish := fed.subscriber
	fed.mu.Unlock()
	publish("host-other", json.RawMessage(`{"t":"federation_host_connected"}`))
	publish("host-one", json.RawMessage(`{"t":"federation_host_connected"}`))
	got := recv(t, c)
	if got["t"] != "resubscribe" || got["hostId"] != "host-one" {
		t.Fatalf("resubscribe = %#v", got)
	}
	ids, _ := got["sessionIds"].([]any)
	if len(ids) != 1 || ids[0] != remoteID {
		t.Fatalf("resubscribe sessions = %#v", got)
	}
}

// A subscribe sent while the host is unreachable fails, but the browser still
// wants the session: the host's return must ask it to subscribe again.
func TestFailedRemoteSubscribeIsRetriedWhenHostReturns(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{subscribeError: errors.New("route is offline"), hosts: []federation.Host{{ID: "host-one", Name: "builder", Status: "offline"}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	remoteID := "fed~host-one~remote-agent"
	send(t, c, map[string]any{"t": "subscribe", "agentId": remoteID, "channels": []string{"transcript"}, "corrId": "sub"})
	if got := recv(t, c); got["corrId"] != "sub" || got["error"] == nil {
		t.Fatalf("failed subscribe = %#v", got)
	}
	fed.mu.Lock()
	publish := fed.subscriber
	fed.mu.Unlock()
	publish("host-one", json.RawMessage(`{"t":"federation_host_connected"}`))
	got := recv(t, c)
	ids, _ := got["sessionIds"].([]any)
	if got["t"] != "resubscribe" || len(ids) != 1 || ids[0] != remoteID {
		t.Fatalf("resubscribe = %#v", got)
	}
}

// A host two hops away only pushes its notifications folded into its parent's
// list. The relayed copy must not be shown, and a change in the parent's list
// must re-read the descendant so an entry withdrawn there does not linger.
func TestDescendantNotificationsRefreshWhenIntermediatePushes(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	leaf := "route@leaf"
	update := `[{"id":"agent-update:claude","severity":"attention","title":"claude ACP update available"}]`
	fed := &testFederation{
		hosts: []federation.Host{
			{ID: "middle", Name: "middle", Status: "connected", Route: []string{"middle"}},
			{ID: leaf, Name: "leaf", Status: "connected", Route: []string{"middle", "leaf"}},
		},
		notificationLists: map[string]string{"middle": `[]`, leaf: update},
	}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: notifications.New(), Federation: fed})
	t.Cleanup(handler.Close)
	handler.fetchHostNotifications(leaf)
	if items := handler.systemNotifications(seeAll); len(items) != 1 || items[0].HostID != leaf {
		t.Fatalf("initial notifications = %#v", items)
	}

	fed.mu.Lock()
	fed.notificationLists[leaf] = `[]`
	subscriber := fed.subscriber
	fed.mu.Unlock()
	subscriber("middle", json.RawMessage(`{"t":"system_notifications","notifications":[{"id":"fed~leaf~agent-update:claude","title":"claude ACP update available"}]}`))
	deadline := time.Now().Add(2 * time.Second)
	for len(handler.systemNotifications(seeAll)) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("stale descendant notification remained: %#v", handler.systemNotifications(seeAll))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two hosts paired in both directions receive each other's broadcasts. One
// that changes nothing must not cause another, or they would go on forever.
func TestUnchangedRemoteNotificationsAreNotBroadcast(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: notifications.New(), Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	send(t, c, map[string]any{"t": "list_system_notifications", "corrId": "ready"})
	for recv(t, c)["corrId"] != "ready" {
	}
	one := `{"t":"system_notifications","notifications":[{"id":"n","title":"News","actions":[{"id":"ok","label":"OK"}]}]}`
	none := `{"t":"system_notifications","notifications":[]}`
	for _, list := range []string{none, one, one, none, none} {
		handler.broadcastFederationEvent("peer", json.RawMessage(list))
	}
	send(t, c, map[string]any{"t": "list_system_notifications", "corrId": "end"})
	var sizes []int
	for {
		got := recv(t, c)
		if got["corrId"] == "end" {
			break
		}
		if got["t"] == "system_notifications" {
			sizes = append(sizes, len(got["notifications"].([]any)))
		}
	}
	if !slices.Equal(sizes, []int{1, 0}) {
		t.Errorf("broadcast lists of sizes %v, want one for each change", sizes)
	}
}

// Acting on a remote notification re-reads that host's list, so an entry the
// host already withdrew disappears even though the action itself failed.
func TestRemoteNotificationActionRefreshesHostList(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{
		hosts:             []federation.Host{{ID: "host-one", Name: "builder", Status: "connected", Route: []string{"host-one"}}},
		notificationLists: map[string]string{"host-one": `[{"id":"agent-update:claude","title":"claude ACP update available"}]`},
	}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: notifications.New(), Federation: fed})
	t.Cleanup(handler.Close)
	handler.fetchHostNotifications("host-one")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	fed.mu.Lock()
	fed.notificationLists["host-one"] = `[]`
	fed.mu.Unlock()
	send(t, c, map[string]any{"t": "system_notification_action", "notificationId": "fed~host-one~agent-update:claude", "action": "dismiss", "corrId": "act"})
	for {
		got := recv(t, c)
		if got["t"] == "system_notifications" && len(got["notifications"].([]any)) == 0 {
			break
		}
	}
}

func TestDownsampleHostMetricsKeepsEndpoints(t *testing.T) {
	metrics := make([]store.HostMetric, 1000)
	for i := range metrics {
		metrics[i].Timestamp = int64(i)
	}
	if got := downsampleHostMetrics(metrics, 0); len(got) != 1000 {
		t.Fatalf("maxPoints=0 returned %d samples", len(got))
	}
	got := downsampleHostMetrics(metrics, 10)
	if len(got) != 10 || got[0].Timestamp != 0 || got[9].Timestamp != 999 {
		t.Fatalf("downsampled = %+v", got)
	}
	if one := downsampleHostMetrics(metrics, 1); len(one) != 1 || one[0].Timestamp != 999 {
		t.Fatalf("maxPoints=1 = %+v", one)
	}
}

func TestWriteDeadlineScalesWithMessageSize(t *testing.T) {
	if got := writeDeadline(1024); got != 5*time.Second {
		t.Fatalf("small message deadline = %v", got)
	}
	if got := writeDeadline(4 << 20); got != 37*time.Second {
		t.Fatalf("4 MiB message deadline = %v", got)
	}
}

func TestPromptRequestDeduplicatesAcrossConnections(t *testing.T) {
	_, b, a, _, url := setupWS(t, 0)
	a.promptGate = make(chan struct{}, 1)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": "hello", "requestId": "unique", "corrId": "one"})
	first := recv(t, c)
	c.Close()
	c = dial(t, url)
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": "hello", "requestId": "unique", "corrId": "two"})
	second := recv(t, c)
	if first["promptId"] == nil || first["promptId"] != second["promptId"] || second["corrId"] != "two" {
		t.Fatalf("receipts: %v / %v", first, second)
	}
	if len(b.sessions["a"].QueuedPrompts()) != 0 {
		t.Fatal("duplicate was queued")
	}
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": "changed", "requestId": "unique", "corrId": "three"})
	if reply := recv(t, c); reply["error"] == nil {
		t.Fatalf("reused ID accepted: %v", reply)
	}
}

func TestRemotePromptRequestForwardedOnce(t *testing.T) {
	fed := &testFederation{}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Federation = fed })
	c := dial(t, url)
	for _, corr := range []string{"first", "retry"} {
		send(t, c, map[string]any{"t": "prompt", "sessionId": "remote", "hostId": "child", "text": "hello", "requestId": "unique-remote", "corrId": corr})
		if reply := recv(t, c); reply["error"] != nil || reply["corrId"] != corr {
			t.Fatalf("reply: %v", reply)
		}
	}
	fed.mu.Lock()
	defer fed.mu.Unlock()
	prompts := 0
	for _, payload := range fed.calls {
		var command map[string]any
		json.Unmarshal(payload, &command)
		if command["t"] == "prompt" {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("forwarded prompt %d times", prompts)
	}
}

// An ordinary command that stalls must not stop the reader: the browser's link
// probe is still answered, so a slow command never reads as a slow link.
func TestPingAnsweredWhileQueuedCommandRuns(t *testing.T) {
	_, b, _, _, url := setupWS(t, 0)
	b.closeGate = make(chan struct{})
	c := dial(t, url)
	send(t, c, map[string]any{"t": "close_agent", "sessionId": "a", "corrId": "close"})
	send(t, c, map[string]any{"t": "ping", "corrId": "alive"})
	c.SetReadDeadline(time.Now().Add(time.Second))
	var got map[string]any
	if err := c.ReadJSON(&got); err != nil || got["t"] != "pong" || got["corrId"] != "alive" {
		close(b.closeGate)
		t.Fatalf("ping blocked behind close_agent: reply=%v err=%v", got, err)
	}
	c.SetReadDeadline(time.Time{})
	close(b.closeGate)
	for {
		if got := recv(t, c); got["corrId"] == "close" {
			return
		}
	}
}

// Installing an update can take minutes; later commands on the same
// connection run meanwhile instead of queueing behind it.
func TestNotificationActionDoesNotBlockLaterCommands(t *testing.T) {
	gate := make(chan struct{})
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) {
		opts.NotificationAction = func(context.Context, string, string) (string, error) {
			<-gate
			return "", nil
		}
	})
	defer close(gate)
	c := dial(t, url)
	send(t, c, map[string]any{"t": "system_notification_action", "notificationId": "tandem-update", "action": "install", "corrId": "act"})
	send(t, c, map[string]any{"t": "ping", "corrId": "alive"})
	send(t, c, map[string]any{"t": "list_hosts", "corrId": "hosts"})
	c.SetReadDeadline(time.Now().Add(time.Second))
	seen := map[string]bool{}
	for !seen["alive"] || !seen["hosts"] {
		var got map[string]any
		if err := c.ReadJSON(&got); err != nil {
			t.Fatalf("blocked behind notification action: seen=%v err=%v", seen, err)
		}
		if id, _ := got["corrId"].(string); id == "act" {
			t.Fatal("notification action finished before its gate opened")
		} else {
			seen[id] = true
		}
	}
}
