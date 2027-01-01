package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	proc "github.com/aiguy110/tandem/internal/process"
)

// userShellShutdownTimeout bounds how long we wait for the shell to exit on
// forced disposal before it is killed.
const userShellShutdownTimeout = 2 * time.Second

// OpenUserShell lazily spawns the user's default shell in cwd for the Terminal
// tab, streaming its bytes as shell_pty events. It is idempotent: if a shell is
// already running it just applies the requested size. The shell is independent
// of the agent adapter, so it is unaffected by ACP↔CLI control swaps and keeps
// running while the agent works.
func (s *Session) OpenUserShell(cwd string, cols, rows uint16) error {
	return s.openUserShell(func() (proc.Spec, error) {
		return proc.Spec{Argv: []string{defaultUserShell()}, Dir: cwd, Env: withTerm(os.Environ())}, nil
	}, cols, rows)
}

// OpenUserShellCommand is OpenUserShell running the command and environment
// command returns, for sessions whose shell is not on the host. It is called
// only when a new shell starts.
func (s *Session) OpenUserShellCommand(command func() (argv, env []string, err error), cols, rows uint16) error {
	return s.openUserShell(func() (proc.Spec, error) {
		argv, env, err := command()
		return proc.Spec{Argv: argv, Env: env}, err
	}, cols, rows)
}

func (s *Session) openUserShell(command func() (proc.Spec, error), cols, rows uint16) error {
	s.shellMu.Lock()
	defer s.shellMu.Unlock()
	if s.shellRunning && s.shell != nil {
		if cols > 0 && rows > 0 {
			_ = s.shell.Resize(proc.Size{Rows: rows, Cols: cols})
		}
		return nil
	}
	spec, err := command()
	if err != nil {
		return fmt.Errorf("user shell: %w", err)
	}
	return s.startShellLocked(spec, cols, rows, "")
}

// OpenAuthTerminal runs the agent's terminal sign-in method methodID in the
// Terminal tab, replacing any running user shell: ACP `terminal` auth methods
// are interactive (OAuth prompts, pasted codes). When the command succeeds the
// agent is hibernated, so the next prompt relaunches it with the new
// credentials.
func (s *Session) OpenAuthTerminal(ctx context.Context, cwd, methodID string, cols, rows uint16) error {
	method, err := s.authMethod(ctx, methodID)
	if err != nil {
		return err
	}
	s.CloseUserShell()
	s.shellMu.Lock()
	defer s.shellMu.Unlock()
	if s.shellRunning && s.shell != nil {
		// A shell_open raced in after CloseUserShell.
		return errors.New("terminal is busy; close it and retry sign-in")
	}
	slog.Info("starting agent sign-in terminal", "session_id", s.ID, "agent", s.Spec.Agent, "method", method.ID, "command", method.Argv[0])
	return s.startShellLocked(proc.Spec{Argv: method.Argv, Dir: cwd, Env: withTerm(method.Env)}, cols, rows, method.ID)
}

// authMethod finds methodID among the cached sign-in methods, falling back to
// the live (or woken) adapter's, e.g. after a daemon restart.
func (s *Session) authMethod(ctx context.Context, methodID string) (agentadapter.TerminalAuthMethod, error) {
	s.shellMu.Lock()
	methods := s.authMethods
	s.shellMu.Unlock()
	if !hasAuthMethod(methods, methodID) {
		if err := s.ensureAwake(ctx); err != nil {
			return agentadapter.TerminalAuthMethod{}, err
		}
		s.mu.RLock()
		auth, ok := s.adapter.(agentadapter.TerminalAuthenticator)
		s.mu.RUnlock()
		if ok {
			methods = auth.TerminalAuthMethods()
			s.rememberAuthMethods(methods)
		}
	}
	for _, m := range methods {
		if m.ID == methodID {
			return m, nil
		}
	}
	return agentadapter.TerminalAuthMethod{}, fmt.Errorf("the agent does not offer sign-in method %q", methodID)
}

func hasAuthMethod(methods []agentadapter.TerminalAuthMethod, id string) bool {
	for _, m := range methods {
		if m.ID == id {
			return true
		}
	}
	return false
}

func (s *Session) rememberAuthMethods(methods []agentadapter.TerminalAuthMethod) {
	if len(methods) == 0 {
		return
	}
	s.shellMu.Lock()
	s.authMethods = methods
	s.shellMu.Unlock()
}

// authMethodSummaries is the client-visible part of the sign-in methods; the
// command and environment stay in the daemon.
func authMethodSummaries(methods []agentadapter.TerminalAuthMethod) []agentadapter.AuthMethod {
	out := make([]agentadapter.AuthMethod, 0, len(methods))
	for _, m := range methods {
		out = append(out, agentadapter.AuthMethod{ID: m.ID, Name: m.Name, Description: m.Description})
	}
	return out
}

