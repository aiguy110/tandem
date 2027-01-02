// Package invites makes and keeps the links this host has over Iroh
// (docs/federation.md). A person on one host creates a ticket, and a person on
// the other redeems it. There are two kinds. An agent invite links one agent
// here to one on the other host; messages travel between them until a deadline
// or a revocation, and internal/messaging enforces that. A host link pairs the
// hosts themselves, with an access level per direction that
// internal/federation enforces. The store keeps the links, and this package
// runs the protocols between the two hosts.
package invites

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/rendezvous"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/gorilla/websocket"
)

const (
	DefaultBudget   = 60 // messages per hour in each direction
	maxBudget       = 10_000
	DefaultLifetime = 24 * time.Hour
	MinLifetime     = time.Minute
	MaxLifetime     = 30 * 24 * time.Hour

	// onlineWait bounds how long creating a ticket waits for a relay.
	onlineWait = 10 * time.Second
	loopEvery  = 30 * time.Second
	// idleStop is how long the endpoint stays up without any link or invite.
	idleStop = 10 * time.Minute
	// probeEvery spaces the attempts to connect to a peer whose link is shown.
	probeEvery = 30 * time.Second
	// keepEnded is how long ended links are listed. It covers MaxLifetime, so
	// a peer that asks about a link before its deadline always gets an answer.
	keepEnded = 31 * 24 * time.Hour
)

// Transport is this host's Iroh endpoint.
type Transport interface {
	ID() string
	// Relayed reports whether relays are configured.
	Relayed() bool
	Start(ctx context.Context) error
	Stop()
	Online(ctx context.Context) (iroh.Address, error)
	Address() iroh.Address
	Dial(ctx context.Context, addr iroh.Address, alpn string) (net.Conn, error)
	Accept(ctx context.Context) (iroh.Stream, error)
	// Path says how the connection to a peer runs, "" without one.
	Path(peer string) string
	// SetRelays stops the endpoint; the next Start uses the new relays.
	SetRelays(public bool, custom []string)
	Status() iroh.Status
}

// Messaging is the part of internal/messaging that links attach to.
type Messaging interface {
	SelfID() string
	EndpointFor(agent string) (messaging.Address, error)
	FleetHostNames() map[string]string
	Ref(messaging.Address) string
	DeliverPeer(ctx context.Context, link store.PeerLink, env messaging.Envelope) messaging.Result
	PeerLinksChanged()
	// RevokeHostLinks ends what agents on hosts of the fleet may send here.
	RevokeHostLinks(hosts []string) error
}

// Federation is the part of internal/federation that host links attach to.
type Federation interface {
	// PeersChanged is called after every change to the host links. When it
	// returns, no host has more access than the links now give it.
	PeersChanged()
	// ServePeer runs this host's end of a tunnel that the peer of an active
	// link opened, until it ends.
	ServePeer(conn *websocket.Conn, grantID string)
	// TreeLinks lists the links with this host's parent and direct children,
	// Call sends one of them a command, and LinkMoved is PeersChanged after
	// the store replaced one of them with a host link.
	TreeLinks() []federation.TreeLink
	Call(ctx context.Context, hostID string, payload json.RawMessage) (json.RawMessage, error)
	LinkMoved(hostID, side string)
	// RemoveChild forgets a direct child and returns the hosts that left.
	RemoveChild(hostID string) ([]string, error)
}

// Rendezvous is where invites handed over as a phrase are published and found.
type Rendezvous interface {
	// Publish returns how many DHT nodes are known to have the record.
	Publish(ctx context.Context, r rendezvous.Record) (int, error)
	Lookup(ctx context.Context, k rendezvous.Keys) ([]byte, error)
}

