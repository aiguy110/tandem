package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

func TestSteelDriverLifecycle(t *testing.T) {
	t.Parallel()
	var paths []string
	var createBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("steel-api-key") != "secret" {
			t.Errorf("missing API key")
		}
		switch r.URL.Path {
		case "/v1/sessions":
			_ = json.NewDecoder(r.Body).Decode(&createBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "session-1", "websocketUrl": "ws://0.0.0.0:3000/devtools/browser/1", "profileId": "profile-1"})
		case "/v1/sessions/session-1/release":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	d, err := NewSteelDriver(SteelConfig{BaseURL: server.URL, APIKey: "secret", SessionOptions: map[string]any{"solveCaptcha": true}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Provision(context.Background(), "agent/one")
	if err != nil {
		t.Fatal(err)
	}
	if got.CDPURL != "ws://127.0.0.1:3000/devtools/browser/1" {
		t.Fatalf("normalized URL = %q", got.CDPURL)
	}
	if !d.IsProvisioned("agent/one") || d.PID("agent/one") != 0 {
		t.Fatal("bad provision state")
	}
	got2, err := d.Provision(context.Background(), "agent/one")
	if err != nil || got2 != got {
		t.Fatalf("idempotent provision = %#v, %v", got2, err)
	}
	if createBody["solveCaptcha"] != true {
		t.Fatalf("session options not merged: %#v", createBody)
	}
	if err := d.Teardown(context.Background(), "agent/one"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(paths, []string{"/v1/sessions", "/v1/sessions/session-1/release"}) {
		t.Fatalf("paths = %v", paths)
	}
}

type fakeSessionStore struct {
	saved   map[string][3]string // sessionID -> {driverSessionID, profileID, cdpURL}
	deleted []string
}

func (f *fakeSessionStore) SaveBrowserSession(sessionID, driverSessionID, profileID, cdpURL string) error {
	if f.saved == nil {
		f.saved = map[string][3]string{}
	}
	f.saved[sessionID] = [3]string{driverSessionID, profileID, cdpURL}
	return nil
}
func (f *fakeSessionStore) DeleteBrowserSession(sessionID string) error {
	f.deleted = append(f.deleted, sessionID)
	return nil
}

func TestSteelDriverPersistsAndAdopts(t *testing.T) {
	t.Parallel()
	creates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions":
			creates++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "session-9", "websocketUrl": "ws://0.0.0.0:3000/devtools/browser/9", "profileId": "profile-9"})
		case "/v1/sessions/session-9/release":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	fs := &fakeSessionStore{}
	d, err := NewSteelDriver(SteelConfig{BaseURL: server.URL, Store: fs})
	if err != nil {
		t.Fatal(err)
	}
	// Provisioning persists the session handle.
	if _, err := d.Provision(context.Background(), "agent/x"); err != nil {
		t.Fatal(err)
	}
	got, ok := fs.saved["agent/x"]
	if !ok || got[0] != "session-9" || got[1] != "profile-9" || got[2] != "ws://127.0.0.1:3000/devtools/browser/9" {
		t.Fatalf("saved = %#v", fs.saved)
	}
	// Teardown forgets it.
	if err := d.Teardown(context.Background(), "agent/x"); err != nil {
		t.Fatal(err)
	}
	if len(fs.deleted) != 1 || fs.deleted[0] != "agent/x" {
		t.Fatalf("deleted = %v", fs.deleted)
	}

	// A fresh driver that adopts a persisted handle re-attaches without creating
	// a new Steel session.
	d2, err := NewSteelDriver(SteelConfig{BaseURL: server.URL, Store: fs})
	if err != nil {
		t.Fatal(err)
	}
	d2.Adopt("agent/x", "session-9", "profile-9", "ws://127.0.0.1:3000/devtools/browser/9")
	res, err := d2.Provision(context.Background(), "agent/x")
	if err != nil {
		t.Fatal(err)
	}
	if res.CDPURL != "ws://127.0.0.1:3000/devtools/browser/9" {
		t.Fatalf("adopted CDP URL = %q", res.CDPURL)
	}
	if creates != 1 {
		t.Fatalf("adopt created a new session: creates=%d", creates)
	}
}

func TestDiscoverChromiumConfigured(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "my-chrome")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := DiscoverChromium(exe)
	if err != nil {
		t.Fatal(err)
	}
	if got != exe {
		t.Fatalf("got %q", got)
	}
	if _, err := DiscoverChromium(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("expected configured executable error")
	}
}

