package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/session"
)

// PaddlerEndpoint is a registered paddler as the messaging directory shows
// it.
type PaddlerEndpoint struct{ Slug, Name, Card, Status, PrimarySession string }

// Paddlers is the paddler registry messaging routes through. A paddler is
// a stable messaging endpoint ("paddler:<slug>") whose messages are presented
// to its current primary session; links held by or granted to the endpoint
// outlive any one session.
type Paddlers interface {
	// PaddlerOfPrimary reports the slug when sessionID is the live primary of an active or paused paddler.
	PaddlerOfPrimary(sessionID string) (slug string, ok bool)
	// WakePrimary returns the paddler's live primary, applying its session policy and spawning one if none is live.
	// Errors: ErrPaddlerPaused, ErrPaddlerUnknown.
	WakePrimary(ctx context.Context, slug string) (*session.Session, error)
	// ListPaddlers returns registered, non-archived paddlers.
	ListPaddlers() []PaddlerEndpoint
}

var (
	// ErrPaddlerPaused is returned by WakePrimary for a paused paddler.
	ErrPaddlerPaused = errors.New("paddler is paused")
	// ErrPaddlerUnknown is returned by WakePrimary for an unregistered or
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

// legacyPaddlerAgentPrefix is paddlerAgentPrefix before v0.47.0, when
// paddlers were called identities; a host on an older version still sends it.
const legacyPaddlerAgentPrefix = "identity:"

// canonicalEndpoint rewrites a legacy paddler endpoint ID to the current one.
func canonicalEndpoint(agent string) string {
	if slug, ok := strings.CutPrefix(agent, legacyPaddlerAgentPrefix); ok {
		return paddlerAgentPrefix + slug
	}
	return agent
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

// paddlerOfPrimary reports the paddler slug of a live primary session.
func (s *Service) paddlerOfPrimary(sessionID string) (string, bool) {
	ids := s.paddlers()
	if ids == nil || sessionID == "" {
		return "", false
	}
	return ids.PaddlerOfPrimary(sessionID)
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
// paddler's endpoint when it is a live primary, else its own session ID.
func (s *Service) endpointOf(sessionID string) string {
	if slug, ok := s.paddlerOfPrimary(sessionID); ok {
		return PaddlerEndpointID(slug)
	}
	return sessionID
}

// endpointIDs lists the endpoint IDs whose rows belong to a local session:
// its own ID and, for a live primary, its paddler endpoint.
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
// or the paddler endpoint sess is the primary of.
func (s *Service) addressFor(sess *session.Session, id string) Address {
	if slug, ok := paddlerSlug(id); ok {
		return s.paddlerAddress(slug)
	}
	return Address{Host: s.selfID(), Agent: sess.ID, Name: sess.DisplayName()}
}

// liveSessionFor resolves a local endpoint ID to the live session behind it
// without spawning one: the session itself, or a paddler's live primary.
// Nil when none is open.
func (s *Service) liveSessionFor(id string) *session.Session {
	slug, ok := paddlerSlug(id)
	if !ok {
		return s.opts.Sessions.Get(id)
	}
	e, ok := s.paddlerEndpoint(slug)
	if !ok || e.PrimarySession == "" {
		return nil
	}
	return s.opts.Sessions.Get(e.PrimarySession)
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

// wakePaddler returns the paddler's live primary, spawning one under its
// session policy when none is live (single-flight in the paddler service).
// The spawn runs on the service context: it is a durable side effect that a
// caller timing out must not cut short.
func (s *Service) wakePaddler(slug string, log *slog.Logger) (sess *session.Session, code, message string) {
	ids := s.paddlers()
	if ids == nil {
		return nil, ErrRecipientGone, "no such paddler " + slug
	}
	start := s.now()
	sess, err := ids.WakePrimary(s.ctx, slug)
	switch {
	case errors.Is(err, ErrPaddlerPaused):
		return nil, ErrRecipientUnavailable, "paddler is paused"
	case errors.Is(err, ErrPaddlerUnknown):
		return nil, ErrRecipientGone, "no such paddler " + slug
	case err != nil:
		log.Warn("paddler primary could not be woken", "paddler", slug, "error", err)
		return nil, ErrRecipientUnavailable, "paddler " + slug + " could not be started: " + err.Error()
	case sess == nil:
		return nil, ErrRecipientUnavailable, "paddler " + slug + " has no session"
	}
	log.Info("paddler primary resolved for delivery", "paddler", slug, "session_id", sess.ID, "wake_duration", s.now().Sub(start).String())
	return sess, "", ""
}

// linkScope resolves the endpoint whose links a link-management call on id
// manages: a registered paddler's endpoint, or a live session's (its
// paddler's endpoint when it is a primary, else its own ID).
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
	s.invalidateDirectory()
	for target := range targets {
		s.notifyLinksChanged(target)
	}
	s.summaryChanged()
	return nil
}
