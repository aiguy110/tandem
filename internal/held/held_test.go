package held

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	idA = "aaaaaaaa11112222"
	idB = "bbbbbbbb11112222"
	idC = "cccccccc11112222"
)

// world is what a held service sees of the daemon.
type world struct {
	t  *testing.T
	db *store.Store

	mu       sync.Mutex
	links    map[string]*invites.Info // by ID; Agent is the local endpoint
	sent     []string                 // "<session or slug> <request ID> <text>"
	fail     error
	block    chan struct{}
	unstaged []string
}

func (w *world) Find(agent, prefix string) (*invites.Info, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, l := range w.links {
		if l.Agent.Agent == agent && strings.HasPrefix(id, prefix) {
			c := *l
			return &c, nil
		}
	}
	return nil, nil
}

func (w *world) invite(id, agent string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.links[id] = &invites.Info{ID: id, State: store.PeerLinkIssued, Agent: invites.AgentInfo{Address: messaging.Address{Agent: agent}}}
}

func (w *world) redeem(id, ref string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.links[id].State, w.links[id].Peer = store.PeerLinkActive, &invites.AgentInfo{Ref: ref}
}

func (w *world) end(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.links[id].State, w.links[id].EndReason = store.PeerLinkEnded, store.PeerLinkRevoked
}

func (w *world) deliver(to, id, text string) error {
	w.mu.Lock()
	block := w.block
	w.mu.Unlock()
	if block != nil {
		<-block
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return w.fail
	}
	w.sent = append(w.sent, to+" "+id+" "+text)
	return nil
}

func (w *world) StageQuickSend(string, []orchestration.QuickSendAttachment) ([]orchestration.StagedFile, error) {
	return []orchestration.StagedFile{{Name: "a.txt", Size: 1}}, nil
}
func (w *world) UnstageQuickSend(id string) { w.unstaged = append(w.unstaged, id) }
func (w *world) QuickSendStaged(slug, id, text string, files []orchestration.StagedFile, _ *orchestration.SessionOverrides) (bool, error) {
	for _, f := range files {
		text += " +" + f.Name
	}
	return true, w.deliver(slug, id, text)
}

func (w *world) got() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.sent...)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &world{t: t, db: db, links: map[string]*invites.Info{}}
}

// run starts a daemon's worth of service; stop ends it.
func (w *world) run() (s *Service, stop func()) {
	s = New(Options{Store: w.db, Invites: w, QuickSend: w, Prompt: func(_ context.Context, session, id string, blocks []agentadapter.PromptBlock) error {
		text := ""
		for _, b := range blocks {
			text += b.Text + b.Comment
		}
		return w.deliver(session, id, text)
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); <-done; s.wg.Wait() })
	w.t.Cleanup(stop)
	return s, stop
}

func (w *world) eventually(what string, cond func() bool) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	w.t.Fatalf("timed out waiting for %s; sent %q", what, w.got())
}

func (w *world) wantSent(want ...string) {
	w.t.Helper()
	w.eventually("sends", func() bool { return len(w.got()) >= len(want) })
	time.Sleep(20 * time.Millisecond) // a second send would follow at once
	if got := w.got(); !reflect.DeepEqual(got, want) {
		w.t.Fatalf("sent %q, want %q", got, want)
	}
}

func only(t *testing.T, s *Service) Info {
	t.Helper()
	list, err := s.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v; want one message", list, err)
	}
	return list[0]
}

