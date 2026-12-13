package wsserver

import (
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

type fakeQuickSend struct {
	queued map[string]string
	prefs  store.QuickSendPrefs
}

func (f *fakeQuickSend) QuickSend(slug, id, text string) (bool, error) {
	if _, ok := f.queued[id]; ok {
		return false, nil
	}
	f.queued[id] = slug + ":" + text
	return true, nil
}
func (f *fakeQuickSend) QuickSendState(string) (string, error)         { return "done", nil }
func (f *fakeQuickSend) QuickSendPrefs() (store.QuickSendPrefs, error) { return f.prefs, nil }
func (f *fakeQuickSend) SetQuickSendDefault(target string) error {
	f.prefs.Default = target
	return nil
}
func (f *fakeQuickSend) NoteQuickSendUsed(target string) error {
	f.prefs.Recent[target] = 1
	return nil
}

func TestQuickSendCommands(t *testing.T) {
	qs := &fakeQuickSend{queued: map[string]string{}, prefs: store.QuickSendPrefs{Recent: map[string]int64{}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.QuickSend = qs })
	c := dial(t, url)

	for _, bad := range []map[string]any{
		{"id": "has space", "slug": "visa", "text": "hi"},
		{"id": "qs-1", "slug": "", "text": "hi"},
		{"id": "qs-1", "slug": "visa", "text": "  \n"},
		{"id": "qs-1", "slug": "visa", "text": strings.Repeat("x", maxQuickSendText+1)},
	} {
		bad["t"], bad["corrId"] = "quick_send", "bad"
		send(t, c, bad)
		if got := recv(t, c); got["ok"] == true || got["error"] == nil {
			t.Fatalf("%v accepted: %#v", bad["id"], got)
		}
	}
	if len(qs.queued) != 0 {
		t.Fatalf("invalid sends queued: %v", qs.queued)
	}

	send(t, c, map[string]any{"t": "quick_send", "corrId": "q1", "id": "qs-1", "slug": "visa", "text": "hi"})
	if got := recv(t, c); got["ok"] != true || got["state"] != "pending" || got["id"] != "qs-1" || got["corrId"] != "q1" {
		t.Fatalf("send ack = %#v", got)
	}
	// A resend after a lost ack learns what became of the original.
	send(t, c, map[string]any{"t": "quick_send", "corrId": "q2", "id": "qs-1", "slug": "visa", "text": "hi"})
	if got := recv(t, c); got["ok"] != true || got["state"] != "done" {
		t.Fatalf("resend ack = %#v", got)
	}

	send(t, c, map[string]any{"t": "set_quick_send_default", "corrId": "d1", "target": "local/visa"})
	if got := recv(t, c); got["t"] != "ack" || got["error"] != nil {
		t.Fatalf("default ack = %#v", got)
	}
	if got := recv(t, c); got["t"] != "quick_send_prefs" || got["default"] != "local/visa" {
		t.Fatalf("prefs broadcast = %#v", got)
	}
	send(t, c, map[string]any{"t": "quick_send_used", "corrId": "u1", "target": ""})
	if got := recv(t, c); got["error"] == nil {
		t.Fatalf("empty used target accepted: %#v", got)
	}
	send(t, c, map[string]any{"t": "get_quick_send", "corrId": "g1"})
	if got := recv(t, c); got["t"] != "quick_send_prefs" || got["corrId"] != "g1" || got["default"] != "local/visa" {
		t.Fatalf("prefs = %#v", got)
	}
}
