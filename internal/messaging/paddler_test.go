package messaging

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/inbox"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	paddlerTestSlug = "release-manager"
	paddlerTestID   = "paddler:release-manager"
	paddlerTestRef  = "@paddler:local/release-manager"
)

type fakePaddlers struct {
	mu       sync.Mutex
	host     *testHost
	sessions *testSessions
	endpoint PaddlerEndpoint
	threads  map[string]bool         // per-thread sessions speaking for the paddler
	held     map[string]string       // thread -> session holding it (NoteThread)
	start    func() *session.Session // invoked when SessionFor finds no live primary
}

func setupPaddler(h *testHost) *fakePaddlers {
	h.t.Helper()
	row, err := h.db.Paddler(paddlerTestSlug)
	if err != nil {
		h.t.Fatal(err)
	}
	if row == nil {
		row = &store.Paddler{Slug: paddlerTestSlug, Home: "/work/paddler", Status: "active"}
		if err := h.db.UpsertPaddler(*row); err != nil {
			h.t.Fatal(err)
		}
	}
	ids := &fakePaddlers{host: h, sessions: h.sessions, endpoint: PaddlerEndpoint{
		Slug: row.Slug, Name: "Release Manager", Card: "Coordinates releases", Status: row.Status,
	}}
	h.svc.SetPaddlers(ids)
	return ids
}

func (f *fakePaddlers) PaddlerOfSession(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.endpoint.Slug, (id == f.endpoint.PrimarySession || f.threads[id]) && f.endpoint.Status != "archived" && f.sessions.Get(id) != nil
}

func (f *fakePaddlers) LiveSession(slug, thread string) *session.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slug != f.endpoint.Slug {
		return nil
	}
	if live := f.sessions.Get(f.held[thread]); thread != "" && live != nil {
		return live
	}
	if live := f.sessions.Get(f.endpoint.PrimarySession); live != nil {
		return live
	}
	for id := range f.threads {
		if live := f.sessions.Get(id); live != nil {
			return live
		}
	}
	return nil
}

func (f *fakePaddlers) NoteThread(sessionID, thread string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held == nil {
		f.held = map[string]string{}
	}
	if _, ok := f.held[thread]; !ok {
		f.held[thread] = sessionID
	}
}

func (f *fakePaddlers) SessionFor(_ context.Context, slug, _ string) (*session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slug != f.endpoint.Slug || f.endpoint.Status == "archived" {
		return nil, ErrPaddlerUnknown
	}
	if f.endpoint.Status == "paused" {
		return nil, ErrPaddlerPaused
	}
	if p := f.sessions.Get(f.endpoint.PrimarySession); p != nil {
		return p, nil
	}
	if f.start == nil {
		return nil, errors.New("unexpected paddler start")
	}
	p := f.start()
	f.endpoint.PrimarySession = p.ID
	return p, nil
}

func (f *fakePaddlers) ListPaddlers() []PaddlerEndpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.endpoint.Status == "archived" {
		return nil
	}
	return []PaddlerEndpoint{f.endpoint}
}

func (f *fakePaddlers) primary(sess *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endpoint.PrimarySession = sess.ID
}

func (f *fakePaddlers) thread(sess *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.threads == nil {
		f.threads = map[string]bool{}
	}
	f.threads[sess.ID] = true
}

func (f *fakePaddlers) status(status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endpoint.Status = status
	if err := f.host.db.SetPaddlerStatus(f.endpoint.Slug, status); err != nil {
		f.host.t.Fatal(err)
	}
}

func (f *fakePaddlers) onStart(start func() *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start = start
}

func startMessageInbox(h *testHost) (*inbox.Service, func()) {
	h.t.Helper()
	runner := inbox.New(inbox.Options{Store: h.db, Consume: h.svc.ConsumePaddlerMessage})
	h.svc.SetInboxWake(runner.Wake)
	ctx, cancel := context.WithCancel(context.Background())
	stop := func() {
		cancel()
		runner.Wait()
	}
	h.t.Cleanup(stop)
	if err := runner.Start(ctx); err != nil {
		h.t.Fatal(err)
	}
	return runner, stop
}

func waitPaddlerInboxEmpty(h *testHost) {
	h.t.Helper()
	eventually(h.t, "paddler inbox to finish all turns", func() bool {
		counts, err := h.db.PaddlerInboxCounts()
		return err == nil && counts[paddlerTestSlug] == (store.PaddlerInboxSummary{})
	})
}

