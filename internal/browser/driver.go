// Package browser provides browser lifecycle drivers and the agent-facing CDP broker.
package browser

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type ProvisionResult struct{ CDPURL string }

type Driver interface {
	Kind() string
	Provision(context.Context, string) (ProvisionResult, error)
	Teardown(context.Context, string) error
	IsProvisioned(string) bool
	PID(string) int
}

type DriverConfig struct {
	Driver              string
	UserDataRoot        string
	ChromiumExecutable  string
	SteelBaseURL        string
	SteelAPIKey         string
	SteelSessionOptions map[string]any
	HTTPClient          *http.Client
	// SessionStore, when set, persists Steel sessions for re-attach across a
	// daemon restart. Ignored by the local driver (its Chromium dies with us).
	SessionStore SessionStore
}

func NewDriver(cfg DriverConfig) (Driver, error) {
	switch cfg.Driver {
	case "", "local":
		return NewLocalDriver(LocalConfig{UserDataRoot: cfg.UserDataRoot, Executable: cfg.ChromiumExecutable}), nil
	case "steel":
		return NewSteelDriver(SteelConfig{BaseURL: cfg.SteelBaseURL, APIKey: cfg.SteelAPIKey, SessionOptions: cfg.SteelSessionOptions, Client: cfg.HTTPClient, Store: cfg.SessionStore})
	default:
		return nil, fmt.Errorf("unknown browser driver %q", cfg.Driver)
	}
}

