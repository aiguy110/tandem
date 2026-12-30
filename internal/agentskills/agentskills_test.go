package agentskills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/paddler"
)

// The paddler.md example agents copy from must stay valid.
func TestPaddlerExampleParses(t *testing.T) {
	doc, err := files.ReadFile("tandem/references/paddlers.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(doc), "```markdown\n")
	example, _, ok := strings.Cut(rest, "```\n")
	if !ok {
		t.Fatal("no paddler.md example in references/paddlers.md")
	}
	m, err := paddler.Parse("nac-migration-shepherd", example)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.WakeSpec.Schedules) != 1 || len(m.WakeSpec.Triggers) != 1 {
		t.Fatalf("example wake = %+v", m.WakeSpec)
	}
}

func TestInstallRefreshesFilesAndLinksOnlyFreePaths(t *testing.T) {
	home, skills := t.TempDir(), filepath.Join(t.TempDir(), "skills")
	dst := filepath.Join(home, "skills", "tandem")
	if err := Install(home, skills); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(skills, "tandem")); err != nil || target != dst {
		t.Fatalf("link = %q, %v; want %q", target, err, dst)
	}
	proposal, err := os.ReadFile(filepath.Join(skills, "make-proposal", "SKILL.md"))
	if err != nil || !strings.HasPrefix(string(proposal), "---\nname: make-proposal\n") {
		t.Fatalf("make-proposal skill not discoverable through installed link: %v", err)
	}
	want, err := files.ReadFile("tandem/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	// A local edit and a file a newer release dropped are both undone.
	skill := filepath.Join(dst, "SKILL.md")
	stale := filepath.Join(dst, "references", "old.md")
	for _, path := range []string{skill, stale} {
		if err := os.WriteFile(path, []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Install(home, skills); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(skill); string(got) != string(want) {
		t.Fatal("reinstall kept a local edit to SKILL.md")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale file survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "references", "paddlers.md")); err != nil {
		t.Fatal(err)
	}

	// A user's own directory at the link path is never replaced.
	other := filepath.Join(t.TempDir(), "skills")
	own := filepath.Join(other, "tandem")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "SKILL.md"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Install(home, other); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(own, "SKILL.md")); string(got) != "mine" {
		t.Fatal("install replaced the user's own tandem skill")
	}
}
