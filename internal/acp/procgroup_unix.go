//go:build unix

package acp

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureProcessGroup puts the ACP child in its own process group so its
// whole tree (the harness, its MCP servers, npx wrappers) can be signalled
// together. Without it the child shares the daemon's group and only the
// direct child can be reached; everything below it is orphaned on stop.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminateGroup asks the child's process group to shut down, giving the
// harness a chance to stop work it detached into its own sessions (shell
// tool commands, browsers) before anything is killed.
func terminateGroup(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGTERM) }

// killGroup force-kills whatever is left of the child's process group.
func killGroup(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGKILL) }

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
