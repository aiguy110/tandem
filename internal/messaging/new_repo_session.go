package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/session"
)

// The exports below let the prompt path spawn an agent for an `@new-repo-session:`
// reference (docs/agent-messaging.md) with the same host resolution and
// linking an `@session:` mention gets.

// MatchHost resolves a reference's <host> label to a node ID exactly as an
// `@session:` reference's host is resolved; local reports that it is this host.
func (s *Service) MatchHost(sel string) (nodeID string, local bool, err error) {
	nodeID, err = matchHost(s.hostNames(), sel)
	if err != nil && s.opts.LocalName != "" && strings.EqualFold(sel, s.opts.LocalName) {
		nodeID, err = s.selfID(), nil
	}
	if err != nil {
		return "", false, err
	}
	return nodeID, nodeID == s.selfID(), nil
}

// CallHost sends one browser-protocol command to the connected host with node
// ID nodeID, bounded only by ctx (a spawn can outlast the messaging call
// timeout). An access-policy denial is returned as an error.
func (s *Service) CallHost(ctx context.Context, nodeID string, payload map[string]any) (json.RawMessage, error) {
	h, ok := s.remoteHost(nodeID)
	if !ok {
		return nil, fmt.Errorf("no route to host %s", nodeID)
	}
	if h.Status != "connected" {
		return nil, fmt.Errorf("host %s is %s", nodeID, h.Status)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return s.opts.Federation.Call(ctx, h.ID, data)
}

// SessionRef is the canonical `@session:` reference to agent sessionID (display
// name name) on the host with node ID host.
func (s *Service) SessionRef(host, sessionID, name string) string {
	return s.Ref(Address{Host: host, Agent: sessionID, Name: name})
}

// LocalSessionRef is the canonical `@session:` reference to agent sessionID on
// this host.
func (s *Service) LocalSessionRef(sessionID, name string) string {
	return s.SessionRef(s.selfID(), sessionID, name)
}

// LinkSpawned links sess and a freshly spawned agent in both directions,
// synchronously, as mentioning it does: the user's reference is the approval.
// It addresses the agent directly because a cached directory may predate it.
// paddler is the slug of the paddler a spawned paddler session speaks for.
func (s *Service) LinkSpawned(ctx context.Context, sess *session.Session, host, sessionID, name, paddler string) {
	dest := Address{Host: host, Agent: sessionID, Name: name}
	log := slog.With("session_id", sess.ID, "spawned", dest.String(), "paddler", paddler)
	if s.Paused() {
		log.Info("new-repo-session link skipped: messaging paused")
		return
	}
	if err := s.linkMention(ctx, sess, s.addressOf(sess), dest, log); err != nil {
		log.Warn("new-repo-session could not be linked to the prompted agent", "error", err)
	}
	if paddler != "" && host != s.selfID() {
		// A paddler's session speaks as its paddler: its replies come from
		// the paddler's endpoint on that host, not from the session.
		s.ensureLocalLink(Address{Host: host, Agent: PaddlerEndpointID(paddler), Name: paddler}, sess.ID, SourceMention, log)
	}
	log.Info("new-repo-session linked to the prompted agent")
}