func TestPaddlerReference(t *testing.T) {
	a := Address{Host: "node-id", Agent: paddlerTestID, Name: "DifferentDisplayName"}
	ref := refFor(hostNameTable{a.Host: "renamed-host"}, a)
	if want := "@paddler:renamed-host/release-manager"; ref != want {
		t.Fatalf("ref = %q, want %q", ref, want)
	}
	kind, host, slug, ok := parseRef(" @PADDLER:renamed-host/release-manager ")
	if !ok || kind != refPaddler || host != "renamed-host" || slug != paddlerTestSlug {
		t.Fatalf("parseRef = (%v, %q, %q, %v)", kind, host, slug, ok)
	}
}

// A per-thread paddler's session speaks as the paddler. Its directory must not
// list the session itself: that reference does not reach it (links and
// replies are keyed to the paddler), so an agent handing it out as its own
// address strands the answers. Its sibling sessions, the primary included,
// are listed and messageable without a link.
func TestPaddlerThreadSessionIsNotListedToItself(t *testing.T) {
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, _ := h.addSession("primary", "Primary")
	ids.primary(primary)
	thread, _ := h.addSession("thread", "semantic-search-ux")
	ids.thread(thread)
	h.addSession("other", "other")
	entries, err := h.svc.Directory(context.Background(), thread.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	can := map[string]bool{}
	for _, e := range entries {
		can[e.Address.Agent] = e.CanMessage
	}
	if want := map[string]bool{"other": false, "primary": true}; !maps.Equal(can, want) {
		t.Fatalf("directory for the paddler's thread session lists %v, want %v", can, want)
	}
}

// Sessions of one paddler message each other session to session without a
// link, each as its own address so the other can answer it.
func TestPaddlerSiblingSessionsMessageWithoutLink(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, primaryAdapter := h.addSession("primary", "Primary")
	ids.primary(primary)
	thread, threadAdapter := h.addSession("thread", "Thread")
	ids.thread(thread)
	h.addSession("other", "Other")

	delivered := func(a *fakeAdapter, from string) bool {
		texts := append(a.promptTexts(), a.steerTexts()...)
		return slices.ContainsFunc(texts, func(text string) bool {
			return strings.Contains(text, `from="`+from+`"`)
		})
	}
	ask, err := h.svc.SendMessage(ctx, thread.ID, "@session:local/primary", "question from a sibling", "", true, false, 10)
	if err != nil {
		t.Fatalf("sibling ask: %v", err)
	}
	eventually(t, "the ask reaches the primary from the thread session", func() bool { return delivered(primaryAdapter, "@session:local/Thread") })
	if _, err := h.svc.Send(ctx, primary.ID, "@session:local/thread", "answer", ""); err != nil {
		t.Fatalf("sibling answer: %v", err)
	}
	eventually(t, "the answer reaches the thread session from the primary", func() bool { return delivered(threadAdapter, "@session:local/Primary") })
	if waiting, _ := h.svc.SummaryState(thread.ID); len(waiting) != 0 {
		t.Fatalf("ask %s still open after the answer: %+v", ask.RequestID, waiting)
	}
	if _, err := h.svc.Send(ctx, thread.ID, "@session:local/other", "hello", ""); err == nil {
		t.Fatal("a non-sibling session was messaged without a link")
	}
}

// A paddler session addressing its own paddler gets a clear error naming its
// siblings, not recipient_gone.
func TestPaddlerSessionMessagingOwnPaddlerNamesSiblings(t *testing.T) {
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, _ := h.addSession("primary", "Primary")
	ids.primary(primary)
	thread, _ := h.addSession("thread", "Thread")
	ids.thread(thread)
	_, err := h.svc.Send(context.Background(), thread.ID, paddlerTestRef, "hi", "")
	var rej *Rejection
	if !errors.As(err, &rej) || rej.Code != ErrInvalid || !strings.Contains(rej.Message, "@session:local/Primary") {
		t.Fatalf("send to own paddler = %v, want invalid naming @session:local/Primary", err)
	}
}

// Mentioning a sibling session grants nothing (siblings need no link), and
// self-links that older mentions created are removed at startup.
func TestPaddlerSiblingMentionMakesNoSelfLink(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, adapter := h.addSession("primary", "Primary")
	ids.primary(primary)
	thread, _ := h.addSession("thread", "Thread")
	ids.thread(thread)
	h.addSession("other", "Other")
	if _, err := primary.EnqueuePrompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: "Ask @session:local/thread and @session:local/other."}}); err != nil {
		t.Fatal(err)
	}
	// The non-sibling mention is linked; by then the sibling one was handled.
	eventually(t, "the non-sibling mention is linked", func() bool {
		out, _ := h.svc.Links("other")
		return len(adapter.promptTexts()) > 0 && len(out.Links) == 1
	})
	if in, _ := h.svc.Links(paddlerTestID); len(in.Links) != 1 || in.Links[0].From.Agent != "other" {
		t.Fatalf("links to the paddler = %+v, want only other's", in.Links)
	}
	if link, err := h.db.AgentMsgLink(h.id, paddlerTestID, thread.ID); err != nil || link != nil {
		t.Fatalf("sibling mention linked the thread session: %+v, %v", link, err)
	}

	if _, err := h.db.UpsertAgentMsgLink(store.AgentMsgLink{ID: "lnk_self", FromHost: h.id, FromAgent: paddlerTestID, ToSession: paddlerTestID,
		Delivery: DeliverySteer, BudgetPerHour: DefaultBudgetPerHour, MaxHops: DefaultMaxHops, Source: SourceMention}); err != nil {
		t.Fatal(err)
	}
	h.restart(nil)
	h.svc.SetPaddlers(ids)
	h.svc.Start(ctx)
	if in, _ := h.svc.Links(paddlerTestID); len(in.Links) != 1 || in.Links[0].From.Agent != "other" {
		t.Fatalf("links to the paddler after startup = %+v, want only other's", in.Links)
	}
}

