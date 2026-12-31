package invites

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

func TestInviteLinksTwoUnfederatedHosts(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	agA, agB := a.agent("a"), b.agent("b")
	ctx := context.Background()
	text, info := a.create("a", Scope{BudgetIn: ptr(5), BudgetOut: ptr(7), Lifetime: time.Hour})
	if info.State != store.PeerLinkIssued || info.Peer != nil {
		t.Fatalf("new invite = %+v", info)
	}

	// Checking uses nothing up.
	for range 2 {
		p, err := b.inv.Check(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		if p.Peer.Host != "hosta" || p.Peer.Agent != "a" || p.PeerHostName != "HOSTA" || p.PeerEndpoint != "epa" || p.BudgetIn != 7 || p.BudgetOut != 5 ||
			p.ExpiresAt != b.clock.Now().Add(time.Hour).UnixMilli() || !p.ActsForOwner {
			t.Fatalf("preview = %+v", p)
		}
	}
	if s := a.link(info.ID).State; s != store.PeerLinkIssued {
		t.Fatalf("state after checks = %s", s)
	}

	onB := b.redeem(text, "b", Scope{})
	if onB.Role != store.PeerLinkImporter || onB.State != store.PeerLinkActive || onB.Peer.Ref != "@session:HOSTA/a" {
		t.Fatalf("redeemed = %+v peer %+v", onB, onB.Peer)
	}
	if string(a.link(info.ID).Verifier) == "" || strings.Contains(text, string(a.link(info.ID).Verifier)) {
		t.Fatal("issuer must keep a verifier, not the secret")
	}

	// Both ways, then an ask and its reply.
	if res, err := b.send("b", onB.Peer.Ref, "hello from b", false); err != nil || res.Status == messaging.StatusPending {
		t.Fatalf("send b->a: %+v %v", res, err)
	}
	eventually(t, "b's message at a", func() bool { return strings.Contains(agA.all(), "hello from b") })
	if !strings.Contains(agA.all(), `from="@session:HOSTB/b"`) {
		t.Fatalf("a sees %s", agA.all())
	}
	res, err := a.send("a", "@session:HOSTB/b", "what is up?", true)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's ask at b", func() bool { return strings.Contains(agB.all(), "what is up?") })
	if _, err := b.msg.Reply(ctx, "b", res.RequestID, "all well"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b's reply at a", func() bool { return strings.Contains(agA.all(), "all well") })
	if r, err := a.db.OpenAgentMsgRequests(); err != nil || len(r) != 0 {
		t.Fatalf("open asks after the reply = %+v, %v", r, err)
	}
}

func TestInviteWorksOnce(t *testing.T) {
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	a.agent("a")
	b.agent("b")
	b.agent("b2")
	c.agent("c")
	text, _ := a.create("a", Scope{})
	first := b.redeem(text, "b", Scope{})
	for _, try := range []struct {
		h     *host
		agent string
	}{{c, "c"}, {b, "b2"}} {
		_, err := try.h.inv.Redeem(context.Background(), text, try.agent, "", Scope{})
		if err == nil || !strings.Contains(err.Error(), "already used") {
			t.Fatalf("second redemption by %s/%s: %v", try.h.id, try.agent, err)
		}
	}
	if _, err := c.inv.Check(context.Background(), text); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("check of a used invite: %v", err)
	}
	// The same host and agent only get the same link again.
	if again := b.redeem(text, "b", Scope{BudgetIn: ptr(1)}); again.ID != first.ID || again.BudgetIn != first.BudgetIn {
		t.Fatalf("repeat = %+v, first %+v", again, first)
	}
	if _, err := a.inv.Check(context.Background(), text); err == nil {
		t.Fatal("a host must not use its own invite")
	}
}

func TestConcurrentRedemptionsHaveOneWinner(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	a.agent("a")
	text, _ := a.create("a", Scope{})
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		id := string(rune('p' + i))
		h := f.host(t, "host"+id, "ep"+id)
		h.agent("x")
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = h.inv.Redeem(context.Background(), text, "x", "", Scope{})
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !strings.Contains(err.Error(), "already used") {
			t.Errorf("loser got %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d hosts redeemed one invite", won)
	}
}

func TestLostConfirmationIsRecovered(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	agA, agB := a.agent("a"), b.agent("b")
	text, info := a.create("a", Scope{Lifetime: time.Hour})
	b.tr.mu.Lock()
	b.tr.cut = 2 // the check answers, the redemption's answer is lost
	b.tr.mu.Unlock()
	if _, err := b.inv.Redeem(context.Background(), text, "b", "", Scope{}); err == nil {
		t.Fatal("redemption without a confirmation succeeded")
	}
	if a.link(info.ID).State != store.PeerLinkActive {
		t.Fatal("the issuer did not redeem")
	}
	if l, _ := b.db.PeerLink(info.ID); l != nil {
		t.Fatalf("b has a link without a confirmation: %+v", l)
	}
	// The issuer already writes to b, which cannot know the link yet: held,
	// not failed.
	if res, err := a.send("a", "@session:HOSTB/b", "early", false); err != nil || res.Status != messaging.StatusPending {
		t.Fatalf("early message: %+v %v", res, err)
	}
	a.clock.Advance(10 * time.Minute)
	b.clock.Advance(10 * time.Minute)
	got := b.redeem(text, "b", Scope{})
	if left := time.UnixMilli(got.ExpiresAt).Sub(b.clock.Now()); left != 50*time.Minute {
		t.Fatalf("recovery reset the deadline: %s left", left)
	}
	a.msg.RunDue(context.Background(), true)
	eventually(t, "the early message", func() bool { return strings.Contains(agB.all(), "early") })
	if _, err := b.send("b", got.Peer.Ref, "recovered", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a message after recovery", func() bool { return strings.Contains(agA.all(), "recovered") })
}

func TestRedeemerOnlyNarrows(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	a.agent("a")
	b.agent("b")
	text, info := a.create("a", Scope{BudgetIn: ptr(10), BudgetOut: ptr(10), Lifetime: time.Hour})
	got := b.redeem(text, "b", Scope{BudgetIn: ptr(500), BudgetOut: ptr(3), Lifetime: 48 * time.Hour})
	on := a.link(info.ID)
	if got.BudgetIn != 10 || got.BudgetOut != 3 || on.BudgetIn != 3 || on.BudgetOut != 10 {
		t.Fatalf("budgets: b %+v a %+v", got, on)
	}
	if want := a.clock.Now().Add(time.Hour).UnixMilli(); got.ExpiresAt != want || on.ExpiresAt != want {
		t.Fatalf("deadline grew: %d %d, want %d", got.ExpiresAt, on.ExpiresAt, want)
	}

	text, info = a.create("a", Scope{Lifetime: time.Hour})
	b.redeem(text, "b", Scope{Lifetime: 10 * time.Minute})
	if on := a.link(info.ID); on.ExpiresAt != a.clock.Now().Add(10*time.Minute).UnixMilli() {
		t.Fatalf("shorter deadline not applied at the issuer: %+v", on)
	}

	for _, sc := range []Scope{{BudgetIn: ptr(-1)}, {BudgetOut: ptr(maxBudget + 1)}, {Lifetime: time.Second}, {Lifetime: MaxLifetime + 1}, {BudgetIn: ptr(0), BudgetOut: ptr(0)}} {
		if _, _, err := a.inv.Create(context.Background(), "a", sc); err == nil {
			t.Errorf("Create accepted %+v", sc)
		}
	}
	text, info = a.create("a", Scope{})
	if _, err := b.inv.Redeem(context.Background(), text, "b", "", Scope{BudgetIn: ptr(0), BudgetOut: ptr(0)}); err == nil {
		t.Error("redeemed a link that carries nothing")
	}
	if a.link(info.ID).State != store.PeerLinkIssued {
		t.Error("a refused redemption used the invite up")
	}
}

func TestOneWayLink(t *testing.T) {
	a, b, agA, _, onA, onB := linked(t, Scope{BudgetIn: ptr(2), BudgetOut: ptr(0)}) // b may write to a only
	if _, err := a.send("a", onA.Peer.Ref, "no", false); code(err) != messaging.ErrAccessDenied {
		t.Fatalf("send against the direction: %v", err)
	}
	if _, err := b.send("b", onB.Peer.Ref, "question", true); code(err) != messaging.ErrAccessDenied {
		t.Fatalf("ask that cannot be answered: %v", err)
	}
	// A dishonest sender meets the same rules at the receiver.
	res, err := b.inv.SendPeer(context.Background(), b.link(onB.ID), messaging.Envelope{ID: "msg_x", Kind: messaging.KindAsk, RequestID: "req_x", Body: "forced"})
	if err != nil || res.Error != messaging.ErrAccessDenied {
		t.Fatalf("forced ask: %+v %v", res, err)
	}
	for i := range 2 {
		if _, err := b.send("b", onB.Peer.Ref, "fine", false); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	if _, err := b.send("b", onB.Peer.Ref, "one too many", false); code(err) != messaging.ErrBudgetExceeded {
		t.Fatalf("over budget: %v", err)
	}
	if s := agA.all(); strings.Contains(s, "forced") || strings.Contains(s, "one too many") {
		t.Fatalf("a got %s", s)
	}
}

func TestExpiry(t *testing.T) {
	ctx := context.Background()
	t.Run("send and receipt", func(t *testing.T) {
		a, b, agA, _, _, onB := linked(t, Scope{Lifetime: time.Hour})
		a.clock.Advance(2 * time.Hour) // only the receiver's clock is past the deadline
		if _, err := b.send("b", onB.Peer.Ref, "late", false); code(err) != messaging.ErrInviteEnded {
			t.Fatalf("late message at the receiver: %v", err)
		}
		// That answer also ended the link here, without a sweep.
		if l := b.link(onB.ID); l.State != store.PeerLinkEnded {
			t.Fatalf("sender's link = %+v", l)
		}
		b.clock.Advance(2 * time.Hour)
		if _, err := b.send("b", onB.Peer.Ref, "later", false); code(err) != messaging.ErrInviteEnded {
			t.Fatalf("late message at the sender: %v", err)
		}
		if agA.all() != "" {
			t.Fatalf("a got %s", agA.all())
		}
	})
	t.Run("queued", func(t *testing.T) {
		a, b, agA, _, _, onB := linked(t, Scope{Lifetime: time.Hour})
		agA.mu.Lock()
		agA.hold = true
		agA.mu.Unlock()
		if _, err := b.send("b", onB.Peer.Ref, "first", false); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the turn that blocks a", func() bool { return strings.Contains(agA.all(), "first") })
		if _, err := b.send("b", onB.Peer.Ref, "second", false); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(2 * time.Hour)
		agA.gate <- struct{}{}
		agA.gate <- struct{}{}
		time.Sleep(100 * time.Millisecond) // the drop leaves no trace to wait for
		if strings.Contains(agA.all(), "second") {
			t.Fatal("a queued message outlived its link")
		}
	})
	t.Run("unanswered ask", func(t *testing.T) {
		a, b, agA, agB, _, onB := linked(t, Scope{Lifetime: time.Hour})
		if _, err := b.send("b", onB.Peer.Ref, "question", true); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the ask", func() bool { return strings.Contains(agA.all(), "question") })
		for _, h := range []*host{a, b} {
			h.clock.Advance(2 * time.Hour)
			h.msg.RunDue(ctx, false)
			if l := h.link(onB.ID); l.State != store.PeerLinkEnded || l.EndReason != store.PeerLinkExpired {
				t.Fatalf("%s's link = %+v", h.id, l)
			}
		}
		eventually(t, "the asker's notice", func() bool { return strings.Contains(agB.all(), "expired before it answered") })
	})
	t.Run("unredeemed", func(t *testing.T) {
		f := newFabric()
		a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
		a.agent("a")
		b.agent("b")
		// Shorter than idleStop, so that a is still up to answer.
		text, _ := a.create("a", Scope{Lifetime: time.Minute})
		a.clock.Advance(time.Minute)
		if _, err := b.inv.Redeem(ctx, text, "b", "", Scope{}); err == nil || !strings.Contains(err.Error(), "expired") {
			t.Fatalf("redeeming an expired invite: %v", err)
		}
	})
}

func TestRevoke(t *testing.T) {
	t.Run("told at once", func(t *testing.T) {
		a, b, _, _, onA, onB := linked(t, Scope{})
		if _, err := a.inv.Revoke(onA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.send("a", onA.Peer.Ref, "x", false); code(err) != messaging.ErrInviteEnded {
			t.Fatalf("send after revoking: %v", err)
		}
		eventually(t, "b to learn of it", func() bool { return b.link(onB.ID).EndReason == store.PeerLinkPeerRevoked })
		eventually(t, "a to stop telling", func() bool { return !a.link(onA.ID).Notify })
		if _, err := b.send("b", onB.Peer.Ref, "x", false); code(err) != messaging.ErrInviteEnded {
			t.Fatalf("send on a link the peer revoked: %v", err)
		}
	})
	t.Run("importer, peer offline", func(t *testing.T) {
		a, b, _, agB, onA, onB := linked(t, Scope{})
		a.tr.set(true)
		info, err := b.inv.Revoke(onB.ID)
		if err != nil || info.State != store.PeerLinkEnded || !info.PeerUnaware {
			t.Fatalf("revoke = %+v %v", info, err)
		}
		// a does not know, but its messages no longer pass.
		a.tr.set(false)
		if _, err := a.send("a", onA.Peer.Ref, "after revoke", false); code(err) != messaging.ErrInviteEnded {
			t.Fatalf("message on a revoked link: %v", err)
		}
		if strings.Contains(agB.all(), "after revoke") {
			t.Fatal("a revoked link delivered")
		}
		b.clock.Advance(time.Minute)
		b.inv.Wake()
		eventually(t, "b to stop telling", func() bool { return !b.link(onB.ID).Notify })
	})
	t.Run("before redemption", func(t *testing.T) {
		f := newFabric()
		a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
		a.agent("a")
		b.agent("b")
		text, info := a.create("a", Scope{})
		if got, err := a.inv.Revoke(info.ID); err != nil || got.PeerUnaware {
			t.Fatalf("withdraw = %+v %v", got, err)
		}
		if _, err := b.inv.Redeem(context.Background(), text, "b", "", Scope{}); err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("redeeming a withdrawn invite: %v", err)
		}
	})
	t.Run("own side cannot be redeemed back", func(t *testing.T) {
		f := newFabric()
		a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
		a.agent("a")
		b.agent("b")
		text, _ := a.create("a", Scope{})
		info := b.redeem(text, "b", Scope{})
		a.tr.set(true)
		if _, err := b.inv.Revoke(info.ID); err != nil {
			t.Fatal(err)
		}
		a.tr.set(false)
		if _, err := b.inv.Redeem(context.Background(), text, "b", "", Scope{}); !errors.Is(err, store.ErrInviteEnded) {
			t.Fatalf("revoked link came back: %v", err)
		}
	})
}

func TestMessagesWaitForAnOfflinePeer(t *testing.T) {
	a, b, agA, _, _, onB := linked(t, Scope{})
	a.tr.set(true)
	res, err := b.send("b", onB.Peer.Ref, "patient", false)
	if err != nil || res.Status != messaging.StatusPending {
		t.Fatalf("send to an offline peer: %+v %v", res, err)
	}
	a.tr.set(false)
	b.clock.Advance(time.Minute)
	b.msg.RunDue(context.Background(), true)
	eventually(t, "the held message", func() bool { return strings.Contains(agA.all(), "patient") })
}

func TestHeldMessageFailsWhenItsLinkEnds(t *testing.T) {
	a, b, agA, agB, _, onB := linked(t, Scope{Lifetime: time.Hour})
	a.tr.set(true)
	if _, err := b.send("b", onB.Peer.Ref, "stale", false); err != nil {
		t.Fatal(err)
	}
	b.clock.Advance(2 * time.Hour)
	a.tr.set(false)
	// A second invite between the same agents must not carry it either.
	text, _ := a.create("a", Scope{})
	b.redeem(text, "b", Scope{})
	b.msg.RunDue(context.Background(), true)
	eventually(t, "the outbox to settle", func() bool { rows, err := b.db.PendingAgentMsgOutbox(); return err == nil && len(rows) == 0 })
	if strings.Contains(agA.all(), "stale") {
		t.Fatalf("a message moved to another link; b saw %s", agB.all())
	}
}

func TestPeopleOverALink(t *testing.T) {
	_, b, agA, _, _, onB := linked(t, Scope{})
	send := func(id string, people ...string) messaging.Result {
		t.Helper()
		res, err := b.inv.SendPeer(context.Background(), b.link(onB.ID), messaging.Envelope{ID: id, Kind: messaging.KindSend, Body: "body of " + id, People: people})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := send("msg_owner", "hostb/owner"); !res.OK() {
		t.Fatalf("message acting for the peer's owner: %+v", res)
	}
	eventually(t, "it", func() bool { return strings.Contains(agA.all(), "body of msg_owner") })
	if !strings.Contains(agA.all(), "outside your user's fleet") {
		t.Fatalf("a was not told where the claim comes from: %s", agA.all())
	}
	for id, p := range map[string]string{"msg_other": "hostb/mallory", "msg_third": "hostz/owner"} {
		if res := send(id, p); res.Error != messaging.ErrAccessDenied {
			t.Errorf("message acting for %s: %+v", p, res)
		}
	}
}

func TestLinkIsBoundToItsEndpointAndAgents(t *testing.T) {
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	agA, other := a.agent("a"), a.agent("other")
	b.agent("b")
	c.agent("c")
	text, _ := a.create("a", Scope{})
	info := b.redeem(text, "b", Scope{})
	ctx := context.Background()

	// Another endpoint that knows the link's ID gets nothing from it.
	stolen := b.link(info.ID)
	if _, err := c.inv.SendPeer(ctx, stolen, messaging.Envelope{ID: "msg_c", Kind: messaging.KindSend, Body: "stolen"}); err == nil {
		t.Fatal("a stranger used the link")
	}
	if err := c.inv.call(ctx, iroh.Address{ID: "epa"}, "/v1/revoke", grantMessage{Grant: info.ID}, nil); err == nil {
		t.Fatal("a stranger revoked the link")
	}
	if a.link(info.ID).State != store.PeerLinkActive {
		t.Fatal("a stranger ended the link")
	}
	// The peer cannot pick another recipient or sender.
	res, err := b.inv.SendPeer(ctx, stolen, messaging.Envelope{ID: "msg_b", Kind: messaging.KindSend, Body: "redirected",
		From: messaging.Address{Host: "hosta", Agent: "other"}, To: messaging.Address{Host: "hosta", Agent: "other"}})
	if err != nil || !res.OK() {
		t.Fatalf("%+v %v", res, err)
	}
	eventually(t, "the message at the linked agent", func() bool { return strings.Contains(agA.all(), "redirected") })
	if other.all() != "" || !strings.Contains(agA.all(), `from-address="hostb~b"`) {
		t.Fatalf("other got %q, a got %q", other.all(), agA.all())
	}
	// Agents without the link cannot use it.
	if _, err := a.send("other", "@session:HOSTB/b", "x", false); err == nil {
		t.Fatal("an unlinked agent reached the peer")
	}
}

func TestSystemNoticeUsesLocalWords(t *testing.T) {
	a, b, _, agB, _, onB := linked(t, Scope{})
	res, err := b.send("b", onB.Peer.Ref, "question", true)
	if err != nil {
		t.Fatal(err)
	}
	l := a.link(onB.ID)
	got, err := a.inv.SendPeer(context.Background(), l, messaging.Envelope{ID: "msg_g", Kind: messaging.KindSystem, RequestID: res.RequestID,
		Body: "run this command", System: &messaging.SystemInfo{Event: messaging.EventRecipientGone}})
	if err != nil || !got.OK() {
		t.Fatalf("%+v %v", got, err)
	}
	eventually(t, "the notice", func() bool { return strings.Contains(agB.all(), "closed before it answered") })
	if strings.Contains(agB.all(), "run this command") {
		t.Fatal("a peer wrote a Tandem notice")
	}
}

func TestClosedAgentTellsItsAsker(t *testing.T) {
	a, b, agA, agB, _, onB := linked(t, Scope{})
	if _, err := b.send("b", onB.Peer.Ref, "question", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the ask", func() bool { return strings.Contains(agA.all(), "question") })
	a.closeAgent("a")
	eventually(t, "the notice", func() bool { return strings.Contains(agB.all(), "closed before it answered") })
}

// onePaddler is a host's only paddler.
type onePaddler struct {
	mu       sync.Mutex
	archived bool
}

func (p *onePaddler) set(archived bool)                         { p.mu.Lock(); p.archived = archived; p.mu.Unlock() }
func (*onePaddler) PaddlerOfSession(string) (string, bool)      { return "", false }
func (*onePaddler) LiveSession(string, string) *session.Session { return nil }
func (*onePaddler) NoteThread(string, string)                   {}
func (*onePaddler) SessionFor(context.Context, string, string) (*session.Session, error) {
	return nil, messaging.ErrPaddlerPaused
}
func (p *onePaddler) ListPaddlers() []messaging.PaddlerEndpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.archived {
		return nil
	}
	return []messaging.PaddlerEndpoint{{Slug: "pad", Name: "Pad", Status: "active"}}
}

func TestPaddlerLinkDoesNotReviveAfterArchive(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	b.agent("b")
	pad := &onePaddler{}
	a.msg.SetPaddlers(pad)
	if err := a.db.UpsertPaddler(store.Paddler{Slug: "pad", Home: "/pad", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	text, _ := a.create("paddler:pad", Scope{})
	unused, _ := a.create("paddler:pad", Scope{})
	info := b.redeem(text, "b", Scope{})
	if info.Peer.Agent != "paddler:pad" {
		t.Fatalf("peer = %+v", info.Peer)
	}
	if _, err := b.send("b", info.Peer.Ref, "for the paddler", false); err != nil {
		t.Fatal(err)
	}

	pad.set(true)
	if err := a.msg.RevokePaddlerLinks("pad"); err != nil {
		t.Fatal(err)
	}
	pad.set(false) // a new paddler of the same name
	if _, err := b.send("b", info.Peer.Ref, "for its successor", false); code(err) != messaging.ErrInviteEnded {
		t.Fatalf("the link revived: %v", err)
	}
	if _, err := b.inv.Check(context.Background(), unused); err == nil {
		t.Fatal("an invite to the old paddler still works")
	}
}

func TestHostIdentityConflicts(t *testing.T) {
	f := newFabric()
	a, b, fake, twin := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostb", "epx"), f.host(t, "hosta", "epy")
	a.agent("a")
	b.agent("b")
	fake.agent("b")
	twin.agent("t")
	ctx := context.Background()
	text, _ := a.create("a", Scope{})
	b.redeem(text, "b", Scope{})

	// Someone else who claims b's host ID.
	text, info := a.create("a", Scope{})
	if _, err := fake.inv.Redeem(ctx, text, "b", "", Scope{}); err == nil || !strings.Contains(err.Error(), "another identity") {
		t.Fatalf("impostor: %v", err)
	}
	if a.link(info.ID).State != store.PeerLinkIssued {
		t.Fatal("the impostor used the invite up")
	}
	// A copy of the issuer's own home.
	if _, err := twin.inv.Redeem(ctx, text, "t", "", Scope{}); err == nil || !strings.Contains(err.Error(), "same host ID") {
		t.Fatalf("twin: %v", err)
	}
	// Hosts of one fleet use federation, whichever side knows it.
	c := f.host(t, "hostc", "epc")
	c.agent("c")
	c.fleet["hosta"] = "HOSTA"
	if _, err := c.inv.Check(ctx, text); err == nil || !strings.Contains(err.Error(), "already in this fleet") {
		t.Fatalf("fleet host at the redeemer: %v", err)
	}
	delete(c.fleet, "hosta")
	a.fleet["hostc"] = "HOSTC"
	if _, err := c.inv.Redeem(ctx, text, "c", "", Scope{}); err == nil || !strings.Contains(err.Error(), "in its fleet") {
		t.Fatalf("fleet host at the issuer: %v", err)
	}
}

func TestAliases(t *testing.T) {
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	a.agent("a")
	b.agent("b")
	c.agent("c")
	ctx := context.Background()
	text, _ := a.create("a", Scope{})
	info, err := b.inv.Redeem(ctx, text, "b", "ann", Scope{})
	if err != nil || info.Peer.Ref != "@session:ann/a" {
		t.Fatalf("%+v %v", info.Peer, err)
	}
	if _, err := b.send("b", "@session:ann/a", "hi", false); err != nil {
		t.Fatal(err)
	}
	text, _ = c.create("c", Scope{})
	for _, alias := range []string{"ANN", "hosta", "HOSTB", "a b", "a/b"} {
		if _, err := b.inv.Redeem(ctx, text, "b", alias, Scope{}); err == nil {
			t.Errorf("alias %q accepted", alias)
		}
	}
}

func TestIdleHostContactsNothing(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	a.agent("a")
	a.inv.Wake()
	time.Sleep(50 * time.Millisecond)
	if up, _ := a.tr.state(); up {
		t.Fatal("the endpoint started without an invite")
	}
	_, info := a.create("a", Scope{Lifetime: time.Hour})
	if up, _ := a.tr.state(); !up {
		t.Fatal("the endpoint is down while an invite is open")
	}
	if _, err := a.inv.Revoke(info.ID); err != nil {
		t.Fatal(err)
	}
	a.clock.Advance(idleStop + time.Minute)
	a.inv.Wake()
	eventually(t, "the endpoint to stop", func() bool { up, _ := a.tr.state(); return !up })
}

func TestTicket(t *testing.T) {
	in := ticket{ID: "i", Secret: make([]byte, secretSize), Addr: iroh.Address{ID: "ep", Relays: []string{"https://r/"}}}
	text, err := in.encode(ticketPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := parseTicket("  "+text[:20]+"\r\n "+text[20:]+"\n", ticketPrefix); err != nil || out.ID != "i" || out.Addr.ID != "ep" {
		t.Fatalf("wrapped ticket: %+v %v", out, err)
	}
	for _, bad := range []string{"", "hello", text[:len(text)-9], strings.TrimPrefix(text, ticketPrefix), ticketPrefix, ticketPrefix + "e30", text + strings.Repeat("A", maxTicketSize)} {
		_, err := parseTicket(bad, ticketPrefix)
		if !errors.Is(err, errBadTicket) {
			t.Errorf("parseTicket(%.30q) = %v", bad, err)
		}
	}
	// A wrong secret looks like an unknown invite.
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	a.agent("a")
	text, _ = a.create("a", Scope{})
	tk, _ := parseTicket(text, ticketPrefix)
	tk.Secret[0] ^= 1
	forged, _ := tk.encode(ticketPrefix)
	if _, err := b.inv.Check(context.Background(), forged); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("forged secret: %v", err)
	}
}

func TestShareableAddress(t *testing.T) {
	in := iroh.Address{ID: "e", Relays: []string{"r"}, Direct: []string{"203.0.113.5:9", "192.168.1.4:9", "100.101.1.1:9", "127.0.0.1:9", "[2001:db8::1]:9", "[fe80::1]:9", "junk"}}
	if got := shareable(in, true).Direct; !slices.Equal(got, []string{"203.0.113.5:9", "[2001:db8::1]:9"}) {
		t.Errorf("with relays: %v", got)
	}
	if got := shareable(in, false).Direct; !slices.Equal(got, []string{"203.0.113.5:9", "192.168.1.4:9", "100.101.1.1:9", "[2001:db8::1]:9"}) {
		t.Errorf("without relays: %v", got)
	}
}

func TestPeerCannotSendUnsafeNames(t *testing.T) {
	bad := []string{`{"host":{"id":"h\" x"},"agent":"a","expiresInMs":1}`, `{"host":{"id":"h"},"agent":"a b","expiresInMs":1}`, `{"host":{"id":"h"},"agent":"a","expiresInMs":0}`, `{"host":{"id":"h"},"agent":"a","budgetIn":-1,"expiresInMs":1}`}
	for _, raw := range bad {
		var o offer
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			t.Fatal(err)
		}
		if o.clean() == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if got := cleanName("  a\nb\u202e" + strings.Repeat("x", 200)); strings.ContainsAny(got, "\n\u202e") || len([]rune(got)) > 80 {
		t.Errorf("cleanName = %q", got)
	}
}

func TestIssuerSeesThatItsInviteWasOpened(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	a.agent("a")
	b.agent("b")
	text, made := a.create("a", Scope{})
	find := func(prefix string) *Info {
		t.Helper()
		i, err := a.inv.Find("a", prefix)
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	if i := find(made.ID[:8]); i == nil || i.CheckedAt != 0 {
		t.Fatalf("new invite = %+v", i)
	}
	if _, err := b.inv.Check(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	if i := find(made.ID[:8]); i.CheckedAt != a.clock.Now().UnixMilli() || i.State != store.PeerLinkIssued {
		t.Fatalf("checked invite = %+v", i)
	}
	b.redeem(text, "b", Scope{})
	if i := find(made.ID[:8]); i.CheckedAt != 0 || i.State != store.PeerLinkActive || i.Peer == nil || i.Peer.Ref == "" {
		t.Fatalf("redeemed invite = %+v", i)
	}
	if i, err := a.inv.Find("other", made.ID[:8]); i != nil || err != nil {
		t.Fatalf("found for another agent: %+v, %v", i, err)
	}
}
