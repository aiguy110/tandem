package updater

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sourceFixture is an upstream repository with a release tag and a clone of
// it laid out like a Tandem source checkout, using the real sync script and a
// stub build script that records it ran.
type sourceFixture struct {
	t        *testing.T
	upstream string
	checkout string
}

func newSourceFixture(t *testing.T) *sourceFixture {
	t.Helper()
	root := t.TempDir()
	f := &sourceFixture{t: t, upstream: filepath.Join(root, "upstream"), checkout: filepath.Join(root, "checkout")}
	f.git(root, "init", "--quiet", "--initial-branch=master", f.upstream)
	f.commit(f.upstream, "README", "v1")
	f.git(f.upstream, "tag", "v1.0.0")
	f.git(root, "clone", "--quiet", f.upstream, f.checkout)
	sync, err := os.ReadFile(filepath.Join("..", "..", syncUpstreamScript))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.checkout, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.checkout, syncUpstreamScript), sync, 0o755); err != nil {
		t.Fatal(err)
	}
	build := "#!/bin/sh\ngit rev-parse HEAD > built\n"
	if err := os.WriteFile(filepath.Join(f.checkout, buildDaemonScript), []byte(build), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.checkout, ".git", "info", "exclude"), []byte("/scripts/\n/built\n/tandem\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.checkout, "tandem"), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *sourceFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *sourceFixture) commit(dir, file, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.git(dir, "add", file)
	f.git(dir, "commit", "--quiet", "-m", content)
}

func (f *sourceFixture) built() string {
	data, err := os.ReadFile(filepath.Join(f.checkout, "built"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func TestSourceCheckoutFastForwardsToReleaseAndRebuilds(t *testing.T) {
	f := newSourceFixture(t)
	f.commit(f.upstream, "README", "v2")
	f.git(f.upstream, "tag", "v1.1.0")
	if dir, ok := SourceCheckout(filepath.Join(f.checkout, "tandem")); !ok || dir != f.checkout {
		t.Fatalf("SourceCheckout = %q, %v", dir, ok)
	}
	var log strings.Builder
	if err := updateSourceCheckout(context.Background(), f.checkout, "v1.1.0", &log); err != nil {
		t.Fatalf("update: %v\n%s", err, log.String())
	}
	want := f.git(f.upstream, "rev-parse", "HEAD")
	if got := f.git(f.checkout, "rev-parse", "HEAD"); got != want {
		t.Fatalf("checkout HEAD = %s, want upstream %s", got, want)
	}
	if got := f.built(); got != want {
		t.Fatalf("build ran at %q, want %s", got, want)
	}
}

func TestSourceCheckoutDivergedNeedsMerge(t *testing.T) {
	f := newSourceFixture(t)
	f.commit(f.upstream, "README", "v2")
	f.git(f.upstream, "tag", "v1.1.0")
	f.commit(f.checkout, "LOCAL", "local work")
	local := f.git(f.checkout, "rev-parse", "HEAD")
	var log strings.Builder
	err := updateSourceCheckout(context.Background(), f.checkout, "v1.1.0", &log)
	var diverged *DivergedError
	if !errors.As(err, &diverged) || diverged.Release != "v1.1.0" || diverged.Checkout != f.checkout || !strings.Contains(diverged.Detail, "1 local, 1 upstream") {
		t.Fatalf("err = %#v (%v)\n%s", err, err, log.String())
	}
	if got := f.git(f.checkout, "rev-parse", "HEAD"); got != local {
		t.Fatalf("diverged checkout moved to %s", got)
	}
	if f.built() != "" {
		t.Fatal("diverged checkout was rebuilt")
	}
}

func TestSourceCheckoutWithTrackedChangesIsNotUpdated(t *testing.T) {
	f := newSourceFixture(t)
	f.commit(f.upstream, "README", "v2")
	f.git(f.upstream, "tag", "v1.1.0")
	if err := os.WriteFile(filepath.Join(f.checkout, "README"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	err := updateSourceCheckout(context.Background(), f.checkout, "v1.1.0", &log)
	var diverged *DivergedError
	if err == nil || errors.As(err, &diverged) || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("err = %v\n%s", err, log.String())
	}
	if f.built() != "" {
		t.Fatal("checkout with uncommitted changes was rebuilt")
	}
}

func TestSourceCheckoutUpstreamWithoutReleaseFails(t *testing.T) {
	f := newSourceFixture(t)
	f.commit(f.upstream, "README", "v2")
	var log strings.Builder
	err := updateSourceCheckout(context.Background(), f.checkout, "v1.1.0", &log)
	if err == nil || !strings.Contains(err.Error(), "does not contain release v1.1.0") {
		t.Fatalf("err = %v\n%s", err, log.String())
	}
	if f.built() != "" {
		t.Fatal("checkout without the release was rebuilt")
	}
}