// An ask sent by one of a paddler's sessions is held by the paddler endpoint,
// but only the session that sent it (it holds the thread) is waiting on it,
// not every session speaking for the paddler.
func TestPaddlerAskShowsOnlyOnSendingSession(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, _ := h.addSession("primary", "Primary")
	ids.primary(primary)
	sender, _ := h.addSession("thread", "Thread")
	ids.thread(sender)
	other, _ := h.addSession("thread-two", "Other thread")
	ids.thread(other)
	answerer, _ := h.addSession("answerer", "Answerer")
	h.link(Address{Host: h.id, Agent: paddlerTestID}, answerer.ID)

	res, err := h.svc.Ask(ctx, sender.ID, "@session:local/answerer", "question from a thread session", 10)
	if err != nil {
		t.Fatal(err)
	}
	if waiting, _ := h.svc.SummaryState(sender.ID); len(waiting) != 1 || waiting[0].RequestID != res.RequestID {
		t.Fatalf("sending session waitingOn = %+v", waiting)
	}
	for _, id := range []string{primary.ID, other.ID} {
		if waiting, _ := h.svc.SummaryState(id); len(waiting) != 0 {
			t.Fatalf("uninvolved paddler session %s waitingOn = %+v", id, waiting)
		}
	}
	if _, asks := h.svc.SummaryState(answerer.ID); asks != 1 {
		t.Fatalf("answerer openAsks = %d", asks)
	}
}

func TestPaddlerDeliveryKeepsLinkAndBudgetAcrossRotation(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	ids := setupPaddler(h)
	started := make(chan *fakeAdapter, 1)
	ids.onStart(func() *session.Session {
		// The inbox, rather than Send, wakes a primary after admission.
		p, a := h.addSession("primary-one", "First primary")
		started <- a
		return p
	})
	if _, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "unlinked message", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("unlinked message: %v", err)
	}
	from := h.addr(sender.ID)
	if err := h.svc.SetLink(paddlerTestID, LinkInput{From: from, BudgetPerHour: 2}); err != nil {
		t.Fatal(err)
	}
	entries, err := h.svc.Directory(ctx, sender.ID, "coordinates releases")
	if err != nil || len(entries) != 1 || entries[0].Ref != paddlerTestRef || !entries[0].CanMessage || entries[0].Status != "idle" || entries[0].Address.Name != "Release Manager" {
		t.Fatalf("idle paddler directory entries = %+v, err = %v", entries, err)
	}
	res, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "hello first primary", "")
	if err != nil || res.Ref != paddlerTestRef || res.Status != StatusQueued || h.sessions.Get("primary-one") != nil {
		t.Fatalf("first admission = %+v, err = %v", res, err)
	}
	startMessageInbox(h)
	var firstAdapter *fakeAdapter
	select {
	case firstAdapter = <-started:
	case <-time.After(time.Second):
		t.Fatal("inbox did not wake the primary")
	}
	eventually(t, "first primary to receive its message", func() bool {
		return strings.Contains(strings.Join(firstAdapter.promptTexts(), "\n"), "hello first primary")
	})
	first, err := h.svc.Links("primary-one")
	if err != nil || len(first.Links) != 1 || first.Links[0].To != paddlerTestID || first.Links[0].UsedLastHour != 1 {
		t.Fatalf("first primary's link view = %+v, err = %v", first, err)
	}
	firstAdapter.release()
	waitPaddlerInboxEmpty(h)

	h.closeSession("primary-one")
	p2, a2 := h.addSession("primary-two", "Second primary")
	ids.primary(p2)
	if _, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "hello replacement", res.ThreadID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "replacement primary to receive its message", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "hello replacement")
	})
	a2.release()
	waitPaddlerInboxEmpty(h)
	second, err := h.svc.Links(p2.ID)
	if err != nil || len(second.Links) != 1 || second.Links[0].ID != first.Links[0].ID || second.Links[0].UsedLastHour != 2 {
		t.Fatalf("replacement's link view = %+v, err = %v", second, err)
	}
	if _, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "over the original budget", ""); rejectionCode(err) != ErrBudgetExceeded {
		t.Fatalf("expected the original budget to hold, got %v", err)
	}
}

