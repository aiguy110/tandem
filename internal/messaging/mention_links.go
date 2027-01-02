package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// mentionLinkTimeout bounds linking every agent one prompt mentions.
const mentionLinkTimeout = 30 * time.Second

// linkMentioned links a session with every agent the user @-mentioned in a
// prompt to it, in both directions, so the agent can message them without
// asking for a link: the user's mention is the approval. Existing links are
// left as they are (a human may have paused or tuned them). When this host
// may not set links on a remote agent's host, it falls back to an ordinary
// link request, which the human approves there; nothing is linked here
// meanwhile if that host is above this one. The agent is told about mentions
// that end up without a link.
func (s *Service) linkMentioned(sess *session.Session, refs []string) {
	if s.Paused() {
		slog.Info("agent mention links skipped: messaging paused", "session_id", sess.ID, "refs", len(refs))
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, mentionLinkTimeout)
	defer cancel()
	from := s.addressOf(sess)
	var failed strings.Builder
	for _, ref := range refs {
		log := slog.With("session_id", sess.ID, "ref", ref)
		dest, err := s.resolve(ctx, sess, ref)
		if err != nil {
			log.Warn("agent mention not linked: reference did not resolve", "error", err)
			fmt.Fprintf(&failed, "\n- %s: %v", ref, err)
			continue
		}
		if err := s.linkMention(ctx, sess, from, dest, log); err != nil {
			fmt.Fprintf(&failed, "\n- %s: %v", ref, err)
		}
	}
	if failed.Len() > 0 {
		body := "The user mentioned these agents, but Tandem could not link them to you, so you cannot message them yet:" + failed.String() +
			"\nIf your task needs one of them, tell the user it could not be linked and why."
		s.deliverSystem(sess.ID, EventMentionNotLinked, body, "", "", s.systemAddress())
	}
}

// linkMention links from (sess's address) and dest in both directions. The
// error says why sess cannot message dest and nobody was asked to allow it.
func (s *Service) linkMention(ctx context.Context, sess *session.Session, from, dest Address, log *slog.Logger) error {
	if dest.Same(from) || (dest.Host == from.Host && dest.Agent == sess.ID) {
		return nil
	}
	log = log.With("to", dest.String())
	if from.Agent != sess.ID {
		if link, _ := s.peerLinkTo(sess.ID, dest); link.Active(ms(s.now())) {
			log.Info("agent mention linked to this session by invite")
			return nil
		}
	}
	if known, err := s.peerMention(from.Agent, dest); known {
		log.Info("agent mention of an agent linked by invite", "error", err)
		return err
	}
	if dest.Host == s.selfID() {
		back := dest
		if slug, ok := paddlerSlug(dest.Agent); ok {
			if _, found := s.paddlerEndpoint(slug); !found {
				log.Info("agent mention target paddler is not registered")
				return errors.New("no such paddler")
			}
		} else if target := s.opts.Sessions.Get(dest.Agent); target != nil {
			back = s.addressOf(target)
			if back.Same(from) {
				log.Info("agent mention target speaks for the same paddler; siblings message without a link")
				return nil
			}
		} else {
			log.Info("agent mention target is not open here")
			return errors.New("the agent is not open")
		}
		s.ensureLocalLink(back, from.Agent, SourceMention, log)
		s.ensureLocalLink(from, dest.Agent, SourceMention, log)
		return nil
	}
	above := s.isAncestor(dest.Host)
	var linked bool
	if above {
		// Only the upper host may approve this link, so grant nothing here
		// until it has.
		existing, err := s.st.AgentMsgLink(dest.Host, dest.Agent, from.Agent)
		linked = err == nil && existing != nil
	} else {
		linked = s.ensureLocalLink(dest, from.Agent, SourceMention, log)
	}
	endpoint, err := s.ensureRemoteLink(ctx, from, dest, log)
	if err != nil {
		if _, visible := s.remoteHost(dest.Host); !visible && linked {
			// Links are granted in both directions; the host that relayed
			// the prompt or an earlier mention set the other one.
			log.Info("agent mention already linked with an agent on a host this one cannot see")
			return nil
		}
		if s.mayMessage(ctx, from, dest) {
			log.Info("agent mention already linked on the remote host")
			return nil
		}
		log.Info("agent mention could not set the remote link directly; requesting it", "error", err)
		reason := fmt.Sprintf("The user mentioned this agent in a prompt to %s.", firstNonEmpty(from.Name, from.Agent))
		if _, rerr := s.RequestLink(ctx, sess.ID, s.Ref(dest), reason); rerr != nil {
			log.Warn("agent mention link request failed", "error", rerr)
			if linked {
				// It was linked before; the other direction may well exist.
				return nil
			}
			return rerr
		}
		return nil
	}
	if above {
		s.ensureLocalLink(dest, from.Agent, SourceMention, log)
	}
	if endpoint.Agent != "" && !endpoint.Same(dest) {
		// dest speaks for a paddler: what it sends comes from there.
		s.ensureLocalLink(endpoint, from.Agent, SourceMention, log)
	}
	return nil
}

