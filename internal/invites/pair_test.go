package invites

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

const (
	none    = federation.LevelNone
	view    = federation.LevelView
	message = federation.LevelMessage
	operate = federation.LevelOperate
	admin   = federation.LevelAdmin
)

func (h *host) pairTicket(want HostAccess) string {
	h.t.Helper()
	text, _, err := h.inv.PairCreate(context.Background(), want)
	if err != nil {
		h.t.Fatal(err)
	}
	return text
}

// hostLink returns the link id as the UI shows it, without dialling anyone.
func (h *host) hostLink(id string) HostLinkInfo {
	h.t.Helper()
	i, err := h.inv.hostLink(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return i
}

// paired returns two hosts, of which b redeemed a's ticket. have is what a has
// on b and gives b.
func paired(t *testing.T, have HostAccess) (a, b *host, id string) {
	t.Helper()
	f := newFabric()
	a, b = f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	info, err := b.inv.PairRedeem(context.Background(), a.pairTicket(have), have.mirrored())
	if err != nil {
		t.Fatal(err)
	}
	return a, b, info.ID
}

// echo opens the tunnel with which h controls its peer, and uses it.
func (h *host) echo(id string) (string, error) {
	conn, err := h.inv.DialPeer(context.Background(), id)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hi")); err != nil {
		return "", err
	}
	_, data, err := conn.ReadMessage()
	return string(data), err
}

func TestPairingGivesEachHostItsOwnLevel(t *testing.T) {
	a, b, id := paired(t, HostAccess{Access: operate, Grants: view})
	onA, onB := a.hostLink(id), b.hostLink(id)
	if onA.HostAccess != (HostAccess{operate, view}) || onB.HostAccess != (HostAccess{view, operate}) {
		t.Fatalf("access: a %+v, b %+v", onA.HostAccess, onB.HostAccess)
	}
	if onA.PeerHost != "hostb" || onA.PeerHostName != "HOSTB" || onA.PeerEndpoint != "epb" || onB.PeerHost != "hosta" || onA.State != store.PeerLinkActive || onA.PeerUnaware || onB.PeerUnaware {
		t.Fatalf("links: %+v / %+v", onA, onB)
	}
	for _, h := range []*host{a, b} {
		if got, err := h.echo(id); err != nil || got != id+" hi" {
			t.Errorf("tunnel of %s: %q %v", h.id, got, err)
		}
	}
	// A link without agents must not become a way to reach them.
	if links, err := a.inv.List(""); err != nil || len(links) != 0 {
		t.Errorf("the host link is listed as an agent link: %+v %v", links, err)
	}
}

