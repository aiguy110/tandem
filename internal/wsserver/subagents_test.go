package wsserver

import (
	"encoding/json"
	"errors"
	"github.com/aiguy110/tandem/internal/automation"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
)

func TestFederatedSubagentParentIDIsNamespacedLikeItsID(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := &testFederation{hosts: []federation.Host{{
		ID: "host-one", Name: "builder", Status: "connected",
		Snapshot: json.RawMessage(`{"t":"agents","agents":[` +
			`{"id":"root","name":"root","adapter":"acp","status":"working","controlMode":"transcript"},` +
			`{"id":"root-0-Task","name":"root-0-Task","adapter":"acp","status":"working","controlMode":"transcript","parentId":"root","subagent":{"externalId":"s/0-Task","state":"running","canPrompt":false}}]}`),
	}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Federation: fed})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := dial(t, "ws"+strings.TrimPrefix(server.URL, "http"))

	send(t, c, map[string]any{"t": "list_agents", "corrId": "agents"})
	got := recv(t, c)
	byID := map[string]map[string]any{}
	for _, item := range got["agents"].([]any) {
		agent := item.(map[string]any)
		byID[agent["id"].(string)] = agent
	}
	child := byID["fed~host-one~root-0-Task"]
	if child == nil || child["parentId"] != "fed~host-one~root" || byID["fed~host-one~root"] == nil {
		t.Fatalf("federated agents = %#v", byID)
	}
	if _, ok := byID["fed~host-one~root"]["parentId"]; ok {
		t.Fatal("a top-level remote session gained a parentId")
	}

	send(t, c, map[string]any{"t": "subagent_send_to_parent", "sessionId": child["id"], "text": "ship it", "corrId": "remote-send"})
	if got := recv(t, c); got["t"] != "ack" || got["sessionId"] != child["id"] || got["delivery"] != "injected" || got["corrId"] != "remote-send" {
		t.Fatalf("remote send ack = %#v", got)
	}
	fed.mu.Lock()
	payload := fed.calls[len(fed.calls)-1]
	fed.mu.Unlock()
	var forwarded clientMessage
	if err := json.Unmarshal(payload, &forwarded); err != nil || forwarded.SessionID != "root-0-Task" || forwarded.HostID != "" || forwarded.Text != "ship it" {
		t.Fatalf("forwarded send = %s, error = %v", payload, err)
	}
}

func TestSubagentSendToParentAcksTheAgentsDelivery(t *testing.T) {
	_, backend, _, _, url := setupWS(t, 0)
	c := dial(t, url)

	send(t, c, map[string]any{"t": "subagent_send_to_parent", "sessionId": "a", "text": "ship it", "corrId": "sent"})
	if got := recv(t, c); got["t"] != "ack" || got["corrId"] != "sent" || got["sessionId"] != "a" || got["ok"] != true || got["delivery"] != "turn" || got["error"] != nil {
		t.Fatalf("send ack = %#v", got)
	}
	backend.mu.Lock()
	calls := append([]string(nil), backend.sentToParent...)
	backend.sendToParentErr = errors.New("send to parent: subagent a has no reply to send yet; pass text")
	backend.mu.Unlock()
	if len(calls) != 1 || calls[0] != "a ship it" {
		t.Fatalf("backend calls = %q", calls)
	}

	send(t, c, map[string]any{"t": "subagent_send_to_parent", "sessionId": "a", "corrId": "refused"})
	if got := recv(t, c); got["corrId"] != "refused" || got["error"] != "send to parent: subagent a has no reply to send yet; pass text" {
		t.Fatalf("refused send ack = %#v", got)
	}
	send(t, c, map[string]any{"t": "subagent_send_to_parent", "sessionId": "missing", "corrId": "missing"})
	if got := recv(t, c); got["corrId"] != "missing" || got["error"] != "no such agent: missing" {
		t.Fatalf("unknown session ack = %#v", got)
	}
}
