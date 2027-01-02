package invites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	MinionPrefix     = "minion:"
	minionAgent      = "minion"
	minionClaimPath  = "/v1/minions/claim"
	minionStatusPath = "/v1/minions/status"
	minionLeavePath  = "/v1/minions/leave"
	minionPoll       = 5 * time.Second
)

// MinionInfo is the home's view of one temporary agent. It has no phrase or secret.
type MinionInfo struct {
	ID        string   `json:"id"`
	HomeKey   string   `json:"homeKey"`
	State     string   `json:"state"`
	Session   string   `json:"session"`
	Host      string   `json:"host,omitempty"`
	HostName  string   `json:"hostName,omitempty"`
	User      string   `json:"user,omitempty"`
	Key       string   `json:"key,omitempty"`
	Models    []string `json:"models"`
	Confirm   bool     `json:"confirm"`
	RedeemBy  int64    `json:"redeemBy"`
	Deadline  int64    `json:"deadline"`
	EndReason string   `json:"endReason,omitempty"`
}

func (s *Service) minionInfo(m store.Minion) MinionInfo {
	return MinionInfo{ID: m.ID, HomeKey: shortKey(s.tr.ID()), State: m.State, Session: m.LocalAgent, Host: m.PeerHost,
		HostName: m.PeerName, User: m.PeerUser, Key: shortKey(m.EndpointID), Models: m.Models, Confirm: m.Confirm,
		RedeemBy: m.RedeemBy, Deadline: m.Deadline, EndReason: m.EndReason}
}

func (s *Service) CreateMinion(ctx context.Context, session string, models []string, confirm bool, lifetime time.Duration) (string, MinionInfo, error) {
	if s.minionOnly {
		return "", MinionInfo{}, errors.New("a minion cannot invite a minion")
	}
	if err := (Scope{Lifetime: lifetime}).check(); err != nil {
		return "", MinionInfo{}, err
	}
	if len(models) == 0 || len(models) > 32 || slices.Contains(models, "") {
		return "", MinionInfo{}, errors.New("choose 1 to 32 inference models")
	}
	_, err := s.msg.EndpointFor(session)
	if err != nil || !wireID.MatchString(session) || strings.HasPrefix(session, "paddler:") {
		return "", MinionInfo{}, errors.New("choose an open local session")
	}
	if lifetime == 0 {
		lifetime = DefaultLifetime
	}
	t, phrase, record, err := s.newPhrase(ctx, kindMinion)
	if err != nil {
		return "", MinionInfo{}, err
	}
	now := s.now()
	m := store.Minion{ID: t.ID, Role: store.PeerLinkIssuer, State: store.PeerLinkIssued, LocalAgent: session, Models: models,
		Confirm: confirm, CreatedAt: now.UnixMilli(), Deadline: now.Add(lifetime).UnixMilli(), RedeemBy: now.Add(min(lifetime, phraseLifetime)).UnixMilli(),
		Verifier: verifier(t.Secret), PhraseRecord: record}
	if err := s.st.AddMinion(m); err != nil {
		return "", MinionInfo{}, err
	}
	slog.Info("minion invite created", "grant", m.ID, "session", session, "confirm", confirm, "deadline", m.Deadline)
	s.Wake()
	return phrase, s.minionInfo(m), nil
}

func (s *Service) Minions() ([]MinionInfo, error) {
	rows, err := s.st.Minions()
	if err != nil {
		return nil, err
	}
	out := make([]MinionInfo, 0, len(rows))
	for _, m := range rows {
		if m.Role == store.PeerLinkIssuer {
			out = append(out, s.minionInfo(m))
		}
	}
	return out, nil
}

func (s *Service) ApproveMinion(id string) error {
	ok, err := s.st.ApproveMinion(id, s.now().UnixMilli())
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("that minion no longer waits for confirmation")
	}
	slog.Info("minion claim approved", "grant", id)
	s.Wake()
	return nil
}

func (s *Service) DismissMinion(id string) error {
	m, err := s.st.Minion(id)
	if err != nil {
		return err
	}
	if m == nil || m.Role != store.PeerLinkIssuer {
		return errors.New("no such minion")
	}
	return s.endMinion(id, store.PeerLinkRevoked)
}

func (s *Service) HandleMinionAction(id, action string) error {
	id = strings.TrimPrefix(id, MinionPrefix)
	switch action {
	case "approve":
		return s.ApproveMinion(id)
	case "dismiss":
		return s.DismissMinion(id)
	default:
		return fmt.Errorf("unknown minion action %q", action)
	}
}

