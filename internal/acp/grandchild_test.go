package acp

import (
	"os"
	"os/exec"
	"strconv"
)

// startGrandchild launches a long-lived process in the helper's process group
// and records its PID, standing in for an MCP server a harness spawned.
func startGrandchild() {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(os.Getenv("TANDEM_ACP_GRANDCHILD_PID"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
}