// DiscoverChromium resolves a configured executable, then well-known browser names.
// It deliberately does not depend on Playwright or its private browser cache.
func DiscoverChromium(configured string) (string, error) {
	if configured != "" {
		p, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("configured chromium executable %q: %w", configured, err)
		}
		return p, nil
	}
	// Branded Chrome first: its UA brands, codecs, and fingerprint match what
	// sites see from real users, whereas Chromium is a mild automation tell.
	names := []string{"google-chrome-stable", "google-chrome", "chrome", "chromium", "chromium-browser"}
	if runtime.GOOS == "darwin" {
		names = append([]string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"}, names...)
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("chromium executable not found; configure TANDEM_CHROMIUM_EXECUTABLE")
}

// localNetworkAccessArgs disables Chrome's Local Network Access checks for the
// daemon-owned browser. LNA gates public-origin subresource requests to loopback
// and private IPs behind a permission prompt; headless Chrome has no permission
// UI, so the prompt auto-denies and any page that talks to a local agent (device
// compliance/posture checks, dev servers, printer and IoT consoles) breaks with
// no way for the user to grant access from the shared-browser pane.
var localNetworkAccessArgs = []string{"--disable-features=LocalNetworkAccessChecks"}

// stealthArgs strip the launch-level signals bot detectors key on: the
// AutomationControlled blink feature (navigator.webdriver = true) and the
// "Chrome is being controlled by automated test software" infobar.
var stealthArgs = []string{"--disable-blink-features=AutomationControlled", "--disable-infobars", "--test-type"}

// basicPasswordStoreArgs keep Chrome's cookie/password encryption key out of
// the desktop keyring. On Linux Chrome otherwise fetches the key through the
// Secret Service (now via xdg-desktop-portal, which hands it over a pipe) and
// blocks every cookie-bearing request until it arrives; a wedged keyring,
// portal, or session bus (e.g. a stalled D-Bus monitor pinning the pipe's write
// end) then hangs all navigations forever. A daemon-owned profile gains little
// from the keyring anyway: the key is released to any same-user process without
// a prompt, and basic-store profiles stay portable across hosts. Ignored off Linux.
var basicPasswordStoreArgs = []string{"--password-store=basic"}

// localLaunchArgs builds the Chromium command line for a daemon-owned browser
// listening for CDP on port and using profile as its user-data-dir. When
// userAgent is non-empty it overrides the browser's default (used in headless
// mode to hide the "HeadlessChrome" product token).
func localLaunchArgs(port int, profile string, headless bool, userAgent string) []string {
	return launchArgs(port, profile, headless, userAgent, "")
}

// nativeLaunchArgs builds the command line for a browser shown as a real
// window on the user's desktop. It keeps the GPU (the point of a native window
// is judging animation and rendering at full frame rate) and lets the window
// manager place the window. ozone is "wayland" or "x11".
func nativeLaunchArgs(port int, profile, ozone string) []string {
	return launchArgs(port, profile, false, "", ozone)
}

func launchArgs(port int, profile string, headless bool, userAgent, nativeOzone string) []string {
	args := []string{"--disable-dev-shm-usage",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir=" + profile,
		"--no-first-run", "--no-default-browser-check", "--window-size=" + browserWindowSize}
	if nativeOzone == "" {
		args = append([]string{"--disable-gpu"}, append(args, "--window-position=0,0")...)
	}
	if nativeOzone != "" {
		args = append(args, "--ozone-platform="+nativeOzone)
	} else if headless {
		args = append([]string{"--headless=new"}, args...)
	} else {
		// Headful runs target the private Xvfb display; without this Chrome's
		// ozone auto-detection prefers Wayland and opens on the user's desktop.
		args = append(args, "--ozone-platform=x11")
	}
	// Chrome refuses to run its sandbox as root; elsewhere --no-sandbox only
	// weakens isolation and adds an "unsupported flag" banner detectors notice.
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	if userAgent != "" {
		args = append(args, "--user-agent="+userAgent)
	}
	args = append(args, stealthArgs...)
	args = append(args, localNetworkAccessArgs...)
	args = append(args, basicPasswordStoreArgs...)
	return append(args, "about:blank")
}

// headfulUserAgent derives the UA a headful build of exe would send, so a
// headless fallback does not advertise "HeadlessChrome". It returns "" when
// the version cannot be determined.
func headfulUserAgent(exe string) string {
	out, err := exec.Command(exe, "--version").Output()
	if err != nil {
		return ""
	}
	var version string
	for _, f := range strings.Fields(string(out)) {
		if len(f) > 0 && f[0] >= '0' && f[0] <= '9' && strings.Contains(f, ".") {
			version = f
			break
		}
	}
	if version == "" {
		return ""
	}
	// Chrome reduces the UA to MAJOR.0.0.0 on every platform.
	major, _, _ := strings.Cut(version, ".")
	platform := "X11; Linux x86_64"
	if runtime.GOOS == "darwin" {
		platform = "Macintosh; Intel Mac OS X 10_15_7"
	}
	return "Mozilla/5.0 (" + platform + ") AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
}

// browserWindowSize is the window of a daemon-owned browser (Chrome's
// --window-size); the private Xvfb screen is the same size, so the whole-screen
// view is the browser window and its native dialogs.
const (
	browserWindowSize = "1280,800"
	xvfbScreen        = "1280x800x24"
)

// noSessionBus is the session bus address given to a browser on the private
// display: a socket that cannot exist, so neither libdbus nor GDBus falls back
// to the user's bus at $XDG_RUNTIME_DIR/bus.
const noSessionBus = "unix:path=/dev/null"

// xvfbEnv returns environ pointed at the private Xvfb display. Any inherited
// desktop-session display variables are dropped so Chromium cannot attach to
// the user's real Wayland/X session and pop up a visible window. The user's
// session bus is cut off too: through it Chrome's file chooser goes to
// xdg-desktop-portal, which draws the dialog on the user's desktop instead of
// the private display (and GTK_USE_PORTAL=0 keeps GTK from asking for it).
func xvfbEnv(environ []string, display, authFile string) []string {
	env := make([]string, 0, len(environ)+5)
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_SESSION_TYPE", "DBUS_SESSION_BUS_ADDRESS", "GTK_USE_PORTAL":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "DISPLAY="+display, "XAUTHORITY="+authFile, "XDG_SESSION_TYPE=x11",
		"DBUS_SESSION_BUS_ADDRESS="+noSessionBus, "GTK_USE_PORTAL=0")
}

// desktopOzone reports how a native browser window can reach the user's
// desktop session from environ: "wayland", "x11", or "" with the reason when
// the daemon has no desktop (a server, a container, an SSH-only host, or a
// desktop session that has ended while DISPLAY stayed in the environment).
// probeX connects to an X display to confirm it accepts this daemon.
func desktopOzone(environ []string, probeX func(display, xauthority string) error) (string, error) {
	var wayland, display, runtimeDir, xauthority string
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		switch key {
		case "WAYLAND_DISPLAY":
			wayland = value
		case "DISPLAY":
			display = value
		case "XDG_RUNTIME_DIR":
			runtimeDir = value
		case "XAUTHORITY":
			xauthority = value
		}
	}
	if wayland != "" {
		socket := wayland
		if !filepath.IsAbs(socket) && runtimeDir != "" {
			socket = filepath.Join(runtimeDir, socket)
		}
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			return "wayland", nil
		}
	}
	if display == "" {
		return "", errors.New("no DISPLAY or WAYLAND_DISPLAY in the daemon environment")
	}
	if err := probeX(display, xauthority); err != nil {
		return "", fmt.Errorf("X display %s is not reachable: %w", display, err)
	}
	return "x11", nil
}

