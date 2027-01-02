package invites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

// The protocol is HTTP/1.1 with one Iroh stream per request. Iroh proves the
// caller's endpoint ID, so a request about a link must come from the endpoint
// that link is bound to. Times travel as durations: the hosts' clocks differ.

// Each protocol has its own name and gives access to nothing of the other.
const (
	ALPN     = "tandem/invite/1"
	HostALPN = "tandem/host/1"
)

const (
	// addressHeader carries the sender's current Iroh address, both ways.
	addressHeader = "Tandem-Address"
	maxBody       = 1 << 20
	callTimeout   = 40 * time.Second
	// unreachableFor spares messages the wait for a peer that just did not
	// answer; the outbox retries them.
	unreachableFor = 45 * time.Second
)

type hostInfo struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type proof struct {
	ID     string `json:"id"`
	Secret []byte `json:"secret"`
}

// offer is an invite, or the link it became, seen from the issuer.
type offer struct {
	Host        hostInfo `json:"host"`
	Agent       string   `json:"agent"`
	AgentName   string   `json:"agentName,omitempty"`
	BudgetIn    int      `json:"budgetIn"`
	BudgetOut   int      `json:"budgetOut"`
	ExpiresInMs int64    `json:"expiresInMs"`
}

// redemption carries the importer's agent and terms, budgets again seen from
// the issuer.
type redemption struct {
	proof
	Host        hostInfo `json:"host"`
	Agent       string   `json:"agent"`
	AgentName   string   `json:"agentName,omitempty"`
	BudgetIn    int      `json:"budgetIn"`
	BudgetOut   int      `json:"budgetOut"`
	ExpiresInMs int64    `json:"expiresInMs"`
}

type grantMessage struct {
	Grant    string              `json:"grant"`
	Envelope *messaging.Envelope `json:"envelope,omitempty"`
}

// Error codes of the protocol.
const (
	codeUnknown = "unknown" // no such invite, or no such link with the caller
	codeUsed    = "used"
	codeEnded   = "ended"
	codeRefused = "refused"
	codeFailed  = "failed"
	codeDenied  = "denied" // the link gives the caller no access
)

type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *wireError) Error() string { return e.Message }

// wireID is what host and agent IDs look like. A peer chooses its own, and
// agents read them.
var wireID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)

// cleanName makes a name from another host safe to show in one line.
func cleanName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s))
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

// clean checks an offer from the issuer before anything here relies on it.
func (o *offer) clean() error {
	if !wireID.MatchString(o.Host.ID) || !wireID.MatchString(o.Agent) || o.BudgetIn < 0 || o.BudgetOut < 0 ||
		o.ExpiresInMs <= 0 || o.ExpiresInMs > MaxLifetime.Milliseconds() {
		return errors.New("the other host sent an invalid invite")
	}
	o.Host.Name, o.AgentName = cleanName(o.Host.Name), cleanName(o.AgentName)
	return nil
}

func (o *offer) address() messaging.Address {
	return messaging.Address{Host: o.Host.ID, Agent: o.Agent, Name: o.AgentName}
}

// Client side.

// dialKey holds the target of a request in its context.
type dialKey struct{}

type dialTarget struct {
	addr iroh.Address
	alpn string
}

func (s *Service) newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true, // the helper reuses the QUIC connection
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				to := ctx.Value(dialKey{}).(dialTarget)
				return s.tr.Dial(ctx, to.addr, to.alpn)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// call sends one request of the invite protocol to a peer. A *wireError is the
// peer's answer; any other error means there was none.
func (s *Service) call(ctx context.Context, addr iroh.Address, path string, body, out any) error {
	return s.request(ctx, dialTarget{addr, ALPN}, path, body, out)
}

func (s *Service) request(ctx context.Context, to dialTarget, path string, body, out any) error {
	addr := to.addr
	s.touch()
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, dialKey{}, to), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr.ID+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(addressHeader, encodeAddress(s.address()))
	res, err := s.client.Do(req)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.noAnswer(addr.ID)
		}
		return fmt.Errorf("the other host does not answer: %w", err)
	}
	defer res.Body.Close()
	s.heardFrom(addr.ID, res.Header.Get(addressHeader))
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return fmt.Errorf("the other host's answer was cut off: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return refusal(res.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("the other host sent an unreadable answer: %w", err)
	}
	return nil
}

// refusal is the error in a peer's answer.
func refusal(status int, body []byte) error {
	e := &wireError{}
	if json.Unmarshal(body, e) != nil || e.Code == "" {
		return fmt.Errorf("the other host answered with status %d", status)
	}
	e.Message = cleanName(e.Message)
	return e
}

// noAnswer notes that a peer cannot be reached.
func (s *Service) noAnswer(endpointID string) {
	s.mu.Lock()
	_, wasDown := s.coolDown[endpointID]
	s.coolDown[endpointID] = s.now().Add(unreachableFor)
	s.mu.Unlock()
	if !wasDown {
		s.changed()
	}
}

