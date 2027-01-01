package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// BrowserInstancesEvent is the durable session event carrying a session's full
// browser instance list. The newest one is authoritative: the daemon reloads
// it after a restart and the UI projects it from the transcript.
const BrowserInstancesEvent = "browser_instances"

// browserInstanceList is the full list of the session's browser instances. The
// newest one wins.
type browserInstanceList struct {
	Instances []browser.Instance `json:"instances" ts:"nonnull"`
	// Next is the ordinal of the next additional instance. IDs are never
	// reused within a session, so a stale ID cannot alias a newer browser.
	Next int `json:"next" ts:"optional"`
}

func (browserInstanceList) EventKind() string { return BrowserInstancesEvent }

// browserInstances is each session's additional browsers, where its default
// browser starts from, and its standing approvals, all loaded lazily from the
// event log. Changes are appended to that log under the lock, so the newest
// event always carries the newest list.
type browserInstances struct {
	store *store.Store
	mu    sync.Mutex
	lists map[string]*browserInstanceList
	// defaults holds the sources of restarted default browsers.
	defaults map[string]*browser.Instance
	grants   map[string][]browser.InstanceGrant
}

func newBrowserInstances(st *store.Store) *browserInstances {
	return &browserInstances{store: st, lists: map[string]*browserInstanceList{}, defaults: map[string]*browser.Instance{}, grants: map[string][]browser.InstanceGrant{}}
}

// browserOwner is the session whose browsers a browserInstances method
// changes. It is looked up first, because that can wait for the session's
// startup restore.
type browserOwner struct {
	id string
	// s is nil once the session is gone; its changes are then not recorded.
	s *session.Session
	// initial is the default browser as the session was spawned with it.
	initial browser.Instance
}

func (r *Registry) browserOwner(sessionID string) browserOwner {
	s := r.Get(sessionID)
	return browserOwner{id: sessionID, s: s, initial: r.defaultInstance(s)}
}

// list returns the session's additional (non-default) browser
// instances, loading them from the event log on first use. b.mu must be
// held.
func (b *browserInstances) list(sessionID string) *browserInstanceList {
	if list := b.lists[sessionID]; list != nil {
		return list
	}
	list := &browserInstanceList{Next: 2}
	if event, err := b.store.LatestEventOfKind(sessionID, BrowserInstancesEvent); err != nil {
		slog.Warn("load browser instances failed", "session_id", sessionID, "error", err)
	} else if event != nil {
		var stored browserInstanceList
		if err := json.Unmarshal([]byte(event.Payload), &stored); err != nil {
			slog.Warn("decode browser instances failed", "session_id", sessionID, "error", err)
		} else {
			for _, instance := range stored.Instances {
				if instance.ID == browser.DefaultBrowserID {
					source := instance
					b.defaults[sessionID] = &source
					continue
				}
				if browser.ValidBrowserID(instance.ID) {
					list.Instances = append(list.Instances, instance)
				}
			}
			if stored.Next > list.Next {
				list.Next = stored.Next
			}
		}
	}
	b.lists[sessionID] = list
	return list
}

// defaultInstance describes the browser every session starts with, seeded
// from the spawn-time saved profile when there was one.
func (r *Registry) defaultInstance(s *session.Session) browser.Instance {
	instance := browser.Instance{ID: browser.DefaultBrowserID, Name: "Default"}
	switch {
	case s == nil:
	case s.Spec.Paddler != nil && s.Spec.Paddler.Browser != "":
		instance.SourceProfileID = s.Spec.Paddler.Browser
	case s.Spec.Profile != nil && s.Spec.Profile.Snapshot != "":
		instance.SourceProfileID = s.Spec.Profile.Snapshot
	}
	if instance.SourceProfileID != "" {
		if snap, err := r.store.BrowserSnapshot(instance.SourceProfileID); err == nil && snap != nil {
			instance.SourceProfileName = snap.Name
		}
	}
	return instance
}

