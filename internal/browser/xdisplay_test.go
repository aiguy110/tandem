package browser

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
)

func TestXauthEntryIsWildcardCookie(t *testing.T) {
	cookie := bytes.Repeat([]byte{0xab}, 16)
	got := xauthEntry(cookie)
	want := append([]byte{0xff, 0xff, 0, 0, 0, 0, 0, 18}, "MIT-MAGIC-COOKIE-1"...)
	want = append(append(want, 0, 16), cookie...)
	if !bytes.Equal(got, want) {
		t.Fatalf("xauthEntry = %x, want %x", got, want)
	}
}

func TestKeysymForKey(t *testing.T) {
	for key, want := range map[string]xproto.Keysym{"a": 'a', "A": 'A', "/": '/', "Enter": 0xff0d, "ArrowDown": 0xff54, "é": 0xe9, "ж": 0x01000436} {
		if got, ok := keysymForKey(key); !ok || got != want {
			t.Errorf("keysymForKey(%q) = %#x, %v; want %#x", key, got, ok, want)
		}
	}
	for _, key := range []string{"Shift", "Control", "Meta", "Alt", "Unidentified"} {
		if _, ok := keysymForKey(key); ok {
			t.Errorf("modifier/unknown key %q mapped", key)
		}
	}
}

func TestLookupKeycodeReportsShiftColumn(t *testing.T) {
	// Two keycodes starting at 8, four keysyms each.
	keysyms := []xproto.Keysym{'a', 'A', 0, 0, '1', '!', 0, 0}
	if code, shift, ok := lookupKeycode(keysyms, 4, 8, '!'); !ok || code != 9 || !shift {
		t.Fatalf("'!' = %d shift=%v ok=%v", code, shift, ok)
	}
	if code, shift, ok := lookupKeycode(keysyms, 4, 8, 'a'); !ok || code != 8 || shift {
		t.Fatalf("'a' = %d shift=%v ok=%v", code, shift, ok)
	}
	if _, _, ok := lookupKeycode(keysyms, 4, 8, 'z'); ok {
		t.Fatal("unmapped keysym found")
	}
}

// An Xvfb that reports a display it does not serve is never handed out.
func TestStartXvfbRejectsUnservedDisplay(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'fake Xvfb gave up' >&2\necho 987 >&3\n"
	if err := os.WriteFile(filepath.Join(dir, "Xvfb"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	x, err := startXvfb(ctx)
	if err == nil {
		x.stop()
		t.Fatalf("startXvfb returned unserved display %s", x.display)
	}
	if !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("error = %v", err)
	}
}

// TestPrivateDisplayRequiresCookie checks the Xvfb auth cookie end to end:
// the right cookie connects, captures and injects input; a wrong one is
// refused.
func TestPrivateDisplayRequiresCookie(t *testing.T) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	x, err := startXvfb(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer x.stop()
	if _, err := dialXDisplay(x.display, bytes.Repeat([]byte{1}, 16)); err == nil {
		t.Fatal("connected with a wrong cookie")
	}
	d, err := dialXDisplay(x.display, x.cookie)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	frame, err := d.capture()
	if err != nil || frame == nil {
		t.Fatalf("first capture = %v, %v", frame, err)
	}
	if frame.Meta.DeviceWidth != 1280 || frame.Meta.DeviceHeight != 800 {
		t.Fatalf("frame size = %vx%v", frame.Meta.DeviceWidth, frame.Meta.DeviceHeight)
	}
	if again, err := d.capture(); err != nil || again != nil {
		t.Fatalf("unchanged screen produced a frame: %v, %v", again, err)
	}
	for _, event := range []BrowserInputEvent{
		{Kind: "mousedown", X: 10, Y: 10}, {Kind: "mouseup", X: 10, Y: 10},
		{Kind: "wheel", X: 10, Y: 10, DeltaY: 120},
		{Kind: "keydown", Key: "A", Code: "KeyA", Text: "A", Modifiers: 8}, {Kind: "keyup", Key: "A", Code: "KeyA"},
		{Kind: "text", Text: "ж/"},
	} {
		if err := d.Input(event); err != nil {
			t.Fatalf("Input(%+v) = %v", event, err)
		}
	}
	pointer, err := xproto.QueryPointer(d.conn, d.root).Reply()
	if err != nil || pointer.RootX != 10 || pointer.RootY != 10 {
		t.Fatalf("pointer = %+v, %v", pointer, err)
	}
}
