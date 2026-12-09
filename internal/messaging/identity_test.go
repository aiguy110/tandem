package messaging

import (
	"context"
	"errors"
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
	identityTestSlug = "release-manager"
	identityTestID   = "identity:release-manager"
	identityTestRef  = "@identity:local/release-manager"
)

type fakeIdentities struct {
	mu       sync.Mutex
	host     *testHost
	sessions *testSessions
	endpoint IdentityEndpoint
	start    func() *session.Session // invoked when WakePrimary finds no live primary
}

func setupIdentity(h *testHost) *fakeIdentities {
	h.t.Helper()
	row, err := h.db.Identity(identityTestSlug)
	if err != nil {
		h.t.Fatal(err)
	}
	if row == nil {
		row = &store.Identity{Slug: identityTestSlug, Home: "/work/identity", Status: "active"}
		if err := h.db.UpsertIdentity(*row); err != nil {
			h.t.Fatal(err)
		}
	}
	ids := &fakeIdentities{host: h, sessions: h.sessions, endpoint: IdentityEndpoint{
		Slug: row.Slug, Name: "Release Manager", Card: "Coordinates releases", Status: row.Status,
	}}
	h.svc.SetIdentities(ids)
	return ids
}

func (f *fakeIdentities) IdentityOfPrimary(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.endpoint.Slug, id == f.endpoint.PrimarySession && f.endpoint.Status != "archived" && f.sessions.Get(id) != nil
}

func (f *fakeIdentities) WakePrimary(_ context.Context, slug string) (*session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slug != f.endpoint.Slug || f.endpoint.Status == "archived" {
		return nil, ErrIdentityUnknown
	}
	if f.endpoint.Status == "paused" {
		return nil, ErrIdentityPaused
	}
	if p := f.sessions.Get(f.endpoint.PrimarySession); p != nil {
		return p, nil
	}
	if f.start == nil {
		return nil, errors.New("unexpected identity start")
	}
	p := f.start()
	f.endpoint.PrimarySession = p.ID
	return p, nil
}

func (f *fakeIdentities) ListIdentities() []IdentityEndpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.endpoint.Status == "archived" {
		return nil
	}
	return []IdentityEndpoint{f.endpoint}
}

func (f *fakeIdentities) primary(sess *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endpoint.PrimarySession = sess.ID
}

func (f *fakeIdentities) status(status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endpoint.Status = status
	if err := f.host.db.SetIdentityStatus(f.endpoint.Slug, status); err != nil {
		f.host.t.Fatal(err)
	}
}

func (f *fakeIdentities) onStart(start func() *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start = start
}

