package messaging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
)

const (
	identityTestSlug = "release-manager"
	identityTestID   = "identity:release-manager"
	identityTestRef  = "@identity:local/release-manager"
)

type fakeIdentities struct {
	mu       sync.Mutex
	sessions *testSessions
	endpoint IdentityEndpoint
	start    func() *session.Session // invoked when WakePrimary finds no live primary
}

func setupIdentity(h *testHost) *fakeIdentities {
	ids := &fakeIdentities{sessions: h.sessions, endpoint: IdentityEndpoint{
		Slug: identityTestSlug, Name: "Release Manager", Card: "Coordinates releases", Status: "active",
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
}

func (f *fakeIdentities) onStart(start func() *session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start = start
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
	starts := 0
	var firstAdapter *fakeAdapter
	ids.onStart(func() *session.Session {
		starts++
		p, a := h.addSession("primary-one", "First primary")
		firstAdapter = a
		return p
	})
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "unlinked message", ""); rejectionCode(err) != ErrNoLink || starts != 0 {
		t.Fatalf("unlinked message: starts = %d, err = %v", starts, err)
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
	if err != nil || res.Ref != identityTestRef || starts != 1 {
		t.Fatalf("first delivery = %+v, starts = %d, err = %v", res, starts, err)
	}
	eventually(t, "first primary to receive its message", func() bool {
		return strings.Contains(strings.Join(firstAdapter.promptTexts(), "\n"), "hello first primary")
	})
	first, err := h.svc.Links("primary-one")
	if err != nil || len(first.Links) != 1 || first.Links[0].To != identityTestID || first.Links[0].UsedLastHour != 1 {
		t.Fatalf("first primary's link view = %+v, err = %v", first, err)
	}

	h.closeSession("primary-one")
	p2, a2 := h.addSession("primary-two", "Second primary")
	ids.primary(p2)
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "hello replacement", res.ThreadID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "replacement primary to receive its message", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "hello replacement")
	})
	second, err := h.svc.Links(p2.ID)
	if err != nil || len(second.Links) != 1 || second.Links[0].ID != first.Links[0].ID || second.Links[0].UsedLastHour != 2 {
		t.Fatalf("replacement's link view = %+v, err = %v", second, err)
	}
	if _, err := h.svc.Send(ctx, sender.ID, identityTestRef, "over the original budget", ""); rejectionCode(err) != ErrBudgetExceeded {
		t.Fatalf("expected the original budget to hold, got %v", err)
	}
}

type observedIdentityWakes struct {
	*fakeIdentities
	waking chan struct{}
}

func (f observedIdentityWakes) WakePrimary(ctx context.Context, slug string) (*session.Session, error) {
	f.waking <- struct{}{}
	return f.fakeIdentities.WakePrimary(ctx, slug)
}

func TestConcurrentIdentityDeliveriesRespectLinkBudgetDuringWake(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	primary, _ := h.addSession("primary", "Primary")
	ids := setupIdentity(h)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	starts := 0
	ids.onStart(func() *session.Session {
		starts++
		<-release
		return primary
	})
	waking := make(chan struct{}, 2)
	h.svc.SetIdentities(observedIdentityWakes{fakeIdentities: ids, waking: waking})
	from := h.addr(sender.ID)
	if err := h.svc.SetLink(identityTestID, LinkInput{From: from, BudgetPerHour: 1}); err != nil {
		t.Fatal(err)
	}

	results := make(chan Result, 2)
	var deliveries sync.WaitGroup
	defer func() {
		unblock()
		deliveries.Wait()
	}()
	for _, id := range []string{"first", "second"} {
		deliveries.Add(1)
		go func() {
			defer deliveries.Done()
			results <- h.svc.Deliver(ctx, "", Envelope{
				ID: id, Kind: KindSend, From: from, To: Address{Host: h.id, Agent: identityTestID}, Body: id,
			})
		}()
		select {
		case <-waking:
		case <-time.After(time.Second):
			t.Fatal("concurrent message was prevented from joining the wake")
		}
	}
	unblock()
	r1, r2 := <-results, <-results
	if !r1.OK() {
		r1, r2 = r2, r1
	}
	if !r1.OK() || r2.Error != ErrBudgetExceeded || starts != 1 {
		t.Fatalf("expected one accepted delivery during one wake: got %+v, %+v, starts=%d", r1, r2, starts)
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
	if _, err := from.svc.Send(ctx, sender.ID, identityTestRef, "hello over the approved link", ""); err != nil {
		t.Fatal(err)
	}
	if err := to.svc.DeleteLink(primary.ID, from.addr(sender.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := from.svc.Send(ctx, sender.ID, identityTestRef, "revoked link", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("send after deleting the link through the primary: %v", err)
	}
}

func TestPausedAndUnknownIdentityRejectDelivery(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	sender, _ := h.addSession("sender", "Sender")
	primary, _ := h.addSession("primary", "Primary")
	ids := setupIdentity(h)
	ids.primary(primary)
	h.link(h.addr(sender.ID), primary.ID)
	ids.status("paused")
	entries, err := h.svc.Directory(ctx, sender.ID, "coordinates releases")
	if err != nil || len(entries) != 1 || entries[0].Status != "paused" {
		t.Fatalf("paused identity directory entries = %+v, err = %v", entries, err)
	}
	_, err = h.svc.Send(ctx, sender.ID, identityTestRef, "do not deliver this", "")
	var rejected *Rejection
	if !errors.As(err, &rejected) || rejected.Code != ErrRecipientUnavailable || rejected.Message != "identity is paused" {
		t.Fatalf("paused send: %v", err)
	}
	ids.status("archived")
	// The raw endpoint bypasses directory resolution; the receiver must
	// still reject it, even if a stale caller knows the former endpoint ID.
	if _, err := h.svc.Send(ctx, sender.ID, "local~"+identityTestID, "not registered", ""); rejectionCode(err) != ErrRecipientGone {
		t.Fatalf("archived send: %v", err)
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
	if waiting, asks := h.svc.SummaryState(p2.ID); len(waiting) != 1 || waiting[0].RequestID != outgoing.RequestID || asks != 1 {
		t.Fatalf("replacement waitingOn = %+v, openAsks = %d", waiting, asks)
	}
	if res, err := h.svc.Send(ctx, p2.ID, "@session:local/asker", "answer from the replacement", ""); err != nil || res.RequestID != incoming.RequestID {
		t.Fatalf("replacement replying to old ask = %+v, err = %v", res, err)
	}
	eventually(t, "asker to receive a reply from the replacement", func() bool {
		return strings.Contains(strings.Join(askerAdapter.promptTexts(), "\n"), "answer from the replacement")
	})
	if res, err := h.svc.Send(ctx, answerer.ID, identityTestRef, "answer for the replacement", ""); err != nil || res.RequestID != outgoing.RequestID {
		t.Fatalf("answer to old primary's ask = %+v, err = %v", res, err)
	}
	eventually(t, "replacement to receive a reply to the old primary's ask", func() bool {
		return strings.Contains(strings.Join(a2.promptTexts(), "\n"), "answer for the replacement")
	})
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