// LinkRelayedMentions links the agents mentioned in a prompt this daemon's own
// user sends to an agent on another host, before the prompt is relayed there.
// The user picked them from this host's view of the fleet, but a parent grants
// its children no access by default, so the prompted agent's host may be unable
// to see, and so to link, agents on the hosts above it. Those are the mentions
// handled here, with those that need an introduction because either host is
// only paired with this one; the prompted agent's host links the others itself.
//
// hostID is the route ID the prompt is relayed to and agentID the session or
// paddler endpoint there. renamed maps references to the form the prompted
// agent's host resolves, for those that name a host as only this one does.
// notices tell the user which introductions failed or are still under way.
func (s *Service) LinkRelayedMentions(ctx context.Context, hostID, agentID string, refs []string) (renamed map[string]string, notices []string) {
	log := slog.With("host_id", hostID, "to_agent", agentID)
	if s.opts.Federation == nil {
		return nil, nil
	}
	if s.Paused() {
		log.Info("relayed mention links skipped: messaging paused", "refs", len(refs))
		return nil, nil
	}
	hosts := map[string]federation.Host{}
	for _, h := range s.opts.Federation.Hosts() {
		hosts[h.ID] = h
	}
	target, ok := hosts[hostID]
	if !ok || target.NodeID == "" || target.Upstream {
		return nil, nil
	}
	above := map[string]bool{s.selfID(): true}
	for id, depth := target.ParentID, 0; id != "" && depth < len(hosts); depth++ {
		h, ok := hosts[id]
		if !ok || h.Local {
			break
		}
		above[h.NodeID] = true
		id = h.ParentID
	}
	prompted := Address{Host: target.NodeID, Agent: agentID}
	renamed = map[string]string{}
	rename := func(ref string, to Address) {
		if stable := refFor(nil, to); !strings.EqualFold(stable, ref) {
			renamed[ref] = stable
		}
	}
	type pending struct {
		ref  string
		done <-chan introduction
	}
	var introducing []pending
	for _, ref := range refs {
		log := log.With("ref", ref)
		dest, err := s.resolveMentioned(ctx, prompted, ref)
		if err != nil {
			log.Info("relayed mention not resolved here; leaving it to the prompted agent's host", "error", err)
			if why := unresolvedIntroduction(hosts, target, ref); why != nil {
				log.Warn("mentioned agent cannot be introduced", "reason", why)
				notices = append(notices, fmt.Sprintf("Could not link %s: %v.", ref, why))
			}
			continue
		}
		if !above[dest.Host] {
			if other, ok := s.remoteHost(dest.Host); ok && dest.Host != target.NodeID && needsIntroduction(target, other) {
				introducing = append(introducing, pending{ref, s.startIntroduction(target, other, prompted, dest, log)})
			}
			continue
		}
		if err := s.linkRelayed(ctx, prompted, dest, SourceMention, log); err != nil {
			log.Warn("relayed mention could not be linked", "agent", dest.String(), "error", err)
			continue
		}
		log.Info("relayed mention linked", "agent", dest.String())
		rename(ref, dest)
	}
	for _, p := range introducing {
		select {
		case got := <-p.done:
			if got.err != nil {
				notices = append(notices, fmt.Sprintf("Could not link %s: %v.", p.ref, got.err))
				continue
			}
			rename(p.ref, got.to)
		case <-ctx.Done():
			log.Info("prompt relayed before its introduction finished", "ref", p.ref)
			notices = append(notices, fmt.Sprintf("Still linking %s. The agent can message it once that is done.", p.ref))
		}
	}
	return renamed, notices
}

// resolveMentioned resolves a session or paddler reference against the
// directory this host shows its user.
func (s *Service) resolveMentioned(ctx context.Context, prompted Address, ref string) (Address, error) {
	kind, hostSel, agentSel, ok := parseRef(ref)
	if !ok || hostSel == "" || agentSel == "" || kind == refUser {
		return Address{}, fmt.Errorf("%q is not an agent reference", ref)
	}
	names := s.hostNames()
	host, err := matchHost(names, hostSel)
	if err != nil {
		if s.opts.LocalName == "" || !strings.EqualFold(hostSel, s.opts.LocalName) {
			return Address{}, err
		}
		host = s.selfID()
	}
	var entries []DirectoryEntry
	if host == s.selfID() {
		entries = s.LocalDirectory(nil, "")
	} else {
		entries = s.fetchDirectory(ctx, host, names[host], prompted)
	}
	wantID := agentSel
	if kind == refPaddler {
		wantID = PaddlerEndpointID(agentSel)
	}
	matches := matchRef(entries, kind, host, wantID, agentSel)
	if len(matches) != 1 {
		return Address{}, fmt.Errorf("%d listed agents match %s", len(matches), ref)
	}
	return matches[0].Address, nil
}

