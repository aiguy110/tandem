package wsserver

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/gorilla/websocket"
)

func TestHostRequestsAndEventPushes(t *testing.T) {
	db, backend, _, _, _ := setupWS(t, 0)
	fed := pairedTestFederation{&testFederation{hosts: []federation.Host{{ID: "child", Status: "connected"}, {ID: "friend", Status: "connected"}}}}
	handler := New(Options{Token: "secret", Registry: backend, Automation: &automation.Service{Store: db}, Notifications: notifications.New(), Federation: fed,
		HostRequest: func(command, origin string, request json.RawMessage) (any, error) {
			if command == "mark_turn_handled" {
				return nil, errors.New("refused")
			}
			return map[string]any{"command": command, "origin": origin, "request": request, "sessionId": "s1"}, nil
		}})
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for _, tc := range []struct {
		scope  string
		pushes string // the hosts whose pushes arrive, "" being this one
	}{{"", "none"}, {federation.ScopeTree, ",child"}, {federation.ScopeLocal, ""}} {
		t.Run("scope "+tc.scope, func(t *testing.T) {
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/?token=secret&scope="+tc.scope, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			reply := func(corr string, command map[string]any) (map[string]any, []string) {
				t.Helper()
				var pushed []string
				command["corrId"] = corr
				send(t, c, command)
				for {
					got := recv(t, c)
					if got["t"] == EventsLogged {
						host, _ := got["hostId"].(string)
						pushed = append(pushed, host)
					}
					if got["corrId"] == corr {
						return got, pushed
					}
				}
			}
			got, _ := reply("read", map[string]any{"t": "read_turn", "federationOrigin": "friend", "request": map[string]any{"sessionId": "s9"}})
			result, _ := got["result"].(map[string]any)
			request, _ := result["request"].(map[string]any)
			if got["t"] != HostResult || result["command"] != "read_turn" || result["origin"] != "friend" || request["sessionId"] != "s9" {
				t.Fatalf("read_turn: %v", got)
			}
			if got, _ := reply("mark", map[string]any{"t": "mark_turn_handled"}); got["error"] != "refused" {
				t.Fatalf("mark_turn_handled: %v", got)
			}

			handler.BroadcastEventsLogged()
			for _, host := range []string{"child", "friend"} {
				handler.broadcastFederationEvent(host, json.RawMessage(`{"t":"events_logged"}`))
			}
			_, pushed := reply("after", map[string]any{"t": "list_hosts"})
			want := tc.pushes
			if joined := strings.Join(pushed, ","); (want == "none" && len(pushed) != 0) || (want != "none" && (len(pushed) == 0 || joined != want)) {
				t.Fatalf("pushes of %q, want %q", pushed, want)
			}
		})
	}
}
