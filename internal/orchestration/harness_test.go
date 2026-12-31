package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// fakeAdapter answers every prompt with reply, streamed like an ACP agent:
// working, the reply as a message chunk, then idle.
type fakeAdapter struct {
	events chan eventlog.Event
	done   chan struct{}
	once   sync.Once

	image bool // advertises image prompts

	mu      sync.Mutex
	reply   string
	prompts [][]agentadapter.PromptBlock
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{events: make(chan eventlog.Event, 64), done: make(chan struct{})}
}

func event(payload map[string]any) eventlog.Event {
	data, _ := json.Marshal(payload)
	return eventlog.Event{Kind: payload["kind"].(string), Payload: data}
}

func (f *fakeAdapter) Capabilities() agentadapter.Capabilities {
	return agentadapter.Capabilities{Image: f.image}
}
func (f *fakeAdapter) Events() <-chan eventlog.Event { return f.events }
func (f *fakeAdapter) Done() <-chan struct{}         { return f.done }
func (f *fakeAdapter) Prompt(_ context.Context, blocks []agentadapter.PromptBlock) (string, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, blocks)
	reply := f.reply
	f.mu.Unlock()
	f.events <- event(map[string]any{"kind": "status", "status": "working"})
	if reply != "" {
		f.events <- event(map[string]any{"kind": "message_chunk", "text": reply})
	}
	f.events <- event(map[string]any{"kind": "status", "status": "idle"})
	return "end_turn", nil
}
func (f *fakeAdapter) SendInput([]byte) error                            { return nil }
func (f *fakeAdapter) Resize(uint16, uint16) error                       { return nil }
func (*fakeAdapter) RespondElicitation(string, elicitation.Answer) error { return nil }
func (f *fakeAdapter) RespondPermission(string, string) error            { return nil }
func (f *fakeAdapter) Interrupt() error                                  { return nil }
func (f *fakeAdapter) Close(context.Context) error {
	f.once.Do(func() { close(f.done) })
	return nil
}
func (f *fakeAdapter) ExternalSessionID() string { return "ext" }
func (f *fakeAdapter) PID() int                  { return 1 }

func (f *fakeAdapter) setReply(reply string) { f.mu.Lock(); f.reply = reply; f.mu.Unlock() }
func (f *fakeAdapter) promptTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.prompts))
	for _, blocks := range f.prompts {
		text := ""
		for _, b := range blocks {
			text += b.Text
		}
		out = append(out, text)
	}
	return out
}

type fakeSessions struct {
	mu       sync.Mutex
	sessions map[string]*session.Session
	idents   map[string]*agentadapter.PaddlerSpec
}

func (f *fakeSessions) Get(id string) *session.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[id]
}

func (f *fakeSessions) SessionPaddler(id string) *agentadapter.PaddlerSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idents[id]
}

type fakePaddlers struct {
	db       *store.Store
	sessions *fakeSessions
	// overrides records each SessionWith call.
	overrides []SessionOverrides
}

func (f *fakePaddlers) SessionWith(ctx context.Context, slug, lane string, o SessionOverrides) (*session.Session, error) {
	f.overrides = append(f.overrides, o)
	return f.SessionFor(ctx, slug, lane)
}

func (f *fakePaddlers) SessionFor(_ context.Context, slug, _ string) (*session.Session, error) {
	row, err := f.db.Paddler(slug)
	if err != nil || row == nil {
		return nil, err
	}
	return f.sessions.Get(row.PrimarySession), nil
}

func (f *fakePaddlers) PaddlerOfSession(id string) (string, bool) {
	slug, err := f.db.PaddlerSlugForSession(id)
	return slug, err == nil && slug != ""
}

type harness struct {
	t        *testing.T
	db       *store.Store
	clock    *testClock
	sessions *fakeSessions
	center   *notifications.Center
	svc      *Service
	wakes    int
	// stagingDir stages quick-send attachments; uploads records files saved
	// into session workspaces as "<session>/<name>".
	stagingDir string
	uploads    map[string][]byte
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &harness{t: t, db: db, clock: &testClock{t: time.Now().Truncate(time.Second)},
		sessions: &fakeSessions{sessions: map[string]*session.Session{}, idents: map[string]*agentadapter.PaddlerSpec{}},
		center:   notifications.New(), stagingDir: filepath.Join(t.TempDir(), "quick-send"), uploads: map[string][]byte{}}
	h.svc = h.newService()
	return h
}

// newService is a service on the harness's store, as after a restart.
func (h *harness) newService() *Service {
	return New(Options{Store: h.db, Sessions: h.sessions, Paddlers: &fakePaddlers{db: h.db, sessions: h.sessions},
		Notifications: h.center, Token: "tok", Now: h.clock.Now, InboxWake: func() { h.wakes++ },
		QuickSendDir: h.stagingDir,
		Files: promptfiles.New(promptfiles.Options{PutAsset: func(_ string, data []byte, mime string) (assets.Stored, error) {
			return assets.Stored{AssetID: fmt.Sprintf("asset-%d", len(data)), MIMEType: mime, Size: int64(len(data))}, nil
		},
			SaveUpload: func(sessionID, name string, data []byte) (string, error) {
				path := sessionID + "/" + name
				h.uploads[path] = data
				return path, nil
			},
			HasUploadDirectory: func(string) (bool, error) { return false, nil }})})
}

