package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type ControlOwner string

const (
	ControlAgent ControlOwner = "agent"
	ControlUser  ControlOwner = "user"
)

type BrokerConfig struct {
	Host                          string
	MaxPayloadBytes, MaxHeldBytes int64
	HTTPClient                    *http.Client
	// OnRelease receives the broker key (see InstanceKey) whose control was
	// handed back to the agent.
	OnRelease func(key string)
	OnGrab    func(key string)
	OnState   func(key string, state BrowserState)
	// Authorize, when set, gates provisioning of a broker key. It is the
	// enforcement point that keeps an unapproved browser instance from ever
	// launching, whichever path (agent CDP proxy or human view) asks first.
	Authorize func(key string) error
	// WindowMode, when set, reports whether a browser should open as a native
	// desktop window. It is consulted before every launch so a persisted
	// choice survives daemon restarts and relaunches.
	WindowMode func(key string) bool
	// WatchDialogs keeps a dialog watcher on every provisioned browser so
	// JavaScript dialogs appear in BrowserState and can be answered through
	// HandleDialog (see dialogs.go).
	WatchDialogs bool
}
type heldFrame struct {
	kind int
	data []byte
}
type proxyLink struct {
	agent, upstream *websocket.Conn
	writeMu         transportMutex
	agentWriteMu    transportMutex
	held            []heldFrame
	heldBytes       int64
	closed          chan struct{}
}
type agentBrowser struct {
	mu                sync.Mutex
	provisioned       bool
	provisioning      chan struct{}
	provisionErr      error
	cdpURL, browserWS string
	wsRoutes          map[string]string
	owner             ControlOwner
	ownerEpoch        uint64
	releaseMu         transportMutex
	links             map[*proxyLink]struct{}
	shared            *SharedBrowser
	dialogs           *dialogWatcher
	nextListener      uint64
	stateListeners    map[uint64]*browserStateListener
	frameListeners    map[uint64]func(ScreencastFrame)
	// waitingUntil is when the latest report of an agent tool call blocked
	// behind the human's control lapses (see NoteAgentWaiting).
	waitingUntil  time.Time
	waitingTimer  *time.Timer
	waitDismissed bool
	// native mirrors the driver's window mode for state reports.
	native, nativeAvailable bool
	// displayAvailable is set while the running browser renders on a private
	// X display the whole-screen view can show.
	displayAvailable bool
	// displayListeners receive whole-display frames; displayStop ends the
	// capture loop serving them. xdisplay is the connection shared by capture
	// and input, redialed when the browser relaunches on a new display.
	displayListeners map[uint64]func(ScreencastFrame)
	displayStop      chan struct{}
	xdisplay         *xDisplay
}

// agentWaitingTTL is how long one report of a blocked agent tool call stays
// visible. tandem mcp-browser re-reports every DialogPollInterval while the
// call is alive, so the flag clears shortly after the call ends or gives up.
const agentWaitingTTL = 3 * time.Second

// browserStateListener serializes the initial state snapshot with later state
// changes. Without this, a release racing subscription setup could deliver the
// new agent-owned state first and then overwrite it with a stale user-owned
// snapshot.
type browserStateListener struct {
	mu       sync.Mutex
	callback func(BrowserState)
}

type BrowserState struct {
	Active       bool         `json:"active"`
	ControlOwner ControlOwner `json:"controlOwner"`
	// Dialogs are JavaScript dialogs currently blocking pages of the browser.
	Dialogs []PendingDialog `json:"dialogs,omitempty"`
	// AgentWaiting reports that an agent browser tool call is stalled because
	// the human holds control — the inverse of a takeover request.
	AgentWaiting  bool `json:"agentWaiting,omitempty"`
	WaitDismissed bool `json:"-"`
	// Window is "native" while the browser shows as a real desktop window on
	// the daemon's host; empty means mirrored through the screencast.
	Window string `json:"window,omitempty"`
	// NativeAvailable reports that this host has a desktop the browser could
	// be moved onto.
	NativeAvailable bool `json:"nativeAvailable,omitempty"`
	// DisplayAvailable reports that the browser's whole private display can
	// be viewed and driven (the "display" surface).
	DisplayAvailable bool `json:"displayAvailable,omitempty"`
}