// xserver is a private Xvfb display serving one browser. It only accepts
// clients presenting cookie (MIT-MAGIC-COOKIE-1), read from authFile.
type xserver struct {
	cmd      *exec.Cmd
	display  string
	cookie   []byte
	authFile string
}

func (x *xserver) displayName() string {
	if x == nil {
		return ""
	}
	return x.display
}

// Display reports the private X display a running browser renders on, with
// the cookie that authorizes connecting to it. ok is false for a browser that
// is not running or runs headless or as a native desktop window.
func (d *LocalDriver) Display(id string) (display string, cookie []byte, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.handles[id]
	if h == nil || h.x == nil {
		return "", nil, false
	}
	return h.x.display, h.x.cookie, true
}

// stop kills the server and removes its authority file. Safe on nil.
func (x *xserver) stop() {
	if x == nil {
		return
	}
	_ = x.cmd.Process.Kill()
	_ = os.Remove(x.authFile)
}

// xauthEntry encodes one Xauthority record. FamilyWild with an empty address
// and display number matches any connection, so the file needs no knowledge
// of the display number Xvfb picks.
func xauthEntry(cookie []byte) []byte {
	const familyWild = 0xffff
	field := func(b []byte, v []byte) []byte {
		b = append(b, byte(len(v)>>8), byte(len(v)))
		return append(b, v...)
	}
	b := []byte{familyWild >> 8, familyWild & 0xff}
	b = field(b, nil)
	b = field(b, nil)
	b = field(b, []byte("MIT-MAGIC-COOKIE-1"))
	return field(b, cookie)
}

// writeXauth creates a private authority file holding a fresh cookie. It lives
// outside the browser profile so a saved profile never carries it.
func writeXauth() (path string, cookie []byte, err error) {
	cookie = make([]byte, 16)
	if _, err = rand.Read(cookie); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp("", "tandem-xauth-*")
	if err != nil {
		return "", nil, err
	}
	_, err = f.Write(xauthEntry(cookie))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), cookie, nil
}

// xvfbStartAttempts bounds startXvfb's launches. Xvfb has been seen to report a
// display over -displayfd and then not serve it (CI, under parallel tests);
// a fresh server picks another free display.
const xvfbStartAttempts = 3

// startXvfb launches a private virtual X server so Chrome can run headful
// (headless mode is the single biggest bot-detection signal) without opening
// windows on the user's desktop. Other local users cannot connect: the
// server requires the cookie written to the returned authority file. It
// returns only a server that answered a connection with that cookie.
func startXvfb(ctx context.Context) (*xserver, error) {
	exe, err := exec.LookPath("Xvfb")
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		x, stderr, err := launchXvfb(ctx, exe)
		if err == nil {
			d, derr := dialXDisplay(x.display, x.cookie)
			if derr == nil {
				d.Close()
				return x, nil
			}
			x.stop()
			err = fmt.Errorf("Xvfb reported display %s but does not serve it: %w", x.display, derr)
		}
		slog.Warn("browser Xvfb start failed", "attempt", attempt, "error", err, "stderr", stderr.String())
		if attempt == xvfbStartAttempts || ctx.Err() != nil {
			return nil, err
		}
	}
}

