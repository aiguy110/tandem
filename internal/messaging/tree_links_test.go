package messaging

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/session"
)

// linkedPair is a parent with agent alice and a child with agent bob, over
// real federation with the default policies.
type linkedPair struct {
	parent, child *fedNode
	alice, bob    *session.Session
	aliceAd       *fakeAdapter
	bobAd         *fakeAdapter
}

func startLinkedPair(t *testing.T) linkedPair {
	t.Helper()
	p := linkedPair{}
	p.parent, p.child = startParentChild(t, nil)
	p.aliceAd, p.bobAd = p.parent.addSession("alice", "alice"), p.child.addSession("bob", "bob")
	p.aliceAd.autoEnd, p.bobAd.autoEnd = true, true
	p.alice, p.bob = p.parent.sessions.Get("alice"), p.child.sessions.Get("bob")
	eventually(t, "the child to see the parent", func() bool {
		_, ok := p.child.svc.remoteHost(p.parent.fed.SelfID())
		return ok
	})
	return p
}

func (p linkedPair) aliceRef() string { return "@session:" + p.parent.fed.SelfID() + "/alice" }
func (p linkedPair) bobRef() string   { return "@session:" + p.child.fed.SelfID() + "/bob" }

func canMessage(t *testing.T, from *fedNode, session, to string) (listed, can bool) {
	t.Helper()
	from.svc.invalidateDirectory()
	entries, err := from.svc.Directory(context.Background(), session, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Address.Agent == to {
			return true, e.CanMessage
		}
	}
	return false, false
}

func (p linkedPair) requireLinked(t *testing.T, want bool) {
	t.Helper()
	if listed, can := canMessage(t, p.parent, "alice", "bob"); !listed || can != want {
		t.Fatalf("parent directory: bob listed=%v canMessage=%v, want canMessage=%v", listed, can, want)
	}
	if listed, can := canMessage(t, p.child, "bob", "alice"); !listed || can != want {
		t.Fatalf("child directory: alice listed=%v canMessage=%v, want canMessage=%v", listed, can, want)
	}
}

// decideOnParent answers the approval on alice, and fails if bob got one.
func (p linkedPair) decideOnParent(t *testing.T, option string) {
	t.Helper()
	eventually(t, "approval on the parent", func() bool { return len(p.alice.PendingApprovals()) == 1 })
	if got := p.bob.PendingApprovals(); len(got) != 0 {
		t.Fatalf("approval shown on the child: %+v", got)
	}
	if err := p.alice.RespondPermission(p.alice.PendingApprovals()[0].ReqID, option); err != nil {
		t.Fatal(err)
	}
}

func (p linkedPair) requireConversation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	p.requireLinked(t, true)
	if _, err := p.child.svc.Send(ctx, "bob", p.aliceRef(), "from below", ""); err != nil {
		t.Fatalf("child -> parent: %v", err)
	}
	if _, err := p.parent.svc.Send(ctx, "alice", p.bobRef(), "from above", ""); err != nil {
		t.Fatalf("parent -> child: %v", err)
	}
	eventually(t, "both messages", func() bool { return sawText(p.aliceAd, "from below") && sawText(p.bobAd, "from above") })
}

func TestChildSeesParentDirectoryButNotItsSessions(t *testing.T) {
	p := startLinkedPair(t)
	p.requireLinked(t, false)
	h, _ := p.child.svc.remoteHost(p.parent.fed.SelfID())
	if len(h.Snapshot) != 0 {
		t.Fatalf("the parent's sessions were sent to the child: %s", h.Snapshot)
	}
	for _, typ := range []string{"list_agents", "subscribe", "list_sessions", "search_sessions", "set_agent_link", "permission_response", "prompt"} {
		_, err := p.child.fed.Call(context.Background(), h.ID, json.RawMessage(`{"t":"`+typ+`"}`))
		if !federation.IsAccessDenied(err) {
			t.Errorf("%s on the parent: %v", typ, err)
		}
	}
}

func TestParentRequestIsApprovedOnlyOnParent(t *testing.T) {
	p := startLinkedPair(t)
	ctx := context.Background()
	if res, err := p.parent.svc.RequestLink(ctx, "alice", p.bobRef(), "coordinate"); err != nil || res.Status != StatusPending {
		t.Fatalf("request = %+v, %v", res, err)
	}
	// An approval claimed by the child changes nothing.
	env := p.child.svc.linkOutcomeEnvelope(p.child.addr("bob"), p.parent.addr("alice"), true, "")
	if res := p.parent.svc.Deliver(ctx, p.child.fed.SelfID(), env); res.Error != ErrAccessDenied {
		t.Fatalf("approval from the child = %+v", res)
	}
	p.requireLinked(t, false)
	p.decideOnParent(t, "allow")
	eventually(t, "alice told", func() bool { return sawText(p.aliceAd, `event="link_approved"`) })
	p.requireConversation(t)
	// Asking again confirms the link without another approval.
	if res, err := p.parent.svc.RequestLink(ctx, "alice", p.bobRef(), "again"); err != nil || res.Status != "approved" {
		t.Fatalf("repeat = %+v, %v", res, err)
	}
}

