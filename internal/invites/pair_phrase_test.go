package invites

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

func (h *host) pairPhrase(want HostAccess) (phrase, id string) {
	h.t.Helper()
	text, info, err := h.inv.PairCreatePhrase(context.Background(), want)
	if err != nil {
		h.t.Fatal(err)
	}
	return text, info.ID
}

// pairQuestion returns the text of the question about a claim, "" without one.
func (h *host) pairQuestion(id string) string {
	for _, n := range h.notes.List() {
		if n.ID == PairPrefix+id {
			return n.Title + " " + n.Message
		}
	}
	return ""
}

// claimed returns two hosts, of which b used a's phrase, and a was asked.
func claimed(t *testing.T, f *fabric, have, want HostAccess) (a, b *host, phrase, id string) {
	t.Helper()
	a, b = f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	phrase, id = a.pairPhrase(have)
	p, err := b.inv.PairCheck(context.Background(), phrase)
	if err != nil || !p.Confirm || p.PeerEndpoint != "epa" || p.HostAccess != have.mirrored() {
		t.Fatalf("preview: %+v %v", p, err)
	}
	info, err := b.inv.PairRedeem(context.Background(), phrase, want)
	if err != nil || info.ID != id || info.State != store.HostLinkClaimed || info.Endpoint != "epb" {
		t.Fatalf("claim: %+v %v", info, err)
	}
	eventually(t, "the question at a", func() bool { return a.pairQuestion(id) != "" })
	return a, b, phrase, id
}

// bothEnd waits until the link has ended on a and b, for these reasons.
func bothEnd(t *testing.T, a, b *host, id, onA, onB string) {
	t.Helper()
	eventually(t, "the end on both hosts", func() bool {
		b.inv.Wake()
		return a.hostLink(id).State == store.PeerLinkEnded && b.hostLink(id).State == store.PeerLinkEnded
	})
	if got := a.hostLink(id).EndReason; got != onA {
		t.Errorf("end at a: %s, want %s", got, onA)
	}
	if got := b.hostLink(id).EndReason; got != onB {
		t.Errorf("end at b: %s, want %s", got, onB)
	}
	eventually(t, "the question to go", func() bool { a.inv.Wake(); return a.pairQuestion(id) == "" })
}