// lastLine returns the last non-empty line of s.
func lastLine(s string) string {
	s = strings.TrimRight(s, "\n")
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// tailBuffer keeps the last bytes written to it; safe for concurrent use.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailBufferMax = 4096

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - tailBufferMax; over > 0 {
		b.buf = b.buf[over:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// launchXvfb starts one Xvfb and waits for the display it reports. stderr
// collects the server's output for diagnosing a failed start.
func launchXvfb(ctx context.Context, exe string) (x *xserver, stderr *tailBuffer, err error) {
	stderr = &tailBuffer{}
	authFile, cookie, err := writeXauth()
	if err != nil {
		return nil, stderr, fmt.Errorf("write X authority: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = os.Remove(authFile)
		return nil, stderr, err
	}
	defer r.Close()
	// -noreset: by default Xvfb resets when its last client disconnects,
	// briefly refusing connections; a rejected or closing display viewer
	// must not bounce the display under the browser that relaunches onto it.
	cmd := exec.Command(exe, "-displayfd", "3", "-auth", authFile, "-noreset", "-screen", "0", xvfbScreen, "-nolisten", "tcp", "+extension", "RANDR", "+extension", "XTEST")
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		_ = os.Remove(authFile)
		return nil, stderr, fmt.Errorf("launch Xvfb: %w", err)
	}
	_ = w.Close()
	fail := func(err error) (*xserver, *tailBuffer, error) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.Remove(authFile)
		return nil, stderr, err
	}
	type result struct {
		display string
		err     error
	}
	ch := make(chan result, 1)
	// Xvfb writes the number and its newline in two writes and exits if the
	// second fails, so the pipe must stay open until the newline arrives.
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil {
			line = ""
		}
		ch <- result{strings.TrimSpace(line), err}
	}()
	select {
	case res := <-ch:
		if res.display == "" {
			return fail(fmt.Errorf("Xvfb did not report a display: %v", res.err))
		}
		go func() { _ = cmd.Wait() }()
		return &xserver{cmd: cmd, display: ":" + res.display, cookie: cookie, authFile: authFile}, stderr, nil
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(10 * time.Second):
		return fail(errors.New("Xvfb did not report a display within 10s"))
	}
}

type LocalConfig struct {
	UserDataRoot  string
	Executable    string
	LaunchTimeout time.Duration
}

type localHandle struct {
	cmd             *exec.Cmd
	x               *xserver
	cdpURL, profile string
	// exited closes once Chromium has been reaped.
	exited chan struct{}
}
type LocalDriver struct {
	cfg     LocalConfig
	mu      sync.Mutex
	handles map[string]*localHandle
	seeds   map[string]string // sessionID -> snapshot dir to copy in before first launch
	// native marks browsers to open as real windows on the user's desktop
	// instead of a private Xvfb display. It survives relaunches.
	native map[string]bool
	// environ is the process environment; tests replace it.
	environ func() []string
	// probeX checks that an X display accepts connections; tests replace it.
	probeX func(display, xauthority string) error

	desktopMu      sync.Mutex
	desktopOzone   string
	desktopErr     error
	desktopChecked time.Time
}

func NewLocalDriver(cfg LocalConfig) *LocalDriver {
	if cfg.LaunchTimeout == 0 {
		cfg.LaunchTimeout = 20 * time.Second
	}
	return &LocalDriver{cfg: cfg, handles: make(map[string]*localHandle), seeds: make(map[string]string), native: make(map[string]bool), environ: os.Environ, probeX: probeX11}
}

// ProfileDir is the on-disk user-data-dir Chromium uses for an agent, whether or
// not it is currently provisioned. It is the source for snapshot capture.
func (d *LocalDriver) ProfileDir(id string) string {
	return filepath.Join(d.cfg.UserDataRoot, id)
}

// SeedProfile records a snapshot directory to copy into an agent's user-data-dir
// the first time its browser is provisioned. A later call before provisioning
// overrides an earlier one; passing "" clears the seed.
func (d *LocalDriver) SeedProfile(id, srcDir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if srcDir == "" {
		delete(d.seeds, id)
		return
	}
	d.seeds[id] = srcDir
}
func (*LocalDriver) Kind() string { return "local" }
func (d *LocalDriver) IsProvisioned(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handles[id] != nil
}
func (d *LocalDriver) PID(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if h := d.handles[id]; h != nil && h.cmd.Process != nil {
		return h.cmd.Process.Pid
	}
	return 0
}

func (d *LocalDriver) Provision(ctx context.Context, id string) (ProvisionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if h := d.handles[id]; h != nil {
		return ProvisionResult{CDPURL: h.cdpURL}, nil
	}
	exe, err := DiscoverChromium(d.cfg.Executable)
	if err != nil {
		return ProvisionResult{}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return ProvisionResult{}, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	profile := filepath.Join(d.cfg.UserDataRoot, id)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return ProvisionResult{}, err
	}
	// Seed from a captured snapshot on first launch (empty profile dir only, so a
	// re-provision after a crash never clobbers accumulated state).
	if seed := d.seeds[id]; seed != "" {
		if entries, _ := os.ReadDir(profile); len(entries) == 0 {
			if err := copyTree(seed, profile); err != nil {
				return ProvisionResult{}, fmt.Errorf("seed browser snapshot: %w", err)
			}
		}
	}
	var (
		x        *xserver
		headless bool
		args     []string
		env      []string
	)
	ozone := ""
	if d.native[id] {
		var derr error
		if ozone, derr = d.desktop(true); ozone == "" {
			slog.Warn("browser: native window requested but this host has no desktop session; using the mirrored browser", "session_id", id, "reason", derr)
		}
	}
	if ozone != "" {
		args, env = nativeLaunchArgs(port, profile, ozone), d.environ()
	} else {
		var xerr error
		x, xerr = startXvfb(ctx)
		headless = xerr != nil
		var ua string
		if headless {
			ua = headfulUserAgent(exe)
			slog.Warn("browser: Xvfb unavailable, falling back to headless chromium", "session_id", id, "error", xerr)
		}
		args = localLaunchArgs(port, profile, headless, ua)
		if x != nil {
			env = xvfbEnv(d.environ(), x.display, x.authFile)
		}
	}
	killXvfb := x.stop
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	stderr := &tailBuffer{}
	cmd.Stderr = stderr
	// Chrome's helpers (crashpad) inherit the stderr pipe and may outlive it;
	// do not let them hold up Wait.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		killXvfb()
		return ProvisionResult{}, fmt.Errorf("launch chromium: %w", err)
	}
	slog.Info("browser: launched local chromium", "session_id", id, "pid", cmd.Process.Pid, "executable", exe, "headless", headless, "display", x.displayName(), "native_window", ozone, "cdp_port", port)
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		err := cmd.Wait()
		close(exited)
		// The X server exists only for this browser; reap it with Chrome.
		killXvfb()
		done <- err
	}()
	cdp := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.NewTimer(d.cfg.LaunchTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			_ = os.RemoveAll(profile)
			tail := stderr.String()
			slog.Warn("browser: chromium exited during launch", "session_id", id, "pid", cmd.Process.Pid, "native_window", ozone, "error", err, "stderr", tail)
			if tail != "" {
				return ProvisionResult{}, fmt.Errorf("chromium exited during launch: %w: %s", err, lastLine(tail))
			}
			return ProvisionResult{}, fmt.Errorf("chromium exited during launch: %w", err)
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_ = os.RemoveAll(profile)
			return ProvisionResult{}, ctx.Err()
		case <-deadline.C:
			_ = cmd.Process.Kill()
			_ = os.RemoveAll(profile)
			return ProvisionResult{}, fmt.Errorf("chromium CDP did not start for agent %s", id)
		case <-tick.C:
			r, err := http.Get(cdp + "/json/version")
			if err == nil {
				_ = r.Body.Close()
				if r.StatusCode >= 200 && r.StatusCode < 300 {
					d.handles[id] = &localHandle{cmd: cmd, x: x, cdpURL: cdp, profile: profile, exited: exited}
					return ProvisionResult{CDPURL: cdp}, nil
				}
			}
		}
	}
}

