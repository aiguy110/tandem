package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// PaddlerEndpoint is a registered paddler as the messaging directory shows
// it.
type PaddlerEndpoint struct {
	Slug, Name, Card, Status, PrimarySession string
	// FormerSlugs are slugs the paddler was renamed from; references to them
	// still resolve to it.
	FormerSlugs []string
}

// Paddlers is the paddler registry messaging routes through. A paddler is
// a stable messaging endpoint ("paddler:<slug>") whose messages are presented
// to one of its sessions (its primary, or under the per-thread policy the
// session holding the message's thread); links held by or granted to the
// endpoint outlive any one session.
type Paddlers interface {
	// PaddlerOfSession reports the slug when sessionID is a live session speaking for an active or paused
	// paddler (its primary or a thread session).
	PaddlerOfSession(sessionID string) (slug string, ok bool)
	// SessionFor returns the session that works the paddler's inbox lane (a thread ID, or "" for the
	// primary), applying its session policy and starting or reloading one if none is live.
	// Errors: ErrPaddlerPaused, ErrPaddlerUnknown.
	SessionFor(ctx context.Context, slug, lane string) (*session.Session, error)
	// LiveSession returns the live session holding thread, else the live primary, else the most
	// recently active live thread session, else nil.
	LiveSession(slug, thread string) *session.Session
	// NoteThread records that a paddler session sent on thread, so replies return to it.
	NoteThread(sessionID, thread string)
	// ListPaddlers returns registered, non-archived paddlers.
	ListPaddlers() []PaddlerEndpoint
}

var (
	// ErrPaddlerPaused is returned by SessionFor for a paused paddler.
	ErrPaddlerPaused = errors.New("paddler is paused")
	// ErrPaddlerUnknown is returned by SessionFor for an unregistered or
	// archived paddler.
	ErrPaddlerUnknown = errors.New("no such paddler")
)

// paddlerAgentPrefix starts the Address.Agent of a paddler endpoint.
const paddlerAgentPrefix = "paddler:"

// PaddlerEndpointID is the messaging endpoint ID (Address.Agent, link
// toSession, request/obligation session) of a paddler.
func PaddlerEndpointID(slug string) string { return paddlerAgentPrefix + slug }

// paddlerSlug reports the slug when agent is a paddler endpoint ID.
func paddlerSlug(agent string) (string, bool) {
	slug, ok := strings.CutPrefix(agent, paddlerAgentPrefix)
	return slug, ok && slug != ""
}

// SetPaddlers wires the paddler registry. The daemon calls it once both
// services exist; until then paddler endpoints are unknown.
func (s *Service) SetPaddlers(ids Paddlers) {
	s.idsMu.Lock()
	s.ids = ids
	s.idsMu.Unlock()
	s.invalidateDirectory()
	slog.Info("agent messaging: paddler registry attached")
}

func (s *Service) paddlers() Paddlers {
	s.idsMu.RLock()
	defer s.idsMu.RUnlock()
	return s.ids
}

// paddlerOfSession reports the paddler slug of a live session speaking for
// a paddler.
func (s *Service) paddlerOfSession(sessionID string) (string, bool) {
	ids := s.paddlers()
	if ids == nil || sessionID == "" {
		return "", false
	}
	return ids.PaddlerOfSession(sessionID)
}

// siblingSessions reports whether a and b are two different local sessions
// speaking for the same paddler. They are one principal, so they message each
// other session to session without a link.
func (s *Service) siblingSessions(a, b string) bool {
	if a == b {
		return false
	}
	slugA, ok := s.paddlerOfSession(a)
	if !ok {
		return false
	}
	slugB, ok := s.paddlerOfSession(b)
	return ok && slugA == slugB
}