func TestPhrasePairsHostsOnlyAfterConfirmation(t *testing.T) {
	ctx := context.Background()
	f := newFabric()
	a, b, phrase, id := claimed(t, f, HostAccess{Access: operate, Grants: operate}, HostAccess{Access: admin, Grants: view})
	if q := a.pairQuestion(id); !strings.Contains(q, "HOSTB") || !strings.Contains(q, "epb") || !strings.Contains(q, "It gets operate access here, and this host gets view access there.") {
		t.Errorf("question: %s", q)
	}
	// Nothing changes on either host, however often b asks.
	for range 3 {
		if _, err := b.inv.PairRedeem(ctx, phrase, HostAccess{Access: operate, Grants: view}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.inv.mayTunnel("epb", http.Header{grantHeader: {id}, hostHeader: {"hostb"}}); err == nil {
		t.Error("b may open a tunnel before the confirmation")
	}
	for _, h := range []*host{a, b} {
		if _, err := h.echo(id); err == nil {
			t.Errorf("%s opened a tunnel before the confirmation", h.id)
		}
		if peers, err := h.inv.Peers(); err != nil || len(peers) != 0 {
			t.Errorf("%s lists peers before the confirmation: %+v %v", h.id, peers, err)
		}
		if known, err := h.db.IrohPeers(); err != nil || len(known) != 0 {
			t.Errorf("%s knows its peer before the confirmation: %+v %v", h.id, known, err)
		}
	}
	if i, err := a.inv.SetHostGrant(id, admin); err == nil {
		t.Errorf("changed the access of a claim: %+v", i)
	}
	// The phrase is used up for anyone else.
	c := f.host(t, "hostc", "epc")
	if _, err := c.inv.PairRedeem(ctx, phrase, HostAccess{Access: view}); err == nil {
		t.Error("a second host used the phrase")
	}

	if err := a.inv.HandleAction(PairPrefix+id, "confirm"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the link on both hosts", func() bool {
		b.inv.Wake()
		return a.hostLink(id).State == store.PeerLinkActive && b.hostLink(id).State == store.PeerLinkActive
	})
	if onA, onB := a.hostLink(id), b.hostLink(id); onA.HostAccess != (HostAccess{view, operate}) || onB.HostAccess != (HostAccess{operate, view}) {
		t.Errorf("access: a %+v, b %+v", onA.HostAccess, onB.HostAccess)
	}
	for _, h := range []*host{a, b} {
		if got, err := h.echo(id); err != nil || got != id+" hi" {
			t.Errorf("tunnel of %s: %q %v", h.id, got, err)
		}
	}
	if l, err := b.db.HostLink(id); err != nil || l.Ticket != "" {
		t.Errorf("b kept the ticket: %v", err)
	}
	if _, err := a.inv.ConfirmPairing(id); err == nil {
		t.Error("confirmed twice")
	}
}

func TestUnconfirmedPairingsEnd(t *testing.T) {
	most := HostAccess{Access: operate, Grants: operate}
	t.Run("declined", func(t *testing.T) {
		a, b, _, id := claimed(t, newFabric(), most, most)
		if err := a.inv.HandleAction(PairPrefix+id, "decline"); err != nil {
			t.Fatal(err)
		}
		bothEnd(t, a, b, id, store.PeerLinkRevoked, store.HostLinkDeclined)
	})
	t.Run("cancelled", func(t *testing.T) {
		a, b, phrase, id := claimed(t, newFabric(), most, most)
		if _, err := b.inv.Unpair(id); err != nil {
			t.Fatal(err)
		}
		bothEnd(t, a, b, id, store.PeerLinkPeerRevoked, store.PeerLinkRevoked)
		if _, err := b.inv.PairRedeem(context.Background(), phrase, most); err == nil {
			t.Error("claimed again with a cancelled phrase")
		}
	})
	t.Run("not answered", func(t *testing.T) {
		a, b, _, id := claimed(t, newFabric(), most, most)
		a.clock.Advance(pairLifetime)
		b.clock.Advance(pairLifetime)
		if _, err := a.inv.ConfirmPairing(id); err == nil {
			t.Error("confirmed too late")
		}
		eventually(t, "both claims to go", func() bool {
			a.inv.Wake()
			b.inv.Wake()
			onA, _ := a.db.HostLink(id)
			onB, _ := b.db.HostLink(id)
			return onA == nil && onB == nil && a.pairQuestion(id) == ""
		})
	})
}

// a restarts before it confirms, and b is away when it does.
func TestClaimSurvivesRestartAndAbsence(t *testing.T) {
	most := HostAccess{Access: operate, Grants: operate}
	a, b, _, id := claimed(t, newFabric(), most, most)
	b.tr.set(true)
	a.notes.Remove(PairPrefix + id)
	restarted := New(Options{Store: a.db, Messaging: a.msg, Transport: a.tr, Federation: a.fed, Rendezvous: a.inv.rdv, Notifications: a.notes, Now: a.clock.Now})
	if _, err := restarted.tendHosts(a.clock.Now(), map[string]bool{}); err != nil || a.pairQuestion(id) == "" {
		t.Fatalf("not asked again after a restart: %v", err)
	}
	if i, err := a.inv.ConfirmPairing(id); err != nil || i.State != store.HostLinkConfirmed {
		t.Fatalf("confirm: %+v %v", i, err)
	}
	if _, err := a.echo(id); err == nil {
		t.Error("the link is active before b knows")
	}
	b.tr.set(false)
	eventually(t, "the link", func() bool {
		b.inv.Wake()
		return a.hostLink(id).State == store.PeerLinkActive && b.hostLink(id).State == store.PeerLinkActive
	})
}

func TestPairingPhraseIsPublishedUntilClaimed(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	phrase, _ := a.pairPhrase(HostAccess{Access: view})
	a.clock.Advance(republishEvery)
	a.inv.Wake()
	eventually(t, "the second publication", func() bool { puts, _ := f.dht.counts(); return puts == 2 })
	if _, err := b.inv.PairRedeem(context.Background(), phrase, HostAccess{Grants: view}); err != nil {
		t.Fatal(err)
	}
	links, err := a.db.HostLinks()
	if err != nil || len(links) != 1 {
		t.Fatalf("links = %+v, %v", links, err)
	}
	if open := openPhrases(a.clock.Now(), nil, links); len(open) != 0 {
		t.Error("a used phrase would be published again")
	}
}

func TestPhraseOfTheOtherKind(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	a.agent("a")
	b.agent("b")
	invite, _ := a.createPhrase("a", Scope{Lifetime: time.Hour})
	pairing, _ := a.pairPhrase(HostAccess{Access: view})
	ctx := context.Background()
	for range 2 { // looked up, and then remembered
		if _, err := b.inv.PairCheck(ctx, invite); !errors.Is(err, errAgentPhrase) {
			t.Errorf("agent phrase in Fleet View: %v", err)
		}
		if _, err := b.inv.PairRedeem(ctx, invite, HostAccess{Grants: view}); !errors.Is(err, errAgentPhrase) {
			t.Errorf("agent phrase redeemed in Fleet View: %v", err)
		}
		if _, err := b.inv.Redeem(ctx, pairing, "b", "", Scope{}); !errors.Is(err, errHostPhrase) {
			t.Errorf("host phrase redeemed for an agent: %v", err)
		}
	}
}