type Options struct {
	Store      *store.Store
	Messaging  Messaging
	Federation Federation
	Transport  Transport
	Rendezvous Rendezvous
	// Notifications asks this host's user about moves of tree links, and about
	// hosts that claimed a phrase.
	Notifications *notifications.Center
	HostName      string // what peers are told this host is called
	// SaveRelays checks and keeps the relay settings, and returns them cleaned.
	SaveRelays func(config.RelayConfig) (config.RelayConfig, error)
	// OnChange is called when what List, HostLinks or Relays returns may have
	// changed. It must not block.
	OnChange func()
	Now      func() time.Time
	// HostInference serves the separate streaming protocol, with the authenticated endpoint ID.
	HostInference func(http.ResponseWriter, *http.Request, string)
	OnHostChange  func()
	MinionOnly    bool // this daemon accepts only the links that its home granted
}

type Service struct {
	st     *store.Store
	msg    Messaging
	fed    Federation
	tr     Transport
	rdv    Rendezvous
	notes  *notifications.Center
	name   string
	now    func() time.Time
	client *http.Client
	// servers has one server for each protocol, by ALPN.
	servers map[string]*http.Server
	wake    chan struct{}

	saveRelays   func(config.RelayConfig) (config.RelayConfig, error)
	onChange     func()
	onHostChange func()
	relaysMu     sync.Mutex // one change of the relays at a time

	mu       sync.Mutex
	lastUse  time.Time
	up       bool                 // the endpoint was started and not stopped since
	greet    bool                 // peers have not heard this endpoint's current address
	coolDown map[string]time.Time // peers that did not answer, to when they may be dialled again
	probed   map[string]time.Time // when List last had a peer dialled
	moving   map[string]bool      // moves of tree links and claims being finished, by grant
	checked  map[string]int64     // when a peer last looked at an unredeemed invite, unix ms
	publish  map[string]time.Time // when to publish the record of a phrase again, by grant
	found    map[[32]byte]found   // tickets that phrases led to, by phraseKey

	asked       map[string]bool // questions for this host's user, by notification; tend's own
	minionOnly  bool
	minionCards map[string]string // last shown state; only tend touches it
}

func New(o Options) *Service {
	s := &Service{st: o.Store, msg: o.Messaging, fed: o.Federation, tr: o.Transport, rdv: o.Rendezvous, notes: o.Notifications, name: cleanName(o.HostName), now: o.Now,
		saveRelays: o.SaveRelays, onChange: o.OnChange, onHostChange: o.OnHostChange,
		wake: make(chan struct{}, 1), coolDown: map[string]time.Time{}, probed: map[string]time.Time{},
		moving: map[string]bool{}, checked: map[string]int64{}, publish: map[string]time.Time{}, found: map[[32]byte]found{}, asked: map[string]bool{},
		minionOnly: o.MinionOnly, minionCards: map[string]string{}}
	if s.now == nil {
		s.now = time.Now
	}
	s.client = s.newClient()
	s.servers = map[string]*http.Server{ALPN: newServer(s.inviteRoutes()), HostALPN: newServer(s.hostRoutes())}
	if o.HostInference != nil {
		server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			o.HostInference(w, r, r.Context().Value(peerKey{}).(string))
		}))
		// Requests can upload large conversations and stream for minutes.
		server.ReadHeaderTimeout = 10 * time.Second
		server.ReadTimeout = 0
		server.WriteTimeout = 0
		server.IdleTimeout = 30 * time.Second
		s.servers[peerinference.ALPN] = server
	}
	return s
}

// changed tells the UI to look again.
func (s *Service) changed() {
	if s.onChange != nil {
		s.onChange()
	}
}

// linksChanged is changed for what messaging enforces too.
func (s *Service) linksChanged() {
	s.msg.PeerLinksChanged()
	s.changed()
}

// Scope is what a person allows on one side. Nil fields mean the default when
// creating an invite, and the issuer's maximum when redeeming one.
type Scope struct {
	BudgetIn  *int          // messages per hour from the peer; 0 forbids them
	BudgetOut *int          // messages per hour to the peer
	Lifetime  time.Duration // 0 is the default
}

