package wsserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// pinnedDashboards accepts only artifact "pinned" at revision "r1" of paddler "board".
type pinnedDashboards struct{}

func (pinnedDashboards) ReadDashboard(_ context.Context, req orchestration.DashboardRead) (any, error) {
	return map[string]any{"slug": req.Slug, "op": req.Op}, nil
}

// A read another host relays (its federation bridge sets federationOrigin
// after this host's access policy admitted it) is served like a local one.
func TestDashboardReadServesRelayedRequest(t *testing.T) {
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Dashboards = pinnedDashboards{} })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "dashboard_read", "slug": "board", "op": "view", "federationOrigin": "hostB", "corrId": "relayed"})
	for {
		got := recv(t, c)
		if got["corrId"] != "relayed" {
			continue
		}
		result, _ := got["result"].(map[string]any)
		if got["t"] != "dashboard_read_result" || got["error"] != nil || result["slug"] != "board" {
			t.Fatalf("relayed read reply = %#v", got)
		}
		return
	}
}

func (pinnedDashboards) WriteDashboard(context.Context, orchestration.DashboardWrite) (any, error) {
	return nil, errors.New("unused")
}

func (pinnedDashboards) DashboardAccess(req orchestration.DashboardAccessRequest) (orchestration.DashboardAccess, error) {
	if req != (orchestration.DashboardAccessRequest{Action: "set_level", Slug: "board", Person: "tien", Level: "edit"}) {
		return orchestration.DashboardAccess{}, errors.New("unexpected access request")
	}
	return orchestration.DashboardAccess{Levels: map[string]string{"tien": "edit"}}, nil
}

func TestDashboardAccessCommand(t *testing.T) {
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Dashboards = pinnedDashboards{} })
	c := dial(t, url)
	send(t, c, map[string]any{"t": "dashboard_access", "action": "set_level", "slug": "board", "person": "tien", "dashboardLevel": "edit", "corrId": "access"})
	for {
		got := recv(t, c)
		if got["corrId"] != "access" {
			continue
		}
		access, _ := got["access"].(map[string]any)
		levels, _ := access["levels"].(map[string]any)
		if got["t"] != "dashboard_access" || levels["tien"] != "edit" {
			t.Fatalf("access reply = %#v", got)
		}
		return
	}
}

func (pinnedDashboards) CheckDashboardPin(_ context.Context, slug, artifactID, revision string) error {
	if slug != "board" || artifactID != "pinned" || revision != "r1" {
		return errors.New("dashboard revision changed; reopen it")
	}
	return nil
}

// mentionPaddlers starts paddler sessions backed by a test adapter.
type mentionPaddlers struct {
	Paddlers
	backend      *testBackend
	adapter      *testAdapter
	db           *store.Store
	spawned      atomic.Int32
	rejectPrompt bool
	spawnErr     error
}

func (p *mentionPaddlers) SpawnMentioned(_ context.Context, slug, _ string) (*session.Session, error) {
	p.spawned.Add(1)
	if p.spawnErr != nil {
		return nil, p.spawnErr
	}
	log, err := eventlog.New("worker", p.db, 2)
	if err != nil {
		return nil, err
	}
	s, err := session.New("worker", "worker", agentadapter.Spec{Paddler: &agentadapter.PaddlerSpec{Slug: slug}}, p.adapter, log)
	if err != nil {
		return nil, err
	}
	if p.rejectPrompt {
		s.SetControlMode("switching")
	}
	p.backend.mu.Lock()
	p.backend.sessions["worker"] = s
	p.backend.mu.Unlock()
	return s, nil
}

func (p *mentionPaddlers) Launch(ctx context.Context, slug string, spec agentadapter.Spec) (*session.Session, error) {
	if spec.Paddler != nil || spec.Workspace.Repo != "/src/app" {
		return nil, fmt.Errorf("launch spec = %+v", spec)
	}
	return p.SpawnMentioned(ctx, slug, "")
}

func TestSpawnAgentStartsAPaddlerSessionThroughItsService(t *testing.T) {
	adapter := &testAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{})}
	paddlers := &mentionPaddlers{adapter: adapter}
	db, backend, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.Paddlers = paddlers })
	paddlers.backend, paddlers.db = backend, db
	c := dial(t, url)
	send(t, c, map[string]any{"t": "spawn_agent", "corrId": "launch", "spec": map[string]any{"adapter": "acp",
		"paddler":   map[string]any{"slug": "board", "context": "forged"},
		"workspace": map[string]any{"kind": "worktree", "repo": "/src/app"}}})
	for {
		if got := recv(t, c); got["corrId"] == "launch" {
			if got["sessionId"] != "worker" || got["error"] != nil {
				t.Fatalf("ack = %#v", got)
			}
			return
		}
	}
}

type dashboardRefs struct{ Messaging }

func (dashboardRefs) LocalSessionRef(id, _ string) string { return "@session:hostA/" + id }