func startMessageInbox(h *testHost) (*inbox.Service, func()) {
	h.t.Helper()
	runner := inbox.New(inbox.Options{Store: h.db, Consume: h.svc.ConsumeIdentityMessage})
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

func waitIdentityInboxEmpty(h *testHost) {
	h.t.Helper()
	eventually(h.t, "identity inbox to finish all turns", func() bool {
		counts, err := h.db.IdentityInboxCounts()
		return err == nil && counts[identityTestSlug].Pending == 0 && counts[identityTestSlug].Failed == 0
	})
}

func TestIdentityReference(t *testing.T) {
	a := Address{Host: "node-id", Agent: identityTestID, Name: "DifferentDisplayName"}
	ref := refFor(hostNameTable{a.Host: "renamed-host"}, a)
	if want := "@identity:renamed-host/release-manager"; ref != want {
		t.Fatalf("ref = %q, want %q", ref, want)
	}
	kind, host, slug, ok := parseRef(" @IDENTITY:renamed-host/release-manager ")
	if !ok || kind != refIdentity || host != "renamed-host" || slug != identityTestSlug {
		t.Fatalf("parseRef = (%v, %q, %q, %v)", kind, host, slug, ok)
	}
}

func TestIdentityDeliveryKeepsLinkAndBudgetAcrossRotation(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	ids := setupIdentity(h)
	started := make(chan *fakeAdapter, 1)
	ids.onStart(func() *session.Session {
		// The inbox, rather than Send, wakes a primary after admission.
		p, a := h.addSession("primary-one", "First primary")
		started <- a
		return p
	})
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "unlinked message", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("unlinked message: %v", err)
	}
	from := h.addr(sender.ID)
	if err := h.svc.SetLink(identityTestID, LinkInput{From: from, BudgetPerHour: 2}); err != nil {
		t.Fatal(err)
	}
	entries, err := h.svc.Directory(ctx, sender.ID, "coordinates releases")
	if err != nil || len(entries) != 1 || entries[0].Ref != identityTestRef || !entries[0].CanMessage || entries[0].Status != "idle" || entries[0].Address.Name != "Release Manager" {
		t.Fatalf("idle identity directory entries = %+v, err = %v", entries, err)
	}
	res, err := h.svc.Send(ctx, sender.ID, identityTestRef, "hello first primary", "")
	if err != nil || res.Ref != identityTestRef || res.Status != StatusQueued || h.sessions.Get("primary-one") != nil {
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
	if err != nil || len(first.Links) != 1 || first.Links[0].To != identityTestID || first.Links[0].UsedLastHour != 1 {
		t.Fatalf("first primary's link view = %+v, err = %v", first, err)
	}
	firstAdapter.release()
	waitIdentityInboxEmpty(h)

	h.closeSession("primary-one")
	p2, a2 := h.addSession("primary-two", "Second primary")
	ids.primary(p2)
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "hello replacement", res.ThreadID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "replacement primary to receive its message", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "hello replacement")
	})
	a2.release()
	waitIdentityInboxEmpty(h)
	second, err := h.svc.Links(p2.ID)
	if err != nil || len(second.Links) != 1 || second.Links[0].ID != first.Links[0].ID || second.Links[0].UsedLastHour != 2 {
		t.Fatalf("replacement's link view = %+v, err = %v", second, err)
	}
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "over the original budget", ""); rejectionCode(err) != ErrBudgetExceeded {
		t.Fatalf("expected the original budget to hold, got %v", err)
	}
}