func (sc Scope) check() error {
	for _, b := range []*int{sc.BudgetIn, sc.BudgetOut} {
		if b != nil && (*b < 0 || *b > maxBudget) {
			return fmt.Errorf("a budget is 0 to %d messages per hour", maxBudget)
		}
	}
	if sc.Lifetime != 0 && (sc.Lifetime < MinLifetime || sc.Lifetime > MaxLifetime) {
		return errors.New("an invite lasts from 1 minute to 30 days")
	}
	return nil
}

// AgentInfo names an agent to people.
//
//ts:name InviteAddress
type AgentInfo struct {
	messaging.Address
	// Ref is the mention that reaches it.
	Ref string `json:"ref,omitempty"`
}

// Info is a link or invite as the UI shows it. Budgets are messages per hour:
// BudgetIn from the peer, BudgetOut to it. Times are Unix milliseconds.
//
//ts:name InviteInfo
type Info struct {
	ID        string     `json:"id"`
	Role      string     `json:"role" ts:"'issuer' | 'importer'"`
	State     string     `json:"state" ts:"'issued' | 'active' | 'ended'"`
	EndReason string     `json:"endReason,omitempty"`
	Agent     AgentInfo  `json:"agent"`
	Peer      *AgentInfo `json:"peer,omitempty"` // nil until redeemed
	// PeerHostName is what the peer calls itself, which proves nothing;
	// PeerEndpoint is the key it proved.
	PeerHostName string `json:"peerHostName,omitempty"`
	PeerEndpoint string `json:"peerEndpoint,omitempty"`
	BudgetIn     int    `json:"budgetIn"`
	BudgetOut    int    `json:"budgetOut"`
	CreatedAt    int64  `json:"createdAt"`
	// CheckedAt is when the other host last looked at the unredeemed invite,
	// 0 when it has not since this daemon started.
	CheckedAt  int64 `json:"checkedAt,omitempty"`
	RedeemedAt int64 `json:"redeemedAt,omitempty"`
	ExpiresAt  int64 `json:"expiresAt"`
	// RedeemBy is when an unredeemed invite stops working if that is before
	// ExpiresAt, as for a phrase.
	RedeemBy int64 `json:"redeemBy,omitempty"`
	EndedAt  int64 `json:"endedAt,omitempty"`
	// Path is how an active link's peer is reached now: "direct", "relayed",
	// "unreachable", or "" while there is no connection.
	Path string `json:"path,omitempty" ts:"LinkPath"`
	// PeerUnaware: this host ended the link and could not tell the peer yet.
	PeerUnaware bool `json:"peerUnaware,omitempty"`
	// IntroducedBy names the host whose user's mention made the link; "" when
	// people made it with an invite.
	IntroducedBy string `json:"introducedBy,omitempty"`
}

// Preview is what a ticket offers, before it is redeemed. Budgets and deadline
// are seen from this host.
//
//ts:name InvitePreview
type Preview struct {
	ID           string            `json:"id"`
	Peer         messaging.Address `json:"peer"`
	PeerHostName string            `json:"peerHostName,omitempty"`
	PeerEndpoint string            `json:"peerEndpoint"`
	BudgetIn     int               `json:"budgetIn"`
	BudgetOut    int               `json:"budgetOut"`
	ExpiresAt    int64             `json:"expiresAt"`
	// ActsForOwner: the link accepts messages acting for the peer host's own
	// owner, and gives that person no other access.
	ActsForOwner bool `json:"actsForOwner"`
}

// Create makes an invite to agent and returns its ticket, which is not kept.
func (s *Service) Create(ctx context.Context, agent string, sc Scope) (string, Info, error) {
	return s.create(ctx, agent, sc, func(ctx context.Context) (ticket, string, []byte, error) {
		t, text, err := s.newTicket(ctx, ticketPrefix)
		return t, text, nil, err
	})
}

// CreatePhrase is Create for a phrase instead of a ticket.
func (s *Service) CreatePhrase(ctx context.Context, agent string, sc Scope) (string, Info, error) {
	return s.create(ctx, agent, sc, func(ctx context.Context) (ticket, string, []byte, error) { return s.newPhrase(ctx, kindAgent) })
}

