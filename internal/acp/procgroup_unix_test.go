//go:build unix

package acp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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

func startGrandchildHelper(t *testing.T, mode string) (*Transport, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	cfg := Config{Command: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"},
		Env: append(os.Environ(), "TANDEM_ACP_HELPER="+mode, "TANDEM_ACP_GRANDCHILD_PID="+pidFile)}
	tr, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil && len(b) > 0 {
			pid, _ := strconv.Atoi(string(b))
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			return tr, pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("helper never reported its grandchild")
	return nil, 0
}

func processGone(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return syscall.Kill(pid, 0) != nil
	}
	// A zombie awaiting its reaper (the test process, here) is already dead.
	fields := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d outlived its ACP child", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCloseStopsChildProcessGroup(t *testing.T) {
	tr, pid := startGrandchildHelper(t, "grandchild")
	start := time.Now()
	_ = tr.Close()
	if elapsed := time.Since(start); elapsed > stopGracePeriod+2*time.Second {
		t.Fatalf("Close took %s", elapsed)
	}
	waitGone(t, pid)
}

func TestChildExitReapsLeftoverProcessGroup(t *testing.T) {
	tr, pid := startGrandchildHelper(t, "grandchild-exit")
	_ = tr.Wait()
	waitGone(t, pid)
}
