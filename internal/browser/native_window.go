package browser

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jezek/xgb"
)

// Window modes of a browser instance. Mirrored browsers run on a private
// display and are shown to the human through the CDP screencast; native ones
// open as a real window on the desktop of the machine running the daemon.
//
//ts:name BrowserWindowMode
const (
	WindowMirrored = "mirrored"
	WindowNative   = "native"
)

// ValidWindowMode reports whether mode names a window mode ("" means mirrored).
func ValidWindowMode(mode string) bool {
	return mode == "" || mode == WindowMirrored || mode == WindowNative
}

// windowDriver is implemented by drivers that can show a browser as a native
// desktop window and move a running browser between modes.
type windowDriver interface {
	NativeWindowAvailable() bool
	SetWindowMode(id string, native bool)
	WindowMode(id string) bool
	// Suspend stops a running browser while keeping its profile, returning the
	// URLs of its open pages so they can be reopened after relaunch.
	Suspend(ctx context.Context, id string) ([]string, error)
	// RestorePages reopens urls in a freshly launched browser.
	RestorePages(ctx context.Context, id string, urls []string) error
}

// NativeWindowAvailable reports whether this host has a desktop session a
// native browser window can open on.
func (d *LocalDriver) NativeWindowAvailable() bool {
	ozone, _ := d.desktop(false)
	return ozone != ""
}

// desktopCacheTTL bounds how often browser state queries probe the X server.
const desktopCacheTTL = 10 * time.Second

// desktop reports how a native window reaches the desktop (see desktopOzone).
// State queries reuse a recent answer; a launch passes fresh to probe again,
// since the desktop session may have ended (logout) since the last check.
func (d *LocalDriver) desktop(fresh bool) (string, error) {
	d.desktopMu.Lock()
	defer d.desktopMu.Unlock()
	if !fresh && !d.desktopChecked.IsZero() && time.Since(d.desktopChecked) < desktopCacheTTL {
		return d.desktopOzone, d.desktopErr
	}
	ozone, err := desktopOzone(d.environ(), d.probeX)
	if ozone != d.desktopOzone || (err == nil) != (d.desktopErr == nil) || d.desktopChecked.IsZero() {
		slog.Info("browser: desktop session for native windows", "native_window", ozone, "reason", err)
	}
	d.desktopOzone, d.desktopErr, d.desktopChecked = ozone, err, time.Now()
	return ozone, err
}

// probeX11 completes an X connection handshake with display, authorized by
// its cookie from the xauthority file, the way Chrome will connect. A DISPLAY
// left over from a desktop session that has since logged out names a socket
// that is gone or belongs to the login screen, which rejects the cookie.
// Displays on other hosts (TCP) are trusted without probing.
func probeX11(display, xauthority string) error {
	host, rest, ok := strings.Cut(display, ":")
	if !ok || (host != "" && host != "unix") {
		return nil
	}
	number, _, _ := strings.Cut(rest, ".")
	if number == "" {
		return fmt.Errorf("invalid X display %q", display)
	}
	path := "/tmp/.X11-unix/X" + number
	netConn, err := net.DialTimeout("unix", "@"+path, time.Second)
	if err != nil {
		if netConn, err = net.DialTimeout("unix", path, time.Second); err != nil {
			return err
		}
	}
	_ = netConn.SetDeadline(time.Now().Add(2 * time.Second))
	// Without a cookie, xgb tries its own lookup and then no authorization,
	// which a server allowing this user by host access (xhost) accepts.
	cookie, cerr := xauthCookie(xauthority, number)
	conn, err := xgb.NewConnNetWithCookieHex(netConn, hex.EncodeToString(cookie))
	if err != nil && cerr != nil {
		err = fmt.Errorf("%w (%v)", err, cerr)
	}
	if err != nil {
		_ = netConn.Close()
		return err
	}
	conn.Close()
	return nil
}