func TestConcurrentIdentityAdmissionsShareLinkBudgetAndDedupe(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	setupIdentity(h)
	from := h.addr(sender.ID)
	if err := h.svc.SetLink(identityTestID, LinkInput{From: from, BudgetPerHour: 2}); err != nil {
		t.Fatal(err)
	}

	race := func(first, second string) (Result, Result) {
		results := make(chan Result, 2)
		start := make(chan struct{})
		for _, id := range []string{first, second} {
			go func() {
				<-start
				results <- h.svc.Deliver(ctx, "", Envelope{
					ID: id, Kind: KindSend, From: from, To: Address{Host: h.id, Agent: identityTestID}, Body: id,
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
	if counts, err := h.db.IdentityInboxCounts(); err != nil || counts[identityTestSlug] != (store.IdentityInboxSummary{Pending: 2}) {
		t.Fatalf("inbox after concurrent admissions: counts=%+v, err=%v", counts, err)
	}
}

func TestFederatedIdentityLinkApprovalUsesStableEndpoint(t *testing.T) {
	ctx := context.Background()
	net := newNet()
	from := newTestHost(t, "requester", hostOpts{net: net})
	to := newTestHost(t, "local", hostOpts{net: net})
	t.Cleanup(to.svc.Close)
	t.Cleanup(from.svc.Close)
	sender, _ := from.addSession("sender", "Sender")
	primary, _ := to.addSession("primary", "Primary")
	ids := setupIdentity(to)
	ids.primary(primary)

	if req, err := from.svc.RequestLink(ctx, sender.ID, identityTestRef, "coordinate the release"); err != nil || req.Status != StatusPending {
		t.Fatalf("request to remote identity = %+v, err = %v", req, err)
	}
	eventually(t, "link approval to appear on the primary", func() bool { return len(primary.PendingApprovals()) == 1 })
	if err := primary.RespondPermission(primary.PendingApprovals()[0].ReqID, "allow"); err != nil {
		t.Fatal(err)
	}
	to.svc.Wait()
	view, err := from.svc.Links(sender.ID)
	if err != nil || len(view.Links) != 1 || !view.Links[0].From.Same(Address{Host: to.id, Agent: identityTestID}) {
		t.Fatalf("approved reciprocal link = %+v, err = %v", view.Links, err)
	}
	if res, err := from.svc.Send(ctx, sender.ID, identityTestRef, "hello over the approved link", ""); err != nil || res.Status != StatusQueued {
		t.Fatalf("send over the approved link = %+v, err = %v", res, err)
	}
	if err := to.svc.DeleteLink(primary.ID, from.addr(sender.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := from.svc.Send(ctx, sender.ID, identityTestRef, "revoked link", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("send after deleting the link through the primary: %v", err)
	}
}

func TestPausedIdentityAcceptsUntilResumedAndArchivedRejects(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	primary, adapter := h.addSession("primary", "Primary")
	ids := setupIdentity(h)
	ids.primary(primary)
	h.link(h.addr(sender.ID), primary.ID)
	ids.status("paused")
	entries, err := h.svc.Directory(ctx, sender.ID, "coordinates releases")
	if err != nil || len(entries) != 1 || entries[0].Status != "paused" {
		t.Fatalf("paused identity directory entries = %+v, err = %v", entries, err)
	}
	runner, _ := startMessageInbox(h)
	res, err := h.svc.Send(ctx, sender.ID, identityTestRef, "deliver this after resume", "")
	if err != nil || res.Status != StatusQueued {
		t.Fatalf("paused send = %+v, err = %v", res, err)
	}
	if counts, err := h.db.IdentityInboxCounts(); err != nil || counts[identityTestSlug] != (store.IdentityInboxSummary{Pending: 1}) || len(adapter.promptTexts()) != 0 {
		t.Fatalf("paused inbox: counts=%+v, prompts=%v, err=%v", counts, adapter.promptTexts(), err)
	}
	ids.status("active")
	runner.Wake()
	eventually(t, "resumed inbox prompt", func() bool {
		return strings.Contains(strings.Join(adapter.promptTexts(), "\n"), "deliver this after resume")
	})
	adapter.release()
	waitIdentityInboxEmpty(h)
	ids.status("archived")
	// The raw endpoint bypasses directory resolution; the receiver must
	// still reject it, even if a stale caller knows the former endpoint ID.
	if _, err := h.svc.Send(ctx, sender.ID, "local~"+identityTestID, "not registered", ""); rejectionCode(err) != ErrRecipientGone {
		t.Fatalf("archived send: %v", err)
	}
	if _, err := h.svc.Send(ctx, sender.ID, "local~identity:unknown", "never registered", ""); rejectionCode(err) != ErrRecipientGone {
		t.Fatalf("unknown identity send: %v", err)
	}
}

func TestIdentityInboxReplaysInterruptedTurnAndDedupeSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "identity.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := newTestHost(t, "local", hostOpts{db: db})
	ids := setupIdentity(h)
	first, firstAdapter := h.addSession("first-primary", "First primary")
	ids.primary(first)
	from := Address{Host: h.id, Agent: "sender"}
	h.link(from, identityTestID)
	env := Envelope{ID: "persisted", Kind: KindSend, From: from, To: Address{Host: h.id, Agent: identityTestID}, Body: "after restart"}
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
	ids = setupIdentity(h)
	primary, adapter := h.addSession("new-primary", "New primary")
	ids.primary(primary)
	if ack := h.svc.Deliver(ctx, "", env); ack.Status != StatusQueued {
		t.Fatalf("repeat acknowledgement after restart: %+v", ack)
	}
	startMessageInbox(h)
	eventually(t, "persisted envelope to reach the restored identity", func() bool {
		return strings.Contains(strings.Join(adapter.promptTexts(), "\n"), "after restart")
	})
	adapter.release()
	waitIdentityInboxEmpty(h)
	if prompts := adapter.promptTexts(); len(prompts) != 1 {
		t.Fatalf("duplicate replayed prompt: %v", prompts)
	}
}

func TestIdentityRequestsAndObligationsSurvivePrimaryClose(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	p1, _ := h.addSession("primary-one", "First primary")
	answerer, answererAdapter := h.addSession("answerer", "Answerer")
	asker, askerAdapter := h.addSession("asker", "Asker")
	ids := setupIdentity(h)
	ids.primary(p1)
	h.link(Address{Host: h.id, Agent: identityTestID}, answerer.ID)
	h.link(h.addr(asker.ID), p1.ID)

	outgoing, err := h.svc.Ask(ctx, p1.ID, "@session:local/answerer", "question from the identity", 10)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "peer to see the stable sender address", func() bool {
		p := strings.Join(answererAdapter.promptTexts(), "\n")
		return strings.Contains(p, `from="`+identityTestRef+`"`) && strings.Contains(p, `from-address="local~`+identityTestID+`"`)
	})
	incoming, err := h.svc.Ask(ctx, asker.ID, identityTestRef, "question for the identity", 10)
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
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "question for the identity")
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
	if res, err := h.svc.Send(ctx, answerer.ID, identityTestRef, "answer for the replacement", ""); err != nil || res.RequestID != outgoing.RequestID || res.Status != StatusQueued {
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
	waitIdentityInboxEmpty(h)
	if waiting, asks := h.svc.SummaryState(p2.ID); len(waiting) != 0 || asks != 0 {
		t.Fatalf("replacement after the replies: waitingOn = %+v, openAsks = %d", waiting, asks)
	}
}

func TestRevokeIdentityLinksAndRequests(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	primary, _ := h.addSession("primary", "Primary")
	peer, _ := h.addSession("peer", "Peer")
	ids := setupIdentity(h)
	ids.primary(primary)
	h.link(h.addr(peer.ID), primary.ID)
	h.link(Address{Host: h.id, Agent: identityTestID}, peer.ID)
	// A different host can register the same slug without sharing the link.
	remote := Address{Host: "other-host", Agent: identityTestID}
	h.link(remote, peer.ID)
	if _, err := h.svc.Ask(ctx, primary.ID, "@session:local/peer", "question before revocation", 10); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.RevokeIdentityLinks(identityTestSlug); err != nil {
		t.Fatal(err)
	}
	if view, err := h.svc.Links(primary.ID); err != nil || len(view.Links) != 0 {
		t.Fatalf("identity inbound links after revoke = %+v, err = %v", view.Links, err)
	}
	if view, err := h.svc.Links(peer.ID); err != nil || len(view.Links) != 1 || !view.Links[0].From.Same(remote) {
		t.Fatalf("peer's links after revoke = %+v, err = %v", view.Links, err)
	}
	if waiting, _ := h.svc.SummaryState(primary.ID); len(waiting) != 0 {
		t.Fatalf("identity still waiting on revoked asks: %+v", waiting)
	}
	if _, asks := h.svc.SummaryState(peer.ID); asks != 0 {
		t.Fatalf("peer still owes an answer to a revoked ask: %d", asks)
	}
}

func TestIdentityMentionLinksWithoutStartingPrimary(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	peer, adapter := h.addSession("peer", "Peer")
	ids := setupIdentity(h)
	const prompt = "Contact @identity:local/release-manager."
	if _, err := peer.EnqueuePrompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: prompt}}); err != nil {
		t.Fatal(err)
	}
	from := h.addr(peer.ID)
	eventually(t, "identity mention note and both directions of the link", func() bool {
		blocks := adapter.promptTexts()
		in, _ := h.svc.Links(identityTestID)
		out, _ := h.svc.Links(peer.ID)
		return slices.ContainsFunc(blocks, func(text string) bool {
			return strings.Contains(text, "not shown to the user") && strings.Contains(text, "`@identity:<host>/<slug>`")
		}) && len(in.Links) == 1 && in.Links[0].Source == SourceMention && in.Links[0].From.Same(from) &&
			len(out.Links) == 1 && out.Links[0].From.Agent == identityTestID
	})
	if id := ids.ListIdentities()[0].PrimarySession; id != "" {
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
