//go:build unix

package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

func TestUserShellEnvDefaultsMissingOrEmptyTerm(t *testing.T) {
	t.Setenv("TERM", "")
	if got := envValue(withTerm(os.Environ()), "TERM"); got != "xterm-256color" {
		t.Fatalf("TERM = %q, want xterm-256color", got)
	}

	t.Setenv("TERM", "vt100")
	if got := envValue(withTerm(os.Environ()), "TERM"); got != "vt100" {
		t.Fatalf("explicit TERM = %q, want vt100", got)
	}
}

func envValue(env []string, key string) string {
	for _, entry := range env {
		if k, value, ok := strings.Cut(entry, "="); ok && k == key {
			return value
		}
	}
	return ""
}

// TestUserShellEchoAndExit drives the escape-hatch shell end to end: it opens a
// shell, types a command, and confirms the output arrives as shell_pty events
// and a shell_exit is recorded when the shell ends.
func TestUserShellEchoAndExit(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	s, _, _ := testSession(t)

	var mu sync.Mutex
	var out strings.Builder
	exited := make(chan string, 1)
	unsub := s.OnEvent(func(le eventlog.LoggedEvent) {
		switch le.Event.Kind {
		case "shell_pty":
			mu.Lock()
			out.Write(le.Event.Data)
			mu.Unlock()
		case "shell_exit":
			select {
			case exited <- string(le.Event.Payload):
			default:
			}
		}
	})
	defer unsub()

	if err := s.OpenUserShell(t.TempDir(), 80, 24); err != nil {
		t.Fatalf("open user shell: %v", err)
	}
	// Second call must be idempotent (resize, not a second process).
	if err := s.OpenUserShell(t.TempDir(), 100, 30); err != nil {
		t.Fatalf("re-open user shell: %v", err)
	}

	if err := s.UserShellInput([]byte("echo tandem-shell-ok\n")); err != nil {
		t.Fatalf("input: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := out.String()
		mu.Unlock()
		if strings.Contains(got, "tandem-shell-ok") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	got := out.String()
	mu.Unlock()
	if !strings.Contains(got, "tandem-shell-ok") {
		t.Fatalf("shell output missing echo; got %q", got)
	}

	if err := s.UserShellInput([]byte("exit\n")); err != nil {
		t.Fatalf("exit input: %v", err)
	}
	select {
	case msg := <-exited:
		if !strings.Contains(msg, "shell_exit") {
			t.Fatalf("unexpected shell_exit payload: %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shell_exit event not received after exit")
	}

	// After exit, input must be rejected (shell no longer running).
	if err := s.UserShellInput([]byte("noop\n")); err == nil {
		t.Fatal("expected error writing to exited shell")
	}
}

// TestUserShellCloseStopsProcess verifies CloseUserShell tears the shell down
// and that a subsequent OpenUserShell starts a fresh one.
func TestUserShellCloseStopsProcess(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	s, _, _ := testSession(t)

	if err := s.OpenUserShell(t.TempDir(), 80, 24); err != nil {
		t.Fatalf("open: %v", err)
	}
	s.CloseUserShell()
	if err := s.UserShellInput([]byte("x")); err == nil {
		t.Fatal("expected error after CloseUserShell")
	}
	// A fresh open should succeed.
	if err := s.OpenUserShell(t.TempDir(), 80, 24); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := s.UserShellInput([]byte("echo hi\n")); err != nil {
		t.Fatalf("input after reopen: %v", err)
	}
}

// TestAuthRequiredPromptOffersTerminalSignIn drives ACP terminal auth: a prompt
// rejected with auth_required records the agent's sign-in methods on the error
// event, and OpenAuthTerminal runs the chosen method's command in the Terminal
// tab, reporting a sign-in specific exit.
func TestAuthRequiredPromptOffersTerminalSignIn(t *testing.T) {
	s, a, _ := testSession(t)
	a.promptErr = &agentadapter.AuthRequiredError{
		Err: errors.New("Authentication required"),
		Methods: []agentadapter.TerminalAuthMethod{{
			ID: "login", Name: "Log in", Argv: []string{"/bin/sh", "-c", "echo signed-in-ok"}, Env: os.Environ(),
		}},
	}

	var mu sync.Mutex
	var out strings.Builder
	errEvent := make(chan map[string]any, 1)
	exited := make(chan string, 1)
	unsub := s.OnEvent(func(le eventlog.LoggedEvent) {
		switch le.Event.Kind {
		case "error":
			var p map[string]any
			_ = json.Unmarshal(le.Event.Payload, &p)
			errEvent <- p
		case "shell_pty":
			mu.Lock()
			out.Write(le.Event.Data)
			mu.Unlock()
		case "shell_exit":
			exited <- string(le.Event.Payload)
		}
	})
	defer unsub()

	a.gate <- struct{}{}
	_, _ = s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "hi"}})
	select {
	case p := <-errEvent:
		methods, _ := p["authMethods"].([]any)
		if p["authRequired"] != true || len(methods) != 1 || methods[0].(map[string]any)["id"] != "login" {
			t.Fatalf("error event = %v, want authRequired with the login method", p)
		}
		if _, leaked := methods[0].(map[string]any)["argv"]; leaked {
			t.Fatalf("error event exposes the sign-in command: %v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no error event for auth_required prompt")
	}

	if err := s.OpenAuthTerminal(context.Background(), t.TempDir(), "nope", 80, 24); err == nil {
		t.Fatal("unknown sign-in method accepted")
	}
	if err := s.OpenAuthTerminal(context.Background(), t.TempDir(), "login", 80, 24); err != nil {
		t.Fatalf("open auth terminal: %v", err)
	}
	select {
	case msg := <-exited:
		if !strings.Contains(msg, "sign-in finished") {
			t.Fatalf("shell_exit = %q, want a sign-in finished message", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sign-in command did not exit")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), "signed-in-ok") {
		t.Fatalf("sign-in output missing; got %q", out.String())
	}
}