// SendPeer implements messaging.PeerTransport.
func (s *Service) SendPeer(ctx context.Context, link store.PeerLink, env messaging.Envelope) (messaging.Result, error) {
	addr, err := s.reach(link.EndpointID)
	if err != nil {
		return messaging.Result{}, err
	}
	// What only concerns this host stays here. The peer names both agents from
	// its own record of the link.
	env.Grant, env.FromSession, env.Answers, env.Channel, env.Attachments = "", "", nil, "", nil
	var res messaging.Result
	err = s.call(ctx, addr, "/v1/messages", grantMessage{Grant: link.ID, Envelope: &env}, &res)
	var we *wireError
	switch {
	case err == nil && (res.ID != env.ID || res.Status == ""):
		return messaging.Result{}, errors.New("the other host sent an unreadable receipt")
	case errors.As(err, &we) && we.Code == codeEnded:
		s.peerEnded(link)
		return messaging.Result{ID: env.ID, Status: messaging.StatusRejected, Error: messaging.ErrInviteEnded, Message: "the invite link ended on the other host"}, nil
	}
	// "unknown" is retried like silence: a peer that lost the confirmation of
	// its redemption does not have the link yet.
	return res, err
}

// peerEnded records that the peer no longer has a link.
func (s *Service) peerEnded(link store.PeerLink) {
	ended, err := s.st.EndPeerLink(link.ID, store.PeerLinkPeerRevoked, s.now().UnixMilli())
	if err != nil {
		slog.Error("peer link end could not be stored", "grant", link.ID, "error", err)
		return
	}
	if ended {
		slog.Info("peer link ended by the other host", "grant", link.ID, "endpoint", link.LocalAgent, "peer_host", link.PeerHost)
		s.agentLinkEnded(link.ID)
	}
}

// reach returns a peer's last known address, or an error while it is known not
// to answer.
func (s *Service) reach(endpointID string) (iroh.Address, error) {
	s.mu.Lock()
	until := s.coolDown[endpointID]
	s.mu.Unlock()
	if s.now().Before(until) {
		return iroh.Address{}, errors.New("the other host did not answer a moment ago")
	}
	peers, err := s.peers()
	if err != nil {
		return iroh.Address{}, err
	}
	addr := iroh.Address{}
	if raw := peers[endpointID].Address; raw != "" {
		if err := json.Unmarshal([]byte(raw), &addr); err != nil {
			slog.Warn("stored peer address is unreadable", "peer_endpoint", endpointID, "error", err)
		}
	}
	addr.ID = endpointID // whatever the peer claimed
	return addr, nil
}

// heardFrom notes that a peer answers, and where it says it can be reached.
func (s *Service) heardFrom(endpointID, address string) {
	s.mu.Lock()
	_, wasDown := s.coolDown[endpointID]
	delete(s.coolDown, endpointID)
	s.mu.Unlock()
	if wasDown {
		slog.Info("peer answers again", "peer_endpoint", endpointID)
		s.linksChanged()     // messages may be waiting for it
		s.fed.PeersChanged() // and so may the tunnel
		s.Wake()
	}
	var a iroh.Address
	if address == "" || len(address) > maxTicketSize || json.Unmarshal([]byte(address), &a) != nil || a.ID != endpointID ||
		len(a.Relays) == 0 && len(a.Direct) == 0 {
		return
	}
	if err := s.st.SetIrohPeerAddress(endpointID, encodeAddress(a)); err != nil {
		slog.Error("peer address could not be stored", "peer_endpoint", endpointID, "error", err)
	}
}

// Server side.

type peerKey struct{}

func (s *Service) inviteRoutes() http.Handler {
	mux := http.NewServeMux()
	if !s.minionOnly {
		handle(s, mux, "/v1/check", s.serveCheck)
		handle(s, mux, "/v1/redeem", s.serveRedeem)
	}
	handle(s, mux, "/v1/messages", s.serveMessage)
	handle(s, mux, "/v1/revoke", s.serveRevoke)
	handle(s, mux, "/v1/hello", func(context.Context, string, struct{}) (any, error) { return struct{}{}, nil })
	return mux
}

func newServer(routes http.Handler) *http.Server {
	return &http.Server{
		Handler: routes, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, peerKey{}, c.(iroh.Stream).Peer)
		},
	}
}

// handle serves one request type. Its errors reach the peer only as protocol
// codes, or as "failed".
func handle[T any](s *Service, mux *http.ServeMux, path string, fn func(ctx context.Context, peer string, in T) (any, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		peer := r.Context().Value(peerKey{}).(string)
		s.touch()
		s.heardFrom(peer, r.Header.Get(addressHeader))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(addressHeader, encodeAddress(s.address()))
		var in T
		var out any
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in)
		if err != nil {
			err = &wireError{Code: codeRefused, Message: "unreadable request"}
		} else {
			out, err = fn(r.Context(), peer, in)
		}
		if err != nil {
			we := toWire(err)
			slog.Warn("peer request refused", "path", path, "peer_endpoint", peer, "code", we.Code, "error", err)
			writeRefusal(w, we)
			return
		}
		json.NewEncoder(w).Encode(out)
	})
}

func writeRefusal(w http.ResponseWriter, we *wireError) {
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(we)
}

