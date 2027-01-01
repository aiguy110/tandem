package homebase

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const policyPath = ".tandem/scripts/policy.ts"

type shippedHome struct {
	t   *testing.T
	dir string
}

func newShippedHome(t *testing.T) shippedHome {
	cfg := cfgFor(t)
	if err := Ensure(t.Context(), cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	return shippedHome{t, cfg.HomeBaseDir}
}

func (h shippedHome) install(version, source string) ShippedInstall {
	h.t.Helper()
	result, err := InstallShipped(h.t.Context(), h.dir, version, map[string][]byte{policyPath: []byte(source)})
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (h shippedHome) write(name, source string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(source), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h shippedHome) want(name, source string) {
	h.t.Helper()
	got, err := os.ReadFile(filepath.Join(h.dir, name))
	if err != nil || string(got) != source {
		h.t.Fatalf("%s = %q (%v), want %q", name, got, err, source)
	}
}

func (h shippedHome) git(args ...string) string {
	h.t.Helper()
	out, err := (shippedRepo{ctx: h.t.Context(), dir: h.dir}).git(args...)
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func lines(first, last string) string { return first + "\na\nb\nc\nd\n" + last + "\n" }

func TestInstallShippedKeepsTheUsersChanges(t *testing.T) {
	h := newShippedHome(t)
	one, two := lines("one", "end"), lines("two", "end")
	first := h.install("v1", one)
	if !first.Published || !first.Merged || !first.IsShipped([]byte(one)) || first.IsShipped([]byte(two)) {
		t.Fatalf("first = %+v", first)
	}
	h.want(policyPath, one)
	head := h.git("rev-parse", "HEAD")
	if again := h.install("v1.1", one); again.Published || again.Merged || h.git("rev-parse", "HEAD") != head {
		t.Fatalf("an unchanged version did something: %+v", again)
	}

	// Work of others in the checkout, staged or not, is left alone; an
	// uncommitted change of the script itself is merged.
	h.write("AGENTS.md", "mine\n")
	h.write("staged.md", "staged\n")
	h.git("add", "staged.md")
	h.write(policyPath, lines("one", "my end"))
	if second := h.install("v2", two); !second.Merged || !second.IsShipped([]byte(one)) || !second.IsShipped([]byte(two)) {
		t.Fatalf("second = %+v", second)
	}
	h.want(policyPath, lines("two", "my end"))
	h.want("AGENTS.md", "mine\n")
	if status := h.git("status", "--porcelain"); status != "M AGENTS.md\nA  staged.md" {
		t.Fatalf("status = %q", status)
	}
	if files := h.git("ls-tree", "-r", "--name-only", shippedBranch); files != policyPath {
		t.Fatalf("shipped branch holds %q", files)
	}
}

func TestInstallShippedLeavesAConflictToTheUser(t *testing.T) {
	h := newShippedHome(t)
	h.install("v1", lines("one", "end"))
	mine := lines("my one", "end")
	h.write(policyPath, mine)
	head := h.git("rev-parse", "HEAD")
	three := lines("three", "end")
	if result := h.install("v3", three); !result.Published || result.Merged || strings.Join(result.Conflicts, " ") != policyPath {
		t.Fatalf("result = %+v", result)
	}
	h.want(policyPath, mine)
	if h.git("rev-parse", "HEAD") != head {
		t.Fatal("the home base moved")
	}
	if again := h.install("v3", three); again.Published || len(again.Conflicts) != 1 {
		t.Fatalf("again = %+v", again)
	}

	// Once someone merges the branch, the next update merges by itself again.
	h.git("commit", "-m", "mine", "--", policyPath)
	h.git("merge", "-X", "ours", "-m", "resolve", shippedBranch)
	if result := h.install("v4", lines("three", "new end")); !result.Merged || len(result.Conflicts) != 0 {
		t.Fatalf("result = %+v", result)
	}
	h.want(policyPath, lines("my one", "new end"))
}

func TestInstallShippedKeepsADeletedScriptDeleted(t *testing.T) {
	h := newShippedHome(t)
	h.install("v1", "one\n")
	if err := os.Remove(filepath.Join(h.dir, policyPath)); err != nil {
		t.Fatal(err)
	}
	h.install("v2", "two\n")
	if _, err := os.Stat(filepath.Join(h.dir, policyPath)); !os.IsNotExist(err) {
		t.Fatalf("the script came back: %v", err)
	}
}

func TestShippedConflictsLeavesTheHomeBaseAlone(t *testing.T) {
	h := newShippedHome(t)
	h.install("v1", lines("one", "end"))
	mine := lines("my one", "end")
	h.write(policyPath, mine)
	head := h.git("rev-parse", "HEAD")
	check := func(version, source string) []string {
		t.Helper()
		conflicts, err := ShippedConflicts(t.Context(), h.dir, version, map[string][]byte{policyPath: []byte(source)})
		if err != nil {
			t.Fatal(err)
		}
		h.want(policyPath, mine)
		if h.git("rev-parse", "HEAD") != head {
			t.Fatal("the home base moved")
		}
		return conflicts
	}
	two, three := lines("one", "new end"), lines("three", "end")
	if conflicts := check("v2", two); len(conflicts) != 0 {
		t.Fatalf("conflicts = %v", conflicts)
	}
	if conflicts := check("v3", three); len(conflicts) != 1 || conflicts[0] != policyPath {
		t.Fatalf("conflicts = %v", conflicts)
	}
	// The version is there to merge, and starting it still finds the conflict.
	if got := h.git("show", shippedBranch+":"+policyPath); got != strings.TrimSpace(three) {
		t.Fatalf("shipped = %q", got)
	}
	if result := h.install("v3", three); result.Published || len(result.Conflicts) != 1 {
		t.Fatalf("result = %+v", result)
	}
}