// ListInstances returns the default browser followed by every approved
// additional browser of a live session.
func (r *Registry) ListInstances(sessionID string) ([]browser.Instance, error) {
	owner := r.browserOwner(sessionID)
	if owner.s == nil {
		return nil, fmt.Errorf("no such agent: %s", sessionID)
	}
	return r.instances.all(owner), nil
}

// all returns the default browser followed by the additional ones.
func (b *browserInstances) all(owner browserOwner) []browser.Instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.allLocked(owner, b.list(owner.id))
}

func (b *browserInstances) allLocked(owner browserOwner, list *browserInstanceList) []browser.Instance {
	first := owner.initial
	if override := b.defaults[owner.id]; override != nil {
		first.SourceProfileID, first.SourceProfileName = override.SourceProfileID, override.SourceProfileName
		first.Window = override.Window
	}
	return append([]browser.Instance{first}, list.Instances...)
}

// find returns one additional browser of a session.
func (b *browserInstances) find(sessionID, browserID string) (browser.Instance, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, instance := range b.list(sessionID).Instances {
		if instance.ID == browserID {
			return instance, true
		}
	}
	return browser.Instance{}, false
}

// HasBrowserInstance reports whether browserID names an existing browser of
// sessionID.
func (r *Registry) HasBrowserInstance(sessionID, browserID string) bool {
	if browserID == "" || browserID == browser.DefaultBrowserID {
		return r.Get(sessionID) != nil
	}
	_, ok := r.instances.find(sessionID, browserID)
	return ok
}

// AuthorizeBrowserKey is the broker's provisioning gate. Default browsers keep
// their existing lazy behavior; an additional instance may only launch while
// it is in its live session's approved list.
func (r *Registry) AuthorizeBrowserKey(key string) error {
	sessionID, browserID := browser.SplitInstanceKey(key)
	if browserID == browser.DefaultBrowserID {
		return nil
	}
	if r.Get(sessionID) == nil || !r.HasBrowserInstance(sessionID, browserID) {
		return fmt.Errorf("browser %s is not an approved instance of this agent", browserID)
	}
	return nil
}

// ListSavedProfiles describes saved browser profiles without revealing where
// their state is stored.
func (r *Registry) ListSavedProfiles() ([]browser.SavedProfileInfo, error) {
	snaps, err := r.store.ListBrowserSnapshots()
	if err != nil {
		return nil, err
	}
	driver := ""
	if r.browser != nil {
		driver = r.browser.DriverKind()
	}
	out := make([]browser.SavedProfileInfo, 0, len(snaps))
	for _, snap := range snaps {
		out = append(out, browser.SavedProfileInfo{ID: snap.ID, Name: snap.Name, CreatedAt: snap.CreatedAt, Compatible: snap.Kind == "" || snap.Kind == driver})
	}
	return out, nil
}