// linkRelayed links prompted, on another host, and dest in both directions,
// between the addresses each sends as. prompted also gets a link from dest
// itself when that differs, so its host can resolve a reference to dest.
// source is recorded on a link stored here.
func (s *Service) linkRelayed(ctx context.Context, prompted, dest Address, source string, log *slog.Logger) error {
	sender, err := s.ensureRemoteLink(ctx, dest, prompted, log)
	if err != nil {
		return err
	}
	if sender.Agent == "" {
		sender = prompted
	}
	var endpoint Address
	if dest.Host == s.selfID() {
		endpoint = s.endpointAddress(dest.Agent)
		s.ensureLocalLink(sender, dest.Agent, source, log)
	} else if endpoint, err = s.ensureRemoteLink(ctx, sender, dest, log); err != nil {
		return err
	}
	if endpoint.Agent != "" && !endpoint.Same(dest) {
		_, err = s.ensureRemoteLink(ctx, endpoint, prompted, log)
	}
	return err
}

// ensureLocalLink grants peer access to a local session unless a link exists,
// and reports whether one already did.
func (s *Service) ensureLocalLink(peer Address, sessionID, source string, log *slog.Logger) (existed bool) {
	existing, err := s.st.AgentMsgLink(peer.Host, peer.Agent, sessionID)
	if err != nil {
		log.Error("agent link lookup failed", "to_session", sessionID, "error", err)
		return false
	}
	if existing != nil {
		log.Debug("agent link already exists", "link_id", existing.ID, "to_session", sessionID, "paused", existing.Paused)
		return true
	}
	stored, err := s.st.UpsertAgentMsgLink(store.AgentMsgLink{
		ID: newID("lnk_"), FromHost: peer.Host, FromAgent: peer.Agent, FromName: peer.Name, ToSession: sessionID,
		Delivery: DeliverySteer, BudgetPerHour: DefaultBudgetPerHour, MaxHops: DefaultMaxHops, Source: source,
	})
	if err != nil {
		log.Error("agent link creation failed", "to_session", sessionID, "error", err)
		return false
	}
	log.Info("agent link granted by this host's user", "source", source, "link_id", stored.ID, "from", peer.String(), "to_session", sessionID)
	s.invalidateDirectory()
	s.linksChanged(sessionID, peer)
	if peer.Host != s.selfID() {
		// The peer's host may only be able to reach this one by pull.
		s.kickPull(false)
	}
	return false
}

// ensureRemoteLink grants from access to dest on dest's host through
// federation (list_agent_links, then set_agent_link if absent). It fails when
// this host lacks the access to do so. It returns the address dest sends as,
// empty when its host is too old to say.
func (s *Service) ensureRemoteLink(ctx context.Context, from, dest Address, log *slog.Logger) (Address, error) {
	endpoint, links, err := s.remoteLinks(ctx, dest)
	if err != nil {
		return Address{}, err
	}
	for _, l := range links {
		if l.From.Same(from) {
			log.Debug("agent remote link already exists", "link_id", l.ID, "paused", l.Paused)
			return endpoint, nil
		}
	}
	link := LinkInput{From: from, Delivery: DeliverySteer, BudgetPerHour: DefaultBudgetPerHour, MaxHops: DefaultMaxHops}
	raw, denied, err := s.callFederation(ctx, dest.Host, map[string]any{"t": "set_agent_link", "sessionId": dest.Agent, "link": link})
	if err != nil {
		return Address{}, err
	}
	if denied != nil {
		return Address{}, errors.New(firstNonEmpty(denied.Message, denied.Error))
	}
	var ack struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return Address{}, fmt.Errorf("invalid set_agent_link response: %w", err)
	}
	if ack.Error != "" {
		return Address{}, fmt.Errorf("set_agent_link: %s", ack.Error)
	}
	log.Info("agent link set on remote host", "from", from.String(), "to", dest.String())
	s.invalidateDirectory()
	return endpoint, nil
}

// remoteLinks asks dest's host for the links into dest and the address dest
// sends as, empty when that host is too old to say.
func (s *Service) remoteLinks(ctx context.Context, dest Address) (Address, []Link, error) {
	raw, denied, err := s.callFederation(ctx, dest.Host, map[string]any{"t": "list_agent_links", "sessionId": dest.Agent})
	if err != nil {
		return Address{}, nil, err
	}
	if denied != nil {
		return Address{}, nil, errors.New(firstNonEmpty(denied.Message, denied.Error))
	}
	var view struct {
		T        string  `json:"t"`
		Error    string  `json:"error"`
		Endpoint Address `json:"endpoint"`
		Links    []Link  `json:"links"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		return Address{}, nil, fmt.Errorf("invalid list_agent_links response: %w", err)
	}
	if view.Error != "" || view.T != "agent_links" {
		return Address{}, nil, fmt.Errorf("list_agent_links: %s", firstNonEmpty(view.Error, "unexpected response "+view.T))
	}
	return view.Endpoint, view.Links, nil
}