// xauthCookie reads the MIT-MAGIC-COOKIE-1 for the local display number from
// an Xauthority file ($HOME/.Xauthority when xauthority is empty).
func xauthCookie(xauthority, number string) ([]byte, error) {
	if xauthority == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		xauthority = filepath.Join(home, ".Xauthority")
	}
	data, err := os.ReadFile(xauthority)
	if err != nil {
		return nil, fmt.Errorf("read X authority: %w", err)
	}
	hostname, _ := os.Hostname()
	const familyLocal, familyWild = 256, 65535
	field := func() ([]byte, bool) {
		if len(data) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(data))
		if len(data) < 2+n {
			return nil, false
		}
		f := data[2 : 2+n]
		data = data[2+n:]
		return f, true
	}
	for len(data) >= 2 {
		family := binary.BigEndian.Uint16(data)
		data = data[2:]
		addr, ok1 := field()
		disp, ok2 := field()
		name, ok3 := field()
		cookie, ok4 := field()
		if !ok1 || !ok2 || !ok3 || !ok4 {
			break
		}
		hostMatch := family == familyWild || (family == familyLocal && string(addr) == hostname)
		if hostMatch && (len(disp) == 0 || string(disp) == number) && string(name) == "MIT-MAGIC-COOKIE-1" && len(cookie) == 16 {
			return cookie, nil
		}
	}
	return nil, fmt.Errorf("no MIT-MAGIC-COOKIE-1 for display :%s in %s", number, xauthority)
}

// SetWindowMode chooses how the browser opens at its next launch.
func (d *LocalDriver) SetWindowMode(id string, native bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if native {
		d.native[id] = true
	} else {
		delete(d.native, id)
	}
}

func (d *LocalDriver) WindowMode(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.native[id]
}

type cdpTarget struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

func listCDPTargets(ctx context.Context, cdpURL string) ([]cdpTarget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdpURL+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list CDP targets: %s", resp.Status)
	}
	var targets []cdpTarget
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return nil, err
	}
	return targets, nil
}

func (d *LocalDriver) Suspend(ctx context.Context, id string) ([]string, error) {
	d.mu.Lock()
	h := d.handles[id]
	delete(d.handles, id)
	d.mu.Unlock()
	if h == nil {
		return nil, nil
	}
	var urls []string
	listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	targets, err := listCDPTargets(listCtx, h.cdpURL)
	cancel()
	if err != nil {
		slog.Warn("browser: could not list pages before relaunch; they will not be reopened", "session_id", id, "error", err)
	}
	for _, target := range targets {
		if target.Type == "page" && target.URL != "" && target.URL != "about:blank" && !strings.HasPrefix(target.URL, "devtools://") {
			urls = append(urls, target.URL)
		}
	}
	// SIGTERM lets Chromium flush cookies and storage to the profile it is
	// about to be relaunched from.
	if h.cmd.Process != nil {
		_ = h.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-h.exited:
	case <-time.After(5 * time.Second):
		slog.Warn("browser: chromium ignored SIGTERM during relaunch; killing it", "session_id", id)
		_ = h.cmd.Process.Kill()
		<-h.exited
	}
	h.x.stop()
	slog.Info("browser: suspended local chromium for relaunch", "session_id", id, "pages", len(urls))
	return urls, nil
}

func (d *LocalDriver) RestorePages(ctx context.Context, id string, urls []string) error {
	if len(urls) == 0 {
		return nil
	}
	d.mu.Lock()
	h := d.handles[id]
	d.mu.Unlock()
	if h == nil {
		return errors.New("browser is not running")
	}
	initial, err := listCDPTargets(ctx, h.cdpURL)
	if err != nil {
		return err
	}
	opened := 0
	for _, pageURL := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, h.cdpURL+"/json/new?"+url.QueryEscape(pageURL), nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			opened++
		}
	}
	if opened == 0 {
		return fmt.Errorf("reopen pages: none of %d opened", len(urls))
	}
	// Drop the launch's own about:blank tab now that the real pages are back.
	for _, target := range initial {
		if target.Type == "page" && target.URL == "about:blank" {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.cdpURL+"/json/close/"+target.ID, nil)
			if err == nil {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}
		}
	}
	return nil
}
