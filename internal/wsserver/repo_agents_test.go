package wsserver

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

// repoAgentBackend adds the registry's repo-agent spawn to the test backend.
type repoAgentBackend struct {
	*testBackend
	db     *store.Store
	mu     sync.Mutex
	spawns []string // "<repo> <profileID> <name>"
}

func (b *repoAgentBackend) SpawnRepoAgent(_ context.Context, repo, profileID, name string) (*session.Session, *store.Profile, error) {
	b.mu.Lock()
	b.spawns = append(b.spawns, repo+" "+profileID+" "+name)
	b.mu.Unlock()
	if name == "" {
		name = "worker"
	}
	log, err := eventlog.New(name, b.db, 2)
	if err != nil {
		return nil, nil, err
	}
	s, err := session.New(name, name, agentadapter.Spec{}, &testAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{})}, log)
	if err != nil {
		return nil, nil, err
	}
	b.testBackend.mu.Lock()
	b.sessions[name] = s
	b.testBackend.mu.Unlock()
	if profileID == "" {
		return s, nil, nil
	}
	return s, &store.Profile{ID: profileID, Name: "one"}, nil
}

func setupRepoAgentWS(t *testing.T) (*repoAgentBackend, *testAdapter, *store.Store, *websocket.Conn) {
	t.Helper()
	db, backend, adapter, _, _ := setupWS(t, 0)
	rb := &repoAgentBackend{testBackend: backend, db: db}
	svc, err := messaging.New(messaging.Options{
		Store: db, Sessions: messagingSessions{backend}, SelfID: "hostA", LocalName: "A",
		OnLinksChanged: func(string) {}, OnStateChanged: func() {}, OnSummaryChange: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := New(Options{PromptRequests: db, Token: "secret", Registry: rb, Automation: db, Messaging: svc})
	t.Cleanup(handler.Close)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return rb, adapter, db, dial(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
}

func promptAck(t *testing.T, c *websocket.Conn, text string) map[string]any {
	t.Helper()
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": text, "corrId": "p"})
	for {
		if got := recv(t, c); got["corrId"] == "p" {
			return got
		}
	}
}

func TestRepoAgentReferenceSpawnsLinksAndRewritesPrompt(t *testing.T) {
	rb, adapter, db, c := setupRepoAgentWS(t)
	ack := promptAck(t, c, "Ask @repo-agent:hostA/repo:one/helper and @repo-agent:A/repo to review.")
	if ack["error"] != nil {
		t.Fatalf("prompt ack = %#v", ack)
	}
	rb.mu.Lock()
	spawns := append([]string(nil), rb.spawns...)
	rb.mu.Unlock()
	if strings.Join(spawns, "|") != "/repo p1 helper|/repo  " {
		t.Fatalf("spawns = %q", spawns)
	}
	var sent string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		adapter.mu.Lock()
		if len(adapter.prompts) > 0 {
			for _, b := range adapter.prompts[0] {
				sent += b.Text
			}
		}
		adapter.mu.Unlock()
		if sent != "" {
			break
		}
	}
	if !strings.HasPrefix(sent, "Ask @agent:hostA/helper and @agent:hostA/worker to review.") {
		t.Fatalf("agent received %q", sent)
	}
	if !strings.Contains(sent, "`@agent:hostA/helper` was just spawned for you in `repo (/repo)` with profile one") ||
		!strings.Contains(sent, "`@agent:hostA/worker` was just spawned for you in `repo (/repo)` with the default agent settings") {
		t.Fatalf("agent note missing spawn details: %q", sent)
	}
	for _, pair := range [][3]string{{"hostA", "helper", "a"}, {"hostA", "a", "helper"}, {"hostA", "a", "worker"}} {
		if link, err := db.AgentMsgLink(pair[0], pair[1], pair[2]); err != nil || link == nil {
			t.Fatalf("link %v missing: %v", pair, err)
		}
	}
}

func TestRepoAgentReferenceInAnnotationCommentIsResolved(t *testing.T) {
	rb, adapter, _, c := setupRepoAgentWS(t)
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "corrId": "p", "blocks": []map[string]any{
		{"type": "quote", "refSeq": 1, "role": "agent", "quote": "the diff", "comment": "have @repo-agent:hostA/repo/helper review this"},
	}})
	for {
		got := recv(t, c)
		if got["corrId"] != "p" {
			continue
		}
		if got["error"] != nil {
			t.Fatalf("prompt ack = %#v", got)
		}
		break
	}
	if rb.Get("helper") == nil {
		t.Fatal("annotation comment reference did not spawn an agent")
	}
	var sent string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && sent == ""; time.Sleep(10 * time.Millisecond) {
		adapter.mu.Lock()
		if len(adapter.prompts) > 0 {
			for _, b := range adapter.prompts[0] {
				sent += b.Text
			}
		}
		adapter.mu.Unlock()
	}
	if !strings.Contains(sent, "have @agent:hostA/helper review this") || strings.Contains(sent, "@repo-agent:") {
		t.Fatalf("agent received %q", sent)
	}
	if !strings.Contains(sent, "`@agent:hostA/helper` was just spawned for you") {
		t.Fatalf("agent note missing spawn details: %q", sent)
	}
}

func TestRepoAgentFailureClosesSpawnedAgentsAndRejectsPrompt(t *testing.T) {
	rb, adapter, _, c := setupRepoAgentWS(t)
	ack := promptAck(t, c, "@repo-agent:hostA/repo/helper then @repo-agent:hostA/repo:nope/other")
	msg, _ := ack["error"].(string)
	if !strings.Contains(msg, `unknown profile "nope"`) || !strings.Contains(msg, "- one: one") {
		t.Fatalf("prompt ack = %#v", ack)
	}
	if rb.Get("helper") != nil {
		t.Fatal("agent spawned for the failed prompt was not closed")
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if len(adapter.prompts) != 0 {
		t.Fatalf("failed prompt reached the agent: %#v", adapter.prompts)
	}
}
