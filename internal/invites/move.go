package invites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

// Moving a link of the federation tree to Iroh (docs/federation.md, "Moving a
// link to Iroh"). One host makes a pairing ticket that only its peer may
// redeem and sends it over the old link, which is what proves the peer. The
// peer redeems it over Iroh, so the new link is known to work before the old
// one goes. Each host then replaces the old link in one store transaction, and
// never uses it again.

// The IDs of this package's notifications start with one of these.
const (
	MovePrefix = "host-move-" // a move of a tree link
	PairPrefix = "host-pair-" // a host that claimed a phrase
)

const moveCallTimeout = 30 * time.Second

// Answers to an offer.
const (
	moveAccepted = "accepted"
	moveWaiting  = "waiting" // for the other host's user
)

// TreeLinks lists the tree links, which can be moved.
func (s *Service) TreeLinks() []federation.TreeLink { return s.fed.TreeLinks() }

// RemoveChild makes this host forget a child, together with what the agents
// there, and on the hosts behind it, may send to agents here.
func (s *Service) RemoveChild(hostID string) error {
	links, err := s.st.HostLinks()
	if err != nil {
		return err
	}
	gone, err := s.fed.RemoveChild(hostID)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.PeerHost != hostID || l.Replaces == "" || l.State == store.PeerLinkActive || l.State == store.PeerLinkEnded {
			continue
		}
		// The other host learns of it when it tries to redeem the ticket.
		if _, err := s.Unpair(l.ID); err != nil {
			slog.Warn("move of a removed host's link not given up", "grant", l.ID, "peer_host", hostID, "error", err)
		}
	}
	err = s.msg.RevokeHostLinks(gone)
	s.changed()
	if err != nil {
		return fmt.Errorf("the host was removed, but its agents may still have permission to send messages here: %w", err)
	}
	return nil
}

func (s *Service) treeLink(hostID string) (federation.TreeLink, bool) {
	for _, l := range s.fed.TreeLinks() {
		if l.HostID == hostID {
			return l, true
		}
	}
	return federation.TreeLink{}, false
}

// Move asks a parent or direct child to replace the link with it by a host
// link. want is seen from this host.
func (s *Service) Move(ctx context.Context, hostID string, want HostAccess) (HostLinkInfo, error) {
	if err := want.check(); err != nil {
		return HostLinkInfo{}, err
	}
	tree, ok := s.treeLink(hostID)
	switch {
	case !ok:
		return HostLinkInfo{}, fmt.Errorf("host %s is not a parent or direct child of this one", hostID)
	case !tree.Connected:
		return HostLinkInfo{}, fmt.Errorf("%s is offline; a link is moved while both hosts are connected", tree.Name)
	case tree.Address == "":
		return HostLinkInfo{}, fmt.Errorf("%s does not take requests from this host; start the move there", tree.Name)
	}
	t, text, err := s.newTicket(ctx, hostTicketPrefix)
	if err != nil {
		return HostLinkInfo{}, err
	}
	now := s.now()
	l := store.HostLink{ID: t.ID, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, Verifier: verifier(t.Secret), PeerHost: hostID, Replaces: tree.Side,
		Access: want.Access.String(), Granted: want.Grants.String(), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(pairLifetime).UnixMilli()}
	if err := s.st.AddHostTicket(l); err != nil {
		return HostLinkInfo{}, err
	}
	slog.Info("host link move started", "grant", l.ID, "peer_host", hostID, "side", tree.Side, "access", l.Access, "granted", l.Granted)
	s.changed()
	s.Wake() // the peer may come over Iroh before it answers
	theirs := want.mirrored()
	var answer struct {
		State string `json:"state"`
	}
	err = s.callTree(ctx, tree, map[string]any{"t": "host_move_offer", "ticket": text, "access": theirs.Access, "grants": theirs.Grants}, &answer)
	if err == nil && answer.State != moveAccepted && answer.State != moveWaiting {
		err = errors.New("it sent an unreadable answer")
	}
	if err != nil {
		// The move cuts the link its answer travels on, so the peer may have
		// done it nonetheless. Then there is no ticket left to withdraw.
		withdrawn, storeErr := s.st.WithdrawHostTicket(l.ID)
		if storeErr != nil {
			return HostLinkInfo{}, storeErr
		}
		if withdrawn {
			slog.Warn("host link move was not taken up", "grant", l.ID, "peer_host", hostID, "error", err)
			s.changed()
			if federation.IsAccessDenied(err) {
				return HostLinkInfo{}, fmt.Errorf("%s does not take requests from this host, or its Tandem is too old to move a link: %w", tree.Name, err)
			}
			return HostLinkInfo{}, fmt.Errorf("%s did not take the request (both hosts need this version of Tandem): %w", tree.Name, err)
		}
	}
	slog.Info("host link move offered", "grant", l.ID, "peer_host", hostID, "answer", answer.State)
	return s.hostLink(l.ID)
}

