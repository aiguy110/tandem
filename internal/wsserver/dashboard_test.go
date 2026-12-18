package wsserver

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// pinnedDashboards accepts only artifact "pinned" at revision "r1" of paddler "board".
type pinnedDashboards struct{}

func (pinnedDashboards) ReadDashboard(context.Context, orchestration.DashboardRead) (any, error) {
	return nil, errors.New("unused")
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
	backend *testBackend
	adapter *testAdapter
	db      *store.Store
	spawned atomic.Int32
}

func (p *mentionPaddlers) SpawnMentioned(_ context.Context, slug, _ string) (*session.Session, error) {
	p.spawned.Add(1)
	log, err := eventlog.New("worker", p.db, 2)
	if err != nil {
		return nil, err
	}
	s, err := session.New("worker", "worker", agentadapter.Spec{Paddler: &agentadapter.PaddlerSpec{Slug: slug}}, p.adapter, log)
	if err != nil {
		return nil, err
	}
	p.backend.mu.Lock()
	p.backend.sessions["worker"] = s
	p.backend.mu.Unlock()
	return s, nil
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
	if got := reply("remote"); got["error"] != "dashboards are only available on their own host" {
		t.Fatalf("remote reply = %#v", got)
	}
	if count := paddlers.spawned.Load(); count != 0 {
		t.Fatalf("refused requests spawned %d sessions", count)
	}

	send(t, c, map[string]any{"t": "dashboard_spawn", "slug": "board", "artifactId": "pinned", "revision": "r1", "text": "Work TND-1", "name": "TND-1", "corrId": "ok"})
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