// stateLocked snapshots a's state. a.mu must be held; the dialog watcher's
// lock nests inside it and never the other way round.
func (a *agentBrowser) stateLocked() BrowserState {
	state := BrowserState{Active: a.provisioned, ControlOwner: a.owner}
	waiting := a.owner == ControlUser && time.Now().Before(a.waitingUntil)
	state.AgentWaiting = waiting && !a.waitDismissed
	state.WaitDismissed = waiting && a.waitDismissed
	if a.native {
		state.Window = WindowNative
	}
	state.NativeAvailable = a.nativeAvailable
	state.DisplayAvailable = a.provisioned && a.displayAvailable
	if a.dialogs != nil {
		if dialogs := a.dialogs.Dialogs(); len(dialogs) > 0 {
			state.Dialogs = dialogs
		}
	}
	return state
}

// sessionStateListener observes every browser instance of one session. Like
// browserStateListener, its lock orders the initial snapshot before changes.
type sessionStateListener struct {
	mu       sync.Mutex
	callback func(browserID string, state BrowserState)
}

type Broker struct {
	driver   Driver
	cfg      BrokerConfig
	server   *http.Server
	listener net.Listener
	mu       sync.Mutex
	agents   map[string]*agentBrowser
	// sessionListeners is keyed by session ID, then listener ID.
	sessionListeners map[string]map[uint64]*sessionStateListener
	nextListener     uint64
}

func NewBroker(driver Driver, cfg BrokerConfig) *Broker {
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.MaxPayloadBytes == 0 {
		cfg.MaxPayloadBytes = 16 << 20
	}
	if cfg.MaxHeldBytes == 0 {
		cfg.MaxHeldBytes = 64 << 20
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	return &Broker{driver: driver, cfg: cfg, agents: make(map[string]*agentBrowser), sessionListeners: make(map[string]map[uint64]*sessionStateListener)}
}
func (b *Broker) Start() error {
	ln, err := net.Listen("tcp", net.JoinHostPort(b.cfg.Host, "0"))
	if err != nil {
		return err
	}
	b.listener = ln
	b.server = &http.Server{Handler: http.HandlerFunc(b.serveHTTP)}
	go func() { _ = b.server.Serve(ln) }()
	return nil
}
func (b *Broker) EndpointFor(id string) string {
	return b.CDPBase() + url.PathEscape(id)
}

// CDPBase is the prefix of every agent CDP endpoint; appending a path-escaped
// broker key yields that instance's endpoint.
func (b *Broker) CDPBase() string {
	return "http://" + b.listener.Addr().String() + "/cdp/"
}
func (b *Broker) DriverKind() string           { return b.driver.Kind() }
func (b *Broker) IsProvisioned(id string) bool { return b.driver.IsProvisioned(id) }
func (b *Broker) BrowserPID(id string) int     { return b.driver.PID(id) }
func (b *Broker) record(id string) *agentBrowser {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.agents[id]
	if a == nil {
		a = &agentBrowser{owner: ControlAgent, links: make(map[*proxyLink]struct{}), wsRoutes: make(map[string]string), stateListeners: make(map[uint64]*browserStateListener), frameListeners: make(map[uint64]func(ScreencastFrame)), displayListeners: make(map[uint64]func(ScreencastFrame))}
		if wd, ok := b.driver.(windowDriver); ok {
			a.native, a.nativeAvailable = wd.WindowMode(id), wd.NativeWindowAvailable()
		}
		b.agents[id] = a
	}
	return a
}
func (b *Broker) State(id string) BrowserState {
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a == nil {
		state := BrowserState{ControlOwner: ControlAgent}
		if wd, ok := b.driver.(windowDriver); ok {
			state.NativeAvailable = wd.NativeWindowAvailable()
			if wd.WindowMode(id) {
				state.Window = WindowNative
			}
		}
		return state
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateLocked()
}

func (b *Broker) OnState(id string, callback func(BrowserState)) func() {
	a := b.record(id)
	listener := &browserStateListener{callback: callback}
	// Hold the listener lock across registration and initial delivery. Any state
	// notification that observes this listener waits until the snapshot has been
	// delivered, preserving ownership-event order for subscribers.
	listener.mu.Lock()
	a.mu.Lock()
	a.nextListener++
	listenerID := a.nextListener
	a.stateListeners[listenerID] = listener
	state := a.stateLocked()
	a.mu.Unlock()
	callback(state)
	listener.mu.Unlock()
	return func() {
		a.mu.Lock()
		delete(a.stateListeners, listenerID)
		a.mu.Unlock()
	}
}

func (b *Broker) AddFrameListener(id string, callback func(ScreencastFrame)) func() {
	a := b.record(id)
	a.mu.Lock()
	a.nextListener++
	listenerID := a.nextListener
	a.frameListeners[listenerID] = callback
	active := a.provisioned
	a.mu.Unlock()
	if active {
		go b.startCast(id)
	}
	return func() {
		a.mu.Lock()
		delete(a.frameListeners, listenerID)
		remaining := len(a.frameListeners)
		shared := a.shared
		a.mu.Unlock()
		if remaining == 0 && shared != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = shared.StopScreencast(ctx)
		}
	}
}

func (b *Broker) emitState(id string) {
	a := b.record(id)
	a.mu.Lock()
	state := a.stateLocked()
	listeners := make([]*browserStateListener, 0, len(a.stateListeners))
	for _, callback := range a.stateListeners {
		listeners = append(listeners, callback)
	}
	a.mu.Unlock()
	for _, listener := range listeners {
		listener.mu.Lock()
		listener.callback(state)
		listener.mu.Unlock()
	}
	b.emitSessionState(id, state)
}

func (b *Broker) emitSessionState(id string, state BrowserState) {
	if b.cfg.OnState != nil {
		b.cfg.OnState(id, state)
	}
	sessionID, browserID := SplitInstanceKey(id)
	b.mu.Lock()
	listeners := make([]*sessionStateListener, 0, len(b.sessionListeners[sessionID]))
	for _, listener := range b.sessionListeners[sessionID] {
		listeners = append(listeners, listener)
	}
	b.mu.Unlock()
	for _, listener := range listeners {
		listener.mu.Lock()
		listener.callback(browserID, state)
		listener.mu.Unlock()
	}
}

// OnSessionState reports the state of every browser instance belonging to
// sessionID: first a snapshot (always including the default instance), then
// each change, including instances created later.
func (b *Broker) OnSessionState(sessionID string, callback func(browserID string, state BrowserState)) func() {
	listener := &sessionStateListener{callback: callback}
	listener.mu.Lock()
	b.mu.Lock()
	b.nextListener++
	listenerID := b.nextListener
	if b.sessionListeners[sessionID] == nil {
		b.sessionListeners[sessionID] = make(map[uint64]*sessionStateListener)
	}
	b.sessionListeners[sessionID][listenerID] = listener
	records := make(map[string]*agentBrowser)
	for key, a := range b.agents {
		if owner, browserID := SplitInstanceKey(key); owner == sessionID {
			records[browserID] = a
		}
	}
	b.mu.Unlock()
	if records[DefaultBrowserID] == nil {
		callback(DefaultBrowserID, BrowserState{ControlOwner: ControlAgent})
	}
	for browserID, a := range records {
		a.mu.Lock()
		state := a.stateLocked()
		a.mu.Unlock()
		callback(browserID, state)
	}
	listener.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.sessionListeners[sessionID], listenerID)
		if len(b.sessionListeners[sessionID]) == 0 {
			delete(b.sessionListeners, sessionID)
		}
		b.mu.Unlock()
	}
}

