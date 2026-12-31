package messaging

import (
	"context"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
)

func promptAndFinish(t *testing.T, h *testHost, sessionID, text string) {
	t.Helper()
	h.adapters[sessionID].release()
	if _, err := h.sessions.Get(sessionID).Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}}); err != nil {
		t.Fatal(err)
	}
}

func hasLinkFrom(h *testHost, to string, from Address, source string) bool {
	view, err := h.svc.Links(to)
	if err != nil {
		return false
	}
	for _, l := range view.Links {
		if l.From.Same(from) && (source == "" || l.Source == source) {
			return true
		}
	}
	return false
}

func TestMentionLinksLocalAgentsBothWays(t *testing.T) {
	a := newTestHost(t, "hostA", hostOpts{})
	a.addSession("alice", "alice")
	a.addSession("bob", "bob")
	ctx := context.Background()
	a.svc.Start(ctx)
	t.Cleanup(a.svc.Close)

	promptAndFinish(t, a, "alice", "please ask @session:HOSTA/bob about the schema.")
	eventually(t, "links both ways", func() bool {
		return hasLinkFrom(a, "bob", a.addr("alice"), SourceMention) && hasLinkFrom(a, "alice", a.addr("bob"), SourceMention)
	})
	if _, err := a.svc.Send(ctx, "alice", "@session:HOSTA/bob", "hi", ""); err != nil {
		t.Fatalf("alice -> bob: %v", err)
	}
	if _, err := a.svc.Send(ctx, "bob", "@session:HOSTA/alice", "hi", ""); err != nil {
		t.Fatalf("bob -> alice: %v", err)
	}
}

func TestMentionKeepsExistingLinkSettings(t *testing.T) {
	a := newTestHost(t, "hostA", hostOpts{})
	a.addSession("alice", "alice")
	a.addSession("bob", "bob")
	a.svc.Start(context.Background())
	t.Cleanup(a.svc.Close)
	if err := a.svc.SetLink("bob", LinkInput{From: a.addr("alice"), Paused: true}); err != nil {
		t.Fatal(err)
	}
	promptAndFinish(t, a, "alice", "@session:HOSTA/bob")
	eventually(t, "reverse link", func() bool { return hasLinkFrom(a, "alice", a.addr("bob"), SourceMention) })
	view, _ := a.svc.Links("bob")
	if len(view.Links) != 1 || !view.Links[0].Paused || view.Links[0].Source != SourceUser {
		t.Fatalf("existing link changed: %+v", view.Links)
	}
}

func TestMentionLinksRemoteAgentWithOperateAccess(t *testing.T) {
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	net.setLevel("hostA", "hostB", federation.LevelOperate)
	a.addSession("alice", "alice")
	b.addSession("bob", "bob")
	ctx := context.Background()
	a.svc.Start(ctx)
	b.svc.Start(ctx)
	t.Cleanup(func() { a.svc.Close(); b.svc.Close() })

	promptAndFinish(t, a, "alice", "check with @session:HOSTB/bob")
	eventually(t, "links both ways", func() bool {
		return hasLinkFrom(b, "bob", a.addr("alice"), SourceUser) && hasLinkFrom(a, "alice", b.addr("bob"), SourceMention)
	})
	if len(b.sessions.Get("bob").PendingApprovals()) != 0 {
		t.Fatal("direct link should not raise an approval")
	}
	if _, err := a.svc.Send(ctx, "alice", "hostB~bob", "hi", ""); err != nil {
		t.Fatalf("alice -> bob: %v", err)
	}
}

func TestMentionFallsBackToLinkRequestWithoutOperateAccess(t *testing.T) {
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	a.addSession("alice", "alice")
	bob, _ := b.addSession("bob", "bob")
	ctx := context.Background()
	a.svc.Start(ctx)
	b.svc.Start(ctx)
	t.Cleanup(func() { a.svc.Close(); b.svc.Close() })

	promptAndFinish(t, a, "alice", "check with @session:HOSTB/bob")
	eventually(t, "approval on bob", func() bool { return len(bob.PendingApprovals()) == 1 })
	if !hasLinkFrom(a, "alice", b.addr("bob"), SourceMention) {
		t.Fatal("local link from bob missing")
	}
}

// The user of a parent mentions one of its agents in a prompt to an agent on a
// child denied any view of the parent. The parent links the two before relaying
// the prompt, so the child's agent can write to it and nothing is reported.
func TestRelayedMentionLinksAgentOnHostHiddenFromChild(t *testing.T) {
	parent, child := startParentChild(t, hiddenParent)
	aliceAd := parent.addSession("alice", "alice")
	bobAd := child.addSession("bob", "bob")
	bobAd.autoEnd = true
	ctx := context.Background()
	if _, ok := child.svc.remoteHost(parent.fed.SelfID()); ok {
		t.Fatal("precondition: the child should not be able to see the parent")
	}
	var route string
	for _, h := range parent.fed.Hosts() {
		if h.NodeID == child.fed.SelfID() {
			route = h.ID
		}
	}
	ref := "@session:parent/alice"
	stable := "@session:" + parent.fed.SelfID() + "/alice"
	// "parent" is only this host's own name for itself.
	if got, _ := parent.svc.LinkRelayedMentions(ctx, route, "bob", []string{ref, "@session:nowhere/x"}); len(got) != 1 || got[ref] != stable {
		t.Fatalf("renamed references = %v", got)
	}
	if _, err := child.sessions.Get("bob").Prompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: "ask " + stable}}); err != nil {
		t.Fatal(err)
	}
	if res, err := child.svc.Send(ctx, "bob", stable, "hello from below", ""); err != nil || res.Status != StatusPending {
		t.Fatalf("send to the hidden parent = %+v, %v", res, err)
	}
	eventually(t, "alice receives it by pull", func() bool { return sawText(aliceAd, "hello from below") })
	if _, err := parent.svc.Send(ctx, "alice", child.addr("bob").String(), "hello from above", ""); err != nil {
		t.Fatalf("alice -> bob: %v", err)
	}
	if sawText(bobAd, EventMentionNotLinked) {
		t.Fatal("a linked mention was reported as failed")
	}
}

