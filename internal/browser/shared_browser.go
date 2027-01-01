package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ScreencastFrame is a browser image and the viewport metadata reported by CDP.
type ScreencastFrame struct {
	DataB64 string             `json:"dataB64"`
	Meta    ScreencastMetadata `json:"meta"`
}

type ScreencastMetadata struct {
	DeviceWidth  float64 `json:"deviceWidth"`
	DeviceHeight float64 `json:"deviceHeight"`
	OffsetTop    float64 `json:"offsetTop"`
	Timestamp    float64 `json:"timestamp"`
}

// BrowserInputEvent is the normalized browser_input.event wire shape.
type BrowserInputEvent struct {
	Kind       string  `json:"kind" ts:"'mousemove' | 'mousedown' | 'mouseup' | 'click' | 'wheel' | 'keydown' | 'keyup' | 'text' | 'navigate' | 'back' | 'forward' | 'reload'"`
	URL        string  `json:"url,omitempty"`
	TargetID   string  `json:"targetId,omitempty"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Button     string  `json:"button,omitempty" ts:"'left' | 'middle' | 'right'"`
	Buttons    int     `json:"buttons,omitempty"`
	ClickCount int     `json:"clickCount,omitempty"`
	DeltaX     float64 `json:"deltaX,omitempty"`
	DeltaY     float64 `json:"deltaY,omitempty"`
	Key        string  `json:"key,omitempty"`
	Code       string  `json:"code,omitempty"`
	KeyCode    int     `json:"keyCode,omitempty"`
	AutoRepeat bool    `json:"autoRepeat,omitempty"`
	Text       string  `json:"text,omitempty"`
	// Modifiers is the CDP bitmask: Alt=1, Ctrl=2, Meta=4, Shift=8.
	Modifiers int `json:"modifiers,omitempty"`
	// Surface is DisplaySurface when coordinates and keys target the whole
	// private display rather than the page.
	Surface string `json:"surface,omitempty" ts:"'display'"`
}

const (
	modCtrl = 2
	modMeta = 4
)

// keyModifiers maps the viewer's modifiers onto the Linux Chromium being
// driven. A macOS viewer's Cmd shortcuts (select all, copy, undo) are Ctrl
// shortcuts there, so a lone Meta is sent as Ctrl.
func keyModifiers(m int) int {
	if m&modMeta != 0 && m&modCtrl == 0 {
		m = m&^modMeta | modCtrl
	}
	return m
}

type cdpResponse struct {
	Result json.RawMessage
	Err    error
}

type cdpEnvelope struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// SharedBrowser is the daemon-owned, ungated CDP connection used by the human
// browser pane. It intentionally dials Chrome directly rather than Broker.EndpointFor.
type SharedBrowser struct {
	wsURL   string
	ownerID string

	mu            sync.Mutex
	conn          *websocket.Conn
	sessionID     string
	targetID      string
	pending       map[int64]chan cdpResponse
	nextID        int64
	closed        bool
	desiredCast   bool
	casting       bool
	reconnecting  bool
	frameCallback func(ScreencastFrame)
	lastFrameSent time.Time
	writeMu       transportMutex
	connectMu     transportMutex
	closeOnce     sync.Once
	closedCh      chan struct{}
}

func NewSharedBrowser(browserWSURL string) *SharedBrowser {
	return &SharedBrowser{wsURL: browserWSURL, pending: make(map[int64]chan cdpResponse), closedCh: make(chan struct{})}
}

func (s *SharedBrowser) Connect(ctx context.Context) error {
	if err := s.connectMu.lock(ctx); err != nil {
		return err
	}
	defer s.connectMu.unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("shared browser closed")
	}
	if s.conn != nil && s.sessionID != "" {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, s.wsURL, nil)
	if err != nil {
		return fmt.Errorf("connect direct CDP: %w", err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return errors.New("shared browser closed")
	}
	s.conn = conn
	s.sessionID = ""
	s.casting = false
	s.mu.Unlock()
	go s.readLoop(conn)

	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := s.callOn(ctx, conn, "", "Target.getTargets", map[string]any{}, &targets); err != nil {
		s.disconnect(conn, err)
		return err
	}
	s.mu.Lock()
	preferredTarget := s.targetID
	s.mu.Unlock()
	targetID := ""
	for _, target := range targets.TargetInfos {
		if target.Type == "page" {
			if targetID == "" || target.TargetID == preferredTarget {
				targetID = target.TargetID
			}
			if target.TargetID == preferredTarget {
				break
			}
		}
	}
	if targetID == "" {
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := s.callOn(ctx, conn, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created); err != nil {
			s.disconnect(conn, err)
			return err
		}
		targetID = created.TargetID
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := s.callOn(ctx, conn, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, &attached); err != nil {
		s.disconnect(conn, err)
		return err
	}
	if attached.SessionID == "" {
		s.disconnect(conn, errors.New("CDP attach returned no session"))
		return errors.New("CDP attach returned no session")
	}
	if err := s.callOn(ctx, conn, attached.SessionID, "Page.enable", map[string]any{}, nil); err != nil {
		s.disconnect(conn, err)
		return err
	}
	s.mu.Lock()
	s.sessionID = attached.SessionID
	s.targetID = targetID
	desired := s.desiredCast
	s.mu.Unlock()
	if desired {
		if err := s.startRemoteCast(ctx, conn, attached.SessionID); err != nil {
			s.disconnect(conn, err)
			return err
		}
	}
	return nil
}

func (s *SharedBrowser) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil && s.sessionID != "" && !s.closed
}

func (s *SharedBrowser) StartScreencast(ctx context.Context, callback func(ScreencastFrame)) error {
	s.mu.Lock()
	s.frameCallback = callback
	s.lastFrameSent = time.Time{}
	s.desiredCast = true
	already := s.casting
	s.mu.Unlock()
	if already {
		return nil
	}
	if err := s.Connect(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	conn, session := s.conn, s.sessionID
	already = s.casting
	s.mu.Unlock()
	if already {
		return nil
	}
	return s.startRemoteCast(ctx, conn, session)
}

func (s *SharedBrowser) startRemoteCast(ctx context.Context, conn *websocket.Conn, session string) error {
	err := s.callOn(ctx, conn, session, "Page.startScreencast", map[string]any{
		"format": "jpeg", "quality": 75, "maxWidth": 1280, "maxHeight": 800, "everyNthFrame": 1,
	}, nil)
	if err == nil {
		s.mu.Lock()
		if s.conn == conn && s.sessionID == session {
			s.casting = true
			s.lastFrameSent = time.Time{}
		}
		s.mu.Unlock()
	}
	return err
}

func (s *SharedBrowser) StopScreencast(ctx context.Context) error {
	s.mu.Lock()
	s.frameCallback = nil
	s.desiredCast = false
	if !s.casting || s.conn == nil {
		s.casting = false
		s.mu.Unlock()
		return nil
	}
	conn, session := s.conn, s.sessionID
	s.casting = false
	s.mu.Unlock()
	return s.callOn(ctx, conn, session, "Page.stopScreencast", map[string]any{}, nil)
}

func (s *SharedBrowser) IsCasting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.casting
}

func (s *SharedBrowser) Dispatch(ctx context.Context, event BrowserInputEvent) error {
	if err := s.Connect(ctx); err != nil {
		return err
	}
	method := "Input.dispatchMouseEvent"
	params := map[string]any{"x": event.X, "y": event.Y}
	switch event.Kind {
	case "navigate":
		return s.Navigate(ctx, event.URL)
	case "back", "forward":
		var history navigationHistory
		if err := s.sessionCall(ctx, "Page.getNavigationHistory", map[string]any{}, &history); err != nil {
			return err
		}
		index := history.CurrentIndex - 1
		if event.Kind == "forward" {
			index = history.CurrentIndex + 1
		}
		if index < 0 || index >= len(history.Entries) {
			return nil
		}
		return s.sessionCall(ctx, "Page.navigateToHistoryEntry", map[string]any{"entryId": history.Entries[index].ID}, nil)
	case "reload":
		return s.sessionCall(ctx, "Page.reload", map[string]any{}, nil)
	case "mousemove":
		params["type"], params["buttons"] = "mouseMoved", event.Buttons
	case "mousedown":
		params["type"], params["button"], params["buttons"] = "mousePressed", defaultString(event.Button, "left"), defaultInt(event.Buttons, 1)
		params["clickCount"] = defaultInt(event.ClickCount, 1)
	case "mouseup":
		params["type"], params["button"], params["buttons"] = "mouseReleased", defaultString(event.Button, "left"), event.Buttons
		params["clickCount"] = defaultInt(event.ClickCount, 1)
	case "click":
		press := map[string]any{"type": "mousePressed", "x": event.X, "y": event.Y, "button": "left", "buttons": 1, "clickCount": 1}
		if err := s.sessionCall(ctx, method, press, nil); err != nil {
			return err
		}
		params = map[string]any{"type": "mouseReleased", "x": event.X, "y": event.Y, "button": "left", "buttons": 0, "clickCount": 1}
	case "wheel":
		params["type"], params["deltaX"], params["deltaY"] = "mouseWheel", event.DeltaX, event.DeltaY
	case "keydown":
		method = "Input.dispatchKeyEvent"
		params = map[string]any{"type": "keyDown", "key": event.Key, "code": event.Code, "windowsVirtualKeyCode": event.KeyCode, "autoRepeat": event.AutoRepeat, "modifiers": keyModifiers(event.Modifiers)}
		text := event.Text
		// Chromium only generates the keypress that submits forms / inserts
		// newlines when Enter carries its "\r" character.
		if text == "" && event.Key == "Enter" {
			text = "\r"
		}
		if text != "" {
			params["text"], params["unmodifiedText"] = text, text
		}
	case "keyup":
		method = "Input.dispatchKeyEvent"
		params = map[string]any{"type": "keyUp", "key": event.Key, "code": event.Code, "windowsVirtualKeyCode": event.KeyCode, "modifiers": keyModifiers(event.Modifiers)}
	case "text":
		method, params = "Input.insertText", map[string]any{"text": event.Text}
	default:
		return fmt.Errorf("unknown browser input kind %q", event.Kind)
	}
	return s.sessionCall(ctx, method, params, nil)
}

func (s *SharedBrowser) Navigate(ctx context.Context, targetURL string) error {
	if err := s.Connect(ctx); err != nil {
		return err
	}
	var result struct {
		ErrorText string `json:"errorText"`
	}
	if err := s.sessionCall(ctx, "Page.navigate", map[string]any{"url": targetURL}, &result); err != nil {
		return err
	}
	if result.ErrorText != "" {
		return fmt.Errorf("browser navigation failed: %s", result.ErrorText)
	}
	return nil
}

type BrowserPage struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
}

type BrowserPages struct {
	Pages            []BrowserPage `json:"pages"` // nil if they could not be listed
	SelectedTargetID string        `json:"selectedTargetId"`
	CanGoBack        bool          `json:"canGoBack"`
	CanGoForward     bool          `json:"canGoForward"`
}

type navigationHistory struct {
	CurrentIndex int `json:"currentIndex"`
	Entries      []struct {
		ID int `json:"id"`
	} `json:"entries"`
}

// Pages derives the viewer's tabs and history from the live browser, including
// pages opened by the agent. It does not change the agent's selected page.
func (s *SharedBrowser) Pages(ctx context.Context) (BrowserPages, error) {
	if err := s.Connect(ctx); err != nil {
		return BrowserPages{}, err
	}
	s.mu.Lock()
	conn, targetID := s.conn, s.targetID
	s.mu.Unlock()
	pages, err := s.pageTargets(ctx, conn)
	if err != nil {
		return BrowserPages{}, err
	}
	result := BrowserPages{Pages: pages, SelectedTargetID: targetID}
	found := false
	for _, page := range pages {
		found = found || page.TargetID == targetID
	}
	// Recover when the page the human was viewing closes.
	if !found && len(result.Pages) > 0 {
		if err := s.SelectPage(ctx, result.Pages[0].TargetID); err != nil {
			return BrowserPages{}, err
		}
		result.SelectedTargetID = result.Pages[0].TargetID
	}
	if len(result.Pages) > 0 {
		var history navigationHistory
		if err := s.sessionCall(ctx, "Page.getNavigationHistory", map[string]any{}, &history); err != nil {
			return BrowserPages{}, err
		}
		result.CanGoBack = history.CurrentIndex > 0
		result.CanGoForward = history.CurrentIndex+1 < len(history.Entries)
	}
	return result, nil
}

func (s *SharedBrowser) pageTargets(ctx context.Context, conn *websocket.Conn) ([]BrowserPage, error) {
	var targets struct {
		TargetInfos []BrowserPage `json:"targetInfos"`
	}
	if err := s.callOn(ctx, conn, "", "Target.getTargets", map[string]any{}, &targets); err != nil {
		return nil, err
	}
	pages := targets.TargetInfos[:0]
	for _, target := range targets.TargetInfos {
		if target.Type == "page" {
			pages = append(pages, target)
		}
	}
	if pages == nil {
		pages = []BrowserPage{}
	}
	return pages, nil
}

// closePage closes only a live page target. Replace the last page first so
// closing it cannot shut down the Chrome window hosting the shared browser.
func (s *SharedBrowser) closePage(ctx context.Context, targetID string) error {
	if err := s.Connect(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	conn, selected := s.conn, s.targetID
	s.mu.Unlock()
	pages, err := s.pageTargets(ctx, conn)
	if err != nil {
		return err
	}
	found := false
	var remaining string
	for _, page := range pages {
		if page.TargetID == targetID {
			found = true
		} else if remaining == "" {
			remaining = page.TargetID
		}
	}
	if !found {
		return errors.New("browser page no longer exists")
	}
	if remaining == "" {
		if err := s.NewPage(ctx); err != nil {
			return err
		}
	} else if selected == targetID {
		if err := s.SelectPage(ctx, remaining); err != nil {
			return err
		}
	}
	s.mu.Lock()
	conn = s.conn
	s.mu.Unlock()
	if err := s.callOn(ctx, conn, "", "Target.closeTarget", map[string]any{"targetId": targetID}, nil); err != nil {
		return err
	}
	slog.Info("browser viewer requested page close", "session_id", s.ownerID, "target_id", targetID)
	return nil
}

// NewPage opens a blank page in the browser's default context and attaches the
// viewer to it. Like SelectPage, it leaves the agent's selected page alone.
func (s *SharedBrowser) NewPage(ctx context.Context) error {
	if err := s.Connect(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := s.callOn(ctx, conn, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created); err != nil {
		return err
	}
	if created.TargetID == "" {
		return errors.New("CDP createTarget returned no target")
	}
	slog.Info("browser viewer opened page", "session_id", s.ownerID, "target_id", created.TargetID)
	return s.SelectPage(ctx, created.TargetID)
}

// SelectPage changes only the daemon's viewer attachment. It never activates
// a target or changes the Playwright client's selected tab.
func (s *SharedBrowser) SelectPage(ctx context.Context, targetID string) error {
	if err := s.Connect(ctx); err != nil {
		return err
	}
	if err := s.connectMu.lock(ctx); err != nil {
		return err
	}
	defer s.connectMu.unlock()
	s.mu.Lock()
	conn, oldSession, current, cast := s.conn, s.sessionID, s.targetID, s.desiredCast
	s.mu.Unlock()
	if current == targetID {
		return nil
	}
	pages, err := s.pageTargets(ctx, conn)
	if err != nil {
		return err
	}
	valid := false
	for _, page := range pages {
		valid = valid || page.TargetID == targetID
	}
	if !valid {
		return errors.New("browser page no longer exists")
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := s.callOn(ctx, conn, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, &attached); err != nil {
		return err
	}
	if attached.SessionID == "" {
		return errors.New("CDP attach returned no session")
	}
	if err := s.callOn(ctx, conn, attached.SessionID, "Page.enable", map[string]any{}, nil); err != nil {
		_ = s.callOn(ctx, conn, "", "Target.detachFromTarget", map[string]any{"sessionId": attached.SessionID}, nil)
		return err
	}
	if cast {
		if err := s.startRemoteCast(ctx, conn, attached.SessionID); err != nil {
			_ = s.callOn(ctx, conn, "", "Target.detachFromTarget", map[string]any{"sessionId": attached.SessionID}, nil)
			return err
		}
	}
	s.mu.Lock()
	s.sessionID, s.targetID, s.casting = attached.SessionID, targetID, cast
	s.lastFrameSent = time.Time{}
	s.mu.Unlock()
	if oldSession != "" {
		_ = s.callOn(ctx, conn, "", "Target.detachFromTarget", map[string]any{"sessionId": oldSession}, nil)
	}
	slog.Info("browser viewer selected page", "session_id", s.ownerID, "target_id", targetID)
	return nil
}

func (s *SharedBrowser) sessionCall(ctx context.Context, method string, params any, out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := s.Connect(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		conn, session := s.conn, s.sessionID
		s.mu.Unlock()
		err := s.callOn(ctx, conn, session, method, params, out)
		if err == nil || attempt == 1 || ctx.Err() != nil {
			return err
		}
		s.disconnect(conn, err)
	}
	return nil
}

func (s *SharedBrowser) callOn(ctx context.Context, conn *websocket.Conn, session, method string, params any, out any) error {
	started := time.Now()
	defer func() {
		if elapsed := time.Since(started); elapsed >= 250*time.Millisecond {
			slog.Warn("browser CDP call slow", "session_id", s.ownerID, "method", method, "elapsed_ms", elapsed.Milliseconds())
		}
	}()
	if conn == nil {
		return errors.New("shared browser not connected")
	}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	response := make(chan cdpResponse, 1)
	s.pending[id] = response
	s.mu.Unlock()
	message := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		message["sessionId"] = session
	}
	payload, err := json.Marshal(message)
	if err == nil {
		err = writeTransport(ctx, &s.writeMu, conn, websocket.TextMessage, payload)
	}
	if err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		slog.Warn("browser CDP write failed", "session_id", s.ownerID, "method", method, "bytes", len(payload), "error", err)
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			s.disconnect(conn, err)
		}
		return err
	}
	select {
	case got := <-response:
		if got.Err != nil {
			return got.Err
		}
		if out != nil && len(got.Result) > 0 {
			return json.Unmarshal(got.Result, out)
		}
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		slog.Warn("browser CDP response timed out", "session_id", s.ownerID, "method", method, "error", ctx.Err())
		return ctx.Err()
	case <-s.closedCh:
		return errors.New("shared browser closed")
	}
}

func (s *SharedBrowser) readLoop(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			s.disconnect(conn, err)
			return
		}
		var message cdpEnvelope
		if json.Unmarshal(data, &message) != nil {
			continue
		}
		if message.ID != 0 {
			s.mu.Lock()
			ch := s.pending[message.ID]
			delete(s.pending, message.ID)
			s.mu.Unlock()
			if ch != nil {
				if message.Error != nil {
					ch <- cdpResponse{Err: fmt.Errorf("CDP %d: %s", message.Error.Code, message.Error.Message)}
				} else {
					ch <- cdpResponse{Result: message.Result}
				}
			}
			continue
		}
		if message.Method == "Page.screencastFrame" {
			var frame struct {
				Data      string `json:"data"`
				SessionID int    `json:"sessionId"`
				Metadata  struct {
					DeviceWidth, DeviceHeight float64
					OffsetTop                 float64
					Timestamp                 float64
				} `json:"metadata"`
			}
			if json.Unmarshal(message.Params, &frame) != nil {
				continue
			}
			s.mu.Lock()
			callback, session := s.frameCallback, message.SessionID
			if session != s.sessionID {
				callback = nil
			}
			now := time.Now()
			if callback != nil && !s.lastFrameSent.IsZero() && now.Sub(s.lastFrameSent) < time.Second/15 {
				callback = nil
			} else if callback != nil {
				s.lastFrameSent = now
			}
			s.mu.Unlock()
			if callback != nil {
				callback(ScreencastFrame{DataB64: frame.Data, Meta: ScreencastMetadata{
					DeviceWidth: frame.Metadata.DeviceWidth, DeviceHeight: frame.Metadata.DeviceHeight,
					OffsetTop: frame.Metadata.OffsetTop, Timestamp: frame.Metadata.Timestamp,
				}})
			}
			// Chrome will not send the next frame until this one is acknowledged.
			go func(frameID int, session string) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := s.callOn(ctx, conn, session, "Page.screencastFrameAck", map[string]any{"sessionId": frameID}, nil); err != nil {
					// Switching tabs can detach the old target before its last frame is acknowledged.
					s.mu.Lock()
					current := session == s.sessionID
					s.mu.Unlock()
					if current {
						s.disconnect(conn, err)
					}
				}
			}(frame.SessionID, session)
		}
	}
}

func (s *SharedBrowser) disconnect(conn *websocket.Conn, cause error) {
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.conn, s.sessionID, s.casting = nil, "", false
	pending := s.pending
	s.pending = make(map[int64]chan cdpResponse)
	shouldReconnect := s.desiredCast && !s.closed && !s.reconnecting
	if shouldReconnect {
		s.reconnecting = true
	}
	s.mu.Unlock()
	slog.Info("browser CDP disconnected", "session_id", s.ownerID, "reconnect", shouldReconnect, "pending_calls", len(pending), "error", cause)
	_ = conn.Close()
	for _, ch := range pending {
		select {
		case ch <- cdpResponse{Err: cause}:
		default:
		}
	}
	if shouldReconnect {
		go s.reconnectCasting()
	}
}

func (s *SharedBrowser) reconnectCasting() {
	for {
		s.mu.Lock()
		if s.closed || !s.desiredCast {
			s.reconnecting = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.Connect(ctx)
		cancel()
		if err == nil {
			s.mu.Lock()
			s.reconnecting = false
			s.mu.Unlock()
			return
		}
		select {
		case <-s.closedCh:
			s.mu.Lock()
			s.reconnecting = false
			s.mu.Unlock()
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *SharedBrowser) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.desiredCast = false
		s.frameCallback = nil
		conn := s.conn
		s.conn, s.sessionID, s.casting = nil, "", false
		pending := s.pending
		s.pending = make(map[int64]chan cdpResponse)
		close(s.closedCh)
		s.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		for _, ch := range pending {
			select {
			case ch <- cdpResponse{Err: errors.New("shared browser closed")}:
			default:
			}
		}
	})
	return nil
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
func defaultInt(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}