func TestConcurrentPaddlerAdmissionsShareLinkBudgetAndDedupe(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	setupPaddler(h)
	from := h.addr(sender.ID)
	if err := h.svc.SetLink(paddlerTestID, LinkInput{From: from, BudgetPerHour: 2}); err != nil {
		t.Fatal(err)
	}

	race := func(first, second string) (Result, Result) {
		results := make(chan Result, 2)
		start := make(chan struct{})
		for _, id := range []string{first, second} {
			go func() {
				<-start
				results <- h.svc.Deliver(ctx, "", Envelope{
					ID: id, Kind: KindSend, From: from, To: Address{Host: h.id, Agent: paddlerTestID}, Body: id,
				})
			}()
		}
		close(start)
		return <-results, <-results
	}
	if a, b := race("same", "same"); a.Status != StatusQueued || b.Status != StatusQueued {
		t.Fatalf("duplicate deliveries did not both return queued: %+v, %+v", a, b)
	}
	a, b := race("first", "second")
	if !a.OK() {
		a, b = b, a
	}
	if a.Status != StatusQueued || b.Error != ErrBudgetExceeded {
		t.Fatalf("only one distinct delivery should fit the remaining budget: %+v, %+v", a, b)
	}
	if counts, err := h.db.PaddlerInboxCounts(); err != nil || counts[paddlerTestSlug] != (store.PaddlerInboxSummary{Pending: 2}) {
		t.Fatalf("inbox after concurrent admissions: counts=%+v, err=%v", counts, err)
	}
}

