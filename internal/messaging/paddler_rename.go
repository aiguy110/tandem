package messaging

import (
	"log/slog"
	"regexp"
	"time"
)

const endpointRenameTarget = "endpoint_rename"

var renameSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

// PaddlerRenamed invalidates local views and informs peers that hold state
// for this endpoint, including peers reachable only by pull.
func (s *Service) PaddlerRenamed(from, to string) {
	s.invalidateDirectory()
	self := s.selfID()
	ep := PaddlerEndpointID(to)
	hosts, err := s.st.AgentMsgEndpointPeerHosts(self, ep)
	if err != nil {
		slog.Error("paddler rename peer lookup failed", "paddler", to, "error", err)
	}
	for host := range s.hostNames() {
		if host != self {
			hosts[host] = struct{}{}
		}
	}
	former, err := s.st.FormerPaddlerSlugs(to)
	if err != nil {
		slog.Error("paddler rename aliases lookup failed", "paddler", to, "error", err)
	}
	aliases := []string{PaddlerEndpointID(from)}
	for _, slug := range former {
		if slug == from || slug == to {
			continue
		}
		if current, err := s.st.CurrentPaddlerSlug(slug); err == nil && current == to {
			aliases = append(aliases, PaddlerEndpointID(slug))
		}
	}
	addr := s.paddlerAddress(to)
	for host := range hosts {
		s.dispatchAsync(Envelope{
			ID: newID("msg_"), Kind: KindSystem, From: addr, To: Address{Host: host, Agent: endpointRenameTarget},
			SentAt: s.now().UTC().Format(time.RFC3339), System: &SystemInfo{Event: EventEndpointRenamed, Former: aliases},
		}, "")
	}
	s.notifyLinksChanged(ep)
	s.summaryChanged()
}

func (s *Service) acceptEndpointRename(origin string, env Envelope, log *slog.Logger) Result {
	// Deliver already verified the authenticated origin against From.Host.
	// Neither the destination host's local IDs nor another host's IDs may
	// be rewritten by a rename notice.
	current, ok := paddlerSlug(env.From.Agent)
	if origin == "" || origin == s.selfID() || env.To.Agent != endpointRenameTarget || !ok || !renameSlugPattern.MatchString(current) || len(env.System.Former) == 0 {
		return rejected(env.ID, ErrInvalid, "invalid endpoint rename notice")
	}
	for _, ep := range env.System.Former {
		slug, ok := paddlerSlug(ep)
		if !ok || !renameSlugPattern.MatchString(slug) || ep == env.From.Agent {
			return rejected(env.ID, ErrInvalid, "invalid former paddler endpoint")
		}
	}
	targets, err := s.st.RenameAgentMsgEndpoint(env.ID, origin, env.From.Agent, env.From.Name, env.System.Former, ms(s.now()))
	if err != nil {
		log.Error("federated paddler rename failed", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "endpoint rename not recorded")
	}
	s.dropDirectory(origin)
	for _, target := range targets {
		s.notifyLinksChanged(target)
	}
	s.summaryChanged()
	log.Info("federated paddler rename received", "former", env.System.Former, "link_targets", len(targets))
	return Result{ID: env.ID, Status: StatusDelivered}
}
