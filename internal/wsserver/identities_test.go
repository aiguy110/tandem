package wsserver

import (
	"encoding/json"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
)

func TestForwardedIdentityCreatePreservesFlatDraftFields(t *testing.T) {
	remote := &testFederation{hosts: []federation.Host{{ID: "work-host"}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Federation = remote })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "identity_create", "hostId": "work-host", "corrId": "identity-create", "slug": "release", "name": "Release lead", "profile": "ci", "permissionMode": "ask", "charter": "Ship safely.", "home": "/keep/code", "sessionPolicy": "daily"})
	for {
		reply := recv(t, c)
		if reply["corrId"] != "identity-create" {
			continue
		}
		if reply["hostId"] != "work-host" || reply["error"] != nil {
			t.Fatalf("reply = %v", reply)
		}
		break
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	for _, raw := range remote.calls {
		var req map[string]any
		if json.Unmarshal(raw, &req) != nil || req["t"] != "identity_create" {
			continue
		}
		for key, want := range map[string]string{"slug": "release", "name": "Release lead", "profile": "ci", "permissionMode": "ask", "charter": "Ship safely.", "home": "/keep/code", "sessionPolicy": "daily", "hostId": ""} {
			if req[key] != want {
				t.Fatalf("forwarded %s = %v; want %q", key, req[key], want)
			}
		}
		return
	}
	t.Fatal("identity_create did not reach the destination host")
}