func TestDriverSelection(t *testing.T) {
	d, err := NewDriver(DriverConfig{Driver: "local", UserDataRoot: t.TempDir(), ChromiumExecutable: "configured-at-provision"})
	if err != nil || d.Kind() != "local" {
		t.Fatalf("local selection: %T, %v", d, err)
	}
	if _, err := NewDriver(DriverConfig{Driver: "steel"}); err == nil {
		t.Fatal("steel without base URL accepted")
	}
	if _, err := NewDriver(DriverConfig{Driver: "mystery"}); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

// A headless browser has no permission UI, so Chrome's Local Network Access
// prompt auto-denies and pages that call a loopback agent (device-compliance
// checks, local dev servers) break with no way to grant access from the
// shared-browser pane. The launch line must opt out of those checks.
func TestLocalLaunchArgsDisableLocalNetworkAccessChecks(t *testing.T) {
	t.Parallel()
	args := localLaunchArgs(9222, "/tmp/profile", false, "")
	if !slices.Contains(args, "--disable-features=LocalNetworkAccessChecks") {
		t.Fatalf("launch args missing local network access opt-out: %v", args)
	}
	if args[len(args)-1] != "about:blank" {
		t.Fatalf("initial URL must stay last, got %v", args)
	}
	if !slices.Contains(args, "--remote-debugging-port=9222") || !slices.Contains(args, "--user-data-dir=/tmp/profile") {
		t.Fatalf("launch args dropped port/profile: %v", args)
	}
}

// Chrome must not depend on the desktop keyring for its cookie key: a wedged
// Secret Service/portal/D-Bus path otherwise hangs every navigation.
func TestLocalLaunchArgsUseBasicPasswordStore(t *testing.T) {
	t.Parallel()
	if args := localLaunchArgs(9222, "/tmp/profile", false, ""); !slices.Contains(args, "--password-store=basic") {
		t.Fatalf("launch args missing basic password store: %v", args)
	}
}

// Headless mode and the AutomationControlled blink feature are the most common
// bot-detection signals, so the headful launch line must carry neither, and the
// headless fallback must override the "HeadlessChrome" user agent.
func TestLocalLaunchArgsStealth(t *testing.T) {
	t.Parallel()
	headful := localLaunchArgs(9222, "/tmp/profile", false, "")
	if slices.Contains(headful, "--headless=new") {
		t.Fatalf("headful launch must not pass --headless: %v", headful)
	}
	if !slices.Contains(headful, "--disable-blink-features=AutomationControlled") {
		t.Fatalf("launch args missing AutomationControlled opt-out: %v", headful)
	}
	ua := "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"
	headless := localLaunchArgs(9222, "/tmp/profile", true, ua)
	if !slices.Contains(headless, "--headless=new") || !slices.Contains(headless, "--user-agent="+ua) {
		t.Fatalf("headless fallback missing headless flag or UA override: %v", headless)
	}
}

// On a Wayland desktop the daemon inherits WAYLAND_DISPLAY; Chrome's ozone
// auto-detection would then open a visible window on the user's session
// instead of the private Xvfb display.
func TestHeadfulLaunchStaysOnXvfb(t *testing.T) {
	t.Parallel()
	if args := localLaunchArgs(9222, "/tmp/profile", false, ""); !slices.Contains(args, "--ozone-platform=x11") {
		t.Fatalf("headful launch must force X11 ozone platform: %v", args)
	}
	env := xvfbEnv([]string{"HOME=/h", "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-0", "XAUTHORITY=/x", "XDG_SESSION_TYPE=wayland", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus"}, ":7", "/tmp/xauth")
	// No user session bus: through it the file chooser would open on the
	// user's desktop via xdg-desktop-portal instead of the private display.
	want := []string{"HOME=/h", "DISPLAY=:7", "XAUTHORITY=/tmp/xauth", "XDG_SESSION_TYPE=x11", "DBUS_SESSION_BUS_ADDRESS=" + noSessionBus, "GTK_USE_PORTAL=0"}
	if !slices.Equal(env, want) {
		t.Fatalf("xvfbEnv = %v, want %v", env, want)
	}
}

func TestNativeLaunchArgsKeepGPUAndTargetDesktop(t *testing.T) {
	args := nativeLaunchArgs(9222, "/tmp/profile", "wayland")
	for _, unwanted := range []string{"--disable-gpu", "--ozone-platform=x11", "--headless=new", "--window-position=0,0"} {
		if slices.Contains(args, unwanted) {
			t.Fatalf("native args contain %s: %v", unwanted, args)
		}
	}
	if !slices.Contains(args, "--ozone-platform=wayland") || !slices.Contains(args, "--remote-debugging-port=9222") {
		t.Fatalf("native args = %v", args)
	}
	if mirrored := localLaunchArgs(9222, "/tmp/profile", false, ""); !slices.Contains(mirrored, "--disable-gpu") {
		t.Fatalf("mirrored args lost --disable-gpu: %v", mirrored)
	}
}

func TestDesktopOzone(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, "wayland-9"))
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	defer ln.Close()
	// The X server on :0 accepts the daemon; :1 is a login screen that
	// rejects the cookie of a desktop session that has logged out.
	probe := func(display, xauthority string) error {
		if display == ":0" && xauthority == "/run/auth" {
			return nil
		}
		return errors.New("Invalid MIT-MAGIC-COOKIE-1 key")
	}
	cases := []struct {
		env  []string
		want string
	}{
		{nil, ""},
		{[]string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=wayland-9"}, "wayland"},
		{[]string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=wayland-missing", "DISPLAY=:0", "XAUTHORITY=/run/auth"}, "x11"},
		{[]string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=wayland-missing"}, ""},
		{[]string{"DISPLAY=:1", "XAUTHORITY=/run/auth"}, ""},
	}
	for _, c := range cases {
		got, err := desktopOzone(c.env, probe)
		if got != c.want || (got == "") != (err != nil) {
			t.Errorf("desktopOzone(%v) = %q, %v; want %q", c.env, got, err, c.want)
		}
	}
}

// TestProbeX11RejectsStaleDesktop connects to a real X server: with its own
// cookie it is a usable desktop, with another session's cookie (a DISPLAY
// left over after logout) it is not.
func TestProbeX11RejectsStaleDesktop(t *testing.T) {
	x, err := startXvfb(context.Background())
	if err != nil {
		t.Skipf("Xvfb unavailable: %v", err)
	}
	defer x.stop()
	if err := probeX11(x.display, x.authFile); err != nil {
		t.Fatalf("probe with the server's cookie: %v", err)
	}
	stale := filepath.Join(t.TempDir(), "Xauthority")
	entry := []byte{0xff, 0xff, 0, 0, 0, 0, 0, 18}
	entry = append(entry, "MIT-MAGIC-COOKIE-1"...)
	entry = append(entry, 0, 16)
	entry = append(entry, bytes.Repeat([]byte{7}, 16)...)
	if err := os.WriteFile(stale, entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := probeX11(x.display, stale); err == nil {
		t.Fatal("probe with a foreign cookie succeeded")
	}
	if err := probeX11(":"+strconv.Itoa(60000+os.Getpid()%5000), stale); err == nil {
		t.Fatal("probe of a display with no server succeeded")
	}
}