func TestHeldMessageGoesOutOnceWhenEveryInviteIsRedeemed(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.invite(idA, "s1")
	w.invite(idB, "s1")
	p := Payload{Blocks: []agentadapter.PromptBlock{
		{Type: "text", Text: "ask @ad-hoc-peer:aaaaaaaa, then @ad-hoc-peer:aaaaaaaa."},
		{Type: "quote", Quote: "@ad-hoc-peer:bbbbbbbb said", Comment: "/@ad-hoc-peer:bbbbbbbb"},
	}}
	if _, err := s.Hold("m1", "s1", p, nil); err != nil {
		t.Fatal(err)
	}
	w.redeem(idA, "@session:x/a")
	s.Wake()
	time.Sleep(20 * time.Millisecond)
	if got := only(t, s); got.State != store.HeldWaiting || len(got.Invites) != 2 || len(w.got()) != 0 {
		t.Fatalf("with one of two invites redeemed: %+v, sent %q", got, w.got())
	}
	w.redeem(idB, "@session:x/b")
	s.Wake()
	s.Wake()
	w.wantSent("s1 held-m1-0 ask @session:x/a, then @session:x/a./@session:x/b")
	w.eventually("an empty list", func() bool { l, _ := s.List(); return len(l) == 0 })
	// The browser repeats the request after a lost reply.
	if _, err := s.Hold("m1", "s1", p, nil); err != nil {
		t.Fatal(err)
	}
	w.wantSent("s1 held-m1-0 ask @session:x/a, then @session:x/a./@session:x/b")
}

func TestHeldMessageNeedsAnInviteToItsAgent(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.invite(idA, "s1")
	for agent, text := range map[string]string{"s1": "hi @ad-hoc-peer", "s2": "hi @ad-hoc-peer:aaaaaaaa"} {
		if _, err := s.Hold("m", agent, Payload{Text: text}, nil); err == nil {
			t.Fatalf("held %q for %s", text, agent)
		}
	}
	w.redeem(idA, "@session:x/a")
	if _, err := s.Hold("m", "s1", Payload{Text: "hi @ad-hoc-peer:aaaaaaaa"}, nil); err != nil {
		t.Fatal(err)
	}
	w.wantSent("s1 held-m-0 hi @session:x/a")
}

func TestHeldMessageOutlivesItsInviteAndTakesANewOne(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.invite(idA, "s1")
	if _, err := s.Hold("m", "s1", Payload{Text: "hi @ad-hoc-peer:aaaaaaaa"}, nil); err != nil {
		t.Fatal(err)
	}
	w.end(idA)
	s.Wake()
	if got := only(t, s); got.Invites[0].State != store.PeerLinkEnded || got.Invites[0].EndReason != store.PeerLinkRevoked {
		t.Fatalf("after a revocation: %+v", got)
	}
	w.mu.Lock()
	delete(w.links, idA) // pruned
	w.mu.Unlock()
	if got := only(t, s); got.Invites[0].State != store.PeerLinkEnded {
		t.Fatalf("after the invite was pruned: %+v", got)
	}
	if _, err := s.Resume("m", "aaaaaaaa", idC); err == nil {
		t.Fatal("took an invite that does not exist")
	}
	w.invite(idC, "s1")
	if got, err := s.Resume("m", "aaaaaaaa", idC); err != nil || got.Text != "hi @ad-hoc-peer:cccccccc" {
		t.Fatalf("resumed as %+v, %v", got, err)
	}
	w.redeem(idC, "@session:x/c")
	s.Wake()
	w.wantSent("s1 held-m-0 hi @session:x/c")
}

func TestFailedDeliveryIsKeptAndRetriedUnderANewRequest(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.fail = errors.New("the session is not open")
	w.invite(idA, "s1")
	w.redeem(idA, "@session:x/a")
	if _, err := s.Hold("m", "s1", Payload{Text: "hi @ad-hoc-peer:aaaaaaaa"}, nil); err != nil {
		t.Fatal(err)
	}
	w.eventually("the failure", func() bool { l, _ := s.List(); return len(l) == 1 && l[0].State == store.HeldFailed })
	if got := only(t, s); got.Error != "the session is not open" || got.Text != "hi @session:x/a" {
		t.Fatalf("failed as %+v", got)
	}
	w.mu.Lock()
	w.fail = nil
	w.mu.Unlock()
	w.end(idA) // the text already names the peer
	if _, err := s.Resume("m", "", ""); err != nil {
		t.Fatal(err)
	}
	w.wantSent("s1 held-m-1 hi @session:x/a")
}

