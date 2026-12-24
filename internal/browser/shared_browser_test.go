package browser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type directCDPFake struct {
	t        *testing.T
	server   *httptest.Server
	wsURL    string
	mu       sync.Mutex
	conns    map[*websocket.Conn]struct{}
	writers  map[*websocket.Conn]*sync.Mutex
	commands []cdpTestCommand
	created  int
	pages    []BrowserPage
}

type cdpTestCommand struct {
	ID        int64          `json:"id"`
	Method    string         `json:"method"`
	SessionID string         `json:"sessionId"`
	Params    map[string]any `json:"params"`
}

type fakeWriteTarget struct {
	conn *websocket.Conn
	mu   *sync.Mutex
}

func TestSharedBrowserRealChromiumTabs(t *testing.T) {
	executable := os.Getenv("TANDEM_TEST_CHROMIUM")
	if executable == "" {
		t.Skip("set TANDEM_TEST_CHROMIUM to exercise real browser navigation and tab screencasts")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	args := append([]string{"--headless=new", "--disable-extensions", "--no-sandbox"}, localLaunchArgs(port, t.TempDir(), false, "")...)
	// Isolated data URLs keep this test independent of network and desktop
	// configuration. These launch flags apply only to the test browser.
	command := exec.CommandContext(ctx, executable, args...)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	waitFor(t, "Chrome CDP endpoint", func() bool {
		response, err := http.Get("http://" + address + "/json/version")
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	driver := &fakeDriver{cdp: "http://" + address, provisions: map[string]int{}, teardowns: map[string]int{}}
	broker := NewBroker(driver, BrokerConfig{})
	if err := broker.Start(); err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background())
	defer broker.Teardown(context.Background(), "test")
	shared, err := broker.SharedBrowser(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"navigate", "back", "forward", "reload"} {
		if err := broker.DispatchUserInput(ctx, "test", BrowserInputEvent{Kind: kind}); err == nil {
			t.Fatalf("%s allowed without human control", kind)
		}
	}
	if err := broker.OpenUserPage(ctx, "test"); err == nil {
		t.Fatal("new tab allowed without human control")
	}
	pages, err := shared.Pages(ctx)
	if err != nil || len(pages.Pages) != 1 {
		t.Fatalf("initial tabs=%+v, %v", pages, err)
	}
	if err := broker.CloseUserPage(ctx, "test", pages.SelectedTargetID); err == nil {
		t.Fatal("tab close allowed without human control")
	}
	broker.Grab("test")
	for _, targetURL := range []string{"data:text/html,first", "data:text/html,second"} {
		if err := broker.DispatchUserInput(ctx, "test", BrowserInputEvent{Kind: "navigate", URL: targetURL}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "navigation committed", func() bool {
			pages, err := shared.Pages(ctx)
			return err == nil && len(pages.Pages) == 1 && pages.Pages[0].URL == targetURL
		})
	}
	if err := broker.DispatchUserInput(ctx, "test", BrowserInputEvent{Kind: "back"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "back navigation", func() bool {
		pages, err := shared.Pages(ctx)
		return err == nil && len(pages.Pages) == 1 && pages.Pages[0].URL == "data:text/html,first" && pages.CanGoForward
	})
	shared.mu.Lock()
	firstTarget := shared.targetID
	shared.mu.Unlock()
	if err := broker.OpenUserPage(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	shared.mu.Lock()
	newTarget := shared.targetID
	shared.mu.Unlock()
	if newTarget == "" || newTarget == firstTarget {
		t.Fatalf("viewer not moved to the new tab: %q (was %q)", newTarget, firstTarget)
	}
	frames := make(chan ScreencastFrame, 1)
	if err := shared.StartScreencast(ctx, func(frame ScreencastFrame) {
		select {
		case frames <- frame:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-frames:
	case <-ctx.Done():
		t.Fatal("selected page did not produce a screencast frame")
	}
	pages, err = shared.Pages(ctx)
	if err != nil || len(pages.Pages) != 2 || pages.SelectedTargetID != newTarget {
		t.Fatalf("tabs=%+v, %v", pages, err)
	}
	if err := broker.CloseUserPage(ctx, "test", newTarget); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "selected tab closed and viewer moved to remaining page", func() bool {
		pages, err := shared.Pages(ctx)
		return err == nil && len(pages.Pages) == 1 && pages.SelectedTargetID == firstTarget
	})
	if err := broker.CloseUserPage(ctx, "test", newTarget); err == nil {
		t.Fatal("closing stale tab succeeded")
	}
	if err := broker.CloseUserPage(ctx, "test", firstTarget); err != nil {
		t.Fatal(err)
	}
	var blankTarget string
	waitFor(t, "last tab replaced with a blank tab", func() bool {
		pages, err := shared.Pages(ctx)
		blankTarget = pages.SelectedTargetID
		return err == nil && len(pages.Pages) == 1 && blankTarget != firstTarget &&
			blankTarget == pages.Pages[0].TargetID && pages.Pages[0].URL == "about:blank"
	})
	if err := broker.OpenUserPage(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	shared.mu.Lock()
	selected := shared.targetID
	shared.mu.Unlock()
	if err := broker.CloseUserPage(ctx, "test", blankTarget); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "closing background tab preserves selection", func() bool {
		pages, err := shared.Pages(ctx)
		return err == nil && len(pages.Pages) == 1 && pages.SelectedTargetID == selected
	})
	// Let Chromium flush and reap its children before TempDir cleanup.
	shared.mu.Lock()
	conn := shared.conn
	shared.mu.Unlock()
	_ = shared.callOn(ctx, conn, "", "Browser.close", map[string]any{}, nil)
	_ = command.Wait()
}

func newDirectCDPFake(t *testing.T, pageExists bool) *directCDPFake {
	t.Helper()
	f := &directCDPFake{t: t, conns: make(map[*websocket.Conn]struct{}), writers: make(map[*websocket.Conn]*sync.Mutex)}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns[conn] = struct{}{}
		writeMu := &sync.Mutex{}
		f.writers[conn] = writeMu
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			delete(f.conns, conn)
			delete(f.writers, conn)
			f.mu.Unlock()
			_ = conn.Close()
		}()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var command cdpTestCommand
			if json.Unmarshal(data, &command) != nil {
				continue
			}
			f.mu.Lock()
			f.commands = append(f.commands, command)
			f.mu.Unlock()
			result := map[string]any{}
			switch command.Method {
			case "Target.getTargets":
				f.mu.Lock()
				pages := f.pages
				f.mu.Unlock()
				if pages != nil {
					result["targetInfos"] = pages
				} else if pageExists {
					result["targetInfos"] = []map[string]any{{"targetId": "page-1", "type": "page", "url": "about:blank"}}
				} else {
					result["targetInfos"] = []map[string]any{{"targetId": "worker", "type": "service_worker"}}
				}
			case "Target.createTarget":
				f.mu.Lock()
				f.created++
				f.mu.Unlock()
				result["targetId"] = "created-page"
			case "Target.attachToTarget":
				result["sessionId"] = "human-session"
				if command.Params["targetId"] == "page-2" {
					result["sessionId"] = "second-session"
				}
			case "Page.getNavigationHistory":
				result["currentIndex"] = 1
				result["entries"] = []map[string]any{{"id": 11}, {"id": 22}, {"id": 33}}
			}
			response, _ := json.Marshal(map[string]any{"id": command.ID, "result": result})
			writeMu.Lock()
			err = conn.WriteMessage(websocket.TextMessage, response)
			writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}))
	f.wsURL = "ws" + f.server.URL[len("http"):]
	return f
}

func TestSharedBrowserPagesHistoryAndSelection(t *testing.T) {
	fake := newDirectCDPFake(t, true)
	defer fake.close()
	fake.mu.Lock()
	fake.pages = []BrowserPage{
		{TargetID: "page-1", Type: "page", Title: "First", URL: "https://example.test/first"},
		{TargetID: "page-2", Type: "page", Title: "Second", URL: "https://example.test/second"},
		{TargetID: "worker", Type: "service_worker"},
	}
	fake.mu.Unlock()
	shared := NewSharedBrowser(fake.wsURL)
	defer shared.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pages, err := shared.Pages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages.Pages) != 2 || pages.SelectedTargetID != "page-1" || !pages.CanGoBack || !pages.CanGoForward {
		t.Fatalf("pages=%+v", pages)
	}
	if err := shared.StartScreencast(ctx, func(ScreencastFrame) {}); err != nil {
		t.Fatal(err)
	}
	if err := shared.SelectPage(ctx, "worker"); err == nil {
		t.Fatal("selected non-page target")
	}
	if err := shared.SelectPage(ctx, "page-2"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"back", "forward", "reload", "navigate"} {
		if err := shared.Dispatch(ctx, BrowserInputEvent{Kind: kind, URL: "https://example.test/new"}); err != nil {
			t.Fatal(err)
		}
	}
	commands := fake.commandsFor("Page.navigateToHistoryEntry")
	if len(commands) != 2 || commands[0].Params["entryId"] != float64(11) || commands[1].Params["entryId"] != float64(33) || commands[0].SessionID != "second-session" {
		t.Fatalf("history=%+v", commands)
	}
	casts := fake.commandsFor("Page.startScreencast")
	if len(casts) != 2 || casts[1].SessionID != "second-session" {
		t.Fatalf("casts=%+v", casts)
	}
	if len(fake.commandsFor("Target.activateTarget")) != 0 {
		t.Fatal("viewer selection changed agent focus")
	}
	// A reconnect keeps the selected tab instead of reverting to the first.
	fake.closeConnections()
	waitFor(t, "reconnect to selected page", func() bool {
		attached := fake.commandsFor("Target.attachToTarget")
		return len(attached) > 2 && attached[len(attached)-1].Params["targetId"] == "page-2"
	})
	// Closing that tab elsewhere selects a remaining page for the viewer.
	fake.mu.Lock()
	fake.pages = fake.pages[:1]
	fake.mu.Unlock()
	pages, err = shared.Pages(ctx)
	if err != nil || pages.SelectedTargetID != "page-1" {
		t.Fatalf("closed tab recovery=%+v, %v", pages, err)
	}
}