func TestFederatedPaddlerLinkApprovalUsesStableEndpoint(t *testing.T) {
	ctx := context.Background()
	net := newNet()
	from := newTestHost(t, "requester", hostOpts{net: net})
	to := newTestHost(t, "local", hostOpts{net: net})
	t.Cleanup(to.svc.Close)
	t.Cleanup(from.svc.Close)
	sender, _ := from.addSession("sender", "Sender")
	primary, _ := to.addSession("primary", "Primary")
	ids := setupPaddler(to)
	ids.primary(primary)

	if req, err := from.svc.RequestLink(ctx, sender.ID, paddlerTestRef, "coordinate the release"); err != nil || req.Status != StatusPending {
		t.Fatalf("request to remote paddler = %+v, err = %v", req, err)
	}
	eventually(t, "link approval to appear on the primary", func() bool { return len(primary.PendingApprovals()) == 1 })
	if err := primary.RespondPermission(primary.PendingApprovals()[0].ReqID, "allow"); err != nil {
		t.Fatal(err)
	}
	to.svc.Wait()
	view, err := from.svc.Links(sender.ID)
	if err != nil || len(view.Links) != 1 || !view.Links[0].From.Same(Address{Host: to.id, Agent: paddlerTestID}) {
		t.Fatalf("approved reciprocal link = %+v, err = %v", view.Links, err)
	}
	if res, err := from.svc.Send(ctx, sender.ID, paddlerTestRef, "hello over the approved link", ""); err != nil || res.Status != StatusQueued {
		t.Fatalf("send over the approved link = %+v, err = %v", res, err)
	}
	if err := to.svc.DeleteLink(primary.ID, from.addr(sender.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := from.svc.Send(ctx, sender.ID, paddlerTestRef, "revoked link", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("send after deleting the link through the primary: %v", err)
	}
}

func TestPaddlerLinkRequestWithoutPrimary(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	t.Cleanup(h.svc.Close)
	sender, _ := h.addSession("sender", "Sender")
	worker, _ := h.addSession("worker", "Worker")
	ids := setupPaddler(h)

	// A per-thread paddler has thread sessions but no primary.
	ids.thread(worker)
	if req, err := h.svc.RequestLink(ctx, sender.ID, paddlerTestRef, "coordinate"); err != nil || req.Status != StatusPending {
		t.Fatalf("request to a per-thread paddler = %+v, err = %v", req, err)
	}
	eventually(t, "link approval to appear on the thread session", func() bool { return len(worker.PendingApprovals()) == 1 })
	if err := worker.RespondPermission(worker.PendingApprovals()[0].ReqID, "allow"); err != nil {
		t.Fatal(err)
	}
	h.svc.Wait()
	if link, err := h.db.AgentMsgLink(h.id, sender.ID, paddlerTestID); err != nil || link == nil {
		t.Fatalf("link to the paddler endpoint = %+v, err = %v", link, err)
	}
}

func TestPaddlerLinkRequestWithNoOpenSession(t *testing.T) {
	ctx := context.Background()
	type hosts struct {
		from, to *testHost
		sender   string
	}
	setup := func(t *testing.T) hosts {
		net := newNet()
		from := newTestHost(t, "requester", hostOpts{net: net})
		to := newTestHost(t, "local", hostOpts{net: net, clock: from.clock})
		t.Cleanup(func() { to.svc.Close(); from.svc.Close() })
		sender, _ := from.addSession("sender", "Sender")
		setupPaddler(to)
		return hosts{from, to, sender.ID}
	}
	request := func(t *testing.T, h hosts) string {
		t.Helper()
		if req, err := h.from.svc.RequestLink(ctx, h.sender, paddlerTestRef, "coordinate"); err != nil || req.Status != StatusPending {
			t.Fatalf("request = %+v, err = %v", req, err)
		}
		if n := h.from.center.List(); len(n) != 0 {
			t.Fatalf("the requesting host shows the approval: %+v", n)
		}
		cards := h.to.center.List()
		if len(cards) != 1 || !IsLinkRequestNotification(cards[0].ID) || !strings.Contains(cards[0].Message, "coordinate") {
			t.Fatalf("cards on the paddler's host = %+v", cards)
		}
		return cards[0].ID
	}
	linked := func(t *testing.T, h hosts) bool {
		t.Helper()
		link, err := h.to.db.AgentMsgLink(h.from.id, h.sender, paddlerTestID)
		if err != nil {
			t.Fatal(err)
		}
		return link != nil
	}
	settled := func(t *testing.T, h hosts, wantLink bool) {
		t.Helper()
		h.to.svc.Wait()
		if got := linked(t, h); got != wantLink {
			t.Fatalf("linked = %v, want %v", got, wantLink)
		}
		if cards := h.to.center.List(); len(cards) != 0 {
			t.Fatalf("card left up: %+v", cards)
		}
		if out, err := h.from.db.AgentMsgLinkRequests("out"); err != nil || len(out) != 0 {
			t.Fatalf("requester still waiting: %+v, err = %v", out, err)
		}
	}

	t.Run("allow", func(t *testing.T) {
		h := setup(t)
		id := request(t, h)
		if _, err := h.to.svc.HandleLinkCardAction(ctx, id, "allow"); err != nil {
			t.Fatal(err)
		}
		settled(t, h, true)
		if _, err := h.to.svc.HandleLinkCardAction(ctx, id, "deny"); err == nil {
			t.Fatal("a decided request accepted a second decision")
		}
	})
	t.Run("deny", func(t *testing.T) {
		h := setup(t)
		if _, err := h.to.svc.HandleLinkCardAction(ctx, request(t, h), "deny"); err != nil {
			t.Fatal(err)
		}
		settled(t, h, false)
	})
	t.Run("expires", func(t *testing.T) {
		h := setup(t)
		request(t, h)
		h.to.clock.Advance(linkRequestMaxAge + time.Minute)
		h.to.svc.RunDue(ctx, false)
		settled(t, h, false)
	})
	t.Run("archived", func(t *testing.T) {
		h := setup(t)
		request(t, h)
		if err := h.to.svc.RevokePaddlerLinks(paddlerTestSlug); err != nil {
			t.Fatal(err)
		}
		h.to.svc.RunDue(ctx, false)
		if cards := h.to.center.List(); len(cards) != 0 {
			t.Fatalf("card outlived the paddler: %+v", cards)
		}
	})
	t.Run("restart", func(t *testing.T) {
		h := setup(t)
		id := request(t, h)
		h.to.restart(nil)
		setupPaddler(h.to)
		h.to.svc.resumeLinkApprovals()
		h.to.svc.Wait()
		if cards := h.to.center.List(); len(cards) != 1 || cards[0].ID != id {
			t.Fatalf("cards after restart = %+v, want %s", cards, id)
		}
	})
	t.Run("session closes while asking", func(t *testing.T) {
		h := setup(t)
		worker, _ := h.to.addSession("worker", "Worker")
		h.to.svc.paddlers().(*fakePaddlers).thread(worker)
		if _, err := h.from.svc.RequestLink(ctx, h.sender, paddlerTestRef, "coordinate"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "approval on the session", func() bool { return len(worker.PendingApprovals()) == 1 })
		if err := worker.Dispose(ctx); err != nil {
			t.Fatal(err)
		}
		eventually(t, "approval to move to a card", func() bool { return len(h.to.center.List()) == 1 })
		if _, err := h.to.svc.HandleLinkCardAction(ctx, h.to.center.List()[0].ID, "allow"); err != nil {
			t.Fatal(err)
		}
		settled(t, h, true)
	})
}

func TestPausedPaddlerAcceptsUntilResumedAndArchivedRejects(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	primary, adapter := h.addSession("primary", "Primary")
	ids := setupPaddler(h)
	ids.primary(primary)
	h.link(h.addr(sender.ID), primary.ID)
	ids.status("paused")
	entries, err := h.svc.Directory(ctx, sender.ID, "coordinates releases")
	if err != nil || len(entries) != 1 || entries[0].Status != "paused" {
		t.Fatalf("paused paddler directory entries = %+v, err = %v", entries, err)
	}
	runner, _ := startMessageInbox(h)
	res, err := h.svc.Send(ctx, sender.ID, paddlerTestRef, "deliver this after resume", "")
	if err != nil || res.Status != StatusQueued {
		t.Fatalf("paused send = %+v, err = %v", res, err)
	}
	if counts, err := h.db.PaddlerInboxCounts(); err != nil || counts[paddlerTestSlug] != (store.PaddlerInboxSummary{Pending: 1}) || len(adapter.promptTexts()) != 0 {
		t.Fatalf("paused inbox: counts=%+v, prompts=%v, err=%v", counts, adapter.promptTexts(), err)
	}
	ids.status("active")
	runner.Wake()
	eventually(t, "resumed inbox prompt", func() bool {
		return strings.Contains(strings.Join(adapter.promptTexts(), "\n"), "deliver this after resume")
	})
	adapter.release()
	waitPaddlerInboxEmpty(h)
	ids.status("archived")
	// The raw endpoint bypasses directory resolution; the receiver must
	// still reject it, even if a stale caller knows the former endpoint ID.
	if _, err := h.svc.Send(ctx, sender.ID, "local~"+paddlerTestID, "not registered", ""); rejectionCode(err) != ErrRecipientGone {
		t.Fatalf("archived send: %v", err)
	}
	if _, err := h.svc.Send(ctx, sender.ID, "local~paddler:unknown", "never registered", ""); rejectionCode(err) != ErrRecipientGone {
		t.Fatalf("unknown paddler send: %v", err)
	}
}

func TestPaddlerInboxReplaysInterruptedTurnAndDedupeSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "paddler.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := newTestHost(t, "local", hostOpts{db: db})
	ids := setupPaddler(h)
	first, firstAdapter := h.addSession("first-primary", "First primary")
	ids.primary(first)
	from := Address{Host: h.id, Agent: "sender"}
	h.link(from, paddlerTestID)
	env := Envelope{ID: "persisted", Kind: KindSend, From: from, To: Address{Host: h.id, Agent: paddlerTestID}, Body: "after restart"}
	if ack := h.svc.Deliver(ctx, "", env); ack.Status != StatusQueued {
		t.Fatalf("initial acknowledgement: %+v", ack)
	}
	_, stop := startMessageInbox(h)
	eventually(t, "first delivery before daemon interruption", func() bool {
		return strings.Contains(strings.Join(firstAdapter.promptTexts(), "\n"), "after restart")
	})
	stop()
	eventually(t, "old prompt to stop", first.IdleForRotation)
	h.closeSession(first.ID)
	h.svc.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	h = newTestHost(t, "local", hostOpts{db: reopened})
	ids = setupPaddler(h)
	primary, adapter := h.addSession("new-primary", "New primary")
	ids.primary(primary)
	if ack := h.svc.Deliver(ctx, "", env); ack.Status != StatusQueued {
		t.Fatalf("repeat acknowledgement after restart: %+v", ack)
	}
	startMessageInbox(h)
	eventually(t, "persisted envelope to reach the restored paddler", func() bool {
		return strings.Contains(strings.Join(adapter.promptTexts(), "\n"), "after restart")
	})
	adapter.release()
	waitPaddlerInboxEmpty(h)
	if prompts := adapter.promptTexts(); len(prompts) != 1 {
		t.Fatalf("duplicate replayed prompt: %v", prompts)
	}
}

// A deferred restart shuts the daemon down the moment a session goes idle,
// before the inbox worker has seen the prompt finish. The finished turn must
// still be recorded, or startup recovery presents the message a second time.
func TestPaddlerInboxRecordsTurnThatEndsAsShutdownBegins(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	ids := setupPaddler(h)
	primary, adapter := h.addSession("primary", "Primary")
	ids.primary(primary)
	from := Address{Host: h.id, Agent: "sender"}
	h.link(from, paddlerTestID)
	env := Envelope{ID: "once", Kind: KindSend, From: from, To: Address{Host: h.id, Agent: paddlerTestID}, Body: "deliver once"}
	if ack := h.svc.Deliver(ctx, "", env); ack.Status != StatusQueued {
		t.Fatalf("acknowledgement: %+v", ack)
	}
	runner := inbox.New(inbox.Options{Store: h.db, Consume: h.svc.ConsumePaddlerMessage})
	h.svc.SetInboxWake(runner.Wake)
	runCtx, shutdown := context.WithCancel(ctx)
	defer primary.OnTurnEnd(func(session.TurnEnd) { shutdown() })()
	if err := runner.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "message to reach the paddler", func() bool {
		return strings.Contains(strings.Join(adapter.promptTexts(), "\n"), "deliver once")
	})
	adapter.release()
	<-runCtx.Done()
	runner.Wait()
	if n, err := h.db.RecoverPaddlerInbox(ctx); err != nil || n != 0 {
		t.Fatalf("claims left for startup recovery = %d (err %v), want 0", n, err)
	}
	if counts, err := h.db.PaddlerInboxCounts(); err != nil || counts[paddlerTestSlug] != (store.PaddlerInboxSummary{}) {
		t.Fatalf("pending after shutdown = %+v (err %v), want none", counts[paddlerTestSlug], err)
	}
}