func (d *LocalDriver) Teardown(_ context.Context, id string) error {
	d.mu.Lock()
	h := d.handles[id]
	delete(d.handles, id)
	d.mu.Unlock()
	if h != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	if h != nil {
		h.x.stop()
	}
	if h != nil && h.exited != nil {
		select {
		case <-h.exited:
		case <-time.After(5 * time.Second):
			slog.Warn("browser: chromium did not exit after kill", "session_id", id)
		}
	}
	// Remove the known profile path even when there is no live handle. An
	// explicit fresh restart after a daemon/process crash must not silently
	// inherit the previous Chromium user-data directory. Chromium's helper
	// processes can still be flushing files briefly after the browser exits,
	// so retry a removal that races with them.
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.RemoveAll(d.ProfileDir(id)); err == nil {
			if _, statErr := os.Stat(d.ProfileDir(id)); os.IsNotExist(statErr) {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		slog.Warn("browser: remove profile failed", "session_id", id, "error", err)
	}
	return err
}

// SessionStore persists externalized (Steel) browser sessions so they can be
// re-attached after a daemon restart. It is satisfied structurally by
// *store.Store, so the browser package does not import store.
type SessionStore interface {
	SaveBrowserSession(sessionID, driverSessionID, profileID, cdpURL string) error
	DeleteBrowserSession(sessionID string) error
}

type SteelConfig struct {
	BaseURL, APIKey string
	SessionOptions  map[string]any
	Client          *http.Client
	// Store, when set, durably records each provisioned session so a restart can
	// re-attach to it rather than orphaning it on the Steel server.
	Store SessionStore
}
type steelSession struct{ id, cdpURL string }
type SteelDriver struct {
	cfg      SteelConfig
	mu       sync.Mutex
	sessions map[string]steelSession
	profiles map[string]string
}

func NewSteelDriver(cfg SteelConfig) (*SteelDriver, error) {
	if _, err := url.ParseRequestURI(cfg.BaseURL); err != nil || cfg.BaseURL == "" {
		return nil, errors.New("steel base URL is required")
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 20 * time.Second}
	}
	return &SteelDriver{cfg: cfg, sessions: make(map[string]steelSession), profiles: make(map[string]string)}, nil
}
func (*SteelDriver) Kind() string   { return "steel" }
func (*SteelDriver) PID(string) int { return 0 }
func (d *SteelDriver) IsProvisioned(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.sessions[id]
	return ok
}
func (d *SteelDriver) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(b))
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(d.cfg.BaseURL, "/")+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	if d.cfg.APIKey != "" {
		req.Header.Set("steel-api-key", d.cfg.APIKey)
	}
	return d.cfg.Client.Do(req)
}
func (d *SteelDriver) Provision(ctx context.Context, id string) (ProvisionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.sessions[id]; ok {
		return ProvisionResult{CDPURL: s.cdpURL}, nil
	}
	opts := map[string]any{"dimensions": map[string]any{"width": 1280, "height": 800}, "persistProfile": true}
	for k, v := range d.cfg.SessionOptions {
		opts[k] = v
	}
	if p := d.profiles[id]; p != "" {
		opts["profileId"] = p
	}
	r, err := d.request(ctx, http.MethodPost, "/v1/sessions", opts)
	if err != nil {
		return ProvisionResult{}, err
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return ProvisionResult{}, fmt.Errorf("steel create session: %s", r.Status)
	}
	var out struct{ ID, WebsocketURL, CDPURL, ProfileID string }
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
		return ProvisionResult{}, err
	}
	if out.ID == "" {
		return ProvisionResult{}, errors.New("steel create session: missing id")
	}
	raw := out.CDPURL
	if raw == "" {
		raw = out.WebsocketURL
	}
	if raw == "" {
		raw = strings.TrimRight(d.cfg.BaseURL, "/") + "/v1/sessions/" + url.PathEscape(out.ID)
	}
	raw = normalizeSteelURL(raw, d.cfg.BaseURL)
	d.sessions[id] = steelSession{id: out.ID, cdpURL: raw}
	if out.ProfileID != "" {
		d.profiles[id] = out.ProfileID
	}
	if d.cfg.Store != nil {
		_ = d.cfg.Store.SaveBrowserSession(id, out.ID, out.ProfileID, raw)
	}
	return ProvisionResult{CDPURL: raw}, nil
}

