package wsserver

import (
	"context"
	"github.com/aiguy110/tandem/internal/automation"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

// newRepoSessionBackend adds the registry's new-repo-session spawn to the test backend.
type newRepoSessionBackend struct {
	*testBackend
	db      *store.Store
	mu      sync.Mutex
	spawns  []string // "<repo> <profileID> <name>"
	origins []lineage.Source
}

func (b *newRepoSessionBackend) SpawnNewRepoSession(ctx context.Context, repo, profileID, name string) (*session.Session, *store.Profile, error) {
	b.mu.Lock()
	b.spawns = append(b.spawns, repo+" "+profileID+" "+name)
	b.origins = append(b.origins, lineage.From(ctx))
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

func setupNewRepoSessionWS(t *testing.T) (*newRepoSessionBackend, *testAdapter, *store.Store, *websocket.Conn) {
	t.Helper()
	db, backend, adapter, _, _ := setupWS(t, 0)
	rb := &newRepoSessionBackend{testBackend: backend, db: db}
	svc, err := messaging.New(messaging.Options{
		Store: db, Sessions: messagingSessions{backend}, SelfID: "hostA", LocalName: "A",
		OnLinksChanged: func(string) {}, OnStateChanged: func() {}, OnSummaryChange: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := New(Options{PromptRequests: db, Token: "secret", Registry: rb, Automation: &automation.Service{Store: db}, Messaging: svc})
	t.Cleanup(handler.Close)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return rb, adapter, db, dial(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
}

func promptAck(t *testing.T, c *websocket.Conn, text string) map[string]any {
	t.Helper()
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": text, "corrId": "p"})
	ack, _ := recvPromptAck(t, c)
	return ack
}

// recvPromptAck reads up to the ack of the prompt sent with corrId "p",
// returning it and the spawn phases reported before it.
func recvPromptAck(t *testing.T, c *websocket.Conn) (map[string]any, []string) {
	t.Helper()
	var phases []string
	for {
		got := recv(t, c)
		if got["corrId"] != "p" {
			continue
		}
		if got["t"] == "prompt_progress" {
			phases = append(phases, got["phase"].(string))
			continue
		}
		return got, phases
	}
}

func TestNewRepoSessionReferenceSpawnsLinksAndRewritesPrompt(t *testing.T) {
	rb, adapter, db, c := setupNewRepoSessionWS(t)
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "text": "Ask @new-repo-session:hostA/repo:one/helper and @new-repo-session:A/repo to review.", "corrId": "p"})
	ack, phases := recvPromptAck(t, c)
	if ack["error"] != nil {
		t.Fatalf("prompt ack = %#v", ack)
	}
	if want := []string{"Spawning helper (1 of 2) on hostA…", "Spawning repo (2 of 2) on A…", "Linking new agents…"}; strings.Join(phases, "|") != strings.Join(want, "|") {
		t.Fatalf("progress phases = %q, want %q", phases, want)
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
	if !strings.HasPrefix(sent, "Ask @session:hostA/helper and @session:hostA/worker to review.") {
		t.Fatalf("agent received %q", sent)
	}
	if !strings.Contains(sent, "`@session:hostA/helper` was just spawned for you in `repo (/repo)` with profile one") ||
		!strings.Contains(sent, "`@session:hostA/worker` was just spawned for you in `repo (/repo)` with the default agent settings") {
		t.Fatalf("agent note missing spawn details: %q", sent)
	}
	for _, pair := range [][3]string{{"hostA", "helper", "a"}, {"hostA", "a", "helper"}, {"hostA", "a", "worker"}} {
		if link, err := db.AgentMsgLink(pair[0], pair[1], pair[2]); err != nil || link == nil {
			t.Fatalf("link %v missing: %v", pair, err)
		}
	}
}

func TestNewRepoSessionReferenceInAnnotationCommentIsResolved(t *testing.T) {
	rb, adapter, _, c := setupNewRepoSessionWS(t)
	send(t, c, map[string]any{"t": "prompt", "sessionId": "a", "corrId": "p", "blocks": []map[string]any{
		{"type": "quote", "refSeq": 1, "role": "agent", "quote": "the diff", "comment": "have @new-repo-session:hostA/repo/helper review this"},
	}})
	if ack, _ := recvPromptAck(t, c); ack["error"] != nil {
		t.Fatalf("prompt ack = %#v", ack)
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
	if !strings.Contains(sent, "have @session:hostA/helper review this") || strings.Contains(sent, "@new-repo-session:") {
		t.Fatalf("agent received %q", sent)
	}
	if !strings.Contains(sent, "`@session:hostA/helper` was just spawned for you") {
		t.Fatalf("agent note missing spawn details: %q", sent)
	}
}

func TestNewRepoSessionFailureClosesSpawnedAgentsAndRejectsPrompt(t *testing.T) {
	rb, adapter, _, c := setupNewRepoSessionWS(t)
	ack := promptAck(t, c, "@new-repo-session:hostA/repo/helper then @new-repo-session:hostA/repo:nope/other")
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
