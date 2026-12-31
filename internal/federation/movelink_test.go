package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// moveLink replaces a tree link of s with a host link, as a redeemed move
// ticket does.
func moveLink(t *testing.T, s *Service, hostID, side string) {
	t.Helper()
	id, now := "move-"+hostID, time.Now().UnixMilli()
	if err := s.store.AddHostTicket(store.HostLink{ID: id, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, Verifier: []byte("v"), PeerHost: hostID, Replaces: side, Access: "admin", Granted: "none", CreatedAt: now, ExpiresAt: now + 60_000}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.RedeemHostTicket(id, []byte("v"), "admin", "none", store.IrohPeer{EndpointID: "ep-" + hostID, HostID: hostID, Name: hostID}, now); err != nil {
		t.Fatal(err)
	}
	s.SetPeerTransport(&pairedPeers{service: s, links: []Peer{{GrantID: id, HostID: hostID, Name: hostID, EndpointID: "ep-" + hostID, Granted: LevelView}}})
	s.LinkMoved(hostID, side)
}

func treeLinkTo(s *Service, hostID string) *TreeLink {
	for _, l := range s.TreeLinks() {
		if l.HostID == hostID {
			return &l
		}
	}
	return nil
}

// inTree counts the hosts that s has through its parent or children.
func inTree(s *Service) (n int) {
	for _, h := range s.Hosts() {
		if h.Link == "" {
			n++
		}
	}
	return n
}

func TestTreeLinksDescribeBothEnds(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelOperate}}, Policy{{From: AncestorsSubject, Level: LevelView}}, Policy{{From: "*", Level: LevelView}})
	var up *TreeLink
	eventuallyTest(t, "alpha's links", func() bool {
		up = treeLinkTo(f.alpha, f.rootID)
		return up != nil && len(up.Behind) == 1
	})
	if up.Side != store.TreeParent || !up.Connected || up.Name != "root" || up.Access != LevelOperate || up.Grants != LevelView || up.Behind[0] != "beta" {
		t.Errorf("parent of alpha: %+v", up)
	}
	if _, err := callAck(t, f.alpha, up.Address, "agent_directory"); err != nil {
		t.Errorf("the parent's address does not reach it: %v", err)
	}
	if links := f.alpha.TreeLinks(); len(links) != 1 {
		t.Errorf("alpha lists hosts behind its parent: %+v", links)
	}
	if links := f.root.TreeLinks(); len(links) != 2 {
		t.Errorf("links of root: %+v", links)
	}
	down := treeLinkTo(f.root, f.alphaID)
	if down == nil || down.Side != store.TreeChild || down.Address != f.alphaID || down.Access != LevelView || down.Grants != LevelOperate || len(down.Behind) != 0 {
		t.Errorf("child of root: %+v", down)
	}
}