func (b *Broker) emitFrame(id string, frame ScreencastFrame) {
	a := b.record(id)
	a.mu.Lock()
	callbacks := make([]func(ScreencastFrame), 0, len(a.frameListeners))
	for _, callback := range a.frameListeners {
		callbacks = append(callbacks, callback)
	}
	a.mu.Unlock()
	for _, callback := range callbacks {
		callback(frame)
	}
}

func (b *Broker) startCast(id string) {
	a := b.record(id)
	a.mu.Lock()
	listeners := len(a.frameListeners)
	a.mu.Unlock()
	if listeners == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return
	}
	a.mu.Lock()
	listeners = len(a.frameListeners)
	a.mu.Unlock()
	if listeners == 0 {
		return
	}
	_ = shared.StartScreencast(ctx, func(frame ScreencastFrame) { b.emitFrame(id, frame) })
}
func (b *Broker) Owner(id string) ControlOwner {
	a := b.record(id)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.owner
}

// NoteAgentWaiting records that an agent tool call on browser id is running
// while the human holds control, so its CDP traffic is being held. Reports
// made while the agent owns the browser are ignored. The flag lapses
// agentWaitingTTL after the last report, or at release.
func (b *Broker) NoteAgentWaiting(id string) {
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a == nil {
		return
	}
	now := time.Now()
	a.mu.Lock()
	if a.owner != ControlUser {
		a.mu.Unlock()
		return
	}
	started := !now.Before(a.waitingUntil)
	if started {
		a.waitDismissed = false
	}
	a.waitingUntil = now.Add(agentWaitingTTL)
	if a.waitingTimer == nil {
		a.waitingTimer = time.AfterFunc(agentWaitingTTL, func() { b.expireAgentWaiting(id, a) })
	}
	a.mu.Unlock()
	if started {
		slog.Info("agent browser tool call blocked by user control", "session_id", id)
		b.emitState(id)
	}
}