func TestPaddlerRequestsAndObligationsSurvivePrimaryClose(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	p1, _ := h.addSession("primary-one", "First primary")
	answerer, answererAdapter := h.addSession("answerer", "Answerer")
	asker, askerAdapter := h.addSession("asker", "Asker")
	ids := setupPaddler(h)
	ids.primary(p1)
	h.link(Address{Host: h.id, Agent: paddlerTestID}, answerer.ID)
	h.link(h.addr(asker.ID), p1.ID)

	outgoing, err := h.svc.Ask(ctx, p1.ID, "@session:local/answerer", "question from the paddler", 10)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "peer to see the stable sender address", func() bool {
		p := strings.Join(answererAdapter.promptTexts(), "\n")
		return strings.Contains(p, `from="`+paddlerTestRef+`"`) && strings.Contains(p, `from-address="local~`+paddlerTestID+`"`)
	})
	incoming, err := h.svc.Ask(ctx, asker.ID, paddlerTestRef, "question for the paddler", 10)
	if err != nil {
		t.Fatal(err)
	}
	h.closeSession(p1.ID)
	p2, a2 := h.addSession("primary-two", "Second primary")
	ids.primary(p2)
	if waiting, asks := h.svc.SummaryState(p2.ID); len(waiting) != 1 || waiting[0].RequestID != outgoing.RequestID || asks != 0 {
		t.Fatalf("replacement before executing queued ask: waitingOn = %+v, openAsks = %d", waiting, asks)
	}
	startMessageInbox(h)
	eventually(t, "queued ask to reach the replacement", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "question for the paddler")
	})
	if ob, err := h.db.AgentMsgObligation(incoming.RequestID); err != nil || ob == nil || ob.Status != "open" || ob.ArmedPrompt == "" {
		t.Fatalf("replacement turn did not arm the queued ask: %+v, err = %v", ob, err)
	}
	if res, err := h.svc.Send(ctx, p2.ID, "@session:local/asker", "answer from the replacement", ""); err != nil || res.RequestID != incoming.RequestID {
		t.Fatalf("replacement replying to old ask = %+v, err = %v", res, err)
	}
	eventually(t, "asker to receive a reply from the replacement", func() bool {
		return strings.Contains(strings.Join(askerAdapter.promptTexts(), "\n"), "answer from the replacement")
	})
	if res, err := h.svc.Send(ctx, answerer.ID, paddlerTestRef, "answer for the replacement", ""); err != nil || res.RequestID != outgoing.RequestID || res.Status != StatusQueued {
		t.Fatalf("answer to old primary's ask = %+v, err = %v", res, err)
	}
	if waiting, _ := h.svc.SummaryState(p2.ID); len(waiting) != 0 {
		t.Fatalf("reply must close the request at admission, before its turn: %+v", waiting)
	}
	if prompts := p2.QueuedPrompts(); len(prompts) != 0 {
		t.Fatalf("next inbox message queued in the session before the current turn ended: %+v", prompts)
	}
	a2.release()
	eventually(t, "replacement to receive a reply to the old primary's ask", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "answer for the replacement")
	})
	a2.release()
	waitPaddlerInboxEmpty(h)
	if waiting, asks := h.svc.SummaryState(p2.ID); len(waiting) != 0 || asks != 0 {
		t.Fatalf("replacement after the replies: waitingOn = %+v, openAsks = %d", waiting, asks)
	}
}

