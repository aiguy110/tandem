//go:build unix

package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/notifications"
)

const testConfig = `
sandboxes:
  trial:
    image: img
    env: {FOO: bar}
    shared: [.tool, .tool/state]
    private: [.tool/logs]
    tailscale: {}
    ssh: {user: agent}
    access:
      acme: {targets: {acme-box: "10.0.0.1:22"}}
`

func testManager(t *testing.T) (*Manager, Launch) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.yml"), []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	podman := filepath.Join(home, "podman")
	if err := os.WriteFile(podman, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Home: home, Executable: "/bin/true", Podman: podman, Standalone: true, Token: "daemon-token",
		ReadOnly: []string{filepath.Join(home, "runtime")}})
	t.Cleanup(m.Shutdown)
	return m, Launch{Sandbox: "trial", SessionID: "s1", CWD: filepath.Join(home, "sandboxes/trial/sessions/s1/work"), Argv: []string{"agent"}}
}

func TestCommandExposesOnlyTheSession(t *testing.T) {
	m, l := testManager(t)
	t.Setenv("HOST_SECRET", "leak")
	l.Env = map[string]string{"API_KEY": "sensitive"}
	cmd, err := m.Command(l)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(cmd.Args, " ")
	if strings.Contains(args, "sensitive") {
		t.Error("an environment value is visible in the process arguments")
	}
	for _, want := range []string{"--network none", "--cap-drop ALL", "--read-only", "no-new-privileges"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %s", want)
		}
	}
	var guest map[string]string
	for _, entry := range cmd.Env {
		if raw, ok := strings.CutPrefix(entry, envVariable+"="); ok {
			if err := json.Unmarshal([]byte(raw), &guest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if guest["API_KEY"] != "sensitive" || guest["FOO"] != "bar" {
		t.Errorf("guest environment = %v", guest)
	}
	if guest["HOST_SECRET"] != "" {
		t.Error("the daemon's environment reached the guest")
	}
	writable := map[string]bool{}
	for _, arg := range cmd.Args {
		if source, ok := strings.CutPrefix(arg, "type=bind,source="); ok && !strings.HasSuffix(arg, ",readonly") {
			writable[strings.Split(source, ",")[0]] = true
		}
	}
	root := filepath.Join(m.opts.Home, "sandboxes/trial")
	want := []string{"sessions/s1/home", "sessions/s1/work", "shared/.tool", "shared/.tool%2Fstate", "sessions/s1/private/.tool%2Flogs"}
	for _, dir := range want {
		if !writable[filepath.Join(root, dir)] {
			t.Errorf("%s is not writable in the container", dir)
		}
	}
	if len(writable) != len(want) {
		t.Errorf("writable mounts = %v", writable)
	}
}

func TestCommandFailsClosed(t *testing.T) {
	m, l := testManager(t)
	for name, change := range map[string]func(*Launch){
		"unknown sandbox":  func(l *Launch) { l.Sandbox = "nope" },
		"foreign work dir": func(l *Launch) { l.CWD = t.TempDir() },
		"another sandbox":  func(l *Launch) { l.CWD = strings.Replace(l.CWD, "trial", "other", 1) },
		"no command":       func(l *Launch) { l.Argv = nil },
		"traversing work":  func(l *Launch) { l.CWD = filepath.Join(m.opts.Home, "sandboxes/trial/sessions/work") },
	} {
		bad := l
		change(&bad)
		if _, err := m.Command(bad); err == nil {
			t.Errorf("%s: got a command", name)
		}
	}
	m.opts.Podman = "podman-that-does-not-exist"
	if _, err := m.Command(l); err == nil {
		t.Error("no podman: got a command")
	}
}

// An agent that replaces a mount point's parent with a symlink must not make
// the host create directories where it points.
func TestMountParentsDoNotFollowSymlinksOut(t *testing.T) {
	m, l := testManager(t)
	outside := t.TempDir()
	home := filepath.Join(filepath.Dir(l.CWD), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".tool")); err != nil {
		t.Fatal(err)
	}
	_, _ = m.Command(l)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("created %v outside the sandbox", entries)
	}
}