func (b *Broker) expireAgentWaiting(id string, a *agentBrowser) {
	a.mu.Lock()
	if remaining := time.Until(a.waitingUntil); remaining > 0 && a.owner == ControlUser {
		a.waitingTimer.Reset(remaining)
		a.mu.Unlock()
		return
	}
	visible := a.owner == ControlUser && !a.waitingUntil.IsZero()
	a.waitingTimer = nil
	a.waitingUntil = time.Time{}
	a.mu.Unlock()
	b.mu.Lock()
	current := b.agents[id] == a
	b.mu.Unlock()
	if visible && current {
		slog.Info("agent browser tool call no longer waiting on user control", "session_id", id)
		b.emitState(id)
	}
}

// KeepControl dismisses the current wait without answering the agent's CDP
// request. Subsequent reports of this same wait stay dismissed until it lapses.
func (b *Broker) KeepControl(id string) {
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a == nil {
		return
	}
	a.mu.Lock()
	changed := a.owner == ControlUser && time.Now().Before(a.waitingUntil) && !a.waitDismissed
	if changed {
		a.waitDismissed = true
	}
	a.mu.Unlock()
	if changed {
		b.emitState(id)
	}
}

func (b *Broker) ActiveConnections(id string) int {
	a := b.record(id)
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.links)
}

func (b *Broker) EnsureProvisioned(ctx context.Context, id string) error {
	a := b.record(id)
	a.mu.Lock()
	if a.provisioned {
		a.mu.Unlock()
		return nil
	}
	if wait := a.provisioning; wait != nil {
		a.mu.Unlock()
		select {
		case <-wait:
			a.mu.Lock()
			err := a.provisionErr
			a.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if b.cfg.Authorize != nil {
		if err := b.cfg.Authorize(id); err != nil {
			a.mu.Unlock()
			slog.Warn("browser provision refused", "browser_key", id, "error", err)
			return err
		}
	}
	wait := make(chan struct{})
	a.provisioning = wait
	a.mu.Unlock()
	if wd, ok := b.driver.(windowDriver); ok && b.cfg.WindowMode != nil {
		native := b.cfg.WindowMode(id)
		wd.SetWindowMode(id, native)
		a.mu.Lock()
		a.native = native
		a.mu.Unlock()
	}
	result, err := b.driver.Provision(ctx, id)
	var ws string
	if err == nil {
		ws, err = b.resolveBrowserWS(ctx, result.CDPURL)
	}
	a.mu.Lock()
	a.provisionErr = err
	if err == nil {
		a.provisioned = true
		a.cdpURL = result.CDPURL
		a.browserWS = ws
		// This client dials the real browser WebSocket, not the gated proxy.
		a.shared = NewSharedBrowser(ws)
		a.shared.ownerID = id
		if dd, ok := b.driver.(displayDriver); ok {
			_, _, a.displayAvailable = dd.Display(id)
		}
		if b.cfg.WatchDialogs {
			a.dialogs = newDialogWatcher(ws, id, func() { b.emitState(id) })
		}
	}
	a.provisioning = nil
	close(wait)
	listenerCount := len(a.frameListeners)
	watcher := a.dialogs
	a.mu.Unlock()
	if err == nil && watcher != nil {
		watcher.start()
	}
	if err != nil {
		_ = b.driver.Teardown(context.Background(), id)
	} else {
		b.emitState(id)
		if listenerCount > 0 {
			go b.startCast(id)
		}
	}
	return err
}

// SharedBrowser returns the daemon-owned direct CDP connection for the human
// browser pane. Provisioning remains lazy until this or the agent proxy is used.
func (b *Broker) SharedBrowser(ctx context.Context, id string) (*SharedBrowser, error) {
	if err := b.EnsureProvisioned(ctx, id); err != nil {
		return nil, err
	}
	a := b.record(id)
	a.mu.Lock()
	shared := a.shared
	a.mu.Unlock()
	if shared == nil {
		return nil, errors.New("shared browser unavailable")
	}
	if err := shared.Connect(ctx); err != nil {
		return nil, err
	}
	return shared, nil
}

// Dialogs returns the JavaScript dialogs open in a browser. It never
// provisions one.
func (b *Broker) Dialogs(id string) []PendingDialog {
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a == nil {
		return nil
	}
	a.mu.Lock()
	watcher := a.dialogs
	a.mu.Unlock()
	if watcher == nil {
		return nil
	}
	return watcher.Dialogs()
}

// HandleDialog answers the dialog on targetID (or the only one when empty).
// Either the human or the agent may answer; it does not require control,
// since a dialog blocks both of them.
func (b *Broker) HandleDialog(ctx context.Context, id, targetID string, accept bool, promptText string) (PendingDialog, error) {
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a == nil {
		return PendingDialog{}, ErrNoDialog
	}
	a.mu.Lock()
	watcher := a.dialogs
	a.mu.Unlock()
	if watcher == nil {
		return PendingDialog{}, ErrNoDialog
	}
	return watcher.Handle(ctx, targetID, accept, promptText)
}

// DevNavigate is the low-level development-only navigation hook. Its caller is
// responsible for enforcing the development-mode gate.
func (b *Broker) DevNavigate(ctx context.Context, id, targetURL string) error {
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return err
	}
	return shared.Navigate(ctx, targetURL)
}

func (b *Broker) DispatchUserInput(ctx context.Context, id string, event BrowserInputEvent) error {
	navigation := event.Kind == "navigate" || event.Kind == "back" || event.Kind == "forward" || event.Kind == "reload"
	if b.Owner(id) != ControlUser {
		if navigation {
			return errors.New("take browser control before navigating")
		}
		return nil
	}
	if event.Surface == DisplaySurface && !navigation {
		a := b.record(id)
		xd, err := b.displayConn(id, a)
		if err != nil {
			return err
		}
		if err := xd.Input(event); err != nil {
			dropDisplayConn(a, xd)
			return err
		}
		return nil
	}
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return err
	}
	err = shared.Dispatch(ctx, event)
	if event.Kind == "navigate" || event.Kind == "back" || event.Kind == "forward" || event.Kind == "reload" {
		slog.Info("browser user navigation", "session_id", id, "action", event.Kind, "error", err)
	}
	return err
}