// senderAddress is the From address of a message sess sends to dest: its
// own session address when dest is a sibling session of its paddler (so the
// sibling can tell them apart and reply), else addressOf(sess).
func (s *Service) senderAddress(sess *session.Session, dest Address) Address {
	if dest.Host == s.selfID() && s.siblingSessions(sess.ID, dest.Agent) {
		return Address{Host: dest.Host, Agent: sess.ID, Name: sess.DisplayName()}
	}
	return s.addressOf(sess)
}

// paddlerEndpoint returns the registered paddler named slug.
func (s *Service) paddlerEndpoint(slug string) (PaddlerEndpoint, bool) {
	ids := s.paddlers()
	if ids == nil {
		return PaddlerEndpoint{}, false
	}
	for _, e := range ids.ListPaddlers() {
		if e.Slug == slug {
			return e, true
		}
	}
	return PaddlerEndpoint{}, false
}

// endpointOf is the messaging endpoint ID a local session acts as: its
// paddler's endpoint when it speaks for one, else its own session ID.
func (s *Service) endpointOf(sessionID string) string {
	if slug, ok := s.paddlerOfSession(sessionID); ok {
		return PaddlerEndpointID(slug)
	}
	return sessionID
}

// endpointAddress is the address local agent id sends as.
func (s *Service) endpointAddress(id string) Address {
	if slug, ok := paddlerSlug(id); ok {
		return s.paddlerAddress(slug)
	}
	if sess := s.opts.Sessions.Get(id); sess != nil {
		return s.addressOf(sess)
	}
	return Address{Host: s.selfID(), Agent: id}
}

// grant returns the link that lets a sender message local agent to: the
// agent's own, else for a session speaking for a paddler the paddler's (its
// sessions are one principal). A session's own link wins, so pausing it
// blocks that session. Nil when there is none.
func (s *Service) grant(fromHost, fromAgent, to string) (*store.AgentMsgLink, error) {
	link, err := s.st.AgentMsgLink(fromHost, fromAgent, to)
	if link != nil || err != nil {
		return link, err
	}
	if ep := s.endpointOf(to); ep != to {
		return s.st.AgentMsgLink(fromHost, fromAgent, ep)
	}
	return nil, nil
}

// endpointIDs lists the endpoint IDs whose rows belong to a local session:
// its own ID and, for a paddler session, its paddler endpoint.
func (s *Service) endpointIDs(sessionID string) []string {
	if ep := s.endpointOf(sessionID); ep != sessionID {
		return []string{sessionID, ep}
	}
	return []string{sessionID}
}

// paddlerAddress is the Address of a local paddler endpoint.
func (s *Service) paddlerAddress(slug string) Address {
	name := slug
	if e, ok := s.paddlerEndpoint(slug); ok && e.Name != "" {
		name = e.Name
	}
	return Address{Host: s.selfID(), Agent: PaddlerEndpointID(slug), Name: name}
}

// addressFor is the Address of endpoint id as sess acts for it: sess itself,
// or the paddler endpoint sess speaks for.
func (s *Service) addressFor(sess *session.Session, id string) Address {
	if slug, ok := paddlerSlug(id); ok {
		return s.paddlerAddress(slug)
	}
	return Address{Host: s.selfID(), Agent: sess.ID, Name: sess.DisplayName()}
}

// liveSessionFor resolves a local endpoint ID to the live session behind it
// without spawning one: the session itself, or for a paddler the one
// Paddlers.LiveSession picks. Nil when none is open.
func (s *Service) liveSessionFor(id, thread string) *session.Session {
	slug, ok := paddlerSlug(id)
	if !ok {
		return s.opts.Sessions.Get(id)
	}
	ids := s.paddlers()
	if ids == nil {
		return nil
	}
	if _, ok := s.paddlerEndpoint(slug); !ok {
		return nil
	}
	return ids.LiveSession(slug, thread)
}

// paddlerGate checks whether a registered paddler can receive a delivery.
func (s *Service) paddlerGate(slug string) (PaddlerEndpoint, string, string) {
	e, ok := s.paddlerEndpoint(slug)
	switch {
	case !ok:
		return e, ErrRecipientGone, "no such paddler " + slug
	case e.Status == "paused":
		return e, ErrRecipientUnavailable, "paddler is paused"
	}
	return e, "", ""
}

