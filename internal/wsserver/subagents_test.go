package wsserver

import (
	"encoding/json"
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
	handler := New(Options{Token: "secret", Registry: backend, Automation: db, Federation: fed})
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
}
