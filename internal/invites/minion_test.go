package invites

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
)

func TestMinionConfirmationBindsFirstClaim(t *testing.T) {
	f := newFabric()
	home := f.host(t, "home", "aaaaaaaaaaaaaaaaaaaa")
	one := f.host(t, "one", "bbbbbbbbbbbbbbbbbbbb")
	two := f.host(t, "two", "cccccccccccccccccccc")
	home.agent("requester")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	phrase, info, err := home.inv.CreateMinion(ctx, "requester", []string{"anthropic/test"}, true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := one.inv.MinionJoin(ctx, phrase, "ffff ffff ffff ffff", minionAgent, "operator", io.Discard); err == nil || !strings.Contains(err.Error(), "key does not match") {
		t.Fatalf("join with the wrong home key: %v", err)
	}
	joined := make(chan error, 1)
	go func() {
		_, err := one.inv.MinionJoin(ctx, phrase, info.HomeKey, minionAgent, "operator", io.Discard)
		joined <- err
	}()
	eventually(t, "a confirmation card with the minion key", func() bool {
		for _, n := range home.notes.List() {
			if n.ID == MinionPrefix+info.ID && strings.Contains(n.Message, "bbbb bbbb bbbb bbbb") {
				return true
			}
		}
		return false
	})
	if p, err := home.db.HostLink(info.ID); err != nil || p != nil {
		t.Fatalf("unconfirmed minion got host access: %+v %v", p, err)
	}
	if p, err := home.db.PeerLink(info.ID); err != nil || p != nil {
		t.Fatalf("unconfirmed minion got messaging access: %+v %v", p, err)
	}
	if _, err := two.inv.MinionJoin(ctx, phrase, info.HomeKey, minionAgent, "other", io.Discard); err == nil {
		t.Fatal("another endpoint took over the claim")
	}
	if err := home.inv.HandleMinionAction(MinionPrefix+info.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; err != nil {
		t.Fatal(err)
	}
	assertMinionLinks(t, home, one, info.ID)
}

func TestMinionReconnectAndDismiss(t *testing.T) {
	f := newFabric()
	home := f.host(t, "home", "aaaaaaaaaaaaaaaaaaaa")
	runner := f.host(t, "runner", "bbbbbbbbbbbbbbbbbbbb")
	origin := home.agent("requester")
	other := home.agent("other")
	runner.agent(minionAgent)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	phrase, info, err := home.inv.CreateMinion(ctx, "requester", []string{"anthropic/test"}, false, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := runner.inv.MinionJoin(ctx, phrase, "", minionAgent, "operator", io.Discard)
	if err != nil || joined.ID != info.ID || !joined.Deadline.Equal(time.UnixMilli(info.Deadline)) {
		t.Fatalf("join: %+v %v", joined, err)
	}
	assertMinionLinks(t, home, runner, info.ID)
	if _, err := home.inv.SetHostGrant(info.ID, federation.LevelAdmin); err == nil {
		t.Fatal("minion access could be elevated")
	}
	if _, err := runner.send(minionAgent, "@session:home/requester", "result", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "message delivered to inviting session", func() bool { return strings.Contains(origin.all(), "result") })
	if _, err := runner.send(minionAgent, "@session:home/other", "unwanted", false); err == nil || other.all() != "" {
		t.Fatalf("minion could message another session: %v, %q", err, other.all())
	}
	runner.tr.set(true)
	if conn, err := runner.inv.MinionJoin(ctx, "", "", minionAgent, "operator", io.Discard); err != nil || conn.ID != joined.ID {
		t.Fatalf("offline resume without phrase: %+v %v", conn, err)
	}
	if err := home.inv.DismissMinion(info.ID); err != nil {
		t.Fatal(err)
	}
	link := home.link(info.ID)
	if p, _ := home.db.HostLink(info.ID); p == nil || p.State != store.PeerLinkEnded || link.Active(home.clock.Now().UnixMilli()) {
		t.Fatal("offline dismissal left grants active at home")
	}
	runner.tr.set(false)
	if err := runner.inv.MinionWatch(ctx, info.ID); err != nil {
		t.Fatalf("dismissal not recovered on reconnect: %v", err)
	}
	if _, err := runner.inv.MinionJoin(ctx, "", "", minionAgent, "operator", io.Discard); !errors.Is(err, store.ErrInviteEnded) {
		t.Fatalf("dismissed minion restarted: %v", err)
	}
}

func TestMinionExpiryAndLocalStopRevokeBothGrants(t *testing.T) {
	for _, expiry := range []bool{false, true} {
		name := "local stop"
		if expiry {
			name = "expiry"
		}
		t.Run(name, func(t *testing.T) {
			f := newFabric()
			home := f.host(t, "home", "aaaaaaaaaaaaaaaaaaaa")
			runner := f.host(t, "runner", "bbbbbbbbbbbbbbbbbbbb")
			home.agent("requester")
			ctx := context.Background()
			phrase, info, err := home.inv.CreateMinion(ctx, "requester", []string{"anthropic/test"}, false, MinLifetime)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runner.inv.MinionJoin(ctx, phrase, "", minionAgent, "operator", io.Discard); err != nil {
				t.Fatal(err)
			}
			if expiry {
				home.clock.Advance(MinLifetime)
				runner.clock.Advance(MinLifetime)
				home.inv.Wake()
				if _, err := runner.inv.mayTunnel(home.tr.ID(), http.Header{grantHeader: {info.ID}, hostHeader: {home.id}}); err == nil {
					t.Fatal("accepted a tunnel after the deadline")
				}
				if err := runner.inv.MinionWatch(ctx, info.ID); err != nil {
					t.Fatal(err)
				}
			} else if err := runner.inv.MinionLeave(ctx, info.ID); err != nil {
				t.Fatal(err)
			}
			for _, h := range []*host{home, runner} {
				eventually(t, "both grants ended on "+h.id, func() bool {
					l, err := h.db.HostLink(info.ID)
					return err == nil && l != nil && l.State == store.PeerLinkEnded && h.link(info.ID).State == store.PeerLinkEnded
				})
			}
		})
	}
}

func assertMinionLinks(t *testing.T, home, runner *host, id string) {
	t.Helper()
	if a, b := home.hostLink(id).HostAccess, runner.hostLink(id).HostAccess; a != (HostAccess{Access: federation.LevelOperate}) || b != (HostAccess{Grants: federation.LevelOperate}) {
		t.Fatalf("unexpected host grants: %+v, %+v", a, b)
	}
	if p := home.link(id); p.LocalAgent != "requester" || p.PeerAgent != minionAgent {
		t.Fatalf("unexpected agent grant: %+v", p)
	}
	if _, err := home.inv.mayTunnel(runner.tr.ID(), http.Header{grantHeader: {id}, hostHeader: {runner.id}}); err == nil {
		t.Fatal("minion can open a tunnel to its home")
	}
	if _, err := runner.inv.mayTunnel(home.tr.ID(), http.Header{grantHeader: {id}, hostHeader: {home.id}}); err != nil {
		t.Fatalf("home cannot operate the minion: %v", err)
	}
}
