package browser

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestFillFocusedRealChromium(t *testing.T) {
	executable := os.Getenv("TANDEM_TEST_CHROMIUM")
	if executable == "" {
		t.Skip("set TANDEM_TEST_CHROMIUM to exercise vault fill in a real browser")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<input id="x" type="password" autofocus>`)
	}))
	defer other.Close()
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/inner" {
			fmt.Fprint(w, `<input id="inner" type="password">`)
			return
		}
		fmt.Fprintf(w, `<input id="user" type="email"><input id="pw" type="password"><div id="host"></div>
<iframe id="same" src="/inner"></iframe><iframe id="xo" src="%s"></iframe>
<script>window.events = []; document.getElementById('pw').addEventListener('input', e => window.events.push(e.target.value.length));</script>`, other.URL)
	}))
	defer login.Close()
	origin := login.URL

	broker := realChromiumBroker(t, ctx, executable)
	shared, err := broker.SharedBrowser(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := shared.Navigate(ctx, origin); err != nil {
		t.Fatal(err)
	}
	eval := func(expression string) string {
		t.Helper()
		var out struct {
			Result struct {
				Value any `json:"value"`
			} `json:"result"`
		}
		if err := shared.sessionCall(ctx, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}, &out); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(out.Result.Value)
	}
	waitFor(t, "login page and frames loaded", func() bool {
		return eval(`document.readyState === 'complete' && !!document.getElementById('same').contentDocument?.getElementById('inner')`) == "true"
	})
	fill := func(focus, fillOrigin string, requirePassword bool, value string) error {
		eval(focus)
		return broker.FillFocused(ctx, "test", fillOrigin, requirePassword, []byte(value))
	}

	if err := fill(`document.getElementById('pw').focus()`, origin, true, "s3cret!"); err != nil {
		t.Fatal(err)
	}
	if got := eval(`document.getElementById('pw').value + '|' + window.events.join(',')`); got != "s3cret!|7" {
		t.Fatalf("password field = %q", got)
	}
	if err := fill(`document.getElementById('user').focus()`, origin, false, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := eval(`document.getElementById('user').value`); got != "me@example.com" {
		t.Fatalf("username field = %q", got)
	}
	if err := fill(`document.getElementById('user').focus()`, origin, true, "nope"); err == nil || !strings.Contains(err.Error(), "type=password") {
		t.Fatalf("password into email input: %v", err)
	}
	if err := fill(`document.getElementById('pw').focus()`, other.URL, true, "nope"); err == nil || !strings.Contains(err.Error(), "not the granted origin") {
		t.Fatalf("fill for another origin: %v", err)
	}
	if err := fill(`document.getElementById('same').contentDocument.getElementById('inner').focus()`, origin, true, "framed"); err != nil {
		t.Fatal(err)
	}
	if got := eval(`document.getElementById('same').contentDocument.getElementById('inner').value`); got != "framed" {
		t.Fatalf("same-origin frame field = %q", got)
	}
	if err := fill(`document.getElementById('xo').focus()`, origin, true, "nope"); err == nil || !strings.Contains(err.Error(), "cross-origin frame") {
		t.Fatalf("fill into cross-origin frame: %v", err)
	}
	if err := fill(`document.getElementById('xo').focus()`, other.URL, true, "nope"); err == nil {
		t.Fatal("filled the cross-origin frame's field from its parent")
	}
	if err := fill(`document.activeElement.blur()`, origin, false, "nope"); err == nil || !strings.Contains(err.Error(), "click the field first") {
		t.Fatalf("fill with nothing focused: %v", err)
	}
	broker.Grab("test")
	if err := fill(`document.getElementById('pw').focus()`, origin, true, "nope"); err == nil || !strings.Contains(err.Error(), "human holds browser control") {
		t.Fatalf("fill under user control: %v", err)
	}
}

// realChromiumBroker launches a headless Chromium behind browser ID "test".
func realChromiumBroker(t *testing.T, ctx context.Context, executable string) *Broker {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	// Chromium children can outlive the kill briefly, so removal is best effort.
	profile, err := os.MkdirTemp("", "tandem-chromium-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(profile) })
	command := exec.CommandContext(ctx, executable, append([]string{"--headless=new", "--disable-extensions", "--no-sandbox"}, localLaunchArgs(port, profile, false, "")...)...)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
	waitFor(t, "Chrome CDP endpoint", func() bool {
		response, err := http.Get("http://" + address + "/json/version")
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	broker := NewBroker(&fakeDriver{cdp: "http://" + address, provisions: map[string]int{}, teardowns: map[string]int{}}, BrokerConfig{})
	if err := broker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Teardown(context.Background(), "test"); broker.Stop(context.Background()) })
	return broker
}
