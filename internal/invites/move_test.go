package invites

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
)

const parentURL = "http://parent.example"

// inTree returns a parent and its child, which dials it. grants is what the
// child lets the parent do; the parent lets the child do nothing but message.
func inTree(t *testing.T, grants federation.Level) (parent, child *host) {
	t.Helper()
	f := newFabric()
	parent, child = f.host(t, "parent", "epp"), f.host(t, "child", "epc")
	join := func(h, peer *host, side string, access, grants federation.Level) {
		h.fleet[peer.id] = strings.ToUpper(peer.id)
		h.fed.mu.Lock()
		defer h.fed.mu.Unlock()
		h.fed.peers[peer.id] = peer
		h.fed.tree = append(h.fed.tree, federation.TreeLink{HostID: peer.id, Name: strings.ToUpper(peer.id), Side: side, Address: peer.id, Connected: true, Access: access, Grants: grants})
	}
	join(parent, child, store.TreeChild, grants, federation.LevelDirectory)
	join(child, parent, store.TreeParent, federation.LevelDirectory, grants)
	if err := parent.db.UpsertFederationChild(store.FederationChild{ID: "child", Credential: "secret", Status: "connected"}); err != nil {
		t.Fatal(err)
	}
	if err := child.db.SaveFederationParent(store.FederationParent{URL: parentURL, HostID: "child", Credential: "secret"}); err != nil {
		t.Fatal(err)
	}
	return parent, child
}

func (h *host) inFleet() bool {
	h.t.Helper()
	child, err := h.db.FederationChild("child")
	if err != nil {
		h.t.Fatal(err)
	}
	parent, err := h.db.FederationParent()
	if err != nil {
		h.t.Fatal(err)
	}
	return child != nil || parent != nil
}

// question returns the text of h's one notification, "" without one.
func (h *host) question() string {
	for _, n := range h.notes.List() {
		return n.Title + "\n" + n.Message
	}
	return ""
}

func requireMoved(t *testing.T, parent, child *host, id string, onParent HostAccess) {
	t.Helper()
	eventually(t, "the move", func() bool {
		return parent.hostLink(id).State == store.PeerLinkActive && child.hostLink(id).State == store.PeerLinkActive && !child.hostLink(id).PeerUnaware
	})
	if a, b := parent.hostLink(id).HostAccess, child.hostLink(id).HostAccess; a != onParent || b != onParent.mirrored() {
		t.Errorf("access: parent %+v, child %+v", a, b)
	}
	if parent.inFleet() || child.inFleet() {
		t.Error("the tree link is still stored")
	}
	if id, err := child.db.FederationIdentity(); err != nil || id != "child" {
		t.Errorf("the child's host ID is now %q %v", id, err)
	}
	moved, err := child.db.MovedTreeLinks()
	if err != nil || !moved[store.TreeParent][parentURL] {
		t.Errorf("the child may dial its parent again: %v %v", moved, err)
	}
	for _, h := range []*host{parent, child} {
		eventually(t, "federation to hear of it", func() bool { h.fed.mu.Lock(); defer h.fed.mu.Unlock(); return len(h.fed.moved) == 1 })
	}
}

