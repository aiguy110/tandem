package wsserver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/orchestration"
)

// "spec" means a trigger edit in trigger_resolve and a spawn spec elsewhere;
// routed to another host it must arrive as sent, or stay absent.
func TestForwardedTriggerResolveCarriesOnlyTheTriggerSpec(t *testing.T) {
	remote := &testFederation{hosts: []federation.Host{{ID: "work-host"}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) { opts.Federation = remote })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "trigger_resolve", "hostId": "work-host", "id": "plain", "approve": true, "corrId": "plain"})
	send(t, c, map[string]any{"t": "trigger_resolve", "hostId": "work-host", "id": "edited", "approve": true, "spec": map[string]any{"name": "n", "maxPerHour": 3}, "corrId": "edited"})
	for replies := 0; replies < 2; {
		if reply := recv(t, c); reply["corrId"] == "plain" || reply["corrId"] == "edited" {
			if reply["error"] != nil {
				t.Fatalf("reply = %v", reply)
			}
			replies++
		}
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	specs := map[any]any{}
	for _, raw := range remote.calls {
		var req map[string]any
		if json.Unmarshal(raw, &req) == nil && req["t"] == "trigger_resolve" {
			if req["hostId"] != "" {
				t.Fatalf("forwarded request still names a host: %s", raw)
			}
			specs[req["id"]] = req["spec"]
		}
	}
	want := map[any]any{"plain": nil, "edited": map[string]any{"name": "n", "maxPerHour": 3.0}}
	if !reflect.DeepEqual(specs, want) {
		t.Fatalf("forwarded specs = %v, want %v", specs, want)
	}
}

type listedOrchestration struct{ Orchestration }

func (listedOrchestration) Snapshot(context.Context) (orchestration.Snapshot, error) {
	return orchestration.Snapshot{}, nil
}

// Another host may list triggers and timers, but not a paddler's collections.
func TestRelayedOrchestrationListsButKeepsCollectionsLocal(t *testing.T) {
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Orchestration = listedOrchestration{} })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_orchestration", "federationOrigin": "hostB", "corrId": "list"})
	send(t, c, map[string]any{"t": "list_collections", "slug": "board", "federationOrigin": "hostB", "corrId": "collections"})
	got := map[any]map[string]any{}
	for len(got) < 2 {
		if reply := recv(t, c); reply["corrId"] == "list" || reply["corrId"] == "collections" {
			got[reply["corrId"]] = reply
		}
	}
	if got["list"]["t"] != "orchestration" || got["list"]["error"] != nil || got["collections"]["error"] == nil {
		t.Fatalf("replies = %v", got)
	}
}

func TestTriggerResolveSpecDoesNotDisturbSpawnSpec(t *testing.T) {
	var resolve clientMessage
	if err := json.Unmarshal([]byte(`{"t":"trigger_resolve","id":"trg-1","approve":true,"spec":{"name":"n","match":{"kind":"turn_ended"},"action":{"type":"notify","title":"t"},"debounceSec":0}}`), &resolve); err != nil {
		t.Fatal(err)
	}
	var spec orchestration.TriggerSpec
	if err := json.Unmarshal(resolve.TriggerSpec, &spec); err != nil || spec.Action.Type != "notify" || spec.DebounceSec == nil || *spec.DebounceSec != 0 || resolve.ID != "trg-1" || !*resolve.Approve {
		t.Fatalf("resolve = %+v spec = %+v err=%v", resolve, spec, err)
	}
	var spawn clientMessage
	if err := json.Unmarshal([]byte(`{"t":"spawn_agent","spec":{"adapter":"acp","name":"worker"}}`), &spawn); err != nil {
		t.Fatal(err)
	}
	if spawn.Spec.Adapter != "acp" || spawn.Spec.Name != "worker" || spawn.TriggerSpec != nil {
		t.Fatalf("spawn = %+v", spawn)
	}
}