func (s *Service) endMinion(id, reason string) error {
	changed, err := s.st.EndMinion(id, reason, s.now().UnixMilli())
	if changed {
		slog.Info("minion grant ended", "grant", id, "reason", reason)
		s.hostsChanged()
		s.Wake()
	}
	return err
}

// MinionConnection describes the approved grants as seen on the minion.
type MinionConnection struct {
	ID       string
	Models   []string
	Deadline time.Time
}

func minionConnection(m store.Minion) MinionConnection {
	return MinionConnection{m.ID, m.Models, time.UnixMilli(m.Deadline)}
}

type minionClaim struct {
	proof
	Host hostInfo     `json:"host"`
	Addr iroh.Address `json:"address"`
	User string       `json:"user"`
}

type minionOffer struct {
	State     string   `json:"state"`
	Host      hostInfo `json:"host"`
	Session   string   `json:"session"`
	Models    []string `json:"models"`
	Remaining int64    `json:"remainingMs"`
}

type minionID struct {
	ID string `json:"id"`
}

func (s *Service) serveMinionClaim(_ context.Context, endpoint string, in minionClaim) (any, error) {
	if s.minionOnly || !validPeerHost(in.Host.ID) || in.Addr.ID != endpoint {
		return nil, refused("invalid minion claim")
	}
	m, err := s.st.Minion(in.ID)
	if err != nil {
		return nil, err
	}
	if m == nil || m.Role != store.PeerLinkIssuer {
		return nil, store.ErrInviteUnknown
	}
	if m.State != store.PeerLinkEnded {
		if _, err := s.msg.EndpointFor(m.LocalAgent); err != nil {
			return nil, store.ErrInviteEnded
		}
	}
	if m.EndpointID == "" { // an existing claim is already bound to this host ID
		if paired, err := s.vetHost(in.Host.ID, endpoint, false); err != nil || paired {
			return nil, refused("use a fresh minion, not a host already in this fleet")
		}
	}
	host := hostInfo{ID: in.Host.ID, Name: cleanName(in.Host.Name)}
	alias, err := s.pickAlias("", host, endpoint)
	if err != nil {
		return nil, err
	}
	now := s.now().UnixMilli()
	peer := store.IrohPeer{EndpointID: endpoint, HostID: host.ID, Name: host.Name, Alias: alias, Address: encodeAddress(in.Addr)}
	m, changed, err := s.st.ClaimMinion(in.ID, verifier(in.Secret), peer, cleanName(in.User), minionAgent, DefaultBudget, now)
	if err != nil {
		return nil, err
	}
	if changed {
		slog.Info("minion claim changed", "grant", m.ID, "state", m.State, "peer_host", m.PeerHost, "peer_endpoint", endpoint)
		if m.State == store.PeerLinkActive {
			s.hostsChanged()
		}
		s.Wake()
	}
	return minionOffer{m.State, s.host(), m.LocalAgent, m.Models, m.Deadline - now}, nil
}

func (s *Service) minionFor(endpoint, id string) (*store.Minion, error) {
	m, err := s.st.Minion(id)
	if err != nil {
		return nil, err
	}
	if m == nil || m.Role != store.PeerLinkIssuer || m.EndpointID != endpoint {
		return nil, store.ErrInviteUnknown
	}
	return m, nil
}

func (s *Service) serveMinionStatus(_ context.Context, endpoint string, in minionID) (any, error) {
	m, err := s.minionFor(endpoint, in.ID)
	if err != nil {
		return nil, err
	}
	if m.State != store.PeerLinkActive || s.now().UnixMilli() >= m.Deadline {
		return nil, store.ErrInviteEnded
	}
	return struct{}{}, nil
}

func (s *Service) serveMinionLeave(_ context.Context, endpoint string, in minionID) (any, error) {
	if _, err := s.minionFor(endpoint, in.ID); err != nil {
		return nil, err
	}
	return struct{}{}, s.endMinion(in.ID, store.PeerLinkPeerRevoked)
}