func toWire(err error) *wireError {
	var we *wireError
	switch {
	case errors.As(err, &we):
		return we
	case errors.Is(err, store.ErrInviteUnknown):
		return &wireError{codeUnknown, err.Error()}
	case errors.Is(err, store.ErrInviteUsed):
		return &wireError{codeUsed, err.Error()}
	case errors.Is(err, store.ErrInviteEnded):
		return &wireError{codeEnded, err.Error()}
	case errors.Is(err, store.ErrPeerBound):
		return &wireError{codeRefused, err.Error()}
	}
	return &wireError{codeFailed, "the other host had an internal error"}
}

func refused(format string, args ...any) error {
	return &wireError{Code: codeRefused, Message: fmt.Sprintf(format, args...)}
}

func (s *Service) offer(l *store.PeerLink) (offer, error) {
	a, err := s.msg.EndpointFor(l.LocalAgent)
	if err != nil {
		return offer{}, refused("the agent that invites you is not open")
	}
	return offer{Host: s.host(), Agent: a.Agent, AgentName: cleanName(a.Name), BudgetIn: l.BudgetIn, BudgetOut: l.BudgetOut,
		ExpiresInMs: l.ExpiresAt - s.now().UnixMilli()}, nil
}

func (s *Service) serveCheck(_ context.Context, peer string, in proof) (any, error) {
	l, err := s.st.PeerInvite(in.ID, verifier(in.Secret), s.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if l.State == store.PeerLinkActive && l.EndpointID != peer {
		return nil, store.ErrInviteUsed
	}
	slog.Info("invite checked by a peer", "grant", l.ID, "peer_endpoint", peer)
	if l.State == store.PeerLinkIssued {
		s.mu.Lock()
		s.checked[l.ID] = s.now().UnixMilli()
		s.mu.Unlock()
		s.changed()
	}
	return s.offer(l)
}

func (s *Service) serveRedeem(_ context.Context, peer string, in redemption) (any, error) {
	if !wireID.MatchString(in.Host.ID) || !wireID.MatchString(in.Agent) || in.BudgetIn < 0 || in.BudgetOut < 0 || in.BudgetIn+in.BudgetOut == 0 || in.ExpiresInMs <= 0 {
		return nil, refused("invalid redemption")
	}
	now := s.now()
	// Only someone who holds the ticket learns anything about this host.
	l, err := s.st.PeerInvite(in.ID, verifier(in.Secret), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	first := l.State == store.PeerLinkIssued
	if first && min(l.BudgetIn, in.BudgetIn)+min(l.BudgetOut, in.BudgetOut) == 0 {
		return nil, refused("that would allow no messages in either direction")
	}
	if in.Host.ID == s.msg.SelfID() {
		return nil, refused("both hosts have the same host ID")
	}
	if err := s.vet(in.Host.ID); err != nil {
		return nil, refused("the inviting host already has your host in its fleet")
	}
	if _, err := s.offer(l); err != nil {
		return nil, err
	}
	host := hostInfo{ID: in.Host.ID, Name: cleanName(in.Host.Name)}
	alias, err := s.pickAlias("", host, peer)
	if err != nil {
		return nil, err
	}
	l, err = s.st.RedeemPeerInvite(verifier(in.Secret),
		store.PeerLink{ID: in.ID, PeerAgent: in.Agent, PeerName: cleanName(in.AgentName), BudgetIn: in.BudgetIn, BudgetOut: in.BudgetOut,
			ExpiresAt: now.UnixMilli() + min(in.ExpiresInMs, MaxLifetime.Milliseconds())},
		store.IrohPeer{EndpointID: peer, HostID: host.ID, Name: host.Name, Alias: alias}, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	slog.Info("invite redeemed", "grant", l.ID, "role", l.Role, "first", first, "endpoint", l.LocalAgent, "peer_host", l.PeerHost, "peer_endpoint", peer, "budget_in", l.BudgetIn, "budget_out", l.BudgetOut)
	if first {
		s.linksChanged()
	}
	return s.offer(l)
}

// linkWith returns a link of the calling endpoint. A link of another endpoint
// is as unknown as one that does not exist.
func (s *Service) linkWith(peer, id string) (*store.PeerLink, error) {
	l, err := s.st.PeerLink(id)
	if err != nil {
		return nil, err
	}
	if l == nil || l.EndpointID == "" || l.EndpointID != peer {
		return nil, &wireError{codeUnknown, "no such link"}
	}
	return l, nil
}

func (s *Service) serveMessage(ctx context.Context, peer string, in grantMessage) (any, error) {
	l, err := s.linkWith(peer, in.Grant)
	if err != nil {
		return nil, err
	}
	if !l.Active(s.now().UnixMilli()) {
		return nil, &wireError{codeEnded, "the link ended"}
	}
	if in.Envelope == nil {
		return nil, refused("no message")
	}
	return s.msg.DeliverPeer(ctx, *l, *in.Envelope), nil
}

func (s *Service) serveRevoke(_ context.Context, peer string, in grantMessage) (any, error) {
	l, err := s.linkWith(peer, in.Grant)
	if err != nil {
		return nil, err
	}
	s.peerEnded(*l)
	return struct{}{}, nil
}
