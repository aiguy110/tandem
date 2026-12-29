package store

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestLastMessagesIgnoresToolsAndSubagentText(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, e := range []struct {
		session, kind, payload string
		ts                     int64
	}{
		{"a", "user_message", `{"text":"go"}`, 1},
		{"a", "message_chunk", `{"text":"done"}`, 2},
		{"a", "message_chunk", `{"text":"child","parentId":"t1"}`, 3},
		{"a", "tool_call", `{"id":"t2"}`, 4},
		{"a", "status", `{"status":"idle"}`, 5},
		{"b", "message_chunk", `{"text":"hi"}`, 6},
		{"b", "agent_message", `{"direction":"in"}`, 7},
		{"tools-only", "tool_call", `{"id":"t3"}`, 8},
	} {
		if _, err := s.AppendEvent(e.session, e.kind, e.payload, e.ts); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LastMessages([]string{"a", "b", "tools-only", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{"a": 2, "b": 7}; !reflect.DeepEqual(got, want) {
		t.Fatalf("last messages = %v, want %v", got, want)
	}
}
