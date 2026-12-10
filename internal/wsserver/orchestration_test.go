package wsserver

import (
	"encoding/json"
	"testing"

	"github.com/aiguy110/tandem/internal/orchestration"
)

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