func (f *directCDPFake) close() {
	f.closeConnections()
	f.server.Close()
}

func (f *directCDPFake) closeConnections() {
	f.mu.Lock()
	connections := make([]fakeWriteTarget, 0, len(f.conns))
	for conn := range f.conns {
		connections = append(connections, fakeWriteTarget{conn: conn, mu: f.writers[conn]})
	}
	f.mu.Unlock()
	for _, target := range connections {
		_ = target.conn.Close()
	}
}

func (f *directCDPFake) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	methods := make([]string, len(f.commands))
	for i := range f.commands {
		methods[i] = f.commands[i].Method
	}
	return methods
}

func (f *directCDPFake) commandsFor(method string) []cdpTestCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []cdpTestCommand
	for _, command := range f.commands {
		if command.Method == method {
			out = append(out, command)
		}
	}
	return out
}

func (f *directCDPFake) sendEvent(method string, params any) {
	payload, _ := json.Marshal(map[string]any{"method": method, "sessionId": "human-session", "params": params})
	f.mu.Lock()
	connections := make([]fakeWriteTarget, 0, len(f.conns))
	for conn := range f.conns {
		connections = append(connections, fakeWriteTarget{conn: conn, mu: f.writers[conn]})
	}
	f.mu.Unlock()
	for _, target := range connections {
		target.mu.Lock()
		_ = target.conn.WriteMessage(websocket.TextMessage, payload)
		target.mu.Unlock()
	}
}