// create makes an invite. issue returns its ticket, the text to hand over, and
// for a phrase the record that leads to it.
func (s *Service) create(ctx context.Context, agent string, sc Scope, issue func(context.Context) (ticket, string, []byte, error)) (string, Info, error) {
	if err := sc.check(); err != nil {
		return "", Info{}, err
	}
	in, out := DefaultBudget, DefaultBudget
	if sc.BudgetIn != nil {
		in = *sc.BudgetIn
	}
	if sc.BudgetOut != nil {
		out = *sc.BudgetOut
	}
	if in == 0 && out == 0 {
		return "", Info{}, errors.New("the invite must allow messages in at least one direction")
	}
	if sc.Lifetime == 0 {
		sc.Lifetime = DefaultLifetime
	}
	local, err := s.msg.EndpointFor(agent)
	if err != nil {
		return "", Info{}, err
	}
	t, text, record, err := issue(ctx)
	if err != nil {
		return "", Info{}, err
	}
	now := s.now()
	l := store.PeerLink{ID: t.ID, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, Verifier: verifier(t.Secret), LocalAgent: local.Agent,
		BudgetIn: in, BudgetOut: out, CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(sc.Lifetime).UnixMilli(), PhraseRecord: record}
	if record != nil && sc.Lifetime > phraseLifetime {
		l.RedeemBy = now.Add(phraseLifetime).UnixMilli()
	}
	if err := s.st.AddPeerInvite(l); err != nil {
		return "", Info{}, err
	}
	slog.Info("invite created", "grant", l.ID, "endpoint", l.LocalAgent, "budget_in", in, "budget_out", out, "lifetime", sc.Lifetime, "relayed", len(t.Addr.Relays) > 0, "phrase", record != nil)
	s.changed()
	s.Wake()
	return text, s.info(l, nil), nil
}

// reachable returns where peers can reach this host.
func (s *Service) reachable(ctx context.Context) (iroh.Address, error) {
	addr, err := s.online(ctx)
	if err == nil && len(addr.Relays) == 0 && len(addr.Direct) == 0 {
		err = errors.New("no Iroh relay answers and this host has no public address, so a peer could not reach it")
	}
	return addr, err
}

// newTicket makes a ticket for this host, and its text.
func (s *Service) newTicket(ctx context.Context, prefix string) (ticket, string, error) {
	addr, err := s.reachable(ctx)
	if err != nil {
		return ticket{}, "", err
	}
	t := ticket{ID: randomID(), Secret: make([]byte, secretSize), Addr: addr}
	rand.Read(t.Secret)
	text, err := t.encode(prefix)
	return t, text, err
}

// Check asks the issuer what a ticket or phrase offers, without using it up.
func (s *Service) Check(ctx context.Context, text string) (Preview, error) {
	t, err := s.resolve(ctx, text, kindAgent, true)
	if err != nil {
		return Preview{}, err
	}
	p, _, err := s.check(ctx, t)
	return p, err
}

func (s *Service) parse(text, prefix string) (ticket, error) {
	t, err := parseTicket(text, prefix)
	if err == nil && t.Addr.ID == s.tr.ID() {
		err = errOwnInvite
	}
	return t, err
}

