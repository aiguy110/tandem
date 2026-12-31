package wsserver

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/gorilla/websocket"
)

type pairedTestFederation struct{ *testFederation }

func (pairedTestFederation) Paired(id string) bool { return id == "friend" }

// Hosts that control this one over the tree or a host link must not reach the
// hosts paired with it, nor hear of them.
func TestScopedConnectionsDoNotReachPairedHosts(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	snapshot := func(id string) json.RawMessage {
		return json.RawMessage(`{"agents":[{"id":"` + id + `-agent"}]}`)
	}
	fed := pairedTestFederation{&testFederation{hosts: []federation.Host{
		{ID: "child", Name: "child", Status: "connected", Snapshot: snapshot("child")},
		{ID: "friend", Name: "friend", Status: "connected", Link: federation.LinkIroh, Access: "admin", Snapshot: snapshot("friend")},
	}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: notifications.New(), Federation: fed})
	t.Cleanup(handler.Close)
	handler.setRemoteNotifications("child", []notifications.Notification{{ID: "n", Title: "child news"}})
	handler.setRemoteNotifications("friend", []notifications.Notification{{ID: "n", Title: "friend news"}})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	next := func(c *websocket.Conn, want func(map[string]any) bool) map[string]any {
		t.Helper()
		for {
			if got := recv(t, c); want(got) {
				return got
			}
		}
	}
	for _, tc := range []struct {
		scope         string
		child, friend bool
	}{{"", true, true}, {federation.ScopeTree, true, false}, {federation.ScopeLocal, false, false}, {"typo", false, false}} {
		t.Run("scope "+tc.scope, func(t *testing.T) {
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/?token=secret&scope="+tc.scope, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for _, list := range []string{"list_hosts", "list_agents", "list_system_notifications"} {
				send(t, c, map[string]any{"t": list, "corrId": list})
				raw, _ := json.Marshal(next(c, func(m map[string]any) bool { return m["corrId"] == list }))
				if got := strings.Contains(string(raw), "child"); got != tc.child {
					t.Errorf("%s names the child: %v", list, got)
				}
				if got := strings.Contains(string(raw), "friend"); got != tc.friend {
					t.Errorf("%s names the paired host: %v", list, got)
				}
			}
			for host, visible := range map[string]bool{"child": tc.child, "friend": tc.friend} {
				send(t, c, map[string]any{"t": "list_dirs", "hostId": host, "corrId": host})
				got := next(c, func(m map[string]any) bool { return m["corrId"] == host })
				message, _ := got["error"].(string)
				if refused := strings.Contains(message, "unknown host"); refused == visible {
					t.Errorf("command to %s: %v", host, got)
				}
			}
			// Broadcasts: an event of each host, then the lists.
			for _, host := range []string{"child", "friend"} {
				handler.broadcastFederationEvent(host, json.RawMessage(`{"t":"history_updated"}`))
			}
			handler.broadcastHosts()
			seen := map[string]bool{}
			hosts := next(c, func(m map[string]any) bool {
				if m["t"] == "history_updated" {
					seen[m["hostId"].(string)] = true
				}
				return m["t"] == "hosts"
			})
			if seen["child"] != tc.child || seen["friend"] != tc.friend {
				t.Errorf("events of %v", seen)
			}
			if raw, _ := json.Marshal(hosts); strings.Contains(string(raw), "friend") != tc.friend {
				t.Errorf("hosts broadcast: %s", raw)
			}
		})
	}
}
