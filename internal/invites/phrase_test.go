package invites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/rendezvous"
	"github.com/aiguy110/tandem/internal/store"
)

// fakeDHT stands in for the BitTorrent DHT.
type fakeDHT struct {
	mu         sync.Mutex
	items      map[string][]byte
	nodes      int // that store an item
	err        error
	puts, gets int
}

func (d *fakeDHT) DHTPut(_ context.Context, key, payload []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return 0, d.err
	}
	d.puts++
	d.items[string(key)] = bytes.Clone(payload)
	return d.nodes, nil
}

func (d *fakeDHT) DHTGet(_ context.Context, key []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gets++
	return d.items[string(key)], d.err
}

func (d *fakeDHT) set(nodes int, err error) { d.mu.Lock(); d.nodes, d.err = nodes, err; d.mu.Unlock() }
func (d *fakeDHT) counts() (puts, gets int) { d.mu.Lock(); defer d.mu.Unlock(); return d.puts, d.gets }

func (h *host) createPhrase(agent string, sc Scope) (string, Info) {
	h.t.Helper()
	text, info, err := h.inv.CreatePhrase(context.Background(), agent, sc)
	if err != nil {
		h.t.Fatal(err)
	}
	return text, info
}

func TestPhraseLinksTwoAgents(t *testing.T) {
	f := newFabric()
	a, b, c := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb"), f.host(t, "hostc", "epc")
	a.agent("a")
	agB := b.agent("b")
	c.agent("c")
	ctx := context.Background()
	phrase, info := a.createPhrase("a", Scope{Lifetime: 24 * time.Hour})
	hour, day := a.clock.Now().Add(time.Hour).UnixMilli(), a.clock.Now().Add(24*time.Hour).UnixMilli()
	if info.RedeemBy != hour || info.ExpiresAt != day || len(strings.Fields(phrase)) != rendezvous.Words {
		t.Fatalf("new invite = %+v", info)
	}

	// As another person types it. The preview is about the link.
	typed := " " + strings.ToUpper(strings.ReplaceAll(phrase, " ", ", "))
	p, err := b.inv.Check(ctx, typed)
	if err != nil || p.ID != info.ID || p.Peer.Agent != "a" || p.ExpiresAt != day {
		t.Fatalf("preview = %+v, %v", p, err)
	}
	if _, err := c.inv.Check(ctx, phrase); err != nil {
		t.Fatal(err)
	}

	// A lost confirmation is recovered with the same phrase, and the record is
	// not looked up again.
	b.tr.mu.Lock()
	b.tr.cut = 2
	b.tr.mu.Unlock()
	if _, err := b.inv.Redeem(ctx, typed, "b", "", Scope{}); err == nil {
		t.Fatal("redemption without a confirmation succeeded")
	}
	onB := b.redeem(phrase, "b", Scope{})
	if _, gets := f.dht.counts(); gets != 2 {
		t.Fatalf("%d lookups for two checks", gets)
	}
	if onB.ExpiresAt != day || onB.RedeemBy != 0 {
		t.Fatalf("redeemed = %+v", onB)
	}
	if _, err := c.inv.Redeem(ctx, phrase, "c", "", Scope{}); err == nil {
		t.Fatal("a second host redeemed the phrase")
	}
	if l := a.link(info.ID); l.State != store.PeerLinkActive || l.PhraseRecord != nil {
		t.Fatalf("a's link = %+v", l)
	}

	// The link outlives the phrase.
	a.clock.Advance(2 * time.Hour)
	b.clock.Advance(2 * time.Hour)
	if _, err := a.send("a", "@session:HOSTB/b", "still here", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's message at b", func() bool { return strings.Contains(agB.all(), "still here") })
	if puts, _ := f.dht.counts(); puts != 1 {
		t.Fatalf("a used phrase was published again: %d times", puts)
	}
}

func TestUnusedPhraseEndsAfterAnHour(t *testing.T) {
	f := newFabric()
	a, b := f.host(t, "hosta", "epa"), f.host(t, "hostb", "epb")
	a.agent("a")
	b.agent("b")
	phrase, info := a.createPhrase("a", Scope{Lifetime: 24 * time.Hour})
	if _, err := b.inv.Check(context.Background(), phrase); err != nil {
		t.Fatal(err)
	}
	a.clock.Advance(time.Hour)
	if _, err := b.inv.Redeem(context.Background(), phrase, "b", "", Scope{}); err == nil {
		t.Fatal("redeemed after an hour")
	}
	a.msg.RunDue(context.Background(), false)
	if l := a.link(info.ID); l.State != store.PeerLinkEnded || l.EndReason != store.PeerLinkExpired || l.PhraseRecord != nil {
		t.Fatalf("a's invite = %+v", l)
	}
	if puts, _ := f.dht.counts(); puts != 1 {
		t.Fatalf("an old phrase was published again: %d times", puts)
	}

	// An invite that is shorter than that ends as a whole.
	if _, info := a.createPhrase("a", Scope{Lifetime: time.Minute}); info.RedeemBy != 0 || info.ExpiresAt != a.clock.Now().Add(time.Minute).UnixMilli() {
		t.Fatalf("short invite = %+v", info)
	}
}

func TestPhraseIsPublishedAgain(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	a.agent("a")
	published := func(n int) {
		t.Helper()
		a.inv.Wake()
		eventually(t, fmt.Sprintf("publication %d", n), func() bool { puts, _ := f.dht.counts(); return puts == n })
	}
	_, well := a.createPhrase("a", Scope{})
	f.dht.set(rendezvous.Enough-1, nil)
	_, info := a.createPhrase("a", Scope{}) // on too few nodes
	f.dht.set(rendezvous.Enough, nil)
	a.clock.Advance(republishSoon)
	published(3)
	if _, err := a.inv.Revoke(info.ID); err != nil {
		t.Fatal(err)
	}
	if l := a.link(info.ID); l.PhraseRecord != nil {
		t.Fatal("a withdrawn invite keeps its record")
	}
	a.clock.Advance(republishEvery)
	published(4)

	// A restarted daemon publishes at once, from what is stored.
	links, err := a.db.PeerLinks()
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(Options{Store: a.db, Messaging: a.msg, Transport: a.tr, Federation: a.fed, Rendezvous: a.inv.rdv, Notifications: a.notes, Now: a.clock.Now})
	if due := restarted.toPublish(a.clock.Now(), openPhrases(a.clock.Now(), links, nil)); len(due) != 1 || due[0].id != well.ID {
		t.Fatalf("due after a restart = %+v", due)
	}
}

func TestPhraseThatCannotBePublished(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	a.agent("a")
	f.dht.set(0, errors.New("blocked"))
	if _, _, err := a.inv.CreatePhrase(context.Background(), "a", Scope{}); err == nil || !strings.Contains(err.Error(), "create a ticket instead") {
		t.Fatalf("error = %v", err)
	}
	if links, err := a.db.PeerLinks(); err != nil || len(links) != 0 {
		t.Fatalf("links = %+v, %v", links, err)
	}
}

func TestPhraseRecordDropsExcessAddresses(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	addr := a.tr.Address()
	addr.Direct = nil
	for i := range 60 {
		addr.Direct = append(addr.Direct, fmt.Sprintf("198.51.100.%d:40000", 100+i))
	}
	keys := rendezvous.Derive("any")
	record, err := sealTicket(keys, ticket{ID: "grant", Secret: keys.Redeem, Addr: addr}, kindAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.inv.rdv.Publish(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	plain, err := a.inv.rdv.Lookup(context.Background(), keys)
	if err != nil {
		t.Fatal(err)
	}
	var r phraseRecord
	if err := json.Unmarshal(plain, &r); err != nil {
		t.Fatal(err)
	}
	if n := len(r.Addr.Direct); r.ID != "grant" || r.Addr.ID != "epa" || len(r.Addr.Relays) != 1 || n < 5 || n >= 60 {
		t.Fatalf("record with %d direct addresses: %+v", n, r)
	}
}

func TestTextThatIsNoInviteForThisHost(t *testing.T) {
	f := newFabric()
	a := f.host(t, "hosta", "epa")
	a.agent("a")
	phrase, _ := a.createPhrase("a", Scope{})
	if _, err := a.inv.Check(context.Background(), phrase); !errors.Is(err, errOwnInvite) {
		t.Errorf("own phrase: %v", err)
	}
	pairing, _, err := a.inv.PairCreate(context.Background(), HostAccess{Access: view})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.inv.Check(context.Background(), pairing); !errors.Is(err, errPairingTicket) {
		t.Errorf("pairing ticket: %v", err)
	}
	_, before := f.dht.counts()
	for _, text := range []string{"", "hello", "abacus zoom", "abacus zoom abdomen wrongword"} {
		if _, err := a.inv.Check(context.Background(), text); err == nil {
			t.Errorf("%q was accepted", text)
		}
	}
	if _, after := f.dht.counts(); after != before {
		t.Error("text that is no phrase was looked up")
	}
}