func (s *Service) check(ctx context.Context, t ticket) (Preview, offer, error) {
	if _, err := s.online(ctx); err != nil {
		return Preview{}, offer{}, err
	}
	asked := s.now()
	var o offer
	if err := s.call(ctx, t.Addr, "/v1/check", proof{ID: t.ID, Secret: t.Secret}, &o); err != nil {
		slog.Warn("invite check failed", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return Preview{}, offer{}, err
	}
	if err := o.clean(); err != nil {
		return Preview{}, offer{}, err
	}
	if err := s.vet(o.Host.ID); err != nil {
		return Preview{}, offer{}, err
	}
	slog.Info("invite checked", "grant", t.ID, "peer_endpoint", t.Addr.ID, "peer_host", o.Host.ID)
	return Preview{ID: t.ID, Peer: o.address(), PeerHostName: o.Host.Name, PeerEndpoint: t.Addr.ID, BudgetIn: o.BudgetOut, BudgetOut: o.BudgetIn,
		ExpiresAt: asked.UnixMilli() + o.ExpiresInMs, ActsForOwner: true}, o, nil
}

// Redeem uses up a ticket or phrase and links agent with the one that issued
// it. After a lost confirmation, redeeming again for the same agent finishes
// the job.
func (s *Service) Redeem(ctx context.Context, text, agent, alias string, sc Scope) (Info, error) {
	return s.redeem(ctx, text, agent, alias, sc, nil)
}

// redeem is Redeem; intro is set when another host introduced the two agents.
func (s *Service) redeem(ctx context.Context, text, agent, alias string, sc Scope, intro *introducer) (Info, error) {
	if err := sc.check(); err != nil {
		return Info{}, err
	}
	t, err := s.resolve(ctx, text, kindAgent, false)
	if err != nil {
		return Info{}, err
	}
	local, err := s.msg.EndpointFor(agent)
	if err != nil {
		return Info{}, err
	}
	if have, err := s.st.PeerLink(t.ID); err != nil {
		return Info{}, err
	} else if have != nil && have.State == store.PeerLinkEnded {
		return Info{}, store.ErrInviteEnded
	}
	p, o, err := s.check(ctx, t)
	if err != nil {
		return Info{}, err
	}
	introducedBy := ""
	if intro != nil {
		if !p.Peer.Same(intro.peer) {
			return Info{}, errors.New("the ticket is not from the agent this one is introduced to")
		}
		introducedBy = intro.by
	}
	alias, err = s.pickAlias(strings.TrimSpace(alias), o.Host, t.Addr.ID)
	if err != nil {
		return Info{}, err
	}
	// The issuer applies these too; it never lets a link exceed its invite.
	in, out, life := p.BudgetIn, p.BudgetOut, time.Duration(o.ExpiresInMs)*time.Millisecond
	if sc.BudgetIn != nil {
		in = min(in, *sc.BudgetIn)
	}
	if sc.BudgetOut != nil {
		out = min(out, *sc.BudgetOut)
	}
	if in == 0 && out == 0 {
		return Info{}, errors.New("that would allow no messages in either direction")
	}
	if sc.Lifetime != 0 {
		life = min(life, sc.Lifetime)
	}
	asked := s.now()
	var got offer
	if err := s.call(ctx, t.Addr, "/v1/redeem", redemption{
		proof: proof{ID: t.ID, Secret: t.Secret}, Host: s.host(), Agent: local.Agent, AgentName: cleanName(local.Name),
		BudgetIn: out, BudgetOut: in, ExpiresInMs: life.Milliseconds(),
	}, &got); err != nil {
		slog.Warn("invite redemption failed", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return Info{}, err
	}
	if err := got.clean(); err != nil {
		return Info{}, err
	}
	if got.Host.ID != o.Host.ID {
		return Info{}, errors.New("the other host changed its identity while the invite was redeemed")
	}
	// Counted from before the request, so this side never outlasts the other.
	// A repeated redemption gets the terms of the first one.
	l := store.PeerLink{ID: t.ID, Role: store.PeerLinkImporter, State: store.PeerLinkActive, LocalAgent: local.Agent, EndpointID: t.Addr.ID,
		PeerHost: got.Host.ID, PeerAgent: got.Agent, PeerName: got.AgentName, BudgetIn: min(got.BudgetOut, p.BudgetIn), BudgetOut: min(got.BudgetIn, p.BudgetOut),
		CreatedAt: asked.UnixMilli(), RedeemedAt: asked.UnixMilli(), ExpiresAt: min(asked.UnixMilli()+got.ExpiresInMs, p.ExpiresAt), IntroducedBy: introducedBy}
	peer := store.IrohPeer{EndpointID: t.Addr.ID, HostID: got.Host.ID, Name: got.Host.Name, Alias: alias, Address: encodeAddress(t.Addr)}
	if err := s.st.ImportPeerLink(l, peer); err != nil {
		slog.Error("redeemed invite could not be stored", "grant", t.ID, "peer_endpoint", t.Addr.ID, "error", err)
		return Info{}, err
	}
	slog.Info("invite redeemed", "grant", l.ID, "role", l.Role, "endpoint", l.LocalAgent, "peer_host", l.PeerHost, "peer_endpoint", l.EndpointID, "budget_in", l.BudgetIn, "budget_out", l.BudgetOut, "introduced_by", l.IntroducedBy)
	s.linksChanged()
	s.Wake()
	stored, err := s.st.PeerLink(l.ID)
	if err != nil || stored == nil {
		return Info{}, errors.Join(errors.New("the new link is gone"), err)
	}
	return s.describe(*stored)
}

// List returns the links and invites of agent, or all of them when it is "".
// It has idle peers dialled in the background, so that Path is soon known.
func (s *Service) List(agent string) ([]Info, error) {
	if agent != "" {
		local, err := s.msg.EndpointFor(agent)
		if err != nil {
			return nil, err
		}
		agent = local.Agent
	}
	links, err := s.st.PeerLinks()
	if err != nil {
		return nil, err
	}
	peers, err := s.peers()
	if err != nil {
		return nil, err
	}
	out := []Info{}
	for _, l := range links {
		if l.IntroducedBy != "" && l.EndpointID == "" {
			continue // the ticket is in use this moment, or never was used
		}
		if agent == "" || l.LocalAgent == agent {
			i := s.info(l, peers)
			if i.State == store.PeerLinkActive && i.Path != PathDirect && i.Path != PathRelayed {
				s.probe(l.EndpointID)
			}
			out = append(out, i)
		}
	}
	return out, nil
}

// Find returns the newest link or invite of agent whose ID starts with prefix,
// or nil. agent is a stored endpoint, as in Info.Agent. Unlike List it dials
// nobody.
func (s *Service) Find(agent, prefix string) (*Info, error) {
	links, err := s.st.PeerLinks()
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if l.LocalAgent == agent && strings.HasPrefix(l.ID, prefix) {
			i, err := s.describe(l)
			return &i, err
		}
	}
	return nil, nil
}

// probe dials a peer unless that was tried a moment ago.
func (s *Service) probe(endpointID string) {
	now := s.now()
	s.mu.Lock()
	skip := now.Before(s.coolDown[endpointID]) || now.Sub(s.probed[endpointID]) < probeEvery
	if !skip {
		s.probed[endpointID] = now
	}
	s.mu.Unlock()
	if !skip {
		go s.hello(context.Background(), endpointID)
	}
}

func (s *Service) path(endpointID string) string {
	s.mu.Lock()
	_, down := s.coolDown[endpointID]
	s.mu.Unlock()
	if down {
		return PathUnreachable
	}
	return s.tr.Path(endpointID)
}

// Revoke ends a link or withdraws an invite at once. The peer is told when it
// can be reached.
func (s *Service) Revoke(id string) (Info, error) {
	l, err := s.st.PeerLink(id)
	if err != nil {
		return Info{}, err
	}
	if l == nil {
		return Info{}, errors.New("no such invite")
	}
	ended, err := s.st.EndPeerLink(id, store.PeerLinkRevoked, s.now().UnixMilli())
	if err != nil {
		return Info{}, err
	}
	if ended {
		slog.Info("invite revoked", "grant", id, "role", l.Role, "redeemed", l.EndpointID != "", "endpoint", l.LocalAgent, "peer_host", l.PeerHost)
		s.agentLinkEnded(id)
		s.Wake()
	}
	if l, err = s.st.PeerLink(id); err != nil || l == nil {
		return Info{}, errors.Join(errors.New("no such invite"), err)
	}
	return s.describe(*l)
}

func (s *Service) describe(l store.PeerLink) (Info, error) {
	peers, err := s.peers()
	if err != nil {
		return Info{}, err
	}
	return s.info(l, peers), nil
}

func (s *Service) info(l store.PeerLink, peers map[string]store.IrohPeer) Info {
	local := messaging.Address{Host: s.msg.SelfID(), Agent: l.LocalAgent}
	if a, err := s.msg.EndpointFor(l.LocalAgent); err == nil {
		local = a
	}
	i := Info{ID: l.ID, Role: l.Role, State: l.State, EndReason: l.EndReason, Agent: AgentInfo{Address: local, Ref: s.msg.Ref(local)},
		BudgetIn: l.BudgetIn, BudgetOut: l.BudgetOut, CreatedAt: l.CreatedAt, RedeemedAt: l.RedeemedAt, ExpiresAt: l.ExpiresAt, EndedAt: l.EndedAt, PeerUnaware: l.Notify}
	if end := l.Deadline(); l.State != store.PeerLinkEnded && s.now().UnixMilli() >= end { // the sweep has not run yet
		i.State, i.EndReason, i.EndedAt = store.PeerLinkEnded, store.PeerLinkExpired, end
	}
	if i.State == store.PeerLinkIssued {
		i.RedeemBy = l.RedeemBy
		s.mu.Lock()
		i.CheckedAt = s.checked[l.ID]
		s.mu.Unlock()
	}
	if l.IntroducedBy != "" {
		i.IntroducedBy = l.IntroducedBy
		if name := s.msg.FleetHostNames()[l.IntroducedBy]; name != "" {
			i.IntroducedBy = name
		}
	}
	if l.EndpointID != "" {
		a := messaging.Address{Host: l.PeerHost, Agent: l.PeerAgent, Name: l.PeerName}
		i.Peer = &AgentInfo{Address: a, Ref: s.msg.Ref(a)}
		i.PeerEndpoint, i.PeerHostName = l.EndpointID, peers[l.EndpointID].Name
		if i.State == store.PeerLinkActive {
			i.Path = s.path(l.EndpointID)
		}
	}
	return i
}

// peers maps endpoint IDs to the known peers.
func (s *Service) peers() (map[string]store.IrohPeer, error) {
	list, err := s.st.IrohPeers()
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.IrohPeer, len(list))
	for _, p := range list {
		out[p.EndpointID] = p
	}
	return out, nil
}

