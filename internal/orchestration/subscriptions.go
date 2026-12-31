package orchestration

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// maxSubscriptions bounds the event matches one script declares.
const maxSubscriptions = 10

// ScriptEvent is a bus event as a subscribed script receives it.
type ScriptEvent struct {
	Kind string    `json:"kind"`
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	// Host is the node ID of the other host the event is from, and HostName
	// its name; both are empty for this host's events.
	Host     string            `json:"host,omitempty"`
	HostName string            `json:"hostName,omitempty"`
	Fields   map[string]string `json:"fields"`
	Scope    Scope             `json:"scope"`
	// Text is the event's keyword text, "" for a message body the script's
	// owner may not read.
	Text string `json:"text"`
	// Attempt counts the deliveries of this event to the script, from 1.
	Attempt int `json:"attempt"`
}

// SubscriptionOwner is who a script subscribes for: the local paddler its
// wake profile names, else the user.
func SubscriptionOwner(wakeProfile string) string {
	if slug, ok := strings.CutPrefix(wakeProfile, "paddler:"); ok && slug != "" && !strings.Contains(slug, "/") {
		return slug
	}
	return OwnerUser
}

// NormalizeSubscription validates the events a script declares and fills
// their default scope for the owner its wake profile implies.
func NormalizeSubscription(matches []Match, wakeProfile string) ([]Match, error) {
	if len(matches) > maxSubscriptions {
		return nil, fmt.Errorf("at most %d entries", maxSubscriptions)
	}
	out := make([]Match, len(matches))
	for i, m := range matches {
		owner := SubscriptionOwner(wakeProfile)
		m, err := m.normalizeHost(owner)
		if err == nil {
			m, err = m.normalize(owner)
		}
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i+1, err)
		}
		out[i] = m
	}
	return out, nil
}

// Describe is a one-line description of a normalized match for owner, for an
// approval.
func (m Match) Describe(owner string) string {
	out := m.Kind
	switch {
	case m.Scope == ScopeOwn && owner != OwnerUser:
		out += ", about " + owner
	case m.Scope == ScopeOwn || m.Scope == ScopeAny:
		out += ", about any session"
	default:
		out += ", about " + m.Scope
	}
	switch m.Host {
	case "":
	case HostAny:
		out += ", on this host and every host that lets it view them"
	default:
		out += ", on host " + quote(m.Host)
	}
	for _, name := range slices.Sorted(maps.Keys(m.Fields)) {
		out += ", " + name + " = " + quote(m.Fields[name])
	}
	if len(m.Keywords) > 0 {
		groups := make([]string, len(m.Keywords))
		for i, group := range m.Keywords {
			groups[i] = quote(strings.Join(group, " + "))
		}
		out += ", mentioning " + strings.Join(groups, " or ")
	}
	return out
}

// subscribers returns the script jobs subscribed to subj, each at most once.
func (s *Service) subscribers(log *slog.Logger, subj *subject, chainJSON string) ([]store.OrchJobMatch, error) {
	jobs, err := s.opts.Store.AutomationSubscriptions()
	if err != nil {
		return nil, err
	}
	var out []store.OrchJobMatch
	for _, job := range jobs {
		if slices.Contains(subj.ev.Chain, job.ID) {
			continue
		}
		var matches []Match
		if err := json.Unmarshal(job.Events, &matches); err != nil {
			log.Error("stored script subscription unreadable", "job_id", job.ID, "error", err)
			continue
		}
		owner := SubscriptionOwner(job.DefaultAgentProfile)
		if !slices.ContainsFunc(matches, func(m Match) bool { return m.matches(subj, owner) && s.onThisHost(m) }) {
			continue
		}
		payload, err := json.Marshal(scriptEvent(subj.ev, owner, RemoteHost{}))
		if err != nil {
			return nil, err
		}
		out = append(out, store.OrchJobMatch{JobID: job.ID, Payload: string(payload), Chain: chainJSON})
	}
	return out, nil
}

// ChainSession gives the first turn of a session that a script run just
// started the run's causation chain.
func (s *Service) ChainSession(sessionID string, chain []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.sessionChains[sessionID]; !exists {
		s.sessionChains[sessionID] = sessionChain{chain: chain}
	}
}

// ChainMessage gives the message_received event of a message a script run is
// sending the run's causation chain, until the returned func is called.
func (s *Service) ChainMessage(messageID string, chain []string) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messageChains[messageID] = chain
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.messageChains, messageID)
	}
}