func TestReadOnlyDirectories(t *testing.T) {
	m, l := testManager(t)
	outside := t.TempDir()
	v1, v2, current := filepath.Join(outside, "v1"), filepath.Join(outside, "v2"), filepath.Join(outside, "current")
	for _, dir := range []string{v1, v2} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	define := func(from, to string) {
		t.Helper()
		text := testConfig + "    readOnly: [{from: " + from + ", to: " + to + "}]\n"
		if err := os.WriteFile(filepath.Join(m.opts.Home, "config.yml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	define(current, "/opt/src")
	if _, err := m.Command(l); err == nil || !strings.Contains(err.Error(), current) {
		t.Fatalf("missing source: err = %v", err)
	}
	if _, err := os.Lstat(current); err == nil {
		t.Fatal("a missing source was created")
	}
	for _, version := range []string{v1, v2} {
		_ = os.Remove(current)
		if err := os.Symlink(version, current); err != nil {
			t.Fatal(err)
		}
		cmd, err := m.Command(l)
		if err != nil {
			t.Fatal(err)
		}
		if want := "source=" + version + ",target=/opt/src,readonly"; !strings.Contains(strings.Join(cmd.Args, " "), want) {
			t.Errorf("missing mount %s", want)
		}
	}
	file := filepath.Join(outside, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(outside, "runtime")
	if err := os.Mkdir(runtime, 0o755); err != nil {
		t.Fatal(err)
	}
	m.opts.ReadOnly = []string{runtime}
	for name, tc := range map[string]struct{ from, to, want string }{
		"file":           {file, "/opt/src", "not a directory"},
		"agent-writable": {l.CWD, "/opt/src", "sandboxes' own files"},
		"parent of all":  {m.opts.Home, "/opt/src", "sandboxes' own files"},
		"over a runtime": {v1, runtime + "/bin", "which Tandem mounts"},
	} {
		define(tc.from, tc.to)
		if _, err := m.Command(l); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestSessionSocketServesItsGateway(t *testing.T) {
	m, l := testManager(t)
	var auth, body string
	m.SetHandlers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth, body = r.Header.Get("Authorization"), string(raw)
	}), http.NotFoundHandler())
	if _, err := m.Command(l); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(m.sessions["s1"].run, socketName)
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Post("http://x/internal/messages/send", "application/json", strings.NewReader(`{"sessionId":"s2","text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if auth != "Bearer daemon-token" || !strings.Contains(body, `"sessionId":"s1"`) || strings.Contains(body, "s2") {
		t.Errorf("forwarded auth %q body %s", auth, body)
	}
	m.Close("s1")
	if _, err := net.Dial("unix", socket); err == nil {
		t.Error("the gateway outlived its session")
	}
}

// A question goes to the session's own user, and closing the session cancels
// it at the server.
func TestMCPQuestionReachesTheSession(t *testing.T) {
	m, l := testManager(t)
	replies := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "tools/call") {
			w.WriteHeader(http.StatusAccepted)
			replies <- string(raw)
			return
		}
		stream(w)
		event(w, `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":`+askForm+`}`)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	extra := "    mcp: {desk: {url: \"" + upstream.URL + "\", tools: [read]}}\n"
	if err := os.WriteFile(filepath.Join(m.opts.Home, "config.yml"), []byte(testConfig+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := make(chan string, 1)
	m.opts.Elicit = func(ctx context.Context, sessionID, _ string, request elicitation.Request) (elicitation.Answer, error) {
		asked <- sessionID + " " + request.Server
		<-ctx.Done()
		return elicitation.Answer{}, ctx.Err()
	}
	if _, err := m.Command(l); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(m.sessions["s1"].run, socketName)
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Post("http://x"+MCPPath+"desk", "application/json", strings.NewReader(callOne))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := next(t, asked, "the question"); got != "s1 desk" {
		t.Errorf("asked %s", got)
	}
	m.Close("s1")
	if got := next(t, replies, "the cancellation"); !strings.Contains(got, `"action":"cancel"`) {
		t.Errorf("upstream got %s", got)
	}
}

// The user answers after the tool call returned: the agent is told once, and
// only through the notice.
func TestLateAccessDecisionIsDelivered(t *testing.T) {
	defer func(d time.Duration) { accessWait = d }(accessWait)
	accessWait = 20 * time.Millisecond
	cards := &Cards{Center: notifications.New()}
	told := make(chan string, 2)
	access, err := OpenAccess(filepath.Join(t.TempDir(), "grant.json"), &Access{SessionID: "s1", Ask: cards.Ask,
		Groups: map[string]config.SandboxAccessGroup{"acme": {Label: "Acme", Targets: map[string]string{"acme-box": "h:22"}}}})
	if err != nil {
		t.Fatal(err)
	}
	tools := &accessTools{access: access, ctx: t.Context(), decided: func(_, message string) { told <- message }}
	w := httptest.NewRecorder()
	tools.serve(w, httptest.NewRequest(http.MethodPost, AccessPath, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"access_request","arguments":{"group":"acme","reason":"logs"}}}`)))
	if !strings.Contains(w.Body.String(), "not answered yet") {
		t.Fatalf("response = %s", w.Body)
	}
	if _, err := cards.HandleAction(t.Context(), accessCard+"s1", actionAllow); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-told:
		if !strings.Contains(message, "acme-box") {
			t.Errorf("message = %q", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the decision was not delivered")
	}
	if _, err := cards.HandleAction(t.Context(), accessCard+"s1", actionDeny); err == nil {
		t.Error("a second decision was accepted")
	}
	if groups := access.List(); !groups[0].Granted {
		t.Error("the approval did not grant the group")
	}
}
