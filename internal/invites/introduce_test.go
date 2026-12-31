package invites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// dashboard is a host paired with others, which have no path to each other.
type dashboard struct {
	msg     *messaging.Service
	workers map[string]*host
	access  map[string]string
	offline string                   // a worker that is not connected
	delay   map[string]chan struct{} // holds a worker's answers to introduction_*
}

func (d *dashboard) SelfID() string { return "dash" }
func (d *dashboard) Hosts() (out []federation.Host) {
	for id := range d.workers {
		status := "connected"
		if id == d.offline {
			status = "offline"
		}
		out = append(out, federation.Host{ID: "route-" + id, NodeID: id, Name: strings.ToUpper(id), Status: status, Access: d.access[id], Link: federation.LinkIroh})
	}
	return out
}

func (d *dashboard) Call(ctx context.Context, route string, payload json.RawMessage) (json.RawMessage, error) {
	id := strings.TrimPrefix(route, "route-")
	h := d.workers[id]
	var in struct {
		T         string               `json:"t"`
		SessionID string               `json:"sessionId"`
		To        messaging.Address    `json:"to"`
		Requester *messaging.Address   `json:"requester"`
		InviteID  string               `json:"inviteId"`
		Ticket    string               `json:"ticket"`
		Link      *messaging.LinkInput `json:"link"`
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return nil, err
	}
	if id == d.offline {
		return nil, errors.New("federation: host is offline")
	}
	if level, _ := federation.ParseLevel(d.access[id]); !level.Allows(in.T) {
		return nil, errors.New("federation: dash may not " + in.T)
	}
	reply := map[string]any{"t": in.T}
	var err error
	switch in.T {
	case "agent_directory":
		reply["entries"] = h.msg.LocalDirectory(in.Requester, "")
	case "list_agent_links":
		var v messaging.LinksView
		v, err = h.msg.Links(in.SessionID)
		reply = map[string]any{"t": "agent_links", "endpoint": v.Endpoint, "links": v.Links}
	case "set_agent_link":
		err = h.msg.SetLink(in.SessionID, *in.Link)
	case "introduction_create":
		if gate := d.delay[id]; gate != nil {
			<-gate
		}
		reply["introduction"], err = h.inv.IntroduceCreate(ctx, in.SessionID, in.To, in.InviteID, "dash")
	case "introduction_accept":
		reply["introduction"], err = h.inv.IntroduceAccept(ctx, in.SessionID, in.To, in.InviteID, in.Ticket, "dash")
	default:
		err = fmt.Errorf("unsupported %s", in.T)
	}
	if err != nil {
		reply = map[string]any{"t": "ack", "error": err.Error()}
	}
	return json.Marshal(reply)
}

// mention acts as the dashboard's user mentioning hostb's agent b to hosta's a.
func (d *dashboard) mention(t *testing.T, wait time.Duration) (map[string]string, []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return d.msg.LinkRelayedMentions(ctx, "route-hosta", "a", []string{"@session:HOSTB/b"})
}

// introducible returns a dashboard and two workers with agents "a" and "b".
func introducible(t *testing.T) (d *dashboard, a, b *host, agA, agB *fakeAgent) {
	t.Helper()
	f := newFabric()
	a, b = f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	agA, agB = a.agent("a"), b.agent("b")
	db, err := store.Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	d = &dashboard{workers: map[string]*host{"hosta": a, "hostb": b}, access: map[string]string{"hosta": "operate", "hostb": "operate"}, delay: map[string]chan struct{}{}}
	d.msg, err = messaging.New(messaging.Options{Store: db, Sessions: &sessions{m: map[string]*session.Session{}}, Federation: d, LocalName: "DASH", Token: "tok",
		FilesDir: t.TempDir(), Notifications: notifications.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.msg.Close(); _ = db.Close() })
	return d, a, b, agA, agB
}

// active returns the ID of the host's one active link.
func (h *host) active() string {
	h.t.Helper()
	links, err := h.db.PeerLinks()
	if err != nil {
		h.t.Fatal(err)
	}
	id := ""
	for _, l := range links {
		if l.State == store.PeerLinkActive {
			if id != "" {
				h.t.Fatalf("%s has several active links", h.id)
			}
			id = l.ID
		}
	}
	return id
}