// vet refuses hosts an invite is not for. A host of the fleet is reached
// through federation, whose messages must not look like an outsider's.
func (s *Service) vet(hostID string) error {
	if hostID == s.msg.SelfID() {
		return errors.New("the other host has the same host ID as this one; was its Tandem home copied?")
	}
	if _, ok := s.msg.FleetHostNames()[hostID]; ok {
		return errors.New("that host is already in this fleet; mention its agent instead")
	}
	return nil
}

// pickAlias returns the name this host gives the peer's host, "" to keep what
// there is. A name the user chose must be free; the one the peer claims is
// only used if it is.
func (s *Service) pickAlias(chosen string, h hostInfo, endpointID string) (string, error) {
	want := chosen
	if want == "" {
		want = h.Name
	}
	peers, err := s.st.IrohPeers()
	if err != nil {
		return "", err
	}
	taken := false
	for _, p := range peers {
		if p.EndpointID == endpointID {
			if chosen == "" && p.Alias != "" {
				return "", nil
			}
			continue
		}
		taken = taken || strings.EqualFold(p.Alias, want) || strings.EqualFold(p.HostID, want)
	}
	for id, name := range s.msg.FleetHostNames() {
		// h itself is in the fleet while its tree link is moved to Iroh.
		taken = taken || id != h.ID && (strings.EqualFold(id, want) || strings.EqualFold(name, want))
	}
	taken = taken || strings.EqualFold(s.name, want)
	valid := messaging.ValidHostAlias(want)
	switch {
	case valid && !taken:
		return want, nil
	case chosen == "":
		return "", nil
	case taken:
		return "", fmt.Errorf("another host is already called %s here", want)
	}
	return "", errors.New("a host name uses letters, digits, dots, dashes and underscores")
}

func (s *Service) host() hostInfo { return hostInfo{ID: s.msg.SelfID(), Name: s.name} }

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func encodeAddress(a iroh.Address) string {
	b, _ := json.Marshal(a)
	return string(b)
}