// MinionJoin claims once, polls for approval and persists the resulting
// association. A service restart resumes the stored association without a phrase.
func (s *Service) MinionJoin(ctx context.Context, phrase, expectedHomeKey, localAgent, user string, out io.Writer) (MinionConnection, error) {
	var zero MinionConnection
	if localAgent != minionAgent {
		return zero, errors.New("invalid local minion session")
	}
	rows, err := s.st.Minions()
	if err != nil {
		return zero, err
	}
	for _, m := range rows {
		if m.Role != store.PeerLinkImporter {
			continue
		}
		if m.State != store.PeerLinkActive || s.now().UnixMilli() >= m.Deadline {
			return zero, store.ErrInviteEnded
		}
		if err := s.tr.Start(ctx); err != nil {
			return zero, err
		}
		return minionConnection(m), nil
	}
	if phrase == "" {
		return zero, errors.New("no minion phrase or saved connection")
	}
	t, err := s.resolve(ctx, phrase, kindMinion, false)
	if err != nil {
		return zero, err
	}
	fmt.Fprintf(out, "Home key: %s\nMinion key: %s\n", shortKey(t.Addr.ID), shortKey(s.tr.ID()))
	if key := strings.ToLower(strings.Join(strings.Fields(expectedHomeKey), "")); expectedHomeKey != "" && (len(key) < 16 || !strings.HasPrefix(t.Addr.ID, key)) {
		return zero, errors.New("the home key does not match; refusing to join")
	}
	addr, err := s.online(ctx)
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, phraseLifetime)
	defer cancel()
	request := minionClaim{proof{t.ID, t.Secret}, s.host(), addr, user}
	waiting := false
	for {
		asked := s.now()
		var offer minionOffer
		err := s.callHost(ctx, t.Addr, minionClaimPath, request, &offer)
		var we *wireError
		switch {
		case err == nil:
			if !validPeerHost(offer.Host.ID) || !wireID.MatchString(offer.Session) || len(offer.Models) == 0 || offer.Remaining <= 0 || offer.Remaining > MaxLifetime.Milliseconds() {
				return zero, errors.New("the home sent an invalid minion grant")
			}
			switch offer.State {
			case store.PeerLinkActive:
				host := hostInfo{ID: offer.Host.ID, Name: cleanName(offer.Host.Name)}
				if _, err := s.vetHost(host.ID, t.Addr.ID, false); err != nil {
					return zero, err
				}
				alias, err := s.pickAlias("", host, t.Addr.ID)
				if err != nil {
					return zero, err
				}
				m := store.Minion{ID: t.ID, Role: store.PeerLinkImporter, State: store.PeerLinkActive, LocalAgent: localAgent,
					Models: offer.Models, CreatedAt: asked.UnixMilli(), Deadline: asked.UnixMilli() + offer.Remaining}
				if err := s.st.ImportMinion(m, store.IrohPeer{EndpointID: t.Addr.ID, HostID: host.ID, Name: host.Name, Alias: alias, Address: encodeAddress(t.Addr)}, offer.Session, DefaultBudget); err != nil {
					return zero, err
				}
				s.hostsChanged()
				s.Wake()
				return minionConnection(m), nil
			case store.HostLinkClaimed:
				if !waiting {
					fmt.Fprintln(out, "Waiting for the home operator to confirm this minion…")
					waiting = true
				}
			default:
				return zero, errors.New("the home sent an invalid minion state")
			}
		case errors.As(err, &we) && we.Code == codeEnded:
			return zero, store.ErrInviteEnded
		case we != nil && we.Code != codeFailed:
			return zero, err
		default:
			slog.Warn("minion claim will retry", "grant", t.ID, "error", err)
		}
		if err := waitMinion(ctx, minionPoll); err != nil {
			return zero, err
		}
		request.Addr = s.address()
	}
}

// MinionWatch renews reachability and checks for an authenticated dismissal.
// Loss of connectivity is not dismissal; the local deadline always applies.
func (s *Service) MinionWatch(ctx context.Context, id string) error {
	m, err := s.st.Minion(id)
	if err != nil {
		return err
	}
	if m == nil || m.Role != store.PeerLinkImporter {
		return store.ErrInviteEnded
	}
	deadline, cancel := context.WithTimeout(ctx, time.UnixMilli(m.Deadline).Sub(s.now()))
	defer cancel()
	down := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if deadline.Err() != nil || s.now().UnixMilli() >= m.Deadline {
			return s.endMinion(id, store.PeerLinkExpired)
		}
		m, err := s.st.Minion(id)
		if err != nil {
			return err
		}
		if m == nil || m.State == store.PeerLinkEnded {
			return nil
		}
		addr, err := s.reach(m.EndpointID)
		if err == nil {
			err = s.callHost(deadline, addr, minionStatusPath, minionID{id}, nil)
		}
		var we *wireError
		if errors.As(err, &we) && (we.Code == codeEnded || we.Code == codeUnknown) {
			return s.endMinion(id, store.PeerLinkPeerRevoked)
		}
		if down != (err != nil) {
			down = err != nil
			slog.Info("minion home connectivity changed", "grant", id, "connected", !down, "error", err)
		}
		_ = waitMinion(deadline, minionPoll)
	}
}