func TestSharedBrowserCreatesTargetScreencastsAndDoesNotLeakListeners(t *testing.T) {
	fake := newDirectCDPFake(t, false)
	defer fake.close()
	shared := NewSharedBrowser(fake.wsURL)
	defer shared.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	frames := make(chan ScreencastFrame, 4)
	if err := shared.StartScreencast(ctx, func(frame ScreencastFrame) { frames <- frame }); err != nil {
		t.Fatal(err)
	}
	if fake.created != 1 {
		t.Fatalf("created targets=%d", fake.created)
	}
	start := fake.commandsFor("Page.startScreencast")[0]
	if start.Params["quality"] != float64(75) {
		t.Fatalf("screencast quality=%v", start.Params["quality"])
	}
	fake.sendEvent("Page.screencastFrame", map[string]any{
		"data": "jpeg-one", "sessionId": 41,
		"metadata": map[string]any{"deviceWidth": 1280, "deviceHeight": 800, "offsetTop": 5, "timestamp": 1.25},
	})
	select {
	case frame := <-frames:
		if frame.DataB64 != "jpeg-one" || frame.Meta.DeviceWidth != 1280 || frame.Meta.OffsetTop != 5 {
			t.Fatalf("frame=%+v", frame)
		}
	case <-ctx.Done():
		t.Fatal("frame not delivered")
	}
	waitFor(t, "frame acknowledgement", func() bool { return len(fake.commandsFor("Page.screencastFrameAck")) == 1 })
	ack := fake.commandsFor("Page.screencastFrameAck")[0]
	if ack.SessionID != "human-session" || ack.Params["sessionId"] != float64(41) {
		t.Fatalf("ack=%+v", ack)
	}
	// Frames arriving faster than the UI target rate are acknowledged but not
	// delivered, preventing downstream JSON/decode queues from accumulating.
	fake.sendEvent("Page.screencastFrame", map[string]any{"data": "jpeg-dropped", "sessionId": 42, "metadata": map[string]any{}})
	waitFor(t, "dropped frame acknowledgement", func() bool { return len(fake.commandsFor("Page.screencastFrameAck")) == 2 })
	select {
	case frame := <-frames:
		t.Fatalf("rate-limited frame delivered: %+v", frame)
	case <-time.After(30 * time.Millisecond):
	}
	time.Sleep(40 * time.Millisecond)
	fake.sendEvent("Page.screencastFrame", map[string]any{"data": "jpeg-after-interval", "sessionId": 43, "metadata": map[string]any{}})
	select {
	case frame := <-frames:
		if frame.DataB64 != "jpeg-after-interval" {
			t.Fatalf("post-interval frame=%+v", frame)
		}
	case <-ctx.Done():
		t.Fatal("post-interval frame not delivered")
	}
	if err := shared.StopScreencast(ctx); err != nil {
		t.Fatal(err)
	}
	if err := shared.StartScreencast(ctx, func(frame ScreencastFrame) { frames <- frame }); err != nil {
		t.Fatal(err)
	}
	fake.sendEvent("Page.screencastFrame", map[string]any{"data": "jpeg-two", "sessionId": 42, "metadata": map[string]any{}})
	select {
	case <-frames:
	case <-ctx.Done():
		t.Fatal("second-cycle frame not delivered")
	}
	select {
	case duplicate := <-frames:
		t.Fatalf("duplicate listener delivered frame: %+v", duplicate)
	case <-time.After(50 * time.Millisecond):
	}
	if got := len(fake.commandsFor("Page.startScreencast")); got != 2 {
		t.Fatalf("start commands=%d", got)
	}
	// An unexpected socket loss automatically restores an active cast.
	fake.closeConnections()
	waitFor(t, "screencast reconnect", func() bool {
		return shared.IsConnected() && len(fake.commandsFor("Page.startScreencast")) == 3
	})
	fake.sendEvent("Page.screencastFrame", map[string]any{"data": "jpeg-reconnected", "sessionId": 43, "metadata": map[string]any{}})
	select {
	case frame := <-frames:
		if frame.DataB64 != "jpeg-reconnected" {
			t.Fatalf("reconnected frame=%+v", frame)
		}
	case <-ctx.Done():
		t.Fatal("reconnected frame not delivered")
	}
}