func (h *harness) paddler(slug, status string) {
	h.t.Helper()
	if err := h.db.UpsertPaddler(store.Paddler{Slug: slug, Home: "/home/" + slug, Status: status}); err != nil {
		h.t.Fatal(err)
	}
}

// session starts a live session; with slug it is that paddler's primary.
func (h *harness) session(id, slug string) (*session.Session, *fakeAdapter) {
	h.t.Helper()
	log, err := eventlog.New(id, h.db, 16)
	if err != nil {
		h.t.Fatal(err)
	}
	a := newFakeAdapter()
	spec := agentadapter.Spec{Workspace: workspace.Workspace{Repo: "/repos/" + id}}
	if slug != "" {
		spec.Paddler = &agentadapter.PaddlerSpec{Slug: slug, Primary: true}
	}
	sess, err := session.New(id, id+"-name", spec, a, log)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = sess.Dispose(context.Background()) })
	h.sessions.mu.Lock()
	h.sessions.sessions[id] = sess
	if slug != "" {
		h.sessions.idents[id] = spec.Paddler
	}
	h.sessions.mu.Unlock()
	if slug != "" {
		if err := h.db.SetPaddlerPrimary(slug, id); err != nil {
			h.t.Fatal(err)
		}
	}
	return sess, a
}

// trigger stores an active trigger.
func (h *harness) trigger(owner string, spec TriggerSpec) string {
	h.t.Helper()
	spec, err := spec.normalize(owner, true)
	if err != nil {
		h.t.Fatal(err)
	}
	data, _ := json.Marshal(spec)
	id := newID("trg")
	if err := h.db.AddOrchestrationTrigger(store.OrchTrigger{ID: id, Owner: owner, Name: spec.Name, Spec: string(data), DebounceSec: *spec.DebounceSec,
		MaxPerHour: *spec.MaxPerHour, Status: TriggerActive, CreatedAt: h.clock.Now().UnixMilli()}); err != nil {
		h.t.Fatal(err)
	}
	return id
}

// intent stores an armed intent.
func (h *harness) intent(slug, action string, match Match, maxFires int, cooldown, life time.Duration) string {
	h.t.Helper()
	match, err := match.normalize(slug)
	if err != nil {
		h.t.Fatal(err)
	}
	data, _ := json.Marshal(match)
	now := h.clock.Now()
	id := newID("int")
	if err := h.db.AddOrchestrationIntent(store.OrchIntent{ID: id, Slug: slug, Description: "watch " + match.Kind, Match: string(data), Action: action,
		MaxFires: maxFires, CooldownSec: int(cooldown / time.Second), ExpiresAt: now.Add(life).UnixMilli(), CreatedAt: now.UnixMilli()}, maxLiveIntents); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) publish(ev Event) store.OrchJournalResult {
	h.t.Helper()
	if ev.At.IsZero() {
		ev.At = h.clock.Now()
	}
	result, err := h.svc.publish(ev, nil, "", "")
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (h *harness) triggerRow(id string) store.OrchTrigger {
	h.t.Helper()
	t, err := h.db.OrchestrationTrigger(id)
	if err != nil || t == nil {
		h.t.Fatalf("trigger %s: %+v err=%v", id, t, err)
	}
	return *t
}

func (h *harness) intentRow(id string) store.OrchIntent {
	h.t.Helper()
	rows, err := h.db.OrchestrationIntents("", 0)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, in := range rows {
		if in.ID == id {
			return in
		}
	}
	h.t.Fatalf("intent %s not listed", id)
	return store.OrchIntent{}
}

// claim takes the next inbox item, or fails when want differs ("" = none).
func (h *harness) claim(wantKind string) *store.PaddlerInboxClaim {
	h.t.Helper()
	claim, err := h.db.ClaimPaddlerInbox(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if wantKind == "" {
		if claim != nil {
			h.t.Fatalf("unexpected inbox item %+v", claim.Item)
		}
		return nil
	}
	if claim == nil || claim.Item.Kind != wantKind {
		h.t.Fatalf("inbox claim = %+v, want kind %s", claim, wantKind)
	}
	return claim
}

func (h *harness) finish(claim *store.PaddlerInboxClaim) {
	h.t.Helper()
	if _, err := h.db.FinishPaddlerInbox(context.Background(), claim, nil, false, time.Time{}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) notification(id string) (notifications.Notification, bool) {
	for _, n := range h.center.List() {
		if n.ID == id {
			return n, true
		}
	}
	return notifications.Notification{}, false
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func turnEnded(sessionID, promptID, slug string) Event {
	return Event{Kind: KindTurnEnded, ID: sessionID + ":" + promptID,
		Fields: map[string]string{"sessionId": sessionID, "sessionName": sessionID, "repo": "/repos/" + sessionID, "paddler": slug, "stopReason": "end_turn"},
		Text:   sessionID + " end_turn", Scope: Scope{SessionID: sessionID, Paddler: slug, Repo: "/repos/" + sessionID}}
}
