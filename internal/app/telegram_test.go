package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/telegram"
)

func TestTelegramApprovalsCommand(t *testing.T) {
	bot := telegram.BotStatus{Paddler: "captain", Username: "captain_bot", Approvals: true}
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			var req telegram.AdminRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Action != "approvals" || req.Slug != "captain" || req.Person != "" {
				t.Errorf("request = %+v, %v", req, err)
			}
			bot.Approvals = req.Approvals
		}
		_ = json.NewEncoder(w).Encode(telegram.AdminResult{Bots: []telegram.BotStatus{bot}})
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "token"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TANDEM_HOME", home)
	t.Setenv("TANDEM_BIND", u.Hostname())
	t.Setenv("TANDEM_PORT", u.Port())
	run := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runTelegram(args, strings.NewReader(""), &stdout, &stderr); code != wantCode {
			t.Fatalf("telegram %v = %d, want %d: %s", args, code, wantCode, &stderr)
		}
		return stdout.String()
	}

	const off = "approvals in Telegram: off"
	if out := run(0, "status"); strings.Contains(out, off) {
		t.Fatalf("status = %q", out)
	}
	run(0, "approvals", "captain", "off")
	if out := run(0, "status"); !strings.Contains(out, off) {
		t.Fatalf("status = %q", out)
	}
	run(0, "approvals", "captain", "on")
	if !bot.Approvals {
		t.Fatal("approvals stayed off")
	}
	run(2, "approvals", "captain")
	run(2, "approvals", "captain", "maybe")
	if posts != 2 {
		t.Fatalf("%d changes sent, want 2", posts)
	}
}