func TestParentRequestDeniedOnParentLinksNothing(t *testing.T) {
	p := startLinkedPair(t)
	done := make(chan LinkRequestResult, 1)
	go func() {
		res, _ := p.parent.svc.RequestLinkWait(context.Background(), "alice", p.bobRef(), "coordinate")
		done <- res
	}()
	p.decideOnParent(t, "deny")
	if res := <-done; res.Status != "denied" {
		t.Fatalf("result = %+v", res)
	}
	p.requireLinked(t, false)
}

func TestChildRequestIsApprovedOnlyOnParent(t *testing.T) {
	p := startLinkedPair(t)
	ctx := context.Background()
	if _, err := p.child.svc.Send(ctx, "bob", p.aliceRef(), "hi", ""); rejectionCode(err) != ErrNoLink {
		t.Fatalf("before the link: %v", err)
	}
	if _, err := p.child.svc.RequestLink(ctx, "bob", p.aliceRef(), "coordinate"); err != nil {
		t.Fatal(err)
	}
	p.requireLinked(t, false)
	p.decideOnParent(t, "allow")
	eventually(t, "bob told", func() bool { return sawText(p.bobAd, `event="link_approved"`) })
	p.requireConversation(t)
}

func TestMentionOnChildRaisesApprovalOnParent(t *testing.T) {
	p := startLinkedPair(t)
	if _, err := p.bob.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "ask " + p.aliceRef()}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "approval on the parent", func() bool { return len(p.alice.PendingApprovals()) == 1 })
	p.requireLinked(t, false)
	p.decideOnParent(t, "allow")
	eventually(t, "bob told", func() bool { return sawText(p.bobAd, `event="link_approved"`) })
	p.requireConversation(t)
	// A second mention finds the link and asks nobody.
	p.child.svc.linkMentioned(p.bob, []string{p.aliceRef()})
	if got := p.alice.PendingApprovals(); len(got) != 0 {
		t.Fatalf("approval for an existing link: %+v", got)
	}
}

func TestChildUserCannotGrantParentLink(t *testing.T) {
	p := startLinkedPair(t)
	from := p.parent.addr("alice")
	if err := p.child.svc.SetLink("bob", LinkInput{From: from}); err == nil || !strings.Contains(err.Error(), "only be approved there") {
		t.Fatalf("link set by the child's user: %v", err)
	}
	// An older parent still sends its request down; nothing is raised for it.
	if res := p.child.svc.HandleLinkRequest(context.Background(), from.Host, from, p.child.addr("bob"), "why"); res.Error != ErrAccessDenied {
		t.Fatalf("request raised on the child: %+v", res)
	}
	if got := p.bob.PendingApprovals(); len(got) != 0 {
		t.Fatalf("approvals = %+v", got)
	}
	// Set from the parent, the link may then be paused by the child's user.
	if err := p.child.svc.SetLink("bob", LinkInput{From: from, Origin: from.Host}); err != nil {
		t.Fatal(err)
	}
	if err := p.child.svc.SetLink("bob", LinkInput{From: from, Paused: true}); err != nil {
		t.Fatalf("pausing an existing link: %v", err)
	}
}

func TestParentApprovalSurvivesRestart(t *testing.T) {
	net := newNet()
	net.parent["child"] = "parent"
	net.setLevel("parent", "child", federation.LevelAdmin)
	parent := newTestHost(t, "parent", hostOpts{net: net})
	child := newTestHost(t, "child", hostOpts{net: net, clock: parent.clock})
	alice, _ := parent.addSession("alice", "alice")
	child.addSession("bob", "bob")
	ctx := context.Background()
	parent.svc.Start(ctx)
	if _, err := parent.svc.RequestLink(ctx, "alice", "child~bob", "coordinate"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "approval", func() bool { return len(alice.PendingApprovals()) == 1 })
	parent.restart(net)
	parent.svc.Start(ctx)
	t.Cleanup(func() { parent.svc.Close(); child.svc.Close() })
	eventually(t, "approval after restart", func() bool { return len(alice.PendingApprovals()) == 1 })
	if err := alice.RespondPermission(alice.PendingApprovals()[0].ReqID, "allow"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "links both ways", func() bool {
		return hasLinkFrom(child, "bob", parent.addr("alice"), "") && hasLinkFrom(parent, "alice", child.addr("bob"), SourceApproval)
	})
}