// OpenUserPage opens a blank tab for the human and shows it in the viewer.
// Like navigation, it requires the human to hold control.
func (b *Broker) OpenUserPage(ctx context.Context, id string) error {
	if b.Owner(id) != ControlUser {
		return errors.New("take browser control before opening a tab")
	}
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return err
	}
	return shared.NewPage(ctx)
}

// CloseUserPage closes a tab only while the human holds browser control.
func (b *Broker) CloseUserPage(ctx context.Context, id, targetID string) error {
	if b.Owner(id) != ControlUser {
		return errors.New("take browser control before closing a tab")
	}
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return err
	}
	return shared.closePage(ctx, targetID)
}

func (b *Broker) resolveBrowserWS(ctx context.Context, cdp string) (string, error) {
	if strings.HasPrefix(cdp, "ws://") || strings.HasPrefix(cdp, "wss://") {
		return cdp, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cdp, "/")+"/json/version", nil)
	r, err := b.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return "", fmt.Errorf("CDP metadata: %s", r.Status)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, b.cfg.MaxPayloadBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(body)) > b.cfg.MaxPayloadBytes {
		return "", errors.New("CDP metadata too large")
	}
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err = json.Unmarshal(body, &v); err != nil {
		return "", err
	}
	if v.WebSocketDebuggerURL == "" {
		return "", errors.New("CDP metadata missing webSocketDebuggerUrl")
	}
	return v.WebSocketDebuggerURL, nil
}

