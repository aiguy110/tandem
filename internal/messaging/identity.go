package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/session"
)

// IdentityEndpoint is a registered identity as the messaging directory shows
// it.
type IdentityEndpoint struct{ Slug, Name, Card, Status, PrimarySession string }

// Identities is the identity registry messaging routes through. An identity is
// a stable messaging endpoint ("identity:<slug>") whose messages are presented
// to its current primary session; links held by or granted to the endpoint
// outlive any one session.
type Identities interface {
	// IdentityOfPrimary reports the slug when sessionID is the live primary of an active or paused identity.
	IdentityOfPrimary(sessionID string) (slug string, ok bool)
	// WakePrimary returns the identity's live primary, applying its session policy and spawning one if none is live.
	// Errors: ErrIdentityPaused, ErrIdentityUnknown.
	WakePrimary(ctx context.Context, slug string) (*session.Session, error)
	// ListIdentities returns registered, non-archived identities.
	ListIdentities() []IdentityEndpoint
}

var (
	// ErrIdentityPaused is returned by WakePrimary for a paused identity.
	ErrIdentityPaused = errors.New("identity is paused")
	// ErrIdentityUnknown is returned by WakePrimary for an unregistered or
	// archived identity.
	ErrIdentityUnknown = errors.New("no such identity")
)

// identityAgentPrefix starts the Address.Agent of an identity endpoint.
const identityAgentPrefix = "identity:"

// IdentityEndpointID is the messaging endpoint ID (Address.Agent, link
// toSession, request/obligation session) of an identity.
func IdentityEndpointID(slug string) string { return identityAgentPrefix + slug }

// identitySlug reports the slug when agent is an identity endpoint ID.
func identitySlug(agent string) (string, bool) {
	slug, ok := strings.CutPrefix(agent, identityAgentPrefix)
	return slug, ok && slug != ""
}

// SetIdentities wires the identity registry. The daemon calls it once both
// services exist; until then identity endpoints are unknown.
func (s *Service) SetIdentities(ids Identities) {
	s.idsMu.Lock()
	s.ids = ids
	s.idsMu.Unlock()
	s.invalidateDirectory()
	slog.Info("agent messaging: identity registry attached")
}

func (s *Service) identities() Identities {
	s.idsMu.RLock()
	defer s.idsMu.RUnlock()
	return s.ids
}

// identityOfPrimary reports the identity slug of a live primary session.
func (s *Service) identityOfPrimary(sessionID string) (string, bool) {
	ids := s.identities()
	if ids == nil || sessionID == "" {
		return "", false
	}
	return ids.IdentityOfPrimary(sessionID)
}

// identityEndpoint returns the registered identity named slug.
func (s *Service) identityEndpoint(slug string) (IdentityEndpoint, bool) {
	ids := s.identities()
	if ids == nil {
		return IdentityEndpoint{}, false
	}
	for _, e := range ids.ListIdentities() {
		if e.Slug == slug {
			return e, true
		}
	}
	return IdentityEndpoint{}, false
}

// endpointOf is the messaging endpoint ID a local session acts as: its
// identity's endpoint when it is a live primary, else its own session ID.
func (s *Service) endpointOf(sessionID string) string {
	if slug, ok := s.identityOfPrimary(sessionID); ok {
		return IdentityEndpointID(slug)
	}
	return sessionID
}

// endpointIDs lists the endpoint IDs whose rows belong to a local session:
// its own ID and, for a live primary, its identity endpoint.
func (s *Service) endpointIDs(sessionID string) []string {
	if ep := s.endpointOf(sessionID); ep != sessionID {
		return []string{sessionID, ep}
	}
	return []string{sessionID}
}

// identityAddress is the Address of a local identity endpoint.
func (s *Service) identityAddress(slug string) Address {
	name := slug
	if e, ok := s.identityEndpoint(slug); ok && e.Name != "" {
		name = e.Name
	}
	return Address{Host: s.selfID(), Agent: IdentityEndpointID(slug), Name: name}
}

