package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/daemon"
	"github.com/aiguy110/tandem/internal/sandbox"
)

// shellSession names the state of `tandem sandbox shell`. No daemon session
// has it, so it holds no access and reaches no session's files.
const shellSession = "cli-shell"

func runSandbox(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "load config: %v\n", err)
		return 1
	}
	if len(args) == 1 && args[0] == "list" {
		all, err := config.LoadSandboxes(cfg.Home)
		if err != nil {
			fmt.Fprintf(stderr, "sandbox: %v\n", err)
			return 1
		}
		names := make([]string, 0, len(all))
		for name := range all {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(stdout, "%s\t%s\n", name, all[name].Image)
		}
		return 0
	}
	if len(args) >= 2 && args[0] == "shell" {
		code, err := sandboxShell(cfg, args[1], args[2:], stdout, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "sandbox: %v\n", err)
			return 1
		}
		return code
	}
	fmt.Fprintln(stderr, "usage: tandem sandbox list | tandem sandbox shell NAME [COMMAND...]")
	return 2
}

// sandboxShell runs a command in a sandbox outside any session, sharing its
// `shared` directories: how a user signs its harness in or tries its image.
func sandboxShell(cfg config.Config, name string, argv []string, stdout, stderr io.Writer) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	m := sandbox.New(daemon.SandboxOptions(cfg, exe, "", sandbox.Options{Standalone: true,
		Ask: func(context.Context, sandbox.AccessRequest) (bool, error) {
			return false, errors.New("access can only be requested by a session")
		}}))
	defer m.Shutdown()
	if len(argv) == 0 {
		argv = []string{"/bin/sh", "-c", "command -v bash >/dev/null && exec bash; exec sh"}
	}
	cmd, err := m.Command(sandbox.Launch{Sandbox: name, SessionID: shellSession, TTY: stdinIsTerminal(), Argv: argv,
		CWD: filepath.Join(cfg.Home, "sandboxes", name, "sessions", shellSession, "work")})
	if err != nil {
		return 0, err
	}
	defer m.Remove(cmd.Container)
	run := exec.Command(cmd.Path, cmd.Args...)
	run.Env, run.Stdin, run.Stdout, run.Stderr = cmd.Env, os.Stdin, stdout, stderr
	var exit *exec.ExitError
	if err := run.Run(); errors.As(err, &exit) {
		return exit.ExitCode(), nil
	} else if err != nil {
		return 0, err
	}
	return 0, nil
}
