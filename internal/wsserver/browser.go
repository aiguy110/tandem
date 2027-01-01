package wsserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
)

var browserCommands = commands{
	"browser_view":        {run: (*connection).browserView, lane: laneSubscriptions},
	"browser_input":       {run: (*connection).browserInput, lane: laneBrowser},
	"browser_control":     {run: (*connection).browserControl, lane: laneBrowser},
	"restart_browser":     {run: (*connection).restartBrowser, lane: laneBrowser},
	"browser_pages":       {run: (*connection).browserPages, lane: laneBrowser},
	"browser_select_page": {run: (*connection).browserPages, lane: laneBrowser},
	"browser_new_page":    {run: (*connection).browserPages, lane: laneBrowser},
	"browser_close_page":  {run: (*connection).browserPages, lane: laneBrowser},
	// Not queued behind input: while a dialog is open, every queued click or
	// key waits out its CDP timeout first.
	"browser_dialog":           {run: (*connection).browserDialog, lane: laneOwn},
	"set_browser_window":       {run: (*connection).setBrowserWindow, lane: laneOwn},
	"set_browser_grant":        {run: (*connection).setBrowserGrant},
	"close_browser_instance":   {run: (*connection).closeBrowserInstance},
	"resolve_browser_instance": {run: (*connection).resolveBrowserInstance},
	"dismiss_takeover":         {run: (*connection).dismissTakeover},
	"capture_snapshot":         {run: (*connection).captureSnapshot},
	"list_snapshots":           {run: (*connection).listSnapshots},
	"delete_snapshot":          {run: (*connection).deleteSnapshot},
}

type browserFields struct {
	SnapshotID string `json:"snapshotId"`
	// Always, on resolve_browser_instance approval, records a standing grant.
	Always bool `json:"always,omitempty"`
	// Window is a browser window mode: "mirrored" or "native".
	Window    string `json:"window,omitempty"`
	BrowserID string `json:"browserId"`
	// Surface selects what browser_view/subscribe stream for the browser:
	// "" for the page screencast, browser.DisplaySurface for the whole display.
	Surface string `json:"surface,omitempty"`
}

//wire:command browser_control
type browserControlCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId,omitempty"`
	Action    string `json:"action" ts:"'grab' | 'release'"`
	anyCommand
}

//wire:command restart_browser
type restartBrowserCommand struct {
	SessionID  string `json:"sessionId"`
	BrowserID  string `json:"browserId,omitempty"`
	SnapshotID string `json:"snapshotId,omitempty"`
	anyCommand
}

// Which browser instance this client watches; independent of the agent's target.
//
//wire:command browser_view
type browserViewCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	Surface   string `json:"surface,omitempty" ts:"'display'"`
	anyCommand
}

//wire:command close_browser_instance
type closeBrowserInstanceCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	anyCommand
}

//wire:command browser_input
type browserInputCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Event     browser.BrowserInputEvent `json:"event"`
	anyCommand
}

//wire:command browser_pages browser_select_page browser_new_page browser_close_page
type browserPagesCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Event     browser.BrowserInputEvent `json:"event,omitzero" ts:"{ targetId: string }"`
	anyCommand
}

// Answers a JavaScript dialog; event.text is the prompt reply.
//
//wire:command browser_dialog
type browserDialogCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Action    string                    `json:"action" ts:"'accept' | 'dismiss'"`
	Event     browser.BrowserInputEvent `json:"event" ts:"{ targetId: string; text?: string }"`
	anyCommand
}

// Moves a browser between Tandem's mirrored view and a native desktop window.
//
//wire:command set_browser_window
type setBrowserWindowCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	Window    string `json:"window" ts:"'mirrored' | 'native'"`
	anyCommand
}

// Adds (enabled) or removes a standing approval; snapshotId "" means fresh.
//
//wire:command set_browser_grant
type setBrowserGrantCommand struct {
	SessionID  string `json:"sessionId"`
	SnapshotID string `json:"snapshotId"`
	Enabled    bool   `json:"enabled"`
	anyCommand
}

//wire:command resolve_browser_instance
type resolveBrowserInstanceCommand struct {
	SessionID  string `json:"sessionId"`
	ID         string `json:"id"`
	Action     string `json:"action" ts:"'approve' | 'deny'"`
	SnapshotID string `json:"snapshotId,omitempty"`
	// Always, on approve, also pre-approves later requests from the same profile.
	Always bool `json:"always,omitempty"`
	anyCommand
}

//wire:command capture_snapshot
type captureSnapshotCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId,omitempty"`
	Name      string `json:"name"`
	anyCommand
}

//wire:command dismiss_takeover
type dismissTakeoverCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	anyCommand
}

