package registry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/store"
)

// applyProfile resolves-or-creates the daemon-owned Profile described by the
// spawn spec, records its per-project recency, and arranges for the agent's
// browser to be seeded from the chosen snapshot. It mutates spec.Profile.ID with
// the resolved profile id so it persists on the agent record. A nil spec.Profile
// (older UIs) is a no-op.
func (r *Registry) applyProfile(sessionID, project string, spec *agentadapter.Spec) {
	p := spec.Profile
	if p == nil {
		return
	}
	// Seed the browser before it is lazily provisioned on first use.
	if p.Snapshot != "" && r.browser != nil {
		if snap, err := r.store.BrowserSnapshot(p.Snapshot); err == nil && snap != nil {
			r.browser.SeedSnapshot(sessionID, snap.Kind, snap.Ref)
		} else {
			p.Snapshot = "" // snapshot deleted meanwhile → fall back to fresh
		}
	}
	id, err := r.resolveProfileID(spec)
	if err != nil {
		slog.Warn("profile resolve failed", "session", sessionID, "project", project, "err", err)
		return
	}
	p.ID = id
	if !p.OneOff {
		_ = r.store.TouchProfile(id, project)
	}
}

// resolveProfileID picks the profile a spawn records. An explicit id wins while
// that profile's settings still match the spawn exactly (so picking a named
// profile reuses it). Otherwise the settings resolve to the profile carrying the
// requested name — or, unnamed, to the auto-named profile — creating it when
// missing. Customizing a profile therefore always yields a new profile rather
// than mutating the one it started from.
func (r *Registry) resolveProfileID(spec *agentadapter.Spec) (string, error) {
	p := spec.Profile
	if p.ID != "" {
		existing, err := r.store.Profile(p.ID)
		if err != nil {
			return "", err
		}
		if existing != nil && existing.Agent == spec.Agent && existing.Harness == spec.Harness &&
			existing.Model == p.Model && existing.Effort == p.Effort && existing.Permission == p.Permission &&
			existing.SnapshotID == p.Snapshot {
			return existing.ID, nil
		}
	}
	name := strings.TrimSpace(p.Name)
	existing, err := r.store.FindProfileByTupleName(spec.Agent, spec.Harness, p.Model, p.Effort, p.Permission, p.Snapshot, name)
	if err != nil {
		return "", err
	}
	if existing != nil {
		return existing.ID, nil
	}
	created := store.Profile{
		ID: "prof-" + randHex(8), Name: name, AutoNamed: name == "",
		Agent: spec.Agent, Harness: spec.Harness,
		Model: p.Model, Effort: p.Effort, Permission: p.Permission, SnapshotID: p.Snapshot,
	}
	if created.AutoNamed {
		created.Name = r.profileAutoName(spec)
	}
	if err := r.store.UpsertProfile(created); err != nil {
		return "", err
	}
	slog.Info("profile created", "profile", created.ID, "name", created.Name, "autoNamed", created.AutoNamed, "agent", spec.Agent, "harness", spec.Harness)
	return created.ID, nil
}

// EnsureProfile returns the id of the launch profile with these settings,
// creating it if there is none; settings.ID is reused while it still matches.
func (r *Registry) EnsureProfile(agent, harness string, settings agentadapter.ProfileSpec) (string, error) {
	spec, err := r.resolve(agentadapter.Spec{Adapter: "acp", Agent: agent, Harness: harness, Profile: &settings})
	if err != nil {
		return "", err
	}
	return r.resolveProfileID(&spec)
}

// profileAutoName builds the default concatenated name for a new profile, e.g.
// "Claude · sonnet · high · acceptEdits · Fresh".
func (r *Registry) profileAutoName(spec *agentadapter.Spec) string {
	parts := []string{r.launchLabel(spec.Agent, spec.Harness)}
	for _, v := range []string{spec.Profile.Model, spec.Profile.Effort, spec.Profile.Permission} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	snapLabel := "Fresh"
	if spec.Profile.Snapshot != "" {
		if snap, err := r.store.BrowserSnapshot(spec.Profile.Snapshot); err == nil && snap != nil {
			snapLabel = snap.Name
		}
	}
	parts = append(parts, snapLabel)
	return strings.Join(parts, " · ")
}