func TestMoveOfAdministeredChildNeedsNoAnswer(t *testing.T) {
	parent, child := inTree(t, admin)
	want := HostAccess{Access: admin, Grants: none}
	l, err := parent.inv.Move(context.Background(), "child", want)
	if err != nil {
		t.Fatal(err)
	}
	requireMoved(t, parent, child, l.ID, want)
	if q := child.question() + parent.question(); q != "" {
		t.Errorf("asked: %s", q)
	}
	// The child's name is not taken by its own old entry in the fleet.
	if n := parent.hostLink(l.ID).PeerName; n != "CHILD" {
		t.Errorf("the parent calls it %q", n)
	}
	// Unpairing does not bring the old link back.
	if _, err := parent.inv.Unpair(l.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the child to hear", func() bool { return child.hostLink(l.ID).State == store.PeerLinkEnded })
	if parent.inFleet() || child.inFleet() {
		t.Error("unpairing restored the tree link")
	}
}

func TestMoveAsksTheOtherUser(t *testing.T) {
	ctx := context.Background()
	parent, child := inTree(t, operate)
	want := HostAccess{Access: view, Grants: operate} // from the child
	l, err := child.inv.Move(ctx, "parent", want)
	if err != nil {
		t.Fatal(err)
	}
	if l.State != store.PeerLinkIssued || l.PeerName != "PARENT" || l.Replaces != store.TreeParent {
		t.Fatalf("pending: %+v", l)
	}
	eventually(t, "the question", func() bool { return parent.question() != "" })
	if q := parent.question(); !strings.Contains(q, "CHILD") || !strings.Contains(q, "gets view access here") && !strings.Contains(q, "gets operate access") {
		t.Errorf("question: %s", q)
	}
	if !parent.inFleet() || !child.inFleet() {
		t.Fatal("the tree link went before the answer")
	}
	// One move at a time, from either end.
	if _, err := child.inv.Move(ctx, "parent", want); err == nil {
		t.Error("started a second move")
	}
	if _, err := parent.inv.Move(ctx, "child", want); err == nil {
		t.Error("started an opposite move")
	}
	if err := parent.inv.HandleAction(MovePrefix+l.ID, "accept"); err != nil {
		t.Fatal(err)
	}
	requireMoved(t, parent, child, l.ID, want.mirrored())
	if q := parent.question(); q != "" {
		t.Errorf("still asked: %s", q)
	}
}

func TestMoveGivenUp(t *testing.T) {
	ctx := context.Background()
	want := HostAccess{Access: operate, Grants: operate}
	parent, child := inTree(t, operate)
	start := func() string {
		t.Helper()
		l, err := parent.inv.Move(ctx, "child", want)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "the question", func() bool { return strings.Contains(child.question(), "PARENT") })
		return l.ID
	}
	id := start()
	if err := child.inv.HandleAction(MovePrefix+id, "decline"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the parent to hear", func() bool { return parent.hostLink(id).EndReason == store.HostLinkDeclined })

	id = start()
	if _, err := parent.inv.Unpair(id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the question to go", func() bool { return child.question() == "" && child.hostLink(id).State == store.PeerLinkEnded })

	id = start()
	for _, h := range []*host{parent, child} {
		h.clock.Advance(pairLifetime + time.Second)
		h.inv.Wake()
	}
	eventually(t, "the question to expire", func() bool { return child.question() == "" })
	if err := child.inv.HandleAction(MovePrefix+id, "accept"); err == nil {
		t.Error("accepted an expired request")
	}
	if !parent.inFleet() || !child.inFleet() {
		t.Error("the tree link is gone")
	}
}

func TestRemovedChildLosesItsMoveAndItsMessages(t *testing.T) {
	parent, child := inTree(t, view)
	l, err := parent.inv.Move(context.Background(), "child", HostAccess{Access: view})
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"child", "behind", "elsewhere"} {
		if _, err := parent.db.UpsertAgentMsgLink(store.AgentMsgLink{ID: from, FromHost: from, FromAgent: "a", ToSession: "s", Delivery: "steer"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := child.inv.RemoveChild("parent"); err == nil {
		t.Error("a parent was removed")
	}
	if err := parent.inv.RemoveChild("child"); err != nil {
		t.Fatal(err)
	}
	if s := parent.hostLink(l.ID).State; s != store.PeerLinkEnded {
		t.Errorf("the move is %s", s)
	}
	links, err := parent.db.AllAgentMsgLinks()
	if err != nil || len(links) != 1 || links[0].FromHost != "elsewhere" {
		t.Errorf("links %+v %v", links, err)
	}
}

func TestMoveKeepsTheOldLinkUntilIrohWorks(t *testing.T) {
	parent, child := inTree(t, admin)
	parent.tr.set(true)
	l, err := parent.inv.Move(context.Background(), "child", HostAccess{Access: admin})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a first try", func() bool {
		child.inv.mu.Lock()
		defer child.inv.mu.Unlock()
		_, down := child.inv.coolDown["epp"]
		return down
	})
	if child.hostLink(l.ID).State != store.HostLinkAccepted || !parent.inFleet() || !child.inFleet() {
		t.Fatalf("without Iroh: %+v", child.hostLink(l.ID))
	}
	// The parent may finish first and dial before the child has the answer.
	// "ended" would make it end the new link.
	header := http.Header{}
	header.Set(grantHeader, l.ID)
	header.Set(hostHeader, "parent")
	var we *wireError
	if _, err := child.inv.mayTunnel("epp", header); !errors.As(err, &we) || we.Code != codeFailed {
		t.Errorf("early tunnel: %v", err)
	}
	if _, err := child.inv.serveHostGrant(context.Background(), "epp", hostGrant{Grant: l.ID, Access: view}); !errors.As(err, &we) || we.Code != codeFailed {
		t.Errorf("early level change: %v", err)
	}
	parent.tr.set(false)
	eventually(t, "the next try", func() bool { child.inv.Wake(); return child.hostLink(l.ID).State == store.PeerLinkActive })
	requireMoved(t, parent, child, l.ID, HostAccess{Access: admin})
}

func TestMoveSurvivesLostAnswers(t *testing.T) {
	parent, child := inTree(t, admin)
	child.tr.mu.Lock()
	child.tr.cut = 2 // the redemption, after the check
	child.tr.mu.Unlock()
	l, err := parent.inv.Move(context.Background(), "child", HostAccess{Access: admin})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the parent's half", func() bool { return parent.hostLink(l.ID).State == store.PeerLinkActive })
	// The ticket's deadline passes before the child can ask again.
	parent.clock.Advance(pairLifetime + time.Second)
	eventually(t, "the child's half", func() bool { child.inv.Wake(); return child.hostLink(l.ID).State == store.PeerLinkActive })
	requireMoved(t, parent, child, l.ID, HostAccess{Access: admin})

	// The move cuts the link the answer to the offer travels on.
	parent, child = inTree(t, admin)
	parent.fed.lose = true
	got, err := parent.inv.Move(context.Background(), "child", HostAccess{Access: admin})
	if err == nil {
		requireMoved(t, parent, child, got.ID, HostAccess{Access: admin})
		return
	}
	// The ticket was withdrawn first, so neither host may have moved.
	eventually(t, "the child to give up", func() bool { return child.question() != "" })
	if !parent.inFleet() || !child.inFleet() {
		t.Error("the tree link is gone after a failed move")
	}
}

func TestMoveTicketIsForOneHost(t *testing.T) {
	ctx := context.Background()
	parent, child := inTree(t, operate)
	other := (&fabric{eps: parent.tr.f.eps}).host(t, "other", "epo")
	if _, err := parent.inv.Move(ctx, "child", HostAccess{Access: operate}); err != nil {
		t.Fatal(err)
	}
	links, err := child.db.HostLinks()
	if err != nil || len(links) != 1 {
		t.Fatal(links, err)
	}
	if _, err := other.inv.PairRedeem(ctx, links[0].Ticket, HostAccess{Grants: operate}); err == nil {
		t.Error("another host redeemed the ticket")
	}
	// Only the hosts of a tree link can ask, and only connected ones be asked.
	if _, err := child.inv.OfferMove(ctx, "other", links[0].Ticket, HostAccess{Access: operate}); err == nil {
		t.Error("took an offer from a host that is not linked")
	}
	if err := child.inv.CancelMove("other", links[0].ID); err == nil {
		t.Error("another host cancelled the move")
	}
	if _, err := other.inv.Move(ctx, "child", HostAccess{Access: operate}); err == nil {
		t.Error("moved a link that does not exist")
	}
	parent.fed.mu.Lock()
	parent.fed.tree[0].Connected = false
	parent.fed.mu.Unlock()
	if _, err := parent.inv.Move(ctx, "child", HostAccess{Access: operate}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("moved the link of an offline host: %v", err)
	}
	if !parent.inFleet() || !child.inFleet() {
		t.Error("the tree link is gone")
	}
}