// Adopt seeds an agent's session/profile handles from persisted state so the
// next Provision re-attaches to the existing Steel session (preserving its
// pages) instead of creating a fresh one.
func (d *SteelDriver) Adopt(sessionID, driverSessionID, profileID, cdpURL string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions[sessionID] = steelSession{id: driverSessionID, cdpURL: cdpURL}
	if profileID != "" {
		d.profiles[sessionID] = profileID
	}
}

// ProfileID returns the Steel-side persisted profile id for an agent, if any.
// It is the reference recorded when capturing a snapshot on the Steel driver.
func (d *SteelDriver) ProfileID(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.profiles[id]
}

// SeedProfile makes the agent's next session start from an existing Steel
// profile id (the snapshot ref), rather than a fresh profile.
func (d *SteelDriver) SeedProfile(id, profileID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if profileID == "" {
		delete(d.profiles, id)
		return
	}
	d.profiles[id] = profileID
}

func normalizeSteelURL(raw, base string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	b, err := url.Parse(base)
	if err != nil {
		return raw
	}
	switch u.Hostname() {
	case "0.0.0.0", "::", "127.0.0.1", "localhost":
		host := b.Hostname()
		if p := u.Port(); p != "" {
			host = net.JoinHostPort(host, p)
		}
		u.Host = host
	}
	return u.String()
}
func (d *SteelDriver) Teardown(ctx context.Context, id string) error {
	d.mu.Lock()
	s, ok := d.sessions[id]
	delete(d.sessions, id)
	d.mu.Unlock()
	// The session is ending for good (agent closed, or re-attach found it gone),
	// so drop the persisted handle whether or not we still hold it in memory.
	if d.cfg.Store != nil {
		_ = d.cfg.Store.DeleteBrowserSession(id)
	}
	if !ok {
		return nil
	}
	r, err := d.request(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(s.id)+"/release", nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return fmt.Errorf("steel release session: %s", r.Status)
	}
	return nil
}
