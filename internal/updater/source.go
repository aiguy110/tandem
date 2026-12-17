package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Source checkouts (the daemon built by scripts/build-daemon.sh in a Git clone)
// update by fast-forwarding the checkout and rebuilding it rather than by
// replacing ./tandem with a release binary, which the next source build would
// overwrite with the older tree.
const (
	syncUpstreamScript = "scripts/sync-upstream.sh"
	buildDaemonScript  = "scripts/build-daemon.sh"
)

// Exit statuses of scripts/sync-upstream.sh.
const (
	syncDiverged = 3
	syncBlocked  = 4
)

// DivergedError reports a source checkout whose branch has local commits its
// upstream lacks, so the release cannot be reached by a fast-forward.
type DivergedError struct {
	Checkout string
	Release  string
	Detail   string
}

func (e *DivergedError) Error() string {
	return fmt.Sprintf("%s: %s", e.Checkout, e.Detail)
}

// SourceCheckout returns the Git checkout executable was built in, if it is
// the ./tandem of a source checkout with Tandem's build scripts.
func SourceCheckout(executable string) (string, bool) {
	if executable == "" {
		return "", false
	}
	target, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", false
	}
	dir := filepath.Dir(target)
	for _, required := range []string{".git", syncUpstreamScript, buildDaemonScript} {
		if _, err := os.Stat(filepath.Join(dir, required)); err != nil {
			return "", false
		}
	}
	return dir, true
}

// updateSourceCheckout fast-forwards dir to its upstream branch, checks that the
// result contains release, and rebuilds ./tandem while this daemon keeps
// running. The restart that runs the new build is left to the caller.
func updateSourceCheckout(ctx context.Context, dir, release string, log io.Writer) error {
	slog.Info("source checkout update starting", "checkout", dir, "release", release)
	var syncErr bytes.Buffer
	sync := exec.CommandContext(ctx, filepath.Join(dir, syncUpstreamScript))
	sync.Dir = dir
	sync.Stdout = log
	sync.Stderr = io.MultiWriter(log, &syncErr)
	if err := sync.Run(); err != nil {
		detail := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(syncErr.String()), "sync-upstream: "))
		if detail == "" {
			detail = err.Error()
		}
		var exit *exec.ExitError
		code := -1
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		slog.Warn("source checkout fast-forward failed", "checkout", dir, "release", release, "exit_code", code, "detail", detail)
		if code == syncDiverged {
			return &DivergedError{Checkout: dir, Release: release, Detail: detail}
		}
		return fmt.Errorf("update source checkout %s: %s", dir, detail)
	}
	contains := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", "refs/tags/"+release, "HEAD")
	contains.Dir = dir
	if err := contains.Run(); err != nil {
		slog.Warn("source checkout does not contain release after fast-forward", "checkout", dir, "release", release, "error", err)
		return fmt.Errorf("%s does not contain release %s after fast-forwarding to its upstream branch", dir, release)
	}
	build := exec.CommandContext(ctx, filepath.Join(dir, buildDaemonScript))
	build.Dir = dir
	build.Stdout = log
	build.Stderr = log
	if err := build.Run(); err != nil {
		slog.Error("source checkout build failed", "checkout", dir, "release", release, "error", err)
		return fmt.Errorf("build %s: %w", dir, err)
	}
	slog.Info("source checkout updated and rebuilt", "checkout", dir, "release", release)
	fmt.Fprintf(log, "tandem: updated source checkout %s to %s and rebuilt ./tandem\n", dir, release)
	return nil
}