// addressFor is the Address of endpoint id as sess acts for it: sess itself,
// or the identity endpoint sess is the primary of.
func (s *Service) addressFor(sess *session.Session, id string) Address {
	if slug, ok := identitySlug(id); ok {
		return s.identityAddress(slug)
	}
	return Address{Host: s.selfID(), Agent: sess.ID, Name: sess.DisplayName()}
}

// liveSessionFor resolves a local endpoint ID to the live session behind it
// without spawning one: the session itself, or an identity's live primary.
// Nil when none is open.
func (s *Service) liveSessionFor(id string) *session.Session {
	slug, ok := identitySlug(id)
	if !ok {
		return s.opts.Sessions.Get(id)
	}
	e, ok := s.identityEndpoint(slug)
	if !ok || e.PrimarySession == "" {
		return nil
	}
	return s.opts.Sessions.Get(e.PrimarySession)
}

// identityGate checks whether a registered identity can receive a delivery.
func (s *Service) identityGate(slug string) (IdentityEndpoint, string, string) {
	e, ok := s.identityEndpoint(slug)
	switch {
	case !ok:
		return e, ErrRecipientGone, "no such identity " + slug
	case e.Status == "paused":
		return e, ErrRecipientUnavailable, "identity is paused"
	}
	return e, "", ""
}

// wakeIdentity returns the identity's live primary, spawning one under its
// session policy when none is live (single-flight in the identity service).
// The spawn runs on the service context: it is a durable side effect that a
// caller timing out must not cut short.
func (s *Service) wakeIdentity(slug string, log *slog.Logger) (sess *session.Session, code, message string) {
	ids := s.identities()
	if ids == nil {
		return nil, ErrRecipientGone, "no such identity " + slug
	}
	start := s.now()
	sess, err := ids.WakePrimary(s.ctx, slug)
	switch {
	case errors.Is(err, ErrIdentityPaused):
		return nil, ErrRecipientUnavailable, "identity is paused"
	case errors.Is(err, ErrIdentityUnknown):
		return nil, ErrRecipientGone, "no such identity " + slug
	case err != nil:
		log.Warn("identity primary could not be woken", "identity", slug, "error", err)
		return nil, ErrRecipientUnavailable, "identity " + slug + " could not be started: " + err.Error()
	case sess == nil:
		return nil, ErrRecipientUnavailable, "identity " + slug + " has no session"
	}
	log.Info("identity primary resolved for delivery", "identity", slug, "session_id", sess.ID, "wake_duration", s.now().Sub(start).String())
	return sess, "", ""
}

// linkScope resolves the endpoint whose links a link-management call on id
// manages: a registered identity's endpoint, or a live session's (its
// identity's endpoint when it is a primary, else its own ID).
func (s *Service) linkScope(id string) (ep string, err error) {
	if slug, ok := identitySlug(id); ok {
		if _, ok := s.identityEndpoint(slug); !ok {
			return "", fmt.Errorf("no such identity: %s", slug)
		}
		return id, nil
	}
	if s.opts.Sessions.Get(id) == nil {
		return "", fmt.Errorf("no such agent: %s", id)
	}
	return s.endpointOf(id), nil
}

// RevokeIdentityLinks removes this store's links to and from an identity's
// endpoint and closes its open requests. Identity archive calls it; the
// identity's sessions are closed separately.
func (s *Service) RevokeIdentityLinks(slug string) error {
	ep := IdentityEndpointID(slug)
	targets, err := s.st.RevokeAgentMsgEndpoint(s.selfID(), ep, ms(s.now()))
	if err != nil {
		slog.Error("identity link revocation failed", "identity", slug, "error", err)
		return err
	}
	slog.Info("identity links revoked and requests closed", "identity", slug, "link_targets", len(targets))
	s.invalidateDirectory()
	for target := range targets {
		s.notifyLinksChanged(target)
	}
	s.summaryChanged()
	return nil
}