func TestRelayedMentionLinksPaddlerSessionsBothWays(t *testing.T) {
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	net.setLevel("hostA", "hostB", federation.LevelOperate)
	net.setHidden("hostB", "hostA")
	dest, _ := a.addSession("dest", "dest")
	setupPaddler(a).primary(dest)
	prompted, _ := b.addSession("prompted", "prompted")
	setupPaddler(b).primary(prompted)
	ctx := context.Background()

	a.svc.LinkRelayedMentions(ctx, "hostB", "prompted", []string{"@session:hostA/dest"})
	if got, _ := a.svc.LinkRelayedMentions(ctx, "hostB", "prompted", []string{"@session:hostB/prompted"}); len(got) != 0 {
		t.Fatalf("a mention on the prompted agent's own host was handled here: %v", got)
	}
	// B's session speaks as its paddler; A must accept that address.
	if link, err := a.svc.grant("hostB", paddlerTestID, "dest"); err != nil || link == nil {
		t.Fatalf("prompted paddler may not message dest: %v, %v", link, err)
	}
	for _, from := range []string{"dest", paddlerTestID} {
		if link, err := b.svc.grant("hostA", from, "prompted"); err != nil || link == nil {
			t.Fatalf("%s may not message the prompted session: %v, %v", from, link, err)
		}
	}
	if to, err := b.svc.resolve(ctx, prompted, "@session:hostA/dest"); err != nil || to.Agent != "dest" {
		t.Fatalf("prompted agent resolves dest to %v, %v", to, err)
	}
}

// A paddler's session on another host is linked under its paddler's address;
// messages to that very session must be accepted, and its own let back in.
func TestMentionOfRemotePaddlerSession(t *testing.T) {
	net := newNet()
	a := newTestHost(t, "hostA", hostOpts{net: net})
	b := newTestHost(t, "hostB", hostOpts{net: net, clock: a.clock})
	net.setLevel("hostA", "hostB", federation.LevelOperate)
	a.addSession("alice", "alice")
	primary, primaryAd := b.addSession("primary", "scan")
	setupPaddler(b).primary(primary)
	ctx := context.Background()
	a.svc.Start(ctx)
	b.svc.Start(ctx)
	t.Cleanup(func() { a.svc.Close(); b.svc.Close() })

	paddler := Address{Host: "hostB", Agent: paddlerTestID}
	promptAndFinish(t, a, "alice", "check with @session:HOSTB/scan")
	eventually(t, "links both ways", func() bool {
		return hasLinkFrom(b, paddlerTestID, a.addr("alice"), "") && hasLinkFrom(a, "alice", paddler, SourceMention)
	})
	if _, err := a.svc.Send(ctx, "alice", "@session:HOSTB/scan", "to this session", ""); err != nil {
		t.Fatalf("alice -> session: %v", err)
	}
	eventually(t, "delivery to the session", func() bool { return sawText(primaryAd, "to this session") })
	if _, err := b.svc.Send(ctx, "primary", "@session:HOSTA/alice", "back", ""); err != nil {
		t.Fatalf("session -> alice: %v", err)
	}

	// Pausing a session's own link still blocks that session.
	if _, err := b.db.UpsertAgentMsgLink(store.AgentMsgLink{ID: "own", FromHost: "hostA", FromAgent: "alice", ToSession: "primary", Paused: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.svc.Send(ctx, "alice", "@session:HOSTB/scan", "again", ""); rejectionCode(err) != ErrLinkPaused {
		t.Fatalf("send over a paused session link: %v", err)
	}
}

func TestAgentIsToldAboutMentionsThatCouldNotBeLinked(t *testing.T) {
	a := newTestHost(t, "hostA", hostOpts{net: newNet()})
	_, ad := a.addSession("alice", "alice")
	a.addSession("bob", "bob")
	ctx := context.Background()
	a.svc.Start(ctx)
	t.Cleanup(a.svc.Close)
	ad.autoEnd = true
	if _, err := a.sessions.Get("alice").Prompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: "ask @session:hostA/bob and @paddler:hidden/helper"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "notice", func() bool { return sawText(ad, EventMentionNotLinked) })
	for _, text := range append(ad.promptTexts(), ad.steerTexts()...) {
		if strings.Contains(text, EventMentionNotLinked) && (!strings.Contains(text, "- @paddler:hidden/helper: ") || strings.Contains(text, "- @session:hostA/bob")) {
			t.Fatalf("notice names the wrong agents:\n%s", text)
		}
	}
}
