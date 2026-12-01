package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/store"
)

// windowingDriver adds native-window support to instanceDriver.
type windowingDriver struct {
	*instanceDriver
	nativeOK  bool
	native    map[string]bool
	suspended []string
	restored  map[string][]string
}

func (d *windowingDriver) NativeWindowAvailable() bool { return d.nativeOK }
func (d *windowingDriver) SetWindowMode(id string, native bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.native[id] = native
}
func (d *windowingDriver) WindowMode(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.native[id]
}
func (d *windowingDriver) Suspend(_ context.Context, id string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.running, id)
	d.suspended = append(d.suspended, id)
	return []string{"https://example.test/a"}, nil
}
func (d *windowingDriver) RestorePages(_ context.Context, id string, urls []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restored[id] = urls
	return nil
}

func newWindowingRegistry(t *testing.T) (*Registry, *windowingDriver) {
	t.Helper()
	cdp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools/browser/x"}`))
	}))
	t.Cleanup(cdp.Close)
	r, _, _ := setup(t, &fakeFactory{})
	driver := &windowingDriver{instanceDriver: &instanceDriver{cdp: cdp.URL, running: map[string]bool{}}, nativeOK: true, native: map[string]bool{}, restored: map[string][]string{}}
	r.browser = browser.NewBroker(driver, browser.BrokerConfig{Authorize: r.AuthorizeBrowserKey, WindowMode: r.BrowserWindowNative})
	if err := r.browser.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.browser.Stop(context.Background()) })
	return r, driver
}

func TestBrowserWindowModePersistsAndRelaunches(t *testing.T) {
	r, driver := newWindowingRegistry(t)
	ctx := context.Background()
	s, err := r.Spawn(ctx, existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	key := browser.InstanceKey(s.ID, browser.DefaultBrowserID)
	if err := r.browser.EnsureProvisioned(ctx, key); err != nil {
		t.Fatal(err)
	}
	if driver.WindowMode(key) {
		t.Fatal("default browser started native")
	}
	if err := r.SetBrowserWindow(ctx, s.ID, browser.DefaultBrowserID, browser.WindowNative); err != nil {
		t.Fatal(err)
	}
	if !driver.WindowMode(key) || !driver.IsProvisioned(key) || len(driver.suspended) != 1 {
		t.Fatalf("switch did not relaunch natively: native=%v running=%v suspended=%v", driver.native, driver.running, driver.suspended)
	}
	if got := driver.restored[key]; len(got) != 1 || got[0] != "https://example.test/a" {
		t.Fatalf("pages not reopened: %v", driver.restored)
	}
	if state := r.browser.State(key); state.Window != browser.WindowNative || !state.NativeAvailable {
		t.Fatalf("state = %+v", state)
	}
	// The choice is durable: a restart reloads it from the event log.
	r.instMu.Lock()
	r.browserInstances = map[string]*browserInstanceList{}
	r.defaultSources = map[string]*browser.Instance{}
	r.instMu.Unlock()
	if !r.BrowserWindowNative(key) {
		t.Fatal("native window mode lost on reload")
	}

	opened, err := r.OpenInstance(ctx, s.ID, "", "Anim", browser.WindowNative)
	if err != nil || opened.Window != browser.WindowNative || !driver.WindowMode(browser.InstanceKey(s.ID, opened.ID)) {
		t.Fatalf("native instance = %+v, %v (native=%v)", opened, err, driver.native)
	}

	driver.nativeOK = false
	if _, err := r.OpenInstance(ctx, s.ID, "", "", browser.WindowNative); err == nil {
		t.Fatal("opened a native window on a host without a desktop")
	}
	if err := r.SetBrowserWindow(ctx, s.ID, browser.DefaultBrowserID, browser.WindowMirrored); err != nil {
		t.Fatal(err)
	}
	if err := r.SetBrowserWindow(ctx, s.ID, browser.DefaultBrowserID, browser.WindowNative); err == nil {
		t.Fatal("switched to native without a desktop")
	}
	if r.BrowserWindowNative(key) {
		t.Fatal("failed switch left native mode persisted")
	}
}

func TestBrowserGrantsAutoApprove(t *testing.T) {
	r, _ := newWindowingRegistry(t)
	ctx := context.Background()
	s, err := r.Spawn(ctx, existing(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SaveBrowserSnapshot(store.BrowserSnapshot{ID: "snap-a", Name: "Work", Kind: "local", Ref: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	fresh := browser.InstanceSource{Kind: browser.SourceFresh}
	work := browser.InstanceSource{Kind: browser.SourceSavedProfile, ProfileID: "snap-a"}
	choice := browser.InstanceSource{Kind: browser.SourceUserChoice}
	if _, ok := r.AutoApproveBrowser(s.ID, fresh); ok {
		t.Fatal("auto-approved without a grant")
	}
	if err := r.SetBrowserGrant(s.ID, "snap-a", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.AutoApproveBrowser(s.ID, fresh); ok {
		t.Fatal("a profile grant approved a fresh browser")
	}
	if profile, ok := r.AutoApproveBrowser(s.ID, work); !ok || profile != "snap-a" {
		t.Fatalf("granted profile not approved: %q %v", profile, ok)
	}
	if profile, ok := r.AutoApproveBrowser(s.ID, choice); !ok || profile != "snap-a" {
		t.Fatalf("single grant did not answer user_choice: %q %v", profile, ok)
	}
	if err := r.SetBrowserGrant(s.ID, "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.AutoApproveBrowser(s.ID, choice); ok {
		t.Fatal("ambiguous user_choice auto-approved")
	}
	if _, ok := r.AutoApproveBrowser(s.ID, fresh); !ok {
		t.Fatal("fresh grant not honored")
	}
	if err := r.SetBrowserGrant(s.ID, "missing", true); err == nil {
		t.Fatal("granted an unknown profile")
	}
	// Grants are durable.
	r.instMu.Lock()
	r.browserGrants = map[string][]browser.InstanceGrant{}
	r.instMu.Unlock()
	if grants := r.BrowserGrants(s.ID); len(grants) != 2 || grants[0].ProfileName != "Work" {
		t.Fatalf("grants after reload = %+v", grants)
	}
	// The cap sends requests back to the human once enough browsers are open.
	for i := 0; i < maxAutoApprovedInstances; i++ {
		if _, err := r.OpenInstance(ctx, s.ID, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := r.AutoApproveBrowser(s.ID, fresh); ok {
		t.Fatal("auto-approval ignored the open-browser cap")
	}
	if err := r.SetBrowserGrant(s.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if grants := r.BrowserGrants(s.ID); len(grants) != 1 || grants[0].ProfileID != "snap-a" {
		t.Fatalf("revoke left %+v", grants)
	}
}