func (s *Service) MinionLeave(ctx context.Context, id string) error {
	m, err := s.st.Minion(id)
	if err != nil || m == nil || m.Role != store.PeerLinkImporter {
		return err
	}
	addr, err := s.reach(m.EndpointID)
	if err == nil {
		err = s.callHost(ctx, addr, minionLeavePath, minionID{id}, nil)
	}
	return errors.Join(err, s.endMinion(id, store.PeerLinkRevoked))
}

func waitMinion(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Service) isMinion(id string) bool {
	m, err := s.st.Minion(id)
	return err != nil || m != nil
}

func (s *Service) minionLive(id string) bool {
	m, err := s.st.Minion(id)
	return err == nil && (m == nil || m.State == store.PeerLinkActive && s.now().UnixMilli() < m.Deadline)
}

func (s *Service) agentLinkEnded(id string) {
	if s.isMinion(id) {
		s.hostsChanged()
		return
	}
	s.linksChanged()
}

func (s *Service) minionRoutes(mux *http.ServeMux) {
	handle(s, mux, minionClaimPath, s.serveMinionClaim)
	handle(s, mux, minionStatusPath, s.serveMinionStatus)
	handle(s, mux, minionLeavePath, s.serveMinionLeave)
}

// tendMinions returns the earliest live deadline and phrases to republish.
// A pending claim also needs the endpoint, even though its phrase was consumed.
func (s *Service) tendMinions(now time.Time) (next time.Time, phrases []openPhrase, err error) {
	if err := s.st.PruneMinions(now.Add(-keepEnded).UnixMilli()); err != nil {
		slog.Error("old minions could not be removed", "error", err)
	}
	rows, err := s.st.Minions()
	if err != nil {
		return next, nil, err
	}
	cards := make(map[string]bool)
	for _, m := range rows {
		if m.State == store.PeerLinkEnded {
			continue
		}
		at := m.Deadline
		if m.State != store.PeerLinkActive {
			at = min(at, m.RedeemBy)
		}
		if now.UnixMilli() >= at {
			if err := s.endMinion(m.ID, store.PeerLinkExpired); err != nil {
				slog.Error("minion could not be expired", "minion", m.ID, "error", err)
			}
			continue
		}
		if d := time.UnixMilli(at); next.IsZero() || d.Before(next) {
			next = d
		}
		if m.Role != store.PeerLinkIssuer {
			continue
		}
		if m.State == store.PeerLinkIssued && len(m.PhraseRecord) != 0 {
			phrases = append(phrases, openPhrase{m.ID, m.PhraseRecord})
		}
		if s.notes == nil || m.State != store.HostLinkClaimed && m.State != store.PeerLinkActive {
			continue
		}
		id := MinionPrefix + m.ID
		cards[id] = true
		if s.minionCards[id] == m.State {
			continue
		}
		note := notifications.Notification{ID: id, Severity: "attention",
			Title: "Minion joined: " + m.PeerName, Message: fmt.Sprintf("%s on %s (%s). Key: %s.", m.PeerUser, m.PeerName, m.PeerHost, shortKey(m.EndpointID)),
			Actions: []notifications.Action{{ID: "dismiss", Label: "Dismiss minion"}}}
		if m.State == store.HostLinkClaimed {
			note.Title = "Confirm minion: " + m.PeerName
			note.Message = fmt.Sprintf("Confirm only if the minion shows key %s. %s", shortKey(m.EndpointID), note.Message)
			note.Actions = append([]notifications.Action{{ID: "approve", Label: "Keys match, join", Primary: true}}, note.Actions...)
		}
		s.notes.Upsert(note)
		s.minionCards[id] = m.State
	}
	for id, state := range s.minionCards {
		if !cards[id] {
			s.notes.Remove(id)
			delete(s.minionCards, id)
			if state == store.PeerLinkActive {
				// The ordinary link may have ended when its agent was archived.
				s.hostsChanged()
			}
		}
	}
	return next, phrases, nil
}