func TestPairingTicketLimits(t *testing.T) {
	ctx := context.Background()
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	most := HostAccess{Access: view, Grants: operate} // so b gets operate, and gives view

	// The redeemer cannot take more than offered, whatever it asks for.
	info, err := b.inv.PairRedeem(ctx, a.pairTicket(most), HostAccess{Access: admin, Grants: admin})
	if err != nil || info.HostAccess != (HostAccess{operate, view}) || a.hostLink(info.ID).HostAccess != most {
		t.Fatalf("widened: %+v %v", info, err)
	}
	// It can take less.
	text := a.pairTicket(most)
	if p, err := b.inv.PairCheck(ctx, text); err != nil || !p.Replaces || p.HostAccess != (HostAccess{operate, view}) || p.PeerHost != "hosta" {
		t.Fatalf("preview: %+v %v", p, err)
	}
	less, err := b.inv.PairRedeem(ctx, text, HostAccess{Access: message, Grants: none})
	if err != nil || less.HostAccess != (HostAccess{message, none}) || a.hostLink(less.ID).HostAccess != (HostAccess{none, message}) {
		t.Fatalf("narrowed: %+v %v", less, err)
	}
	// Pairing again replaced the first link on both sides.
	if a.hostLink(info.ID).State != store.PeerLinkEnded || b.hostLink(info.ID).State != store.PeerLinkEnded {
		t.Error("the earlier link is still active")
	}
	// The ticket is used up for everyone else, and for the wrong dialog.
	if _, err := c.inv.PairRedeem(ctx, text, most.mirrored()); err == nil {
		t.Error("a used ticket paired another host")
	}
	b.agent("b")
	if _, err := b.inv.Redeem(ctx, a.pairTicket(most), "b", "", Scope{}); err == nil || !strings.Contains(err.Error(), "pair") {
		t.Errorf("a pairing ticket redeemed as an invite: %v", err)
	}
	a.agent("a")
	invite, _ := a.create("a", Scope{})
	if _, err := c.inv.PairRedeem(ctx, invite, most.mirrored()); err == nil {
		t.Error("an invite paired two hosts")
	}
	// No ticket pairs hosts without giving anything.
	if _, _, err := a.inv.PairCreate(ctx, HostAccess{}); err == nil {
		t.Error("created a ticket for nothing")
	}
	if _, err := c.inv.PairRedeem(ctx, a.pairTicket(HostAccess{Access: view}), HostAccess{Access: admin}); err == nil {
		t.Error("redeemed a ticket for nothing")
	}
	// Expired and withdrawn tickets.
	old := a.pairTicket(most)
	a.clock.Advance(pairLifetime + time.Second)
	if _, err := c.inv.PairRedeem(ctx, old, most.mirrored()); err == nil {
		t.Error("redeemed an expired ticket")
	}
	text, made, err := a.inv.PairCreate(ctx, most)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.inv.Unpair(made.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.inv.PairRedeem(ctx, text, most.mirrored()); err == nil {
		t.Error("redeemed a withdrawn ticket")
	}
	// Hosts of the federation tree have their access from there.
	c.fleet["hosta"] = "A"
	if _, err := c.inv.PairRedeem(ctx, a.pairTicket(most), most.mirrored()); err == nil {
		t.Error("paired a host of the same fleet")
	}
}

func TestLostPairingConfirmationIsRecovered(t *testing.T) {
	ctx := context.Background()
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	text := a.pairTicket(HostAccess{Access: operate, Grants: operate})
	b.tr.mu.Lock()
	b.tr.cut = 2 // the redemption, after the check
	b.tr.mu.Unlock()
	if _, err := b.inv.PairRedeem(ctx, text, HostAccess{Access: operate, Grants: operate}); err == nil {
		t.Fatal("the lost confirmation went unnoticed")
	}
	// The user thinks again and gives less.
	info, err := b.inv.PairRedeem(ctx, text, HostAccess{Access: operate, Grants: view})
	if err != nil || info.HostAccess != (HostAccess{operate, view}) {
		t.Fatalf("second try: %+v %v", info, err)
	}
	eventually(t, "a to hear of its lower access", func() bool { return a.hostLink(info.ID).HostAccess == HostAccess{view, operate} })
}

func TestHostAccessChangesReachThePeer(t *testing.T) {
	a, b, id := paired(t, HostAccess{Access: operate, Grants: operate})
	if _, err := a.inv.SetHostGrant(id, view); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b to hear of its access", func() bool { return b.hostLink(id).Access == view && !a.hostLink(id).PeerUnaware })

	// None closes the tunnel's door before the peer has heard of it.
	b.tr.set(true)
	if _, err := a.inv.SetHostGrant(id, none); err != nil {
		t.Fatal(err)
	}
	if i := a.hostLink(id); i.State != store.PeerLinkActive || !i.PeerUnaware || i.Access != operate {
		t.Fatalf("after taking b's access: %+v", i)
	}
	b.tr.set(false)
	if _, err := b.echo(id); err == nil {
		t.Fatal("b still opened a tunnel")
	}
	if i := b.hostLink(id); i.State != store.PeerLinkActive || i.Access != none {
		t.Fatalf("b did not learn it from the refusal: %+v", i)
	}
	if _, err := a.echo(id); err != nil {
		t.Fatalf("a lost its own access: %v", err)
	}
	// Taking back the other direction too leaves nothing.
	if i, err := b.inv.SetHostGrant(id, none); err != nil || i.State != store.PeerLinkEnded {
		t.Fatalf("nothing left, yet: %+v %v", i, err)
	}
	eventually(t, "a to hear of the end", func() bool { return a.hostLink(id).State == store.PeerLinkEnded })
}

func TestUnpairIsToldToAPeerThatWasAway(t *testing.T) {
	a, b, id := paired(t, HostAccess{Access: operate, Grants: operate})
	b.tr.set(true)
	if i, err := a.inv.Unpair(id); err != nil || i.State != store.PeerLinkEnded || !i.PeerUnaware {
		t.Fatalf("unpair: %+v %v", i, err)
	}
	before := b.fed.changes.Load()
	b.tr.set(false)
	eventually(t, "b to hear of the end", func() bool {
		a.clock.Advance(10 * time.Minute)
		a.inv.Wake()
		return b.hostLink(id).State == store.PeerLinkEnded && !a.hostLink(id).PeerUnaware
	})
	if b.fed.changes.Load() == before {
		t.Error("b's tunnels were not told of the end")
	}
}

func TestTunnelNeedsThePairedEndpoint(t *testing.T) {
	a, b, id := paired(t, HostAccess{Access: operate, Grants: operate})
	c := (&fabric{eps: a.tr.f.eps}).host(t, "hostb", "epc") // b's host ID, another key
	peer, err := b.db.IrohPeers()
	if err != nil || len(peer) == 0 {
		t.Fatal(err)
	}
	if err := c.db.ImportHostLink(store.HostLink{ID: id, Access: "admin", Granted: "none"}, peer[0]); err != nil {
		t.Fatal(err)
	}
	if got, err := c.echo(id); err == nil {
		t.Fatalf("another endpoint used the link: %q", got)
	}
}