// OpenInstance launches an additional browser for a session. It must only be
// called once a human approved the request; the caller enforces that.
func (r *Registry) OpenInstance(ctx context.Context, sessionID, profileID, name, window string) (browser.Instance, error) {
	owner := r.browserOwner(sessionID)
	if owner.s == nil {
		return browser.Instance{}, fmt.Errorf("no such agent: %s", sessionID)
	}
	if r.browser == nil {
		return browser.Instance{}, errors.New("browser subsystem disabled")
	}
	if window == browser.WindowMirrored {
		window = ""
	}
	if !browser.ValidWindowMode(window) {
		return browser.Instance{}, fmt.Errorf("window must be %q or %q", browser.WindowMirrored, browser.WindowNative)
	}
	if window == browser.WindowNative && !r.browser.NativeWindowAvailable() {
		return browser.Instance{}, errors.New("this host has no desktop session to open a native browser window on")
	}
	var kind, ref, profileName string
	if profileID != "" {
		snap, err := r.store.BrowserSnapshot(profileID)
		if err != nil {
			return browser.Instance{}, err
		}
		if snap == nil {
			return browser.Instance{}, fmt.Errorf("no such saved browser profile: %s", profileID)
		}
		if snap.Kind != "" && snap.Kind != r.browser.DriverKind() {
			return browser.Instance{}, fmt.Errorf("saved browser profile %q is for the %s driver, not %s", snap.Name, snap.Kind, r.browser.DriverKind())
		}
		kind, ref, profileName = snap.Kind, snap.Ref, snap.Name
	}
	instance := r.instances.add(owner, browser.Instance{
		Name:            firstNonEmpty(strings.TrimSpace(name), profileName, "Fresh browser"),
		SourceProfileID: profileID, SourceProfileName: profileName,
		CreatedAt: time.Now().UnixMilli(), Window: window,
	})

	key := browser.InstanceKey(sessionID, instance.ID)
	// A never-reused ID has no prior profile, but clear any leftover directory
	// from a crash so the working copy starts exactly from its source.
	_ = r.browser.Teardown(ctx, key)
	r.browser.SeedSnapshot(key, kind, ref)
	if err := r.browser.EnsureProvisioned(ctx, key); err != nil {
		slog.Warn("browser instance launch failed", "session_id", sessionID, "browser_id", instance.ID, "saved_profile_id", profileID, "error", err)
		r.instances.remove(owner, instance.ID)
		_ = r.browser.Teardown(context.Background(), key)
		return browser.Instance{}, fmt.Errorf("launch browser: %w", err)
	}
	slog.Info("browser instance opened", "session_id", sessionID, "browser_id", instance.ID, "saved_profile_id", profileID, "window", firstNonEmpty(window, browser.WindowMirrored))
	return instance, nil
}

// CloseInstance ends an additional browser and discards its working copy.
func (r *Registry) CloseInstance(ctx context.Context, sessionID, browserID string) error {
	if browserID == "" || browserID == browser.DefaultBrowserID {
		return errors.New("the default browser cannot be closed; restart it instead")
	}
	if !r.instances.remove(r.browserOwner(sessionID), browserID) {
		return fmt.Errorf("no such browser instance: %s", browserID)
	}
	if r.browser != nil {
		if err := r.browser.Teardown(ctx, browser.InstanceKey(sessionID, browserID)); err != nil {
			slog.Warn("browser instance teardown failed", "session_id", sessionID, "browser_id", browserID, "error", err)
		}
	}
	slog.Info("browser instance closed", "session_id", sessionID, "browser_id", browserID)
	return nil
}

// add records a new browser under an unused ID and a unique name.
func (b *browserInstances) add(owner browserOwner, instance browser.Instance) browser.Instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.list(owner.id)
	instance.ID = "b" + strconv.Itoa(list.Next)
	instance.Name = uniqueInstanceName(list.Instances, instance.Name)
	list.Next++
	list.Instances = append(list.Instances, instance)
	b.recordLocked(owner, list)
	return instance
}

func (b *browserInstances) remove(owner browserOwner, browserID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.list(owner.id)
	for i, instance := range list.Instances {
		if instance.ID == browserID {
			list.Instances = append(list.Instances[:i:i], list.Instances[i+1:]...)
			b.recordLocked(owner, list)
			return true
		}
	}
	return false
}

// setSource records the saved profile a browser was restarted from.
func (b *browserInstances) setSource(owner browserOwner, browserID, profileID, profileName string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.list(owner.id)
	if browserID == browser.DefaultBrowserID {
		window := ""
		if prior := b.defaults[owner.id]; prior != nil {
			window = prior.Window
		}
		b.defaults[owner.id] = &browser.Instance{SourceProfileID: profileID, SourceProfileName: profileName, Window: window}
	} else {
		for i := range list.Instances {
			if list.Instances[i].ID == browserID {
				list.Instances[i].SourceProfileID, list.Instances[i].SourceProfileName = profileID, profileName
			}
		}
	}
	b.recordLocked(owner, list)
}

