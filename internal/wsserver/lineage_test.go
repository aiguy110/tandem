package wsserver

import (
	"testing"

	"github.com/aiguy110/tandem/internal/lineage"
)

func TestSessionLineageCommands(t *testing.T) {
	rb, _, db, c := setupNewRepoSessionWS(t)
	reply := func(message map[string]any) map[string]any {
		t.Helper()
		message["corrId"] = "l"
		send(t, c, message)
		for {
			if got := recv(t, c); got["corrId"] == "l" {
				return got
			}
		}
	}

	// A prompt on this host, and one on another, name the session they went to.
	if ack := promptAck(t, c, "Ask @new-repo-session:hostA/repo."); ack["error"] != nil {
		t.Fatalf("prompt ack = %#v", ack)
	}
	reply(map[string]any{"t": "spawn_new_repo_session", "repo": "repo", "name": "far", "federationOrigin": "hostB", "from": map[string]any{"agent": "remote-1", "name": "Remote"}})
	rb.mu.Lock()
	origins := append([]lineage.Source(nil), rb.origins...)
	rb.mu.Unlock()
	if len(origins) != 2 || origins[0].Kind != lineage.Mention || origins[0].Session != "a" || origins[0].Host != "" ||
		origins[1] != (lineage.Source{Kind: lineage.Mention, Host: "hostB", Agent: "remote-1", Session: "remote-1", Name: "Remote"}) {
		t.Fatalf("origins = %+v", origins)
	}

	if err := db.AddSessionRequest("a", 7, "p1", origins[1]); err != nil {
		t.Fatal(err)
	}
	got := reply(map[string]any{"t": "session_lineage", "sessionId": "a"})
	view, _ := got["lineage"].(map[string]any)
	requests, _ := view["requests"].([]any)
	if got["t"] != "session_lineage" || got["sessionId"] != "a" || len(requests) != 1 || view["origin"] != nil {
		t.Fatalf("lineage = %#v", got)
	}
	if r := requests[0].(map[string]any); r["host"] != "hostB" || r["session"] != "remote-1" || r["seq"] != 7.0 || r["promptId"] != "p1" {
		t.Fatalf("request = %#v", r)
	}
	if got := reply(map[string]any{"t": "sessions_started_by", "from": map[string]any{"host": "hostB", "agent": "remote-1"}}); got["t"] != "sessions_started" || got["started"] == nil {
		t.Fatalf("started = %#v", got)
	}
	if got := reply(map[string]any{"t": "sessions_started_by"}); got["error"] == nil {
		t.Fatalf("missing from accepted: %#v", got)
	}
}
