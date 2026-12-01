package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Window modes of a browser instance. Mirrored browsers run on a private
// display and are shown to the human through the CDP screencast; native ones
// open as a real window on the desktop of the machine running the daemon.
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
func (d *LocalDriver) NativeWindowAvailable() bool { return desktopOzone(d.environ()) != "" }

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
	if h.xvfb != nil {
		_ = h.xvfb.Process.Kill()
	}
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