func TestMovedLinkIsNotUsedAgain(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelOperate}}, nil, nil)
	eventuallyTest(t, "alpha sees root", func() bool { return treeLinkTo(f.alpha, f.rootID) != nil })
	old, err := f.alpha.store.FederationParent()
	if err != nil || old == nil {
		t.Fatal(old, err)
	}

	// The two hosts switch one after the other. In between, the child still
	// dials with a credential that is no longer good.
	moveLink(t, f.root, f.alphaID, store.TreeChild)
	if treeLinkTo(f.root, f.alphaID) != nil {
		t.Error("root still lists the link")
	}
	time.Sleep(100 * time.Millisecond)
	moveLink(t, f.alpha, f.rootID, store.TreeParent)

	time.Sleep(200 * time.Millisecond)
	f.root.mu.Lock()
	tunnel := f.root.tunnels[f.alphaID]
	f.root.mu.Unlock()
	if child, err := f.root.store.FederationChild(f.alphaID); tunnel != nil || child != nil || err != nil {
		t.Errorf("alpha is back in the tree: tunnel=%v row=%+v %v", tunnel, child, err)
	}
	for _, n := range f.rootCenter.List() {
		if strings.HasPrefix(n.ID, "federation-registration-") {
			t.Errorf("alpha asked to join again: %+v", n)
		}
	}
	if id := f.alpha.SelfID(); id != f.alphaID {
		t.Errorf("alpha is now %q, was %q", id, f.alphaID)
	}
	if f.alpha.HasParent() || f.alpha.IsAncestor(f.rootID) || len(f.alpha.TreeLinks()) != 0 || inTree(f.alpha) != 0 {
		t.Errorf("alpha still has a parent: %+v", f.alpha.Hosts())
	}
	if _, err := callAck(t, f.root, f.betaID, "ping"); err != nil {
		t.Errorf("the link with beta broke: %v", err)
	}

	// A restart with the same setting does not bring the link back, and the
	// setting counts again once it was removed.
	start := func(parentURL string) *Service {
		t.Helper()
		s, err := New(Options{Store: f.alpha.store, ParentURL: parentURL, Name: "alpha", Local: f.alphaLocal, PollInterval: 10 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	again := start(old.URL)
	if again.HasParent() || again.SelfID() != f.alphaID {
		t.Errorf("after a restart: parent=%v id=%q", again.HasParent(), again.SelfID())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := again.RunParentLink(ctx); err != nil || ctx.Err() != nil {
		t.Errorf("the restarted daemon dials its former parent: %v", err)
	}
	start("")
	if !start(old.URL).HasParent() {
		t.Error("a setting that was removed and added again is ignored")
	}
}

func TestMovedChildIsNotDialledAgain(t *testing.T) {
	var dials atomic.Int32
	childStore, parentStore := openStore(t), openStore(t)
	child, _ := adoptionChild(t, Options{Store: childStore, JoinToken: "token"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		child.ServeHTTP(w, r)
	}))
	defer server.Close()
	link := ChildLink{URL: server.URL, JoinToken: "token"}
	parent, _ := runAdoptingParent(t, parentStore, link)
	eventuallyTest(t, "the adoption", func() bool { return connectedHost(parent) != nil && len(child.TreeLinks()) == 1 })
	childID, parentID := child.SelfID(), parent.SelfID()

	moveLink(t, parent, childID, store.TreeChild)
	moveLink(t, child, parentID, store.TreeParent)
	before := dials.Load()
	time.Sleep(200 * time.Millisecond)
	if n := dials.Load(); n != before {
		t.Errorf("the parent dialled its former child %d times", n-before)
	}
	if child.SelfID() != childID || child.HasParent() || inTree(parent) != 0 {
		t.Errorf("child id=%q parent=%v; parent's hosts %+v", child.SelfID(), child.HasParent(), parent.Hosts())
	}
	restarted, err := New(Options{Store: parentStore, Name: "workstation", Children: []ChildLink{link}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	restarted.RunChildLinks(ctx)
	if ctx.Err() != nil || dials.Load() != before {
		t.Error("the restarted parent dials its former child")
	}
}

func TestRemovedChildMustAskAgain(t *testing.T) {
	f := startUpstreamFleet(t, nil, nil, nil)
	if l := treeLinkTo(f.root, f.alphaID); l == nil || l.LastSeen == 0 || l.Dialed {
		t.Fatalf("link before: %+v", l)
	}
	if err := f.root.SetHostName(f.alphaID, "attic"); err != nil {
		t.Fatal(err)
	}
	f.root.mu.Lock()
	f.root.topologies[f.alphaID] = []Host{{ID: "behind", NodeID: "behind"}, {ID: f.betaID, NodeID: f.betaID}}
	f.root.mu.Unlock()
	gone, err := f.root.RemoveChild(f.alphaID)
	if err != nil {
		t.Fatal(err)
	}
	// beta is still a child of its own.
	if len(gone) != 2 || gone[0] != f.alphaID || gone[1] != "behind" {
		t.Errorf("gone: %v", gone)
	}
	if treeLinkTo(f.root, f.alphaID) != nil || treeLinkTo(f.root, f.betaID) == nil || f.root.HostNames()[f.alphaID] != "" {
		t.Errorf("after: %+v, names %v", f.root.TreeLinks(), f.root.HostNames())
	}
	eventuallyTest(t, "alpha to ask again", func() bool {
		for _, n := range f.rootCenter.List() {
			if n.ID == "federation-registration-"+f.alphaID {
				return true
			}
		}
		return false
	})
	if _, err := f.root.RemoveChild(f.alphaID); err == nil {
		t.Error("a host that waits for approval was removed")
	}
	if _, err := f.alpha.RemoveChild(f.rootID); err == nil {
		t.Error("a parent was removed")
	}
}

func TestDialedChildIsNotRemoved(t *testing.T) {
	child, server := adoptionChild(t, Options{JoinToken: "token"})
	parentStore := openStore(t)
	parent, stop := runAdoptingParent(t, parentStore, ChildLink{URL: server.URL, JoinToken: "token"})
	eventuallyTest(t, "the adoption", func() bool { return connectedHost(parent) != nil })
	id := child.SelfID()
	if l := treeLinkTo(parent, id); l == nil || !l.Dialed {
		t.Errorf("link: %+v", l)
	}
	if _, err := parent.RemoveChild(id); err == nil || treeLinkTo(parent, id) == nil {
		t.Errorf("a configured child was removed: %v", err)
	}
	stop()
	// Once the configuration no longer names it, it can be.
	restarted, err := New(Options{Store: parentStore, Name: "workstation"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.RemoveChild(id); err != nil {
		t.Fatal(err)
	}
	if a, err := parentStore.FederationAdoption(server.URL); err != nil || a != nil || len(restarted.TreeLinks()) != 0 {
		t.Errorf("adoption %+v %v, links %+v", a, err, restarted.TreeLinks())
	}
}

// A host's access is its own: neither end of a tree link may speak for a host
// that has a link of its own with this daemon.
func TestLinkedHostsCannotBeImpersonated(t *testing.T) {
	f := startUpstreamFleet(t, Policy{{From: "*", Level: LevelOperate}}, Policy{{From: "leaf-*", Level: LevelAdmin}, {From: AncestorsSubject, Level: LevelView}}, nil)
	eventuallyTest(t, "alpha sees root", func() bool { return treeLinkTo(f.alpha, f.rootID) != nil })
	if err := f.alpha.store.UpsertFederationChild(store.FederationChild{ID: "leaf-1a2b3c", Name: "leaf", Credential: "secret", Status: "offline"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(WithOrigin(context.Background(), "leaf-1a2b3c"), 5*time.Second)
	defer cancel()
	if _, err := f.root.Call(ctx, f.alphaID, json.RawMessage(`{"t":"spawn_agent"}`)); err == nil || !strings.Contains(err.Error(), "does not come through") {
		t.Errorf("root acted as alpha's child: %v", err)
	}
	// Even when a child lists the host as its own.
	f.root.mu.Lock()
	f.root.topologies[f.alphaID] = append(f.root.topologies[f.alphaID], Host{ID: f.betaID, NodeID: f.betaID, Route: []string{f.betaID}})
	f.root.mu.Unlock()
	if got := f.root.childOrigin(f.alphaID, f.betaID); got != f.alphaID {
		t.Errorf("alpha spoke for beta: %q", got)
	}
}