func parseAgentPath(path string) (id, rest string, ok bool) {
	if !strings.HasPrefix(path, "/cdp/") {
		return "", "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/cdp/"), "/", 2)
	v, err := url.PathUnescape(parts[0])
	if err != nil || v == "" {
		return "", "", false
	}
	rest = "/"
	if len(parts) == 2 {
		rest = "/" + parts[1]
	}
	return v, rest, true
}
func (b *Broker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	id, rest, ok := parseAgentPath(r.URL.EscapedPath())
	if !ok {
		http.NotFound(w, r)
		return
	}
	if websocket.IsWebSocketUpgrade(r) {
		if r.URL.RawQuery != "" {
			rest += "?" + r.URL.RawQuery
		}
		b.upgrade(id, rest, w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := b.EnsureProvisioned(r.Context(), id); err != nil {
		http.Error(w, "broker: "+err.Error(), http.StatusBadGateway)
		return
	}
	a := b.record(id)
	a.mu.Lock()
	cdp := a.cdpURL
	browserWS := a.browserWS
	a.mu.Unlock()
	if strings.HasPrefix(cdp, "ws://") || strings.HasPrefix(cdp, "wss://") {
		if rest != "/" && strings.TrimRight(rest, "/") != "/json/version" {
			http.NotFound(w, r)
			return
		}
		b.writeSyntheticVersion(w, id, browserWS)
		return
	}
	path := rest
	if path == "/" {
		path = "/json/version"
	}
	up, err := url.Parse(strings.TrimRight(cdp, "/") + path)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	up.RawQuery = r.URL.RawQuery
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, up.String(), nil)
	resp, err := b.cfg.HTTPClient.Do(req)
	if err != nil {
		http.Error(w, "broker: "+err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, b.cfg.MaxPayloadBytes+1))
	if err != nil || int64(len(body)) > b.cfg.MaxPayloadBytes {
		http.Error(w, "CDP metadata too large", http.StatusBadGateway)
		return
	}
	for k, vals := range resp.Header {
		if strings.EqualFold(k, "content-length") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	body = b.rewriteMetadata(id, body, a)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}
func (b *Broker) proxyWSURL(id string) string {
	return "ws://" + b.listener.Addr().String() + "/cdp/" + url.PathEscape(id) + "/devtools/browser"
}
func (b *Broker) writeSyntheticVersion(w http.ResponseWriter, id, upstream string) {
	a := b.record(id)
	a.mu.Lock()
	a.wsRoutes["/devtools/browser"] = upstream
	a.mu.Unlock()
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": b.proxyWSURL(id)})
}
func (b *Broker) rewriteMetadata(id string, body []byte, a *agentBrowser) []byte {
	var data any
	if json.Unmarshal(body, &data) != nil {
		return body
	}
	changed := false
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, value := range x {
				if k == "webSocketDebuggerUrl" {
					if raw, ok := value.(string); ok {
						u, err := url.Parse(raw)
						if err == nil {
							route := u.EscapedPath()
							if u.RawQuery != "" {
								route += "?" + u.RawQuery
							}
							if route == "" {
								route = "/devtools/browser"
							}
							a.mu.Lock()
							a.wsRoutes[route] = raw
							a.mu.Unlock()
							x[k] = "ws://" + b.listener.Addr().String() + "/cdp/" + url.PathEscape(id) + route
							changed = true
						}
					}
				} else {
					walk(value)
				}
			}
		case []any:
			for _, value := range x {
				walk(value)
			}
		}
	}
	walk(data)
	if !changed {
		return body
	}
	out, err := json.Marshal(data)
	if err != nil {
		return body
	}
	return out
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, EnableCompression: false}

func (b *Broker) upgrade(id, rest string, w http.ResponseWriter, r *http.Request) {
	agent, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	// An upgraded connection outlives the HTTP request. Its lifetime is owned by
	// the two WebSockets and broker teardown, not Request.Context.
	go b.bridge(context.Background(), id, rest, agent)
}
func (b *Broker) bridge(ctx context.Context, id, rest string, agent *websocket.Conn) {
	if err := b.EnsureProvisioned(ctx, id); err != nil {
		_ = agent.Close()
		return
	}
	a := b.record(id)
	a.mu.Lock()
	upURL := a.wsRoutes[rest]
	if upURL == "" {
		upURL = a.browserWS
	}
	a.mu.Unlock()
	up, _, err := websocket.DefaultDialer.DialContext(ctx, upURL, nil)
	if err != nil {
		_ = agent.Close()
		return
	}
	link := &proxyLink{agent: agent, upstream: up, closed: make(chan struct{})}
	agent.SetReadLimit(b.cfg.MaxPayloadBytes)
	up.SetReadLimit(b.cfg.MaxPayloadBytes)
	a.mu.Lock()
	a.links[link] = struct{}{}
	a.mu.Unlock()
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			a.mu.Lock()
			delete(a.links, link)
			a.mu.Unlock()
			close(link.closed)
			_ = agent.Close()
			_ = up.Close()
		})
	}
	go func() {
		defer closeBoth()
		for {
			kind, data, err := up.ReadMessage()
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err = writeTransport(ctx, &link.agentWriteMu, agent, kind, data)
			cancel()
			if err != nil {
				slog.Warn("browser proxy response write failed", "session_id", id, "bytes", len(data), "error", err)
				return
			}
		}
	}()
	defer closeBoth()
	for {
		kind, data, err := agent.ReadMessage()
		if err != nil {
			return
		}
		frame := heldFrame{kind: kind, data: append([]byte(nil), data...)}
		a.mu.Lock()
		if a.owner == ControlUser {
			if link.heldBytes+int64(len(data)) > b.cfg.MaxHeldBytes {
				slog.Warn("browser held command queue full", "session_id", id, "held_bytes", link.heldBytes, "message_bytes", len(data), "limit_bytes", b.cfg.MaxHeldBytes)
				a.mu.Unlock()
				return
			}
			link.held = append(link.held, frame)
			link.heldBytes += int64(len(data))
			slog.Debug("browser agent command held", "session_id", id, "held_frames", len(link.held), "held_bytes", link.heldBytes)
			a.mu.Unlock()
			continue
		}
		a.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = writeTransport(ctx, &link.writeMu, up, kind, data)
		cancel()
		if err != nil {
			slog.Warn("browser proxy command write failed", "session_id", id, "bytes", len(data), "error", err)
			return
		}
	}
}
func (b *Broker) Grab(id string) {
	a := b.record(id)
	a.mu.Lock()
	changed := a.owner != ControlUser
	a.owner = ControlUser
	a.ownerEpoch++
	a.mu.Unlock()
	if b.cfg.OnGrab != nil {
		b.cfg.OnGrab(id)
	}
	if changed {
		b.emitState(id)
	}
}
func (b *Broker) Release(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return b.ReleaseContext(ctx, id)
}

