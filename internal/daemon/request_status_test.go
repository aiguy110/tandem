package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// turnAdapter runs one turn until release is closed.
type turnAdapter struct {
	agentadapter.Adapter
	events  chan eventlog.Event
	done    chan struct{}
	release chan struct{}
}

func (a *turnAdapter) Capabilities() agentadapter.Capabilities { return agentadapter.Capabilities{} }
func (a *turnAdapter) Events() <-chan eventlog.Event           { return a.events }
func (a *turnAdapter) Done() <-chan struct{}                   { return a.done }
func (a *turnAdapter) ExternalSessionID() string               { return "ext" }
func (a *turnAdapter) PID() int                                { return 1 }
func (a *turnAdapter) Close(context.Context) error             { close(a.done); return nil }
func (a *turnAdapter) Prompt(context.Context, []agentadapter.PromptBlock) (string, error) {
	a.events <- statusEvent(session.Working)
	<-a.release
	a.events <- statusEvent(session.Idle)
	return "end_turn", nil
}

func statusEvent(status session.Status) eventlog.Event {
	payload, _ := json.Marshal(map[string]any{"kind": "status", "status": status})
	return eventlog.Event{Kind: "status", Payload: payload}
}

func requestStatusSession(t *testing.T) (*session.Session, *turnAdapter) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	log, err := eventlog.New("s", db, 16)
	if err != nil {
		t.Fatal(err)
	}
	a := &turnAdapter{events: make(chan eventlog.Event, 8), done: make(chan struct{}), release: make(chan struct{})}
	s, err := session.New("s", "s", agentadapter.Spec{}, a, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Dispose(context.Background()) })
	return s, a
}

func waitStatus(t *testing.T, s *session.Session, want session.Status, active bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); s.Status() != want || s.ActiveTurn() != active; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("status = %s active = %v, want %s %v", s.Status(), s.ActiveTurn(), want, active)
		}
	}
}

// A background job can raise a request after its turn ended. The session must
// not look busy while the card waits or after it is answered.
func TestRequestOnIdleSessionKeepsItIdle(t *testing.T) {
	s, _ := requestStatusSession(t)
	blockForRequest(s)
	if got := s.Status(); got != session.Idle {
		t.Fatalf("raised: status = %s, want idle", got)
	}
	unblockAfterRequest(s, false)
	if got := s.Status(); got != session.Idle {
		t.Fatalf("resolved: status = %s, want idle", got)
	}
}

func TestRequestDuringTurnBlocksThenResumes(t *testing.T) {
	s, a := requestStatusSession(t)
	go func() { _, _ = s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "go"}}) }()
	waitStatus(t, s, session.Working, true)
	blockForRequest(s)
	waitStatus(t, s, session.Blocked, true)
	unblockAfterRequest(s, true)
	waitStatus(t, s, session.Blocked, true)
	unblockAfterRequest(s, false)
	waitStatus(t, s, session.Working, true)

	// The turn ends with the card still open; answering it later must not
	// bring the finished turn back.
	blockForRequest(s)
	close(a.release)
	waitStatus(t, s, session.Idle, false)
	unblockAfterRequest(s, false)
	waitStatus(t, s, session.Idle, false)
}

func TestResolvedRequestKeepsErrorAndClearsStaleBlock(t *testing.T) {
	s, _ := requestStatusSession(t)
	s.PushEvent(statusEvent(session.Error))
	blockForRequest(s)
	unblockAfterRequest(s, false)
	if got := s.Status(); got != session.Error {
		t.Fatalf("status = %s, want error", got)
	}
	s.PushEvent(statusEvent(session.Blocked)) // e.g. the turn was cancelled
	unblockAfterRequest(s, false)
	if got := s.Status(); got != session.Idle {
		t.Fatalf("status = %s, want idle", got)
	}
}
