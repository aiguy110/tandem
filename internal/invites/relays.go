package invites

import (
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/iroh"
)

// How the peer of a link is reached.
//
//ts:name LinkPath
const (
	PathDirect  = iroh.PathDirect
	PathRelayed = iroh.PathRelayed
	// PathUnreachable: the peer did not answer when it was last dialled.
	PathUnreachable = "unreachable"
)

// Relays is the relay settings and what became of them.
//
//ts:name RelayStatus
type Relays struct {
	Public bool     `json:"public"`
	Custom []string `json:"custom" ts:"nonnull"`
	// Available is false in a build that cannot reach other hosts by invite.
	Available bool `json:"available"`
	// Running: the endpoint is on the network, which it is while there are
	// links or invites. Connected lists the relays peers can use to reach it.
	Running    bool     `json:"running"`
	Connected  []string `json:"connected" ts:"optional,nonnull"`
	Error      string   `json:"error,omitempty"`
	EndpointID string   `json:"endpointId" ts:"optional"`
}

func (s *Service) Relays() Relays {
	st := s.tr.Status()
	r := Relays{Public: st.Public, Custom: append([]string{}, st.Custom...), Available: iroh.Available(), Running: st.Running,
		Connected: append([]string{}, st.Relays...), EndpointID: s.tr.ID()}
	if st.Err != nil {
		r.Error = st.Err.Error()
	}
	return r
}

// SetRelays saves the relays and uses them from now on. Peers with a link learn
// the new address at once if they still have a way to this host; tickets that
// were handed out keep the old one.
func (s *Service) SetRelays(r config.RelayConfig) (Relays, error) {
	if s.saveRelays == nil {
		return Relays{}, errors.New("relay settings cannot be changed on this host")
	}
	s.relaysMu.Lock()
	defer s.relaysMu.Unlock()
	r, err := s.saveRelays(r)
	if err != nil {
		return Relays{}, err
	}
	slog.Info("invite relays saved", "public", r.Public, "custom", r.Custom)
	s.tr.SetRelays(r.Public, r.Custom)
	s.mu.Lock()
	s.coolDown, s.probed = map[string]time.Time{}, map[string]time.Time{}
	s.greet = true
	s.mu.Unlock()
	s.changed()
	s.Wake()
	return s.Relays(), nil
}