// wakePaddler returns the paddler session for env's thread (its primary unless
// the paddler works per thread), starting one under its session policy when
// none is live (single-flight in the paddler service). The spawn runs on the
// service context: it is a durable side effect that a caller timing out must
// not cut short.
func (s *Service) wakePaddler(slug string, env Envelope, log *slog.Logger) (sess *session.Session, code, message string) {
	thread := env.ThreadID
	ids := s.paddlers()
	if ids == nil {
		return nil, ErrRecipientGone, "no such paddler " + slug
	}
	start := s.now()
	sess, err := ids.SessionFor(lineage.With(s.ctx, s.lineageSource(env)), slug, thread)
	switch {
	case errors.Is(err, ErrPaddlerPaused):
		return nil, ErrRecipientUnavailable, "paddler is paused"
	case errors.Is(err, ErrPaddlerUnknown):
		return nil, ErrRecipientGone, "no such paddler " + slug
	case err != nil:
		log.Warn("paddler session could not be woken", "paddler", slug, "thread", thread, "error", err)
		return nil, ErrRecipientUnavailable, "paddler " + slug + " could not be started: " + err.Error()
	case sess == nil:
		return nil, ErrRecipientUnavailable, "paddler " + slug + " has no session"
	}
	log.Info("paddler session resolved for delivery", "paddler", slug, "thread", thread, "session_id", sess.ID, "wake_duration", s.now().Sub(start).String())
	return sess, "", ""
}

// linkScope resolves the endpoint whose links a link-management call on id
// manages: a registered paddler's endpoint, or a live session's (its
// paddler's endpoint when it speaks for one, else its own ID).
func (s *Service) linkScope(id string) (ep string, err error) {
	if slug, ok := paddlerSlug(id); ok {
		if _, ok := s.paddlerEndpoint(slug); !ok {
			return "", fmt.Errorf("no such paddler: %s", slug)
		}
		return id, nil
	}
	if s.opts.Sessions.Get(id) == nil {
		return "", fmt.Errorf("no such agent: %s", id)
	}
	return s.endpointOf(id), nil
}

// RevokePaddlerLinks removes this store's links to and from a paddler's
// endpoint and closes its open requests. Paddler archive calls it; the
// paddler's sessions are closed separately.
func (s *Service) RevokePaddlerLinks(slug string) error {
	ep := PaddlerEndpointID(slug)
	targets, err := s.st.RevokeAgentMsgEndpoint(s.selfID(), ep, ms(s.now()))
	if err != nil {
		slog.Error("paddler link revocation failed", "paddler", slug, "error", err)
		return err
	}
	slog.Info("paddler links revoked and requests closed", "paddler", slug, "link_targets", len(targets))
	s.linksRevoked(targets)
	return nil
}

// RevokeHostLinks removes what the agents of hosts that left the fleet may do
// here, and ends the open conversations with them. Links from an invite stay.
func (s *Service) RevokeHostLinks(hosts []string) error {
	targets := map[string]struct{}{}
	var errs []error
	for _, host := range hosts {
		got, err := s.st.RevokeAgentMsgHost(host, ms(s.now()))
		if err != nil {
			slog.Error("message links of a removed host not revoked", "host_id", host, "error", err)
			errs = append(errs, err)
			continue
		}
		slog.Info("message links of a removed host revoked", "host_id", host, "link_targets", len(got))
		for target := range got {
			targets[target] = struct{}{}
		}
	}
	s.linksRevoked(targets)
	return errors.Join(errs...)
}

func (s *Service) linksRevoked(targets map[string]struct{}) {
	s.invalidateDirectory()
	for target := range targets {
		s.notifyLinksChanged(target)
	}
	s.summaryChanged()
}