// BrowserWindowNative is the broker's WindowMode hook: whether the browser
// behind key should open as a native desktop window.
func (r *Registry) BrowserWindowNative(key string) bool {
	sessionID, browserID := browser.SplitInstanceKey(key)
	owner := r.browserOwner(sessionID)
	if owner.s == nil {
		return false
	}
	for _, instance := range r.instances.all(owner) {
		if instance.ID == browserID {
			return instance.Window == browser.WindowNative
		}
	}
	return false
}

// SetBrowserWindow moves one browser of a session between a mirrored and a
// native desktop window, relaunching it on its own profile if it is running.
func (r *Registry) SetBrowserWindow(ctx context.Context, sessionID, browserID, window string) error {
	owner := r.browserOwner(sessionID)
	if owner.s == nil {
		return fmt.Errorf("no such agent: %s", sessionID)
	}
	if r.browser == nil {
		return errors.New("browser subsystem disabled")
	}
	if browserID == "" {
		browserID = browser.DefaultBrowserID
	}
	if window == browser.WindowMirrored {
		window = ""
	}
	if !browser.ValidWindowMode(window) {
		return fmt.Errorf("window must be %q or %q", browser.WindowMirrored, browser.WindowNative)
	}
	if !r.HasBrowserInstance(sessionID, browserID) {
		return fmt.Errorf("no such browser instance: %s", browserID)
	}
	previous := r.instances.setWindow(owner, browserID, window)
	slog.Info("browser window change requested", "session_id", sessionID, "browser_id", browserID, "window", firstNonEmpty(window, browser.WindowMirrored))
	if err := r.browser.SwitchWindow(ctx, browser.InstanceKey(sessionID, browserID), window == browser.WindowNative); err != nil {
		r.instances.setWindow(owner, browserID, previous)
		slog.Warn("browser window change failed", "session_id", sessionID, "browser_id", browserID, "error", err)
		return err
	}
	return nil
}

// setWindow records a browser's window mode and returns the previous one.
func (b *browserInstances) setWindow(owner browserOwner, browserID, window string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.list(owner.id)
	previous := ""
	if browserID == browser.DefaultBrowserID {
		override := b.defaults[owner.id]
		if override == nil {
			override = &browser.Instance{SourceProfileID: owner.initial.SourceProfileID, SourceProfileName: owner.initial.SourceProfileName}
			b.defaults[owner.id] = override
		}
		previous, override.Window = override.Window, window
	} else {
		for i := range list.Instances {
			if list.Instances[i].ID == browserID {
				previous, list.Instances[i].Window = list.Instances[i].Window, window
			}
		}
	}
	b.recordLocked(owner, list)
	return previous
}

// forget drops a closing session's state and returns its additional browsers.
func (b *browserInstances) forget(sessionID string) []browser.Instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	instances := b.list(sessionID).Instances
	delete(b.lists, sessionID)
	delete(b.defaults, sessionID)
	delete(b.grants, sessionID)
	return instances
}

// teardownInstances ends every additional browser of a closing session.
func (r *Registry) teardownInstances(ctx context.Context, sessionID string) {
	instances := r.instances.forget(sessionID)
	if r.browser == nil {
		return
	}
	for _, instance := range instances {
		_ = r.browser.Teardown(ctx, browser.InstanceKey(sessionID, instance.ID))
	}
}

// recordLocked appends the full instance list to the session's event log.
// b.mu must be held.
func (b *browserInstances) recordLocked(owner browserOwner, list *browserInstanceList) {
	if owner.s == nil {
		return
	}
	event, err := eventlog.Encode(browserInstanceList{Instances: b.allLocked(owner, list), Next: list.Next})
	if err == nil {
		_, err = owner.s.AppendEvent(event)
	}
	if err != nil {
		slog.Warn("persist browser instances failed", "session_id", owner.id, "error", err)
	}
}

func uniqueInstanceName(existing []browser.Instance, name string) string {
	taken := make(map[string]bool, len(existing))
	for _, instance := range existing {
		taken[instance.Name] = true
	}
	if !taken[name] {
		return name
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s (%d)", name, n)
		if !taken[candidate] {
			return candidate
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
