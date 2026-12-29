package store

import (
	"encoding/json"
	"testing"

	"github.com/aiguy110/tandem/internal/lineage"
)

func TestSessionLineage(t *testing.T) {
	s, _ := openTestStore(t)
	for _, id := range []string{"boss", "worker", "helper"} {
		if err := s.UpsertSession(Session{ID: id, Name: id + " name", Spec: json.RawMessage(`{}`), CWD: "/tmp", Status: "idle", CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	local := lineage.Source{Kind: lineage.Message, Agent: "paddler:ops", Session: "boss", Name: "Ops", ThreadID: "thr_1", MessageID: "msg_1"}
	remote := local
	remote.Host = "node-b"
	if err := s.SetSessionOrigin("worker", local); err != nil {
		t.Fatal(err)
	}
	// The origin never changes.
	if err := s.SetSessionOrigin("worker", lineage.Source{Kind: lineage.User}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionOrigin("helper", remote); err != nil {
		t.Fatal(err)
	}
	for seq := int64(1); seq <= 3; seq++ {
		if err := s.AddSessionRequest("worker", seq, "p1", local); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.SessionLineage("worker", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got.Origin == nil || got.Origin.Source != local || got.Origin.SessionName != "boss name" || got.Origin.At == 0 {
		t.Fatalf("origin = %+v", got.Origin)
	}
	if got.RequestCount != 3 || len(got.Requests) != 2 || got.Requests[0].Seq != 3 || got.Requests[0].PromptID != "p1" || got.Requests[0].Source != local {
		t.Fatalf("requests = %d %+v", got.RequestCount, got.Requests)
	}
	// A session of the same name on another host is another session.
	if got, err = s.SessionLineage("boss", 2); err != nil || got.Origin != nil || len(got.Started) != 1 || got.Started[0].SessionID != "worker" {
		t.Fatalf("boss = %+v, %v", got, err)
	}
	if started, err := s.SessionsStartedBy("node-b", "boss"); err != nil || len(started) != 1 || started[0].SessionID != "helper" {
		t.Fatalf("started from node-b = %+v, %v", started, err)
	}
	if err := s.DeleteSession("worker"); err != nil {
		t.Fatal(err)
	}
	if got, err = s.SessionLineage("worker", 2); err != nil || got.Origin != nil || got.RequestCount != 0 {
		t.Fatalf("deleted session kept lineage: %+v, %v", got, err)
	}
}