// browserIDOf returns the browser instance a command targets, defaulting to
// the session's original browser for clients that predate instances.
func browserIDOf(m clientMessage) string {
	if m.BrowserID == "" {
		return browser.DefaultBrowserID
	}
	return m.BrowserID
}

// browserKey resolves a command's broker key, rejecting instances that do not
// belong to the session.
func (c *connection) browserKey(m clientMessage) (string, bool) {
	browserID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(m.SessionID, browserID) {
		c.commandError(m, fmt.Errorf("no such browser instance: %s", browserID))
		return "", false
	}
	return browser.InstanceKey(m.SessionID, browserID), true
}

// browserSurfaceOf normalizes a requested view surface.
func browserSurfaceOf(m clientMessage) string {
	if m.Surface == browser.DisplaySurface {
		return browser.DisplaySurface
	}
	return ""
}

// addFrameListener streams one browser instance's page screencast, or its
// whole private display for browser.DisplaySurface, to this client.
func (c *connection) addFrameListener(sessionID, browserID, surface string) func() {
	key := browser.InstanceKey(sessionID, browserID)
	send := func(frame browser.ScreencastFrame) {
		c.sendFrame(browserFrameMessage{sessionRef: sessionRef{sessionID}, BrowserID: browserID, Surface: surface, DataB64: frame.DataB64, Meta: frame.Meta})
	}
	if surface == browser.DisplaySurface {
		return c.server.opts.Browser.AddDisplayListener(key, send)
	}
	return c.server.opts.Browser.AddFrameListener(key, send)
}

// browserView switches which of a session's browsers this client watches.
// Viewing is independent of which browser the agent targets.
func (c *connection) browserView(m clientMessage) {
	if c.server.opts.Browser == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	browserID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(m.SessionID, browserID) {
		c.commandError(m, fmt.Errorf("no such browser instance: %s", browserID))
		return
	}
	c.mu.Lock()
	sub := c.subs[m.SessionID]
	c.mu.Unlock()
	if sub == nil {
		c.commandError(m, errors.New("not subscribed to "+m.SessionID))
		return
	}
	surface := browserSurfaceOf(m)
	sub.mu.Lock()
	previous, previousSurface := sub.browserID, sub.browserSurface
	sub.browserID, sub.browserSurface = browserID, surface
	streaming := sub.channels["browser"] && sub.active.Load()
	changed := previous != browserID || previousSurface != surface
	oldFrames := sub.browserFrameOff
	if streaming && changed {
		sub.browserFrameOff = nil
	}
	sub.mu.Unlock()
	if streaming && changed {
		if oldFrames != nil {
			oldFrames()
		}
		frames := c.addFrameListener(m.SessionID, browserID, surface)
		sub.mu.Lock()
		if sub.active.Load() && sub.browserFrameOff == nil {
			sub.browserFrameOff = frames
			frames = nil
		}
		sub.mu.Unlock()
		if frames != nil {
			frames()
		}
	}
	slog.Debug("browser view changed", "connection_id", c.id, "session_id", m.SessionID, "browser_id", browserID, "surface", surface, "previous", previous, "previous_surface", previousSurface)
	c.commandAck(m, m.SessionID)
}

func (c *connection) browserInput(m clientMessage) {
	if c.server.opts.Browser == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	if _, ok := c.requireSession(m); !ok {
		return
	}
	// Preserve input order. In particular, a release must never overtake a
	// press or race a synthetic click on separate goroutines.
	timeout := 2 * time.Second
	if m.Event.Kind == "navigate" || m.Event.Kind == "back" || m.Event.Kind == "forward" || m.Event.Kind == "reload" {
		timeout = 15 * time.Second
	}
	key, ok := c.browserKey(m)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	err := c.server.opts.Browser.DispatchUserInput(ctx, key, m.Event)
	cancel()
	if err != nil {
		c.commandError(m, err)
		return
	}
	if len(m.CorrID) > 0 {
		c.commandAck(m, m.SessionID)
	}
}

