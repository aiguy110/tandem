package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCaptureRealChromium(t *testing.T) {
	executable := os.Getenv("TANDEM_TEST_CHROMIUM")
	if executable == "" {
		t.Skip("set TANDEM_TEST_CHROMIUM to exercise vault capture in a real browser")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<p id="foreign">foreign-secret</p>`)
	}))
	defer other.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/inner" {
			fmt.Fprint(w, `<p id="inner">inner-secret-1</p>`)
			return
		}
		fmt.Fprintf(w, `<code id="text"> text-secret-1 </code><input id="masked" type="password" value="input-secret-1">
<code id="dots">&bull;&bull;&bull;&bull;&bull;&bull;</code><code id="short">abc</code><p class="many">many-secret-1</p><p class="many">many-secret-2</p>
<button id="write">Copy</button><button id="items">Copy</button><button id="exec">Copy</button><button id="event">Copy</button><button id="noop">Copy</button><button id="off" disabled>Copy</button>
<div id="host"></div><iframe id="same" src="/inner"></iframe><iframe src="%s"></iframe>
<script>
const on = (id, f) => document.getElementById(id).addEventListener('click', f);
on('write', () => setTimeout(() => navigator.clipboard.writeText('write-secret-1'), 50));
on('items', () => navigator.clipboard.write([new ClipboardItem({'text/plain': new Blob(['items-secret-1'], {type: 'text/plain'})})]));
on('exec', () => { const t = document.createElement('textarea'); t.value = 'exec-secret-1'; document.body.append(t); t.select(); window.execOK = document.execCommand('copy'); t.remove(); });
on('event', () => { const f = e => { e.clipboardData.setData('text/plain', 'event-secret-1'); e.preventDefault(); }; document.addEventListener('copy', f); document.execCommand('copy'); document.removeEventListener('copy', f); });
document.getElementById('host').attachShadow({mode: 'open'}).innerHTML = '<b id="shadow">shadow-secret-1</b>';
window.originalWrite = Clipboard.prototype.writeText; window.originalExec = Document.prototype.execCommand;
</script>`, other.URL)
	}))
	defer page.Close()
	broker := realChromiumBroker(t, ctx, executable)
	shared, err := broker.SharedBrowser(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := shared.Navigate(ctx, page.URL); err != nil {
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
	waitFor(t, "page and frames loaded", func() bool {
		return eval(`document.readyState === 'complete' && !!document.getElementById('same').contentDocument?.getElementById('inner')`) == "true"
	})
	take := func(origin, selector string, copy, probe bool) (string, error) {
		value, err := broker.Capture(ctx, "test", CaptureRequest{Origin: origin, Selector: selector, Copy: copy, Probe: probe})
		return string(value), err
	}
	for _, c := range []struct {
		selector, want string
		copy           bool
	}{
		{"#text", "text-secret-1", false}, {"#masked", "input-secret-1", false}, {"#inner", "inner-secret-1", false}, {"#shadow", "shadow-secret-1", false},
		{"#write", "write-secret-1", true}, {"#items", "items-secret-1", true}, {"#exec", "exec-secret-1", true}, {"#event", "event-secret-1", true},
	} {
		if got, err := take(page.URL, c.selector, c.copy, true); err != nil || got != "" {
			t.Errorf("probe %s = %q, %v", c.selector, got, err)
		}
		if got, err := take(page.URL, c.selector, c.copy, false); err != nil || got != c.want {
			t.Errorf("capture %s = %q, %v", c.selector, got, err)
		}
	}
	for _, c := range []struct {
		origin, selector, want string
		copy                   bool
	}{
		{page.URL, "#dots", "mask", false}, {page.URL, "#short", "3 bytes", false}, {page.URL, ".many", "matches 2", false},
		{page.URL, "#missing", "no open tab", false}, {page.URL, "a[", "valid CSS", false}, {page.URL, "#foreign", "no open tab", false},
		{other.URL, "#text", "belongs to " + page.URL, false}, {page.URL, "#off", "disabled", true}, {page.URL, "#noop", "did not copy", true},
	} {
		if got, err := take(c.origin, c.selector, c.copy, false); err == nil || got != "" || !strings.Contains(err.Error(), c.want) {
			t.Errorf("capture %s on %s = %q, %v", c.selector, c.origin, got, err)
		}
	}
	if got := eval(`window.execOK && Clipboard.prototype.writeText === window.originalWrite && Document.prototype.execCommand === window.originalExec`); got != "true" {
		t.Error("the page's clipboard functions were not restored")
	}
	broker.Grab("test")
	if _, err := take(page.URL, "#text", false, false); err == nil || !strings.Contains(err.Error(), "human holds browser control") {
		t.Errorf("capture under user control: %v", err)
	}
}
