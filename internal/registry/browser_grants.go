package registry

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
)

// BrowserGrantsEvent is the durable session event carrying a session's full
// list of standing browser-instance approvals. The newest one is
// authoritative; the UI projects it from the transcript.
const BrowserGrantsEvent = "browser_instance_grants"

// maxAutoApprovedInstances caps how many additional browsers a standing
// approval may keep open at once. Past it a request goes to the human again,
// so a looping agent cannot launch browsers until the host runs out of memory.
const maxAutoApprovedInstances = 6

// browserGrantList is the full list of the session's standing browser
// approvals. The newest one wins.
type browserGrantList struct {
	Grants []browser.InstanceGrant `json:"grants" ts:"nonnull"`
}

func (browserGrantList) EventKind() string { return BrowserGrantsEvent }

// grantList returns the session's grants, loading them from the event log on
// first use. b.mu must be held.
func (b *browserInstances) grantList(sessionID string) []browser.InstanceGrant {
	if grants, ok := b.grants[sessionID]; ok {
		return grants
	}
	var grants []browser.InstanceGrant
	if event, err := b.store.LatestEventOfKind(sessionID, BrowserGrantsEvent); err != nil {
		slog.Warn("load browser grants failed", "session_id", sessionID, "error", err)
	} else if event != nil {
		var stored browserGrantList
		if err := json.Unmarshal([]byte(event.Payload), &stored); err != nil {
			slog.Warn("decode browser grants failed", "session_id", sessionID, "error", err)
		} else {
			grants = stored.Grants
		}
	}
	b.grants[sessionID] = grants
	return grants
}

// BrowserGrants lists a session's standing browser-instance approvals.
func (r *Registry) BrowserGrants(sessionID string) []browser.InstanceGrant {
	r.instances.mu.Lock()
	defer r.instances.mu.Unlock()
	return append([]browser.InstanceGrant(nil), r.instances.grantList(sessionID)...)
}

// SetBrowserGrant adds (allow) or removes a standing approval for browser
// instances of sessionID that start from profileID ("" = a fresh profile).
func (r *Registry) SetBrowserGrant(sessionID, profileID string, allow bool) error {
	s := r.Get(sessionID)
	if s == nil {
		return fmt.Errorf("no such agent: %s", sessionID)
	}
	name := ""
	if allow && profileID != "" {
		snap, err := r.store.BrowserSnapshot(profileID)
		if err != nil {
			return err
		}
		if snap == nil {
			return fmt.Errorf("no such saved browser profile: %s", profileID)
		}
		if r.browser != nil && snap.Kind != "" && snap.Kind != r.browser.DriverKind() {
			return fmt.Errorf("saved browser profile %q is for the %s driver, not %s", snap.Name, snap.Kind, r.browser.DriverKind())
		}
		name = snap.Name
	}
	return r.instances.setGrant(s, browser.InstanceGrant{ProfileID: profileID, ProfileName: name}, allow)
}

// setGrant adds (allow) or removes the grant for grant's profile.
func (b *browserInstances) setGrant(s *session.Session, grant browser.InstanceGrant, allow bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	sessionID, profileID := s.ID, grant.ProfileID
	grants := b.grantList(sessionID)
	next := make([]browser.InstanceGrant, 0, len(grants)+1)
	for _, existing := range grants {
		if existing.ProfileID == profileID {
			if allow {
				return nil
			}
			continue
		}
		next = append(next, existing)
	}
	if allow {
		grant.CreatedAt = time.Now().UnixMilli()
		next = append(next, grant)
	} else if len(next) == len(grants) {
		return nil
	}
	b.grants[sessionID] = next
	event, err := eventlog.Encode(browserGrantList{Grants: next})
	if err != nil {
		return err
	}
	if _, err := s.AppendEvent(event); err != nil {
		slog.Warn("persist browser grants failed", "session_id", sessionID, "error", err)
		return err
	}
	slog.Info("browser grant changed", "session_id", sessionID, "saved_profile_id", profileID, "allow", allow, "grants", len(next))
	return nil
}

// AutoApproveBrowser decides whether a browser-instance request may open
// without asking the human, and from which saved profile. A fresh or
// saved-profile request needs a grant for exactly that source; a user_choice
// request is answered only when the session has a single grant, which is then
// unambiguous.
func (r *Registry) AutoApproveBrowser(sessionID string, source browser.InstanceSource) (string, bool) {
	return r.instances.autoApprove(sessionID, source)
}

func (b *browserInstances) autoApprove(sessionID string, source browser.InstanceSource) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	grants := b.grantList(sessionID)
	if len(grants) == 0 {
		return "", false
	}
	if open := len(b.list(sessionID).Instances); open >= maxAutoApprovedInstances {
		slog.Info("browser auto-approval skipped: too many open browsers", "session_id", sessionID, "open", open, "limit", maxAutoApprovedInstances)
		return "", false
	}
	switch source.Kind {
	case browser.SourceFresh, browser.SourceSavedProfile:
		want := ""
		if source.Kind == browser.SourceSavedProfile {
			want = source.ProfileID
		}
		for _, grant := range grants {
			if grant.ProfileID == want {
				return want, true
			}
		}
	case browser.SourceUserChoice:
		if len(grants) == 1 {
			return grants[0].ProfileID, true
		}
	}
	return "", false
}