func (r *Registry) launchLabel(agent, harness string) string {
	if harness != "" {
		if h, ok := r.config.Harnesses[harness]; ok && h.Name != "" {
			return h.Name
		}
	}
	if a, ok := r.config.Agents[agent]; ok && a.Name != "" {
		return a.Name
	}
	if agent != "" {
		return agent
	}
	return "Agent"
}

// CaptureSnapshot copies one of the agent's browsers into a new, named saved
// browser profile and records it. The store and wire still call these
// "snapshots"; user- and agent-facing text calls them saved browser profiles.
func (r *Registry) CaptureSnapshot(ctx context.Context, sessionID, browserID, name string) (store.BrowserSnapshot, error) {
	if r.browser == nil {
		return store.BrowserSnapshot{}, errors.New("browser is disabled")
	}
	if !r.HasBrowserInstance(sessionID, browserID) {
		return store.BrowserSnapshot{}, fmt.Errorf("no such browser instance: %s", browserID)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Saved profile"
	}
	id := "snap-" + randHex(8)
	destDir := filepath.Join(r.config.Browser.SnapshotRoot, id)
	kind, ref, err := r.browser.CaptureSnapshot(ctx, browser.InstanceKey(sessionID, browserID), destDir)
	if err != nil {
		_ = os.RemoveAll(destDir)
		return store.BrowserSnapshot{}, err
	}
	snap := store.BrowserSnapshot{ID: id, Name: name, Kind: kind, Ref: ref}
	if err := r.store.SaveBrowserSnapshot(snap); err != nil {
		_ = os.RemoveAll(destDir)
		return store.BrowserSnapshot{}, err
	}
	return *mustSnapshot(r.store, id, snap), nil
}

func mustSnapshot(s *store.Store, id string, fallback store.BrowserSnapshot) *store.BrowserSnapshot {
	if got, err := s.BrowserSnapshot(id); err == nil && got != nil {
		return got
	}
	return &fallback
}

// ResolveBrowserProfile finds a saved browser profile by exact id or
// unambiguous case-insensitive name, rejecting one captured by a different
// browser driver than this host runs.
func (r *Registry) ResolveBrowserProfile(ref string) (*store.BrowserSnapshot, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("saved browser profile is required")
	}
	snaps, err := r.store.ListBrowserSnapshots()
	if err != nil {
		return nil, err
	}
	var match *store.BrowserSnapshot
	for i := range snaps {
		if snaps[i].ID == ref {
			match = &snaps[i]
			break
		}
	}
	if match == nil {
		for i := range snaps {
			if strings.EqualFold(snaps[i].Name, ref) {
				if match != nil {
					return nil, fmt.Errorf("saved browser profile name %q is ambiguous; use its id", ref)
				}
				match = &snaps[i]
			}
		}
	}
	if match == nil {
		return nil, fmt.Errorf("no such saved browser profile: %s", ref)
	}
	if r.browser != nil && match.Kind != "" && match.Kind != r.browser.DriverKind() {
		return nil, fmt.Errorf("saved browser profile %q is for the %s driver, not %s", match.Name, match.Kind, r.browser.DriverKind())
	}
	return match, nil
}

// applyPaddlerBrowser seeds a paddler session's default browser from the
// paddler's saved browser profile. It takes precedence over a launch
// profile's snapshot and, like it, applies before the browser first starts.
func (r *Registry) applyPaddlerBrowser(sessionID string, spec *agentadapter.Spec) {
	if spec.Paddler == nil || spec.Paddler.Browser == "" || r.browser == nil {
		return
	}
	snap, err := r.store.BrowserSnapshot(spec.Paddler.Browser)
	if err != nil || snap == nil {
		slog.Warn("paddler browser profile unavailable; starting a fresh browser", "session_id", sessionID, "paddler", spec.Paddler.Slug, "browser_profile", spec.Paddler.Browser, "error", err)
		spec.Paddler.Browser = ""
		return
	}
	r.browser.SeedSnapshot(sessionID, snap.Kind, snap.Ref)
	slog.Info("paddler session browser seeded from saved profile", "session_id", sessionID, "paddler", spec.Paddler.Slug, "browser_profile", snap.ID, "browser_profile_name", snap.Name)
}

