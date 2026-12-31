package wsserver

import (
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/store"
)

type fakeQuickSend struct {
	queued    map[string]string
	files     map[string][]orchestration.QuickSendAttachment
	uploads   map[string]string
	prefs     store.QuickSendPrefs
	overrides *orchestration.SessionOverrides
}

func (f *fakeQuickSend) WriteQuickSendUpload(id string, offset int64, r io.Reader) (int64, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	f.uploads[id] = f.uploads[id][:offset] + string(data)
	return int64(len(f.uploads[id])), nil
}

func (f *fakeQuickSend) QuickSend(slug, id, text string, files []orchestration.QuickSendAttachment, overrides *orchestration.SessionOverrides) (bool, error) {
	f.overrides = overrides
	if _, ok := f.queued[id]; ok {
		return false, nil
	}
	f.queued[id] = slug + ":" + text
	f.files[id] = files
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

type overridePaddlers struct{ Paddlers }

func (overridePaddlers) SessionOverrides(s paddler.Settings) (*orchestration.SessionOverrides, error) {
	if s.Launch == nil {
		return nil, errors.New("no session settings to change")
	}
	id := s.Launch.Agent + "-" + s.Launch.Profile.Model
	return &orchestration.SessionOverrides{Profile: &id}, nil
}

func TestQuickSendLaunchCarriesSessionSettings(t *testing.T) {
	qs := &fakeQuickSend{queued: map[string]string{}, files: map[string][]orchestration.QuickSendAttachment{}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.QuickSend, o.Paddlers = qs, overridePaddlers{} })
	c := dial(t, url)
	ack := func(m map[string]any) map[string]any {
		t.Helper()
		m["t"], m["slug"], m["text"], m["corrId"] = "quick_send_launch", "visa", "hi", m["id"]
		send(t, c, m)
		for {
			if got := recv(t, c); got["corrId"] == m["id"] {
				return got
			}
		}
	}
	for _, bad := range []map[string]any{{"id": "a"}, {"id": "b", "settings": map[string]any{}}} {
		if got := ack(bad); got["error"] == nil || len(qs.queued) != 0 {
			t.Fatalf("accepted without settings: %#v", got)
		}
	}
	got := ack(map[string]any{"id": "c", "settings": map[string]any{"launch": map[string]any{"agent": "claude", "profile": map[string]any{"model": "opus"}}}})
	if got["ok"] != true || qs.queued["c"] != "visa:hi" || qs.overrides == nil || *qs.overrides.Profile != "claude-opus" {
		t.Fatalf("ack = %#v, overrides = %+v", got, qs.overrides)
	}
	if federation.CommandLevel("quick_send_launch") != federation.LevelAdmin {
		t.Fatal("another host may choose session settings without admin access")
	}
}

func TestQuickSendCommands(t *testing.T) {
	qs := &fakeQuickSend{queued: map[string]string{}, files: map[string][]orchestration.QuickSendAttachment{}, uploads: map[string]string{}, prefs: store.QuickSendPrefs{Recent: map[string]int64{}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(o *Options) { o.QuickSend = qs })
	c := dial(t, url)

	file := func(name, mime, uploadID string) map[string]any {
		return map[string]any{"name": name, "mimeType": mime, "uploadId": uploadID}
	}
	images := []any{}
	for i := 0; i <= assets.MaxPromptImages; i++ {
		images = append(images, file("i.png", "image/png", "x"))
	}
	for _, bad := range []map[string]any{
		{"id": "has space", "slug": "visa", "text": "hi"},
		{"id": "qs-1", "slug": "", "text": "hi"},
		{"id": "qs-1", "slug": "visa", "text": "  \n"},
		{"id": "qs-1", "slug": "visa", "text": strings.Repeat("x", maxQuickSendText+1)},
		{"id": "qs-1", "slug": "visa", "text": "hi", "attachments": []any{map[string]any{"name": "a.txt"}}},
		{"id": "qs-1", "slug": "visa", "text": "hi", "attachments": []any{file("", "text/plain", "x")}},
		{"id": "qs-1", "slug": "visa", "text": "hi", "attachments": images},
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

	// A federated parent relays a file in chunks.
	for i, chunk := range []string{"bo", "om"} {
		send(t, c, map[string]any{"t": "quick_send_upload", "corrId": "c", "uploadId": "upload-0123456789", "offset": i * 2, "bytesB64": base64.StdEncoding.EncodeToString([]byte(chunk))})
		if got := recv(t, c); got["size"] != float64(i*2+2) {
			t.Fatalf("chunk %d reply = %#v", i, got)
		}
	}
	if qs.uploads["upload-0123456789"] != "boom" {
		t.Fatalf("uploads = %v", qs.uploads)
	}

	// Attachments alone are a message.
	send(t, c, map[string]any{"t": "quick_send", "corrId": "f1", "id": "qs-files", "slug": "visa", "text": "", "attachments": []any{file("log.txt", "text/plain", "upload-0123456789")}})
	if got := recv(t, c); got["ok"] != true {
		t.Fatalf("attachment-only ack = %#v", got)
	}
	if got := qs.files["qs-files"]; len(got) != 1 || got[0].Name != "log.txt" || got[0].UploadID != "upload-0123456789" || got[0].MIMEType != "text/plain" {
		t.Fatalf("files = %+v", got)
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

	// A browser that missed the settle broadcasts asks for the states.
	send(t, c, map[string]any{"t": "quick_send_states", "corrId": "s1", "ids": []any{"qs-1"}})
	if got := recv(t, c); got["t"] != "quick_send_states" || got["corrId"] != "s1" || got["states"].(map[string]any)["qs-1"] != "done" {
		t.Fatalf("states = %#v", got)
	}
	send(t, c, map[string]any{"t": "quick_send_states", "corrId": "s2", "ids": []any{"bad id"}})
	if got := recv(t, c); got["error"] == nil {
		t.Fatalf("invalid state id accepted: %#v", got)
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
