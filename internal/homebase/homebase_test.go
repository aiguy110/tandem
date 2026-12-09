package homebase

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
)

func cfgFor(t *testing.T) config.Config {
	t.Helper()
	home := t.TempDir()
	return config.Config{Home: home, HomeBaseDir: filepath.Join(home, "home-base")}
}

func TestEnsureScaffoldsRepo(t *testing.T) {
	cfg := cfgFor(t)
	if err := Ensure(context.Background(), cfg, io.Discard); err != nil {
		t.Fatal(err)
	}

	agents, err := os.ReadFile(filepath.Join(cfg.HomeBaseDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("AGENTS.md missing: %v", err)
	}
	text := string(agents)
	for _, want := range []string{genBegin, genEnd, "Tandem home base", ".tandem/scripts", "## Skills", "~/.agents/skills", "~/.claude/skills", "a human approves any new MCP grant", authoredStarter} {
		if !strings.Contains(text, want) {
			t.Fatalf("AGENTS.md missing %q", want)
		}
	}

	// CLAUDE.md resolves to AGENTS.md (symlink or pointer).
	claude := filepath.Join(cfg.HomeBaseDir, "CLAUDE.md")
	if _, err := os.Lstat(claude); err != nil {
		t.Fatalf("CLAUDE.md missing: %v", err)
	}
	if target, err := os.Readlink(claude); err == nil && target != "AGENTS.md" {
		t.Fatalf("CLAUDE.md symlink = %q, want AGENTS.md", target)
	}

	if _, err := os.Stat(filepath.Join(cfg.HomeBaseDir, ".tandem", "scripts", "README.md")); err != nil {
		t.Fatalf(".tandem/scripts/README.md missing: %v", err)
	}
	// Skills are user-global (~/.agents/skills); the home base must not hold
	// a skills tree or per-harness bridges to one.
	for _, rel := range []string{
		"skills",
		filepath.Join(".claude", "skills"),
		filepath.Join(".codex", "skills"),
		"opencode.json",
		filepath.Join(".pi", "settings.json"),
	} {
		if _, err := os.Lstat(filepath.Join(cfg.HomeBaseDir, rel)); !os.IsNotExist(err) {
			t.Fatalf("%s should not be scaffolded (err=%v)", rel, err)
		}
	}

	if _, err := os.Stat(filepath.Join(cfg.HomeBaseDir, ".git")); err != nil {
		t.Fatalf("expected a git repo: %v", err)
	}
	gitFiles, err := exec.Command("git", "-C", cfg.HomeBaseDir, "ls-files").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	if !strings.Contains(string(gitFiles), "AGENTS.md") {
		t.Fatalf("initial commit missing AGENTS.md:\n%s", gitFiles)
	}
}

func TestEnsureIsIdempotentAndPreservesAuthored(t *testing.T) {
	cfg := cfgFor(t)
	ctx := context.Background()
	if err := Ensure(ctx, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}

	// Simulate a human/agent editing the authored region, plus skill files and
	// bridges left over from an older Tandem that scaffolded them.
	agentsPath := filepath.Join(cfg.HomeBaseDir, "AGENTS.md")
	orig, _ := os.ReadFile(agentsPath)
	authored := string(orig) + "\n\n## My custom section\nhand-written\n"
	if err := os.WriteFile(agentsPath, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]string{
		filepath.Join("skills", "README.md"):   "old readme",
		filepath.Join("skills", "my-skill.md"): "mine",
		"opencode.json":                        "{\"custom\": true}\n",
		filepath.Join(".pi", "settings.json"):  "{\"custom\": true}\n",
	}
	for rel, body := range legacy {
		path := filepath.Join(cfg.HomeBaseDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	claudeSkills := filepath.Join(cfg.HomeBaseDir, ".claude", "skills")
	if err := os.MkdirAll(filepath.Dir(claudeSkills), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../skills", claudeSkills); err != nil {
		t.Fatal(err)
	}

	// A second Ensure (e.g. next daemon boot) must not clobber authored content
	// or delete files an older version created.
	if err := Ensure(ctx, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(agentsPath)
	if !strings.Contains(string(after), "## My custom section") {
		t.Fatalf("authored section was clobbered")
	}
	for rel, body := range legacy {
		if b, err := os.ReadFile(filepath.Join(cfg.HomeBaseDir, rel)); err != nil || string(b) != body {
			t.Fatalf("existing %s was changed: %q (%v)", rel, b, err)
		}
	}
	if target, err := os.Readlink(claudeSkills); err != nil || target != "../skills" {
		t.Fatalf("existing .claude/skills symlink was changed: %q (%v)", target, err)
	}
}

func TestRegeneratesGeneratedBlockOnly(t *testing.T) {
	cfg := cfgFor(t)
	ctx := context.Background()
	if err := Ensure(ctx, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	agentsPath := filepath.Join(cfg.HomeBaseDir, "AGENTS.md")

	// Corrupt the generated block; a later Ensure should restore it while
	// leaving the authored starter intact.
	text, _ := os.ReadFile(agentsPath)
	broken := strings.Replace(string(text), "Tandem home base", "TAMPERED", 1)
	if err := os.WriteFile(agentsPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(ctx, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	restored, _ := os.ReadFile(agentsPath)
	if strings.Contains(string(restored), "TAMPERED") {
		t.Fatalf("generated block was not regenerated")
	}
	if !strings.Contains(string(restored), authoredStarter) {
		t.Fatalf("authored starter lost during regeneration")
	}
}

func TestLocalDocsLinkedWhenSourcePresent(t *testing.T) {
	cfg := cfgFor(t)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.TandemRoot = src

	block := renderGenerated(cfg)
	if !strings.Contains(block, filepath.Join(src, "docs")) {
		t.Fatalf("expected local docs path in generated block:\n%s", block)
	}
	if !strings.Contains(block, sourceRepoURL) {
		t.Fatalf("expected upstream URL in generated block")
	}
}

func TestEmptyHomeBaseDirIsNoop(t *testing.T) {
	if err := Ensure(context.Background(), config.Config{}, io.Discard); err != nil {
		t.Fatalf("empty HomeBaseDir should be a no-op, got %v", err)
	}
}