// ListSnapshots returns all captured browser snapshots, newest first.
func (r *Registry) ListSnapshots() ([]store.BrowserSnapshot, error) {
	return r.store.ListBrowserSnapshots()
}

// DeleteSnapshot forgets a snapshot and removes its on-disk data (local kind).
func (r *Registry) DeleteSnapshot(id string) error {
	snap, err := r.store.BrowserSnapshot(id)
	if err != nil {
		return err
	}
	if err := r.store.DeleteBrowserSnapshot(id); err != nil {
		return err
	}
	if snap != nil && snap.Kind == "local" && snap.Ref != "" {
		_ = os.RemoveAll(snap.Ref)
	}
	return nil
}

// RestartBrowser replaces one of an agent's browsers, optionally seeded from a
// saved browser profile. An empty snapshotID requests fresh state.
func (r *Registry) RestartBrowser(ctx context.Context, sessionID, browserID, snapshotID string) error {
	if r.Get(sessionID) == nil {
		return fmt.Errorf("no such agent: %s", sessionID)
	}
	if r.browser == nil {
		return errors.New("browser subsystem disabled")
	}
	if browserID == "" {
		browserID = browser.DefaultBrowserID
	}
	if !r.HasBrowserInstance(sessionID, browserID) {
		return fmt.Errorf("no such browser instance: %s", browserID)
	}
	var kind, ref, name string
	if snapshotID != "" {
		snap, err := r.store.BrowserSnapshot(snapshotID)
		if err != nil {
			return err
		}
		if snap == nil {
			return fmt.Errorf("no such saved browser profile: %s", snapshotID)
		}
		if snap.Kind != "" && snap.Kind != r.browser.DriverKind() {
			return fmt.Errorf("saved browser profile %q is for the %s driver, not %s", snap.Name, snap.Kind, r.browser.DriverKind())
		}
		kind, ref, name = snap.Kind, snap.Ref, snap.Name
	}
	r.instances.setSource(r.browserOwner(sessionID), browserID, snapshotID, name)
	slog.Info("browser restart requested", "session_id", sessionID, "browser_id", browserID, "saved_profile_id", snapshotID)
	return r.browser.Restart(ctx, browser.InstanceKey(sessionID, browserID), kind, ref)
}

// ListProfiles returns all profiles and, for the given project, the profile ids
// ordered by that project's most-recent use.
func (r *Registry) ListProfiles(project string) ([]store.Profile, []string, error) {
	profiles, err := r.store.ListProfiles()
	if err != nil {
		return nil, nil, err
	}
	recent, err := r.store.ProfileRecency(project)
	if err != nil {
		return nil, nil, err
	}
	return profiles, recent, nil
}

// ListAllProfiles returns all profiles plus every project's recency list, the
// batch form of ListProfiles used to fill the spawn palette in one round trip.
func (r *Registry) ListAllProfiles() ([]store.Profile, map[string][]string, error) {
	profiles, err := r.store.ListProfiles()
	if err != nil {
		return nil, nil, err
	}
	recent, err := r.store.AllProfileRecency()
	if err != nil {
		return nil, nil, err
	}
	return profiles, recent, nil
}

// RenameProfile gives a profile a user-chosen name (clearing auto-named).
func (r *Registry) RenameProfile(id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("profile name is required")
	}
	return r.store.RenameProfile(id, name)
}

// ForgetProfile removes a profile from one project's recency list; the profile
// itself survives for other projects and the fuzzy picker.
func (r *Registry) ForgetProfile(id, project string) error {
	if project == "" {
		return errors.New("project is required to forget a profile")
	}
	slog.Info("profile forgotten for project", "profile", id, "project", project)
	return r.store.ForgetProfileRecency(id, project)
}

// DeleteProfile removes a profile and its recency records.
func (r *Registry) DeleteProfile(id string) error { return r.store.DeleteProfile(id) }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "x"
	}
	return hex.EncodeToString(b)
}