func TestRevokePaddlerLinksAndRequests(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	primary, _ := h.addSession("primary", "Primary")
	peer, _ := h.addSession("peer", "Peer")
	ids := setupPaddler(h)
	ids.primary(primary)
	h.link(h.addr(peer.ID), primary.ID)
	h.link(Address{Host: h.id, Agent: paddlerTestID}, peer.ID)
	// A different host can register the same slug without sharing the link.
	remote := Address{Host: "other-host", Agent: paddlerTestID}
	h.link(remote, peer.ID)
	if _, err := h.svc.Ask(ctx, primary.ID, "@session:local/peer", "question before revocation", 10); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.RevokePaddlerLinks(paddlerTestSlug); err != nil {
		t.Fatal(err)
	}
	if view, err := h.svc.Links(primary.ID); err != nil || len(view.Links) != 0 {
		t.Fatalf("paddler inbound links after revoke = %+v, err = %v", view.Links, err)
	}
	if view, err := h.svc.Links(peer.ID); err != nil || len(view.Links) != 1 || !view.Links[0].From.Same(remote) {
		t.Fatalf("peer's links after revoke = %+v, err = %v", view.Links, err)
	}
	if waiting, _ := h.svc.SummaryState(primary.ID); len(waiting) != 0 {
		t.Fatalf("paddler still waiting on revoked asks: %+v", waiting)
	}
	if _, asks := h.svc.SummaryState(peer.ID); asks != 0 {
		t.Fatalf("peer still owes an answer to a revoked ask: %d", asks)
	}
}