func TestHeldMessagesSurviveARestart(t *testing.T) {
	w := newWorld(t)
	s, stop := w.run()
	w.invite(idA, "s1")
	w.invite(idB, "s2")
	for id, agent := range map[string]string{"waits": "s1", "sending": "s2"} {
		tok := map[string]string{"s1": "aaaaaaaa", "s2": "bbbbbbbb"}[agent]
		if _, err := s.Hold(id, agent, Payload{Text: "hi @ad-hoc-peer:" + tok}, nil); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	// The daemon died while it sent one of them.
	w.redeem(idB, "@session:x/b")
	if _, _, ok, err := s.take("sending"); !ok || err != nil {
		t.Fatalf("take: %v %v", ok, err)
	}
	w.end(idB)
	s, _ = w.run()
	w.wantSent("s2 held-sending-0 hi @session:x/b")
	w.redeem(idA, "@session:x/a")
	s.Wake()
	w.wantSent("s2 held-sending-0 hi @session:x/b", "s1 held-waits-0 hi @session:x/a")
}

func TestHeldQuickSendFollowsARenameAndRemovalDropsItsFiles(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.invite(idA, "paddler:visa")
	files := []orchestration.QuickSendAttachment{{Name: "a.txt", UploadID: "u"}}
	for _, id := range []string{"keep", "drop"} {
		if got, err := s.Hold(id, "paddler:visa", Payload{Text: id + " @ad-hoc-peer:aaaaaaaa"}, files); err != nil || got.Slug != "visa" || len(got.Files) != 1 {
			t.Fatalf("held %+v, %v", got, err)
		}
	}
	if err := s.Remove("drop"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("drop"); err == nil {
		t.Fatal("removed twice")
	}
	if !reflect.DeepEqual(w.unstaged, []string{"drop"}) {
		t.Fatalf("unstaged %q", w.unstaged)
	}
	if err := w.db.UpsertPaddler(store.Paddler{Slug: "visa", Home: "/visa", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := w.db.RenamePaddler(store.PaddlerRename{From: "visa", To: "travel", Home: "/travel"}); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.links[idA].Agent.Agent = "paddler:travel" // peer_links rows are renamed too
	w.mu.Unlock()
	w.redeem(idA, "@session:x/a")
	s.Wake()
	w.wantSent("travel keep keep @session:x/a +a.txt")
}

func TestASlowAgentDoesNotHoldUpOthersAndIsNotInterrupted(t *testing.T) {
	w := newWorld(t)
	s, _ := w.run()
	w.block = make(chan struct{})
	w.invite(idA, "s1")
	w.redeem(idA, "@session:x/a")
	for _, id := range []string{"m1", "m2"} {
		if _, err := s.Hold(id, "s1", Payload{Text: id + " @ad-hoc-peer:aaaaaaaa"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	w.eventually("m1 being sent", func() bool { l, _ := s.List(); return len(l) == 2 && l[0].State == store.HeldSending })
	if err := s.Remove("m1"); !errors.Is(err, errSending) {
		t.Fatalf("removed a message that is being sent: %v", err)
	}
	w.mu.Lock()
	block := w.block
	w.block = nil
	w.mu.Unlock()
	w.invite(idB, "s2")
	w.redeem(idB, "@session:x/b")
	if _, err := s.Hold("m3", "s2", Payload{Text: "m3 @ad-hoc-peer:bbbbbbbb"}, nil); err != nil {
		t.Fatal(err)
	}
	w.eventually("m3", func() bool { return len(w.got()) == 1 })
	close(block)
	w.wantSent("s2 held-m3-0 m3 @session:x/b", "s1 held-m1-0 m1 @session:x/a", "s1 held-m2-0 m2 @session:x/a")
}