func TestMentionIntroducesAgentsOfPairedHosts(t *testing.T) {
	d, a, b, agA, agB := introducible(t)
	const ref = "@session:hostb/b"
	renamed, notices := d.mention(t, 10*time.Second)
	if len(notices) != 0 {
		t.Fatal(notices)
	}
	if got := renamed["@session:HOSTB/b"]; got != "" && !strings.EqualFold(got, ref) {
		t.Fatalf("renamed to %q", got)
	}
	id := a.active()
	if id == "" || b.active() != id {
		t.Fatalf("links: %q and %q", id, b.active())
	}
	for _, h := range []*host{a, b} {
		l := h.link(id)
		if left := time.UnixMilli(l.ExpiresAt).Sub(h.clock.Now()); l.IntroducedBy != "dash" || left < MaxLifetime-time.Minute || left > MaxLifetime {
			t.Fatalf("%s's link: %+v", h.id, l)
		}
		if list, err := h.inv.List(""); err != nil || len(list) != 1 || list[0].IntroducedBy != "dash" || list[0].Peer == nil {
			t.Fatalf("%s lists %+v, %v", h.id, list, err)
		}
	}
	if _, err := a.send("a", ref, "hello b", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's message", func() bool { return strings.Contains(agB.all(), "hello b") })
	if _, err := b.send("b", "@session:hosta/a", "hello a", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b's answer", func() bool { return strings.Contains(agA.all(), "hello a") })

	// A later mention renews the link instead of adding one.
	for _, h := range []*host{a, b} {
		h.clock.Advance(20 * 24 * time.Hour)
	}
	if _, notices := d.mention(t, 10*time.Second); len(notices) != 0 || a.active() != id || b.active() != id {
		t.Fatalf("renewal: %v, links %q and %q", notices, a.active(), b.active())
	}
	for _, h := range []*host{a, b} {
		if left := time.UnixMilli(h.link(id).ExpiresAt).Sub(h.clock.Now()); left != MaxLifetime {
			t.Fatalf("%s's link has %s left after its renewal", h.id, left)
		}
	}
	// Mentioning them the other way round finds the same link.
	if _, notices := d.msg.LinkRelayedMentions(context.Background(), "route-hostb", "b", []string{"@session:HOSTA/a"}); len(notices) != 0 || b.active() != id {
		t.Fatalf("reverse mention: %v, link %q", notices, b.active())
	}
}

func TestIntroductionReplacesALinkThatEndedOnOneHost(t *testing.T) {
	for _, side := range []string{"prompted", "mentioned"} {
		t.Run(side, func(t *testing.T) {
			d, a, b, _, agB := introducible(t)
			d.mention(t, 10*time.Second)
			old := a.active()
			on := a
			if side == "mentioned" {
				on = b
			}
			// The other host does not know yet.
			if ok, err := on.db.EndPeerLink(old, store.PeerLinkExpired, on.clock.Now().UnixMilli()); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if _, notices := d.mention(t, 10*time.Second); len(notices) != 0 {
				t.Fatal(notices)
			}
			if id := a.active(); id == "" || id == old || b.active() != id {
				t.Fatalf("links after %s: %q and %q", old, id, b.active())
			}
			if _, err := a.send("a", "@session:hostb/b", "again", false); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the message", func() bool { return strings.Contains(agB.all(), "again") })
		})
	}
}

func TestIntroductionKeepsWhatPeopleSet(t *testing.T) {
	d, a, b, _, _ := introducible(t)
	text, _ := a.create("a", Scope{Lifetime: time.Hour, BudgetOut: ptr(5)})
	made := b.redeem(text, "b", Scope{})
	want := a.link(made.ID)
	if _, notices := d.mention(t, 10*time.Second); len(notices) != 0 || a.active() != made.ID {
		t.Fatalf("mention: %v, link %q", notices, a.active())
	}
	if got := a.link(made.ID); got.ExpiresAt != want.ExpiresAt || got.BudgetOut != 5 || got.IntroducedBy != "" {
		t.Fatalf("the invite's link changed: %+v", got)
	}
}

func TestIntroductionUsesFederationWithinAFleet(t *testing.T) {
	for _, side := range []string{"prompted", "mentioned"} {
		t.Run(side, func(t *testing.T) {
			d, a, b, _, _ := introducible(t)
			if side == "prompted" {
				a.fleet["hostb"] = "HOSTB"
			} else {
				b.fleet["hosta"] = "HOSTA"
			}
			if _, notices := d.mention(t, 10*time.Second); len(notices) != 0 || a.active() != "" || b.active() != "" {
				t.Fatalf("mention: %v, links %q and %q", notices, a.active(), b.active())
			}
			for _, c := range []struct {
				h                   *host
				fromHost, fromAgent string
				to                  string
			}{{a, "hostb", "b", "a"}, {b, "hosta", "a", "b"}} {
				if l, err := c.h.db.AgentMsgLink(c.fromHost, c.fromAgent, c.to); err != nil || l == nil {
					t.Fatalf("%s has no link: %v", c.h.id, err)
				}
			}
		})
	}
}

func TestIntroductionFailuresReachTheUser(t *testing.T) {
	// These fail before the mentioned agent is even found.
	t.Run("view only", func(t *testing.T) {
		d, _, _, _, _ := introducible(t)
		d.access["hostb"] = "view"
		if _, notices := d.mention(t, 10*time.Second); len(notices) != 1 || !strings.Contains(notices[0], "needs operate access to HOSTB, and this host has view") {
			t.Fatal(notices)
		}
	})
	t.Run("offline", func(t *testing.T) {
		d, _, _, _, _ := introducible(t)
		d.offline = "hostb"
		if _, notices := d.mention(t, 10*time.Second); len(notices) != 1 || !strings.Contains(notices[0], "HOSTB is not connected") {
			t.Fatal(notices)
		}
	})
	t.Run("closed agent", func(t *testing.T) {
		d, _, _, _, _ := introducible(t)
		if _, notices := d.msg.LinkRelayedMentions(context.Background(), "route-hosta", "a", []string{"@session:HOSTB/gone", "@session:nowhere/x"}); len(notices) != 1 || !strings.Contains(notices[0], "HOSTB did not list that agent") {
			t.Fatal(notices)
		}
	})
	t.Run("access", func(t *testing.T) {
		d, a, _, _, _ := introducible(t)
		d.access["hostb"] = "message"
		if _, notices := d.mention(t, 10*time.Second); len(notices) != 1 || !strings.Contains(notices[0], "needs operate access to HOSTB") || a.active() != "" {
			t.Fatalf("notices = %v", notices)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		d, a, b, _, _ := introducible(t)
		a.tr.set(true)
		if _, notices := d.mention(t, 10*time.Second); len(notices) != 1 || !strings.Contains(notices[0], "HOSTB: the other host does not answer") || b.active() != "" {
			t.Fatalf("notices = %v", notices)
		}
		if list, _ := a.inv.List(""); len(list) != 0 {
			t.Fatalf("an unused introduction is listed: %+v", list)
		}
	})
	t.Run("slow", func(t *testing.T) {
		d, a, b, _, _ := introducible(t)
		d.delay["hosta"] = make(chan struct{})
		if _, notices := d.mention(t, 50*time.Millisecond); len(notices) != 1 || !strings.Contains(notices[0], "Still linking") {
			t.Fatalf("notices = %v", notices)
		}
		close(d.delay["hosta"])
		eventually(t, "the link", func() bool { return a.active() != "" && a.active() == b.active() })
	})
}

func TestIntroductionTicketFitsOnlyThePair(t *testing.T) {
	ctx := context.Background()
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	a.agent("a")
	b.agent("b")
	b.agent("b2")
	c.agent("b")
	to := messaging.Address{Host: "hostb", Agent: "b"}
	made, err := a.inv.IntroduceCreate(ctx, "a", to, "", "dash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.inv.Redeem(ctx, made.Ticket, "b", "", Scope{}); err == nil {
		t.Fatal("another host redeemed the ticket")
	}
	if _, err := b.inv.Redeem(ctx, made.Ticket, "b2", "", Scope{}); err == nil {
		t.Fatal("another agent redeemed the ticket")
	}
	if _, err := b.inv.IntroduceAccept(ctx, "b", messaging.Address{Host: "hosta", Agent: "other"}, made.InviteID, made.Ticket, "dash"); err == nil {
		t.Fatal("a ticket from an unexpected agent was accepted")
	}
	a.clock.Advance(10 * time.Minute)
	if _, err := b.inv.IntroduceAccept(ctx, "b", made.Agent, made.InviteID, made.Ticket, "dash"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("a stale ticket: %v", err)
	}
	if made, err = a.inv.IntroduceCreate(ctx, "a", to, "", "dash"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.inv.IntroduceAccept(ctx, "b", made.Agent, made.InviteID, made.Ticket, "dash"); err != nil {
		t.Fatal(err)
	}
	// Revoked on one host, it ends on the other.
	if _, err := b.inv.Revoke(made.InviteID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the end on a", func() bool { return a.active() == "" })
}