// startShellLocked spawns spec in the Terminal tab's pty. authMethod is the
// sign-in method it runs, if any. The caller holds shellMu.
func (s *Session) startShellLocked(spec proc.Spec, cols, rows uint16, authMethod string) error {
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}
	ctx, cancel := context.WithCancel(context.Background())
	pty, err := proc.StartPTY(ctx, spec, proc.Size{Rows: rows, Cols: cols}, proc.Options{ShutdownTimeout: userShellShutdownTimeout})
	if err != nil {
		cancel()
		return fmt.Errorf("user shell: spawn: %w", err)
	}
	done := make(chan struct{})
	s.shell = pty
	s.shellCancel = cancel
	s.shellDone = done
	s.shellRunning = true
	go s.pumpUserShell(pty, cancel, done, authMethod)
	return nil
}

// pumpUserShell copies shell output into shell_pty events and, on exit, records
// a shell_exit event so the pane can offer a restart. Bytes are forwarded
// verbatim (no UTF-8 decoding) so control sequences survive intact.
func (s *Session) pumpUserShell(pty *proc.PTY, cancel context.CancelFunc, done chan struct{}, authMethod string) {
	defer close(done)
	buf := make([]byte, 32*1024)
	var readErr error
	for {
		n, err := pty.Read(buf)
		if n > 0 {
			s.emit(eventlog.ShellPTY(buf[:n]))
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}
	exit, waitErr := pty.Wait(context.Background())
	_ = pty.Dispose(context.Background())
	cancel()

	s.shellMu.Lock()
	// A concurrent CloseUserShell may already have swapped in a new state.
	if s.shell == pty {
		s.shell = nil
		s.shellCancel = nil
		s.shellDone = nil
		s.shellRunning = false
	}
	s.shellMu.Unlock()

	message := userShellExitMessage(exit, waitErr, readErr)
	if authMethod != "" {
		succeeded := readErr == nil && waitErr == nil && exit.Signal == "" && exit.Code == 0
		slog.Info("agent sign-in terminal exited", "session_id", s.ID, "method", authMethod, "code", exit.Code, "signal", exit.Signal, "succeeded", succeeded)
		if succeeded {
			message = "sign-in finished; your next prompt restarts the agent with the new credentials"
			// Hibernate refuses while a turn runs; the stale process then
			// keeps its old credentials until the user restarts the harness.
			if s.Dormant() {
				// Already stopped; the next prompt launches a fresh process.
			} else if ok, err := s.Hibernate(context.Background()); err != nil || !ok {
				slog.Warn("could not stop agent after sign-in", "session_id", s.ID, "hibernated", ok, "error", err)
				message = "sign-in finished; restart the harness so the agent picks up the new credentials"
			}
		} else {
			message = "sign-in " + message
		}
	}
	s.emit(eventlog.ShellExit(message))
}

// UserShellInput writes bytes to the running shell.
func (s *Session) UserShellInput(data []byte) error {
	s.shellMu.Lock()
	pty := s.shell
	running := s.shellRunning
	s.shellMu.Unlock()
	if !running || pty == nil {
		return errors.New("user shell is not running")
	}
	for len(data) > 0 {
		n, err := pty.Write(data)
		if err != nil {
			return fmt.Errorf("user shell: input: %w", err)
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// UserShellResize applies a new terminal size to the running shell.
func (s *Session) UserShellResize(cols, rows uint16) error {
	s.shellMu.Lock()
	pty := s.shell
	running := s.shellRunning
	s.shellMu.Unlock()
	if !running || pty == nil {
		return errors.New("user shell is not running")
	}
	if err := pty.Resize(proc.Size{Rows: rows, Cols: cols}); err != nil {
		return fmt.Errorf("user shell: resize: %w", err)
	}
	return nil
}

// CloseUserShell tears down the shell if one is running. It is safe to call
// when no shell exists (e.g. on session dispose).
func (s *Session) CloseUserShell() {
	s.shellMu.Lock()
	pty := s.shell
	cancel := s.shellCancel
	done := s.shellDone
	s.shell = nil
	s.shellCancel = nil
	s.shellDone = nil
	s.shellRunning = false
	s.shellMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if pty != nil {
		_ = pty.Dispose(context.Background())
	}
	// Wait for the pump goroutine to emit its final shell_exit and exit, so no
	// event is appended after the session (and its event store) is torn down.
	if done != nil {
		<-done
	}
}

func userShellExitMessage(exit proc.Exit, waitErr, readErr error) string {
	if readErr != nil {
		return fmt.Sprintf("shell error: %v", readErr)
	}
	if waitErr != nil {
		return fmt.Sprintf("shell error: %v", waitErr)
	}
	if exit.Signal != "" {
		return fmt.Sprintf("exited (signal %s)", exit.Signal)
	}
	return fmt.Sprintf("exited (code %d)", exit.Code)
}

func defaultUserShell() string {
	if runtime.GOOS == "windows" {
		return "cmd.exe"
	}
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	return "/bin/sh"
}

// withTerm copies env, supplying the terminal identity interactive programs use to load
// cursor movement and erase capabilities from terminfo. systemd user services
// commonly have no TERM, and zsh then erases a character by printing only a
// space: its line editor updates correctly, but a remote terminal cannot move
// its cursor back because no cursor-left capability was negotiated.
func withTerm(env []string) []string {
	env = append([]string{}, env...)
	for i, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key != "TERM" {
			continue
		}
		if value != "" {
			return env
		}
		env[i] = "TERM=xterm-256color"
		return env
	}
	return append(env, "TERM=xterm-256color")
}