func (b *Broker) ReleaseContext(ctx context.Context, id string) error {
	a := b.record(id)
	if err := a.releaseMu.lock(ctx); err != nil {
		return err
	}
	defer a.releaseMu.unlock()
	started := time.Now()
	a.mu.Lock()
	epoch := a.ownerEpoch
	a.mu.Unlock()
	framesSent, bytesSent := 0, 0
	// New commands remain held while each detached batch drains. No network
	// operation holds the browser state lock, and ownership changes only once
	// every batch is empty. Thus new commands cannot overtake held commands.
	for {
		if err := ctx.Err(); err != nil {
			slog.Warn("browser release timed out", "session_id", id, "frames", framesSent, "bytes", bytesSent, "error", err)
			return err
		}
		a.mu.Lock()
		if a.ownerEpoch != epoch {
			a.mu.Unlock()
			return errors.New("browser release superseded by a new grab")
		}
		batches := make(map[*proxyLink][]heldFrame)
		for l := range a.links {
			if len(l.held) > 0 {
				batches[l] = l.held
				l.held, l.heldBytes = nil, 0
			}
		}
		if len(batches) == 0 {
			a.owner = ControlAgent
			a.waitingUntil = time.Time{}
			a.mu.Unlock()
			break
		}
		a.mu.Unlock()
		for l, frames := range batches {
			for _, f := range frames {
				if err := writeTransport(ctx, &l.writeMu, l.upstream, f.kind, f.data); err != nil {
					// A failed WebSocket write poisons the stream. Closing both ends
					// rejects held RPCs rather than silently losing them.
					for failed := range batches {
						_ = failed.upstream.Close()
						_ = failed.agent.Close()
					}
					slog.Warn("browser release failed", "session_id", id, "frames", framesSent, "bytes", bytesSent, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
					return err
				}
				framesSent++
				bytesSent += len(f.data)
			}
		}
	}
	slog.Info("browser control released", "session_id", id, "frames", framesSent, "bytes", bytesSent, "elapsed_ms", time.Since(started).Milliseconds())
	if b.cfg.OnRelease != nil {
		b.cfg.OnRelease(id)
	}
	b.emitState(id)
	return nil
}

// detach drops the daemon's local hold on an agent's browser — the direct CDP
// connection and any agent proxy links — and removes the in-memory record,
// without ending the underlying browser. For an externalized (Steel) session
// this leaves the session alive on the server so a later Detach-then-restart can
// re-attach to it.
func (b *Broker) detach(id string) {
	b.mu.Lock()
	a := b.agents[id]
	delete(b.agents, id)
	b.mu.Unlock()
	if a == nil {
		return
	}
	a.mu.Lock()
	shared := a.shared
	a.shared = nil
	watcher := a.dialogs
	a.dialogs = nil
	links := make([]*proxyLink, 0, len(a.links))
	for l := range a.links {
		links = append(links, l)
	}
	a.links = make(map[*proxyLink]struct{})
	xd := a.xdisplay
	a.xdisplay = nil
	if a.displayStop != nil {
		close(a.displayStop)
		a.displayStop = nil
	}
	a.mu.Unlock()
	if xd != nil {
		xd.Close()
	}
	if shared != nil {
		_ = shared.Close()
	}
	if watcher != nil {
		watcher.close()
	}
	for _, l := range links {
		_ = l.agent.Close()
		_ = l.upstream.Close()
	}
	b.emitSessionState(id, BrowserState{ControlOwner: ControlAgent})
}

// Detach releases only the daemon-local resources, keeping the underlying
// session alive. Used on daemon shutdown so a redeploy can re-attach.
func (b *Broker) Detach(id string) { b.detach(id) }

// Teardown ends the session for good: detaches locally, then tells the driver to
// destroy (release) the underlying browser. Used when an agent is closed.
func (b *Broker) Teardown(ctx context.Context, id string) error {
	b.detach(id)
	return b.driver.Teardown(ctx, id)
}

// Restart replaces an agent's underlying browser session while keeping the
// broker record (and therefore UI state/frame listeners) intact. ref is an
// optional driver-specific snapshot reference; an empty ref starts fresh.
func (b *Broker) Restart(ctx context.Context, id, kind, ref string) error {
	if err := b.disconnect(id); err != nil {
		return err
	}
	if err := b.driver.Teardown(ctx, id); err != nil {
		return err
	}
	if seeder, ok := b.driver.(snapshotSeeder); ok {
		// Always call SeedProfile, including for fresh state, so a prior spawn
		// seed or Steel profile cannot leak into the replacement browser.
		if kind == "" || kind == b.driver.Kind() {
			seeder.SeedProfile(id, ref)
		} else {
			seeder.SeedProfile(id, "")
		}
	}
	return b.EnsureProvisioned(ctx, id)
}

// NativeWindowAvailable reports whether browsers on this host can open as
// native desktop windows.
func (b *Broker) NativeWindowAvailable() bool {
	wd, ok := b.driver.(windowDriver)
	return ok && wd.NativeWindowAvailable()
}

// SetWindowMode chooses how a browser that is not running yet will open. It
// does not touch a running browser; see SwitchWindow.
func (b *Broker) SetWindowMode(id string, native bool) {
	wd, ok := b.driver.(windowDriver)
	if !ok {
		return
	}
	wd.SetWindowMode(id, native)
	b.mu.Lock()
	a := b.agents[id]
	b.mu.Unlock()
	if a != nil {
		a.mu.Lock()
		a.native = native
		a.mu.Unlock()
	}
}

// SwitchWindow moves a browser between a mirrored and a native desktop
// window. A running browser is relaunched on its own profile, so logins and
// site data carry over, and its open pages are reopened.
func (b *Broker) SwitchWindow(ctx context.Context, id string, native bool) error {
	wd, ok := b.driver.(windowDriver)
	if !ok {
		return fmt.Errorf("the %s browser driver cannot open native windows", b.driver.Kind())
	}
	if native && !wd.NativeWindowAvailable() {
		return errors.New("this host has no desktop session to open a native browser window on")
	}
	if wd.WindowMode(id) == native {
		return nil
	}
	a := b.record(id)
	a.mu.Lock()
	running := a.provisioned
	a.mu.Unlock()
	if !running {
		b.SetWindowMode(id, native)
		b.emitState(id)
		slog.Info("browser window mode set", "browser_key", id, "native", native, "running", false)
		return nil
	}
	if err := b.disconnect(id); err != nil {
		return err
	}
	urls, err := wd.Suspend(ctx, id)
	if err != nil {
		return err
	}
	b.SetWindowMode(id, native)
	if err := b.EnsureProvisioned(ctx, id); err != nil {
		return err
	}
	if err := wd.RestorePages(ctx, id, urls); err != nil {
		slog.Warn("browser pages not fully reopened after window switch", "browser_key", id, "pages", len(urls), "error", err)
	}
	b.emitState(id)
	slog.Info("browser window mode switched", "browser_key", id, "native", native, "pages", len(urls))
	return nil
}

// disconnect drops every client of a running browser and marks it
// unprovisioned, ready for the driver to stop it.
func (b *Broker) disconnect(id string) error {
	a := b.record(id)
	a.mu.Lock()
	if a.provisioning != nil {
		a.mu.Unlock()
		return errors.New("browser is still starting")
	}
	shared := a.shared
	a.shared = nil
	watcher := a.dialogs
	a.dialogs = nil
	links := make([]*proxyLink, 0, len(a.links))
	for link := range a.links {
		links = append(links, link)
	}
	a.links = make(map[*proxyLink]struct{})
	a.wsRoutes = make(map[string]string)
	a.provisioned = false
	a.displayAvailable = false
	xd := a.xdisplay
	a.xdisplay = nil
	a.cdpURL = ""
	a.browserWS = ""
	a.owner = ControlAgent
	a.mu.Unlock()
	if xd != nil {
		xd.Close()
	}

	if shared != nil {
		_ = shared.Close()
	}
	if watcher != nil {
		watcher.close()
	}
	for _, link := range links {
		_ = link.agent.Close()
		_ = link.upstream.Close()
	}
	b.emitState(id)
	return nil
}

func (b *Broker) Stop(ctx context.Context) error {
	b.mu.Lock()
	ids := make([]string, 0, len(b.agents))
	for id := range b.agents {
		ids = append(ids, id)
	}
	b.mu.Unlock()
	// Shutdown must not destroy sessions — detach so a restart can re-attach.
	for _, id := range ids {
		b.detach(id)
	}
	if b.server != nil {
		return b.server.Shutdown(ctx)
	}
	return nil
}