// callTree sends a command over a tree link.
func (s *Service) callTree(ctx context.Context, to federation.TreeLink, command map[string]any, out any) error {
	payload, err := json.Marshal(command)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, moveCallTimeout)
	defer cancel()
	raw, err := s.fed.Call(ctx, to.Address, payload)
	if err != nil {
		return err
	}
	var failed struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &failed); err != nil {
		return errors.New("it sent an unreadable answer")
	}
	if failed.Error != "" {
		return errors.New(failed.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// OfferMove takes a peer's request to move the link with it. origin is the
// host the request came from, and want is seen from this one. A peer with admin
// access here could answer the question itself, so it is not asked.
func (s *Service) OfferMove(_ context.Context, origin, text string, want HostAccess) (state string, err error) {
	tree, ok := s.treeLink(origin)
	if !ok {
		return "", errors.New("only a parent or direct child can move its link with this host")
	}
	if err := want.check(); err != nil {
		return "", err
	}
	t, err := s.parse(text, hostTicketPrefix)
	if err != nil {
		return "", err
	}
	now := s.now()
	l := store.HostLink{ID: t.ID, EndpointID: t.Addr.ID, PeerHost: origin, Replaces: tree.Side, Ticket: text,
		Access: want.Access.String(), Granted: want.Grants.String(), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(pairLifetime).UnixMilli()}
	accepted := tree.Grants >= federation.LevelAdmin
	if err := s.st.AddHostMove(l, accepted); err != nil {
		return "", err
	}
	state = moveWaiting
	if accepted {
		state = moveAccepted
	}
	slog.Info("host link move requested by the other host", "grant", l.ID, "peer_host", origin, "side", tree.Side, "peer_endpoint", l.EndpointID, "access", l.Access, "granted", l.Granted, "state", state)
	s.changed()
	s.Wake()
	return state, nil
}

// CancelMove is told that the other host gave up a move: it withdrew its
// request, or its user declined this host's.
func (s *Service) CancelMove(origin, id string) error {
	l, err := s.st.HostLink(id)
	if err != nil {
		return err
	}
	if l == nil || l.PeerHost != origin || l.Replaces == "" {
		return errors.New("no such move")
	}
	reason := ""
	switch l.State {
	case store.PeerLinkIssued:
		reason = store.HostLinkDeclined
	case store.HostLinkOffered:
		reason = store.PeerLinkPeerRevoked
	default:
		return nil
	}
	if _, err := s.st.EndHostLink(id, reason, s.now().UnixMilli()); err != nil {
		return err
	}
	slog.Info("host link move given up by the other host", "grant", id, "peer_host", origin, "reason", reason)
	s.changed()
	s.Wake() // takes the question away
	return nil
}

// tellMoveCancelled spares the other host's user a request that has no effect.
func (s *Service) tellMoveCancelled(l store.HostLink) {
	tree, ok := s.treeLink(l.PeerHost)
	if !ok || tree.Address == "" {
		return
	}
	if err := s.callTree(context.Background(), tree, map[string]any{"t": "host_move_cancel", "hostLinkId": l.ID}, nil); err != nil {
		slog.Info("peer not told of a cancelled host link move", "grant", l.ID, "peer_host", l.PeerHost, "error", err)
	}
}

// HandleAction answers one of this package's notifications.
func (s *Service) HandleAction(id, action string) error {
	grant := strings.TrimPrefix(strings.TrimPrefix(id, MovePrefix), PairPrefix)
	switch action {
	case "confirm":
		s.notes.Remove(id)
		_, err := s.ConfirmPairing(grant)
		return err
	case "accept":
		ok, err := s.st.AcceptHostMove(grant, s.now().UnixMilli())
		if err != nil {
			return err
		}
		s.notes.Remove(id)
		if !ok {
			return errors.New("that request is no longer open")
		}
		slog.Info("host link move accepted by a person here", "grant", grant)
		s.changed()
		s.Wake()
		return nil
	case "decline":
		s.notes.Remove(id)
		_, err := s.Unpair(grant)
		return err
	case "dismiss":
		s.notes.Remove(id)
		return nil
	}
	return fmt.Errorf("unknown host link action %q", action)
}

// tendQuestions asks about the moves and claims that wait for a person, each
// once, and takes away the questions that are settled. It runs only in tend.
func (s *Service) tendQuestions(links []store.HostLink) {
	open := map[string]bool{}
	for _, l := range links {
		var id string
		var ask func(store.HostLink)
		switch {
		case l.State == store.HostLinkOffered:
			id, ask = MovePrefix+l.ID, s.askMove
		case l.State == store.HostLinkClaimed && l.Role == store.PeerLinkIssuer:
			id, ask = PairPrefix+l.ID, s.askPairing
		default:
			continue
		}
		open[id] = true
		if !s.asked[id] {
			s.asked[id] = true
			ask(l)
		}
	}
	for id := range s.asked {
		if !open[id] {
			delete(s.asked, id)
			s.notes.Remove(id)
		}
	}
}

// terms says what a link gives, to people.
func (a HostAccess) terms() string {
	return strings.ReplaceAll(fmt.Sprintf("It gets %s access here, and this host gets %s access there.", a.Grants, a.Access), "none", "no")
}

func (s *Service) askMove(l store.HostLink) {
	name, behind := l.PeerHost, ""
	if tree, ok := s.treeLink(l.PeerHost); ok {
		name = tree.Name
		if len(tree.Behind) > 0 {
			behind = fmt.Sprintf(" This host then no longer reaches %s.", strings.Join(tree.Behind, ", "))
		}
	}
	s.notes.Upsert(notifications.Notification{
		ID: MovePrefix + l.ID, Severity: "attention",
		Title: "Move the link with " + name + " to Iroh?",
		Message: fmt.Sprintf("%s (%s) asks to replace the federation link between the two hosts with an Iroh link. %s The old link is not used again.%s",
			name, l.PeerHost, accessOf(l).terms(), behind),
		Actions: []notifications.Action{{ID: "accept", Label: "Move", Primary: true}, {ID: "decline", Label: "Decline"}},
	})
}

// finishing keeps two goroutines from finishing one link. done is nil while
// another one does.
func (s *Service) finishing(id string) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moving[id] {
		return nil
	}
	s.moving[id] = true
	return func() { s.mu.Lock(); delete(s.moving, id); s.mu.Unlock() }
}

// finishMove redeems the ticket of an accepted move. Without an answer the
// move stays accepted and tend tries again; until it is done, this host keeps
// using the old link.
func (s *Service) finishMove(ctx context.Context, l store.HostLink) {
	done := s.finishing(l.ID)
	if done == nil {
		return
	}
	defer done()
	err := s.redeemMove(ctx, l)
	var we *wireError
	switch {
	case err == nil || ctx.Err() != nil:
		return
	case !errors.As(err, &we) || we.Code == codeFailed:
		slog.Warn("host link move not finished; trying again", "grant", l.ID, "peer_host", l.PeerHost, "error", err)
		return
	}
	ended, storeErr := s.st.EndHostLink(l.ID, store.HostLinkFailed, s.now().UnixMilli())
	if storeErr != nil {
		slog.Error("failed host link move could not be stored", "grant", l.ID, "error", storeErr)
		return
	}
	if !ended {
		return
	}
	slog.Warn("host link move failed", "grant", l.ID, "peer_host", l.PeerHost, "code", we.Code, "error", err)
	name := l.PeerHost
	if tree, ok := s.treeLink(l.PeerHost); ok {
		name = tree.Name
	}
	s.notes.Upsert(notifications.Notification{
		ID: MovePrefix + l.ID, Severity: "attention", Title: "The link with " + name + " was not moved to Iroh",
		Message: fmt.Sprintf("This host keeps the old link. Reason: %s.", strings.TrimSuffix(err.Error(), ".")),
		Actions: []notifications.Action{{ID: "dismiss", Label: "Dismiss"}},
	})
	s.changed()
}

func (s *Service) redeemMove(ctx context.Context, l store.HostLink) error {
	t, err := s.parse(l.Ticket, hostTicketPrefix)
	if err != nil {
		return refused("%s", err)
	}
	if l.Replaces == store.TreeParent {
		for _, tree := range s.fed.TreeLinks() {
			if tree.Side == store.TreeParent && tree.HostID != l.PeerHost {
				return refused("this host has another parent now")
			}
		}
	}
	return s.redeemHost(ctx, t, accessOf(l), &l)
}