func TestSharedBrowserInputMappingNavigationReconnectAndCleanup(t *testing.T) {
	fake := newDirectCDPFake(t, true)
	defer fake.close()
	shared := NewSharedBrowser(fake.wsURL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	inputs := []BrowserInputEvent{
		{Kind: "mousemove", X: 12, Y: 34, Buttons: 2},
		{Kind: "mousedown", X: 12, Y: 34, Button: "right", ClickCount: 2, Buttons: 2},
		{Kind: "mouseup", X: 12, Y: 34, Button: "right"},
		{Kind: "click", X: 8, Y: 9},
		{Kind: "wheel", X: 4, Y: 5, DeltaX: 6, DeltaY: -7},
		{Kind: "keydown", Key: "A", Code: "KeyA", KeyCode: 65, AutoRepeat: true, Text: "a"},
		{Kind: "keyup", Key: "A", Code: "KeyA", KeyCode: 65},
		{Kind: "text", Text: "hello"},
		{Kind: "keydown", Key: "Enter", Code: "Enter", KeyCode: 13},
		{Kind: "keydown", Key: "a", Code: "KeyA", KeyCode: 65, Modifiers: 2},
		{Kind: "keydown", Key: "a", Code: "KeyA", KeyCode: 65, Modifiers: 4 | 8},
	}
	for _, input := range inputs {
		if err := shared.Dispatch(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	mouse := fake.commandsFor("Input.dispatchMouseEvent")
	if len(mouse) != 6 || mouse[0].Params["type"] != "mouseMoved" || mouse[0].Params["x"] != float64(12) || mouse[4].Params["type"] != "mouseReleased" || mouse[5].Params["deltaY"] != float64(-7) {
		t.Fatalf("mouse mapping=%+v", mouse)
	}
	if mouse[4].Params["buttons"] != float64(0) {
		t.Fatalf("synthetic click release buttons=%v", mouse[4].Params["buttons"])
	}
	keys := fake.commandsFor("Input.dispatchKeyEvent")
	if len(keys) != 5 || keys[0].Params["text"] != "a" || keys[1].Params["type"] != "keyUp" {
		t.Fatalf("key mapping=%+v", keys)
	}
	if keys[0].Params["autoRepeat"] != true {
		t.Fatalf("keydown autoRepeat=%v", keys[0].Params["autoRepeat"])
	}
	// Enter must carry "\r" or Chromium never submits the form.
	if keys[2].Params["text"] != "\r" {
		t.Fatalf("enter text=%q", keys[2].Params["text"])
	}
	// Ctrl+A reaches the page as a modified shortcut, not typed text; a macOS
	// viewer's Cmd is translated to Ctrl for the Linux browser.
	if keys[3].Params["modifiers"] != float64(2) || keys[3].Params["text"] != nil {
		t.Fatalf("ctrl+a=%+v", keys[3].Params)
	}
	if keys[4].Params["modifiers"] != float64(2|8) {
		t.Fatalf("cmd+shift+a modifiers=%v", keys[4].Params["modifiers"])
	}
	if text := fake.commandsFor("Input.insertText"); len(text) != 1 || text[0].Params["text"] != "hello" {
		t.Fatalf("text mapping=%+v", text)
	}

	// A lost direct socket is recreated and reattached before navigation.
	fake.closeConnections()
	waitFor(t, "disconnect observation", func() bool { return !shared.IsConnected() })
	if err := shared.Navigate(ctx, "https://example.test/recovered"); err != nil {
		t.Fatal(err)
	}
	navigation := fake.commandsFor("Page.navigate")
	if len(navigation) != 1 || navigation[0].Params["url"] != "https://example.test/recovered" {
		t.Fatalf("navigation=%+v", navigation)
	}
	if len(fake.commandsFor("Target.attachToTarget")) != 2 {
		t.Fatalf("expected reattach, methods=%v", fake.methods())
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "direct connection cleanup", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.conns) == 0
	})
}