func (c *connection) browserControl(m clientMessage) {
	if c.server.opts.Browser == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	if _, ok := c.requireSession(m); !ok {
		return
	}
	key, ok := c.browserKey(m)
	if !ok {
		return
	}
	switch m.Action {
	case "grab":
		c.server.opts.Browser.Grab(key)
	case "release":
		ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
		err := c.server.opts.Browser.ReleaseContext(ctx, key)
		cancel()
		if err != nil {
			c.commandError(m, err)
			return
		}
	default:
		c.commandError(m, errors.New("invalid browser control action"))
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) restartBrowser(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	if err := c.server.opts.Registry.RestartBrowser(ctx, m.SessionID, browserIDOf(m), m.SnapshotID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) browserPages(m clientMessage) {
	if c.server.opts.Browser == nil {
		c.send(browserPagesMessage{reply: replyTo(m), sessionRef: sessionRef{m.SessionID}, Error: "browser subsystem disabled"})
		return
	}
	if _, ok := c.requireSession(m); !ok {
		return
	}
	key, ok := c.browserKey(m)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	var pages browser.BrowserPages
	var shared *browser.SharedBrowser
	var err error
	switch m.T {
	case "browser_new_page":
		err = c.server.opts.Browser.OpenUserPage(ctx, key)
	case "browser_close_page":
		err = c.server.opts.Browser.CloseUserPage(ctx, key, m.Event.TargetID)
	}
	if err == nil {
		shared, err = c.server.opts.Browser.SharedBrowser(ctx, key)
	}
	if err == nil && m.T == "browser_select_page" {
		err = shared.SelectPage(ctx, m.Event.TargetID)
	}
	if err == nil {
		pages, err = shared.Pages(ctx)
	}
	out := browserPagesMessage{reply: replyTo(m), sessionRef: sessionRef{m.SessionID}, BrowserID: browserIDOf(m), Data: &pages}
	if err != nil {
		slog.Warn("browser viewer command failed", "session_id", m.SessionID, "browser_id", browserIDOf(m), "command", m.T, "error", err)
		out.Error = err.Error()
	}
	c.send(out)
}

func (c *connection) browserDialog(m clientMessage) {
	// A JavaScript dialog blocks the agent and the human alike, so either
	// may answer it without holding control.
	if c.server.opts.Browser == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	if _, ok := c.requireSession(m); !ok {
		return
	}
	key, ok := c.browserKey(m)
	if !ok {
		return
	}
	if m.Action != "accept" && m.Action != "dismiss" {
		c.commandError(m, errors.New("action must be accept or dismiss"))
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	dialog, err := c.server.opts.Browser.HandleDialog(ctx, key, m.Event.TargetID, m.Action == "accept", m.Event.Text)
	if err != nil {
		slog.Warn("browser dialog answer from viewer failed", "session_id", m.SessionID, "browser_id", browserIDOf(m), "target_id", m.Event.TargetID, "error", err)
		c.commandError(m, err)
		return
	}
	slog.Info("browser dialog answered from viewer", "session_id", m.SessionID, "browser_id", browserIDOf(m), "target_id", dialog.TargetID, "type", dialog.Type, "action", m.Action)
	c.commandAck(m, m.SessionID)
}

func (c *connection) setBrowserWindow(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	// A running browser relaunches on its profile and reopens its pages.
	ctx, cancel := context.WithTimeout(c.ctx, 45*time.Second)
	defer cancel()
	if err := c.server.opts.Registry.SetBrowserWindow(ctx, m.SessionID, browserIDOf(m), m.Window); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) setBrowserGrant(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if err := c.server.opts.Registry.SetBrowserGrant(m.SessionID, m.SnapshotID, m.Enabled); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) closeBrowserInstance(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()
	if err := c.server.opts.Registry.CloseInstance(ctx, m.SessionID, m.BrowserID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) resolveBrowserInstance(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if c.server.opts.ResolveBrowserInstance == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	if m.Action != "approve" && m.Action != "deny" {
		c.commandError(m, errors.New("action must be approve or deny"))
		return
	}
	// Approval launches Chromium before acknowledging, which can take a
	// while on a cold profile copy.
	ctx, cancel := context.WithTimeout(c.ctx, 45*time.Second)
	defer cancel()
	if err := c.server.opts.ResolveBrowserInstance(ctx, m.SessionID, m.ID, m.Action == "approve", m.SnapshotID, m.Always); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) dismissTakeover(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if c.server.opts.DismissTakeover == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	if err := c.server.opts.DismissTakeover(m.SessionID, m.ReqID); err != nil {
		slog.Warn("dismiss takeover failed", "session_id", m.SessionID, "reqId", m.ReqID, "err", err)
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) captureSnapshot(m clientMessage) {
	snap, err := c.server.opts.Registry.CaptureSnapshot(context.Background(), m.SessionID, browserIDOf(m), m.Name)
	if err != nil {
		c.send(browserSnapshotsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	snaps, _ := c.server.opts.Registry.ListSnapshots()
	c.send(browserSnapshotsMessage{reply: replyTo(m), Captured: &snap, Snapshots: snaps})
}

func (c *connection) listSnapshots(m clientMessage) {
	snaps, err := c.server.opts.Registry.ListSnapshots()
	if err != nil {
		c.send(browserSnapshotsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(browserSnapshotsMessage{reply: replyTo(m), Snapshots: snaps})
}

func (c *connection) deleteSnapshot(m clientMessage) {
	if err := c.server.opts.Registry.DeleteSnapshot(m.ID); err != nil {
		c.send(browserSnapshotsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	snaps, _ := c.server.opts.Registry.ListSnapshots()
	c.send(browserSnapshotsMessage{reply: replyTo(m), Snapshots: snaps})
}