func TestRailSessionLinksDoNotInheritPaddlerGrants(t *testing.T) {
	h := newTestHost(t, "local", hostOpts{})
	peer, _ := h.addSession("peer", "Peer")
	primary, _ := h.addSession("primary", "Primary")
	ids := setupPaddler(h)
	ids.primary(primary)

	from := h.addr(peer.ID)
	paddler := Address{Host: from.Host, Agent: paddlerTestID}
	if err := h.svc.SetLink(paddlerTestID, LinkInput{From: from}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.SetLink(peer.ID, LinkInput{From: paddler}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{peer.ID, primary.ID} {
		if links := h.svc.LinkedFrom(id); len(links) != 0 {
			t.Fatalf("paddler grant leaked into rail session %s: %+v", id, links)
		}
	}

	// A direct grant may coexist with an identically sourced paddler grant.
	if _, err := h.db.UpsertAgentMsgLink(store.AgentMsgLink{
		ID: "direct", FromHost: from.Host, FromAgent: from.Agent, ToSession: primary.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.refreshSummary(); err != nil {
		t.Fatal(err)
	}
	if links := h.svc.LinkedFrom(primary.ID); len(links) != 1 || !links[0].From.Same(from) {
		t.Fatalf("expected only the direct grant on the rail, got %+v", links)
	}
	if err := h.svc.DeleteSessionLink(primary.ID, from); err != nil {
		t.Fatal(err)
	}
	if links := h.svc.LinkedFrom(primary.ID); len(links) != 0 {
		t.Fatalf("direct grant remained on the rail: %+v", links)
	}
	view, err := h.svc.Links(primary.ID)
	if err != nil || len(view.Links) != 1 || view.Links[0].To != paddlerTestID || !view.Links[0].From.Same(from) {
		t.Fatalf("session unlink affected the paddler grant: %+v, %v", view, err)
	}
}

func TestPaddlerMentionLinksWithoutStartingPrimary(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	peer, adapter := h.addSession("peer", "Peer")
	ids := setupPaddler(h)
	const prompt = "Contact @paddler:local/release-manager."
	if _, err := peer.EnqueuePrompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: prompt}}); err != nil {
		t.Fatal(err)
	}
	from := h.addr(peer.ID)
	eventually(t, "paddler mention note and both directions of the link", func() bool {
		blocks := adapter.promptTexts()
		in, _ := h.svc.Links(paddlerTestID)
		out, _ := h.svc.Links(peer.ID)
		return slices.ContainsFunc(blocks, func(text string) bool {
			return strings.Contains(text, "not shown to the user") && strings.Contains(text, "`@paddler:<host>/<slug>`")
		}) && len(in.Links) == 1 && in.Links[0].Source == SourceMention && in.Links[0].From.Same(from) &&
			len(out.Links) == 1 && out.Links[0].From.Agent == paddlerTestID
	})
	if id := ids.ListPaddlers()[0].PrimarySession; id != "" {
		t.Fatalf("mention unexpectedly started primary %s", id)
	}
	history, err := peer.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range history {
		if e.Event.Kind == "user_message" && strings.Contains(string(e.Event.Payload), "tandem-messages") {
			t.Fatalf("agent-only mention note leaked: %s", e.Event.Payload)
		}
	}
}