func TestDashboardSpawnStartsPromptedSessionOnlyForCurrentPin(t *testing.T) {
	adapter := &testAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{})}
	paddlers := &mentionPaddlers{adapter: adapter}
	db, backend, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) {
		o.Dashboards = pinnedDashboards{}
		o.Paddlers = paddlers
		o.Messaging = dashboardRefs{}
	})
	paddlers.backend = backend
	paddlers.db = db
	c := dial(t, url)
	reply := func(corrID string) map[string]any {
		t.Helper()
		for {
			if got := recv(t, c); got["corrId"] == corrID {
				return got
			}
		}
	}

	send(t, c, map[string]any{"t": "dashboard_spawn", "slug": "board", "artifactId": "pinned", "revision": "r0", "text": "Work TND-1", "corrId": "stale"})
	if got := reply("stale"); got["error"] != "dashboard revision changed; reopen it" {
		t.Fatalf("stale pin reply = %#v", got)
	}
	send(t, c, map[string]any{"t": "dashboard_spawn", "slug": "board", "artifactId": "pinned", "revision": "r1", "text": "Work TND-1", "hostId": "remote", "corrId": "remote"})
	if got := reply("remote"); got["error"] != "remote hosts are unavailable" {
		t.Fatalf("remote reply = %#v", got)
	}
	if count := paddlers.spawned.Load(); count != 0 {
		t.Fatalf("refused requests spawned %d sessions", count)
	}

	send(t, c, map[string]any{"t": "dashboard_spawn", "slug": "board", "artifactId": "pinned", "revision": "r1", "text": "Work TND-1", "name": "TND-1", "corrId": "ok"})
	assertDashboardPhases(t, func() map[string]any { return reply("ok") }, "cold", "creating_session", "submitting_prompt", "prompt_queued")
	if got := reply("ok"); got["error"] != nil || got["sessionId"] != "worker" || got["ref"] != "@session:hostA/worker" {
		t.Fatalf("spawn reply = %#v", got)
	}
	var sent string
	for deadline := time.Now().Add(5 * time.Second); sent == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		adapter.mu.Lock()
		if len(adapter.prompts) > 0 {
			sent = adapter.prompts[0][0].Text
		}
		adapter.mu.Unlock()
	}
	if !strings.Contains(sent, "Work TND-1") || backend.Get("worker").Spec.Paddler.Slug != "board" || paddlers.spawned.Load() != 1 {
		t.Fatalf("prompt %q, spawned %d sessions", sent, paddlers.spawned.Load())
	}
}

func assertDashboardPhases(t *testing.T, next func() map[string]any, launch string, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		got := next()
		elapsed, ok := got["elapsedMs"].(float64)
		if got["t"] != "dashboard_spawn_progress" || got["phase"] != phase || got["launch"] != launch || !ok || elapsed < 0 {
			t.Fatalf("progress for %s (%s) = %#v", phase, launch, got)
		}
	}
}

type dashboardCloseFailure struct{ Backend }

func (dashboardCloseFailure) Close(context.Context, string, bool, bool, bool) (bool, error) {
	return false, errors.New("cleanup failed")
}

func TestDashboardSpawnFailureOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failClose bool
		spawnErr  error
		wantState string
	}{
		{name: "prompt rejection rolled back"},
		{name: "prompt rejection rollback failed", failClose: true, wantState: "dashboard_spawn_uncertain"},
		{name: "creation rollback failed", spawnErr: registry.ErrSpawnRollback, wantState: "dashboard_spawn_uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paddlers := &mentionPaddlers{
				adapter:      &testAdapter{events: make(chan eventlog.Event, 16), done: make(chan struct{})},
				rejectPrompt: true, spawnErr: tc.spawnErr,
			}
			db, backend, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) {
				o.Dashboards = pinnedDashboards{}
				o.Paddlers = paddlers
				o.Messaging = dashboardRefs{}
				if tc.failClose {
					o.Registry = dashboardCloseFailure{o.Registry}
				}
			})
			paddlers.backend, paddlers.db = backend, db
			c := dial(t, url)
			launch := func(corr, temperature string) {
				t.Helper()
				send(t, c, map[string]any{"t": "dashboard_spawn", "slug": "board", "artifactId": "pinned", "revision": "r1", "text": "Do not queue this", "corrId": corr})
				next := func() map[string]any {
					for {
						if got := recv(t, c); got["corrId"] == corr {
							return got
						}
					}
				}
				phases := []string{"creating_session"}
				if tc.spawnErr == nil {
					phases = append(phases, "submitting_prompt")
				}
				assertDashboardPhases(t, next, temperature, phases...)
				got := next()
				state, _ := got["state"].(string)
				if got["t"] != "ack" || got["error"] == nil || got["sessionId"] != nil || state != tc.wantState {
					t.Fatalf("failure outcome = %#v", got)
				}
				if exists := backend.Get("worker") != nil; exists != tc.failClose {
					t.Fatalf("session exists after rollback: %v", exists)
				}
			}
			launch("cold", "cold")
			if tc.wantState == "" {
				launch("warm", "warm")
			}
		})
	}
}
