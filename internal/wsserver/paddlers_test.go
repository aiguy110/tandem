package wsserver

import (
	"encoding/json"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
)

func TestForwardedPaddlerCreatePreservesFlatDraftFields(t *testing.T) {
	remote := &testFederation{hosts: []federation.Host{{ID: "work-host"}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Federation = remote })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "paddler_create", "hostId": "work-host", "corrId": "paddler-create", "slug": "release", "name": "Release lead", "profile": "ci", "permissionMode": "ask", "charter": "Ship safely.", "home": "/keep/code", "sessionPolicy": "daily"})
	for {
		reply := recv(t, c)
		if reply["corrId"] != "paddler-create" {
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
	t.Fatal("paddler_create did not reach the destination host under its pre-v0.47.0 name")
}

func TestNormalizeLegacyPaddlerEnvelopeFromOlderHost(t *testing.T) {
	roster := map[string]any{"t": "identities", "identities": []any{"r"}, "proposals": []any{map[string]any{"id": "p1", "identityMd": "x"}}}
	normalizeLegacyPaddlerEnvelope(roster)
	proposal := roster["proposals"].([]any)[0].(map[string]any)
	if roster["t"] != "paddlers" || roster["paddlers"] == nil || roster["identities"] != nil || proposal["paddlerMd"] != "x" || proposal["identityMd"] != nil {
		t.Fatalf("roster = %v", roster)
	}
	files := map[string]any{"t": "identity_files", "identityMd": "y"}
	normalizeLegacyPaddlerEnvelope(files)
	if files["t"] != "paddler_files" || files["paddlerMd"] != "y" {
		t.Fatalf("files = %v", files)
	}
	snapshot := map[string]any{"t": "orchestration",
		"timers":   []any{map[string]any{"identity": "ops"}},
		"triggers": []any{map[string]any{"action": map[string]any{"type": "wake_identity", "slug": "ops"}}}}
	normalizeLegacyPaddlerEnvelope(snapshot)
	timer := snapshot["timers"].([]any)[0].(map[string]any)
	action := snapshot["triggers"].([]any)[0].(map[string]any)["action"].(map[string]any)
	if timer["paddler"] != "ops" || action["type"] != "wake_paddler" {
		t.Fatalf("snapshot = %v", snapshot)
	}
}
