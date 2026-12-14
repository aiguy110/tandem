package runtimeinstall

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	tandem "github.com/aiguy110/tandem"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
)

func TestEnsureAgentUnknownAgentIsNoop(t *testing.T) {
	cfg := config.Config{RuntimeRoot: t.TempDir()}
	var log bytes.Buffer
	if err := EnsureAgent(context.Background(), cfg, "some-custom-agent", &log); err != nil {
		t.Fatalf("EnsureAgent for unknown agent = %v, want nil", err)
	}
	if log.Len() != 0 {
		t.Fatalf("expected no log output for unknown agent, got %q", log.String())
	}
}

func TestEnsureHistoryStagesEmbeddedRuntimeWithoutInstalling(t *testing.T) {
	root := t.TempDir()
	// PATH is empty: staging must not need any package manager, since Bun runs
	// the importer TypeScript directly.
	t.Setenv("PATH", "")
	cfg := config.Config{RuntimeRoot: root}
	var log bytes.Buffer
	if err := EnsureHistory(context.Background(), cfg, &log); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string][]byte{
		filepath.Join("history", "sdk.ts"):                   tandem.RuntimeHistorySDK,
		filepath.Join("history", "runner.ts"):                tandem.RuntimeHistoryRunner,
		filepath.Join("history", "importers", "common.ts"):   tandem.RuntimeHistoryImporterCommon,
		filepath.Join("history", "importers", "claude.ts"):   tandem.RuntimeHistoryImporterClaude,
		filepath.Join("history", "importers", "codex.ts"):    tandem.RuntimeHistoryImporterCodex,
		filepath.Join("history", "importers", "pi.ts"):       tandem.RuntimeHistoryImporterPi,
		filepath.Join("history", "importers", "omp.ts"):      tandem.RuntimeHistoryImporterOMP,
		filepath.Join("history", "importers", "opencode.ts"): tandem.RuntimeHistoryImporterOpenCode,
		"tsconfig.json": tandem.RuntimeTSConfig,
	} {
		got, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s did not match embedded source", rel)
		}
	}
	if log.Len() != 0 {
		t.Fatalf("unexpected install log: %q", log.String())
	}
}

func TestEnsureAgentFastPathSkipsInstallWhenAlreadyPresent(t *testing.T) {
	root := t.TempDir()
	distRel := agentPins["claude"].dist
	distPath := filepath.Join(root, distRel)
	if err := os.MkdirAll(filepath.Dir(distPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(distPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}

	// PATH is empty so any attempt to shell out to bun would fail loudly,
	// proving the fast path never calls it.
	t.Setenv("PATH", "")
	cfg := config.Config{RuntimeRoot: root, Browser: config.BrowserConfig{MCPEnabled: false}}
	var log bytes.Buffer
	if err := EnsureAgent(context.Background(), cfg, "claude", &log); err != nil {
		t.Fatalf("EnsureAgent fast path = %v, want nil", err)
	}
	if log.Len() != 0 {
		t.Fatalf("expected no log output on the fast path, got %q", log.String())
	}
}

func TestLockfileRoundTripAndEntryPoint(t *testing.T) {
	root := t.TempDir()
	want := Lockfile{Version: 1, Agents: map[string]LockedAgent{"codex": {Package: "@agentclientprotocol/codex-acp", Version: "1.9.0", Path: filepath.Join(root, "agents", "codex", "1.9.0")}}}
	if err := writeLock(root, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agents["codex"].Version != "1.9.0" {
		t.Fatalf("lock=%#v", got)
	}
	entry, ok := EntryPoint("codex", &agentadapter.Distribution{Path: got.Agents["codex"].Path})
	if !ok || entry != filepath.Join(got.Agents["codex"].Path, agentPins["codex"].dist) {
		t.Fatalf("entry=%q ok=%v", entry, ok)
	}
}

func TestManagedLaunchOnlyMatchesManagedEntryPoints(t *testing.T) {
	entry := filepath.Join("/runtime", "agents", "omp", "18.11.1", agentPins["omp"].dist)
	for _, c := range []struct {
		agent string
		args  []string
		want  bool
	}{
		{"omp", []string{entry, "acp"}, true},
		{"omp", []string{"/fixtures/runtime/node_modules/@oh-my-pi/pi-coding-agent/dist/cli.js", "acp"}, true},
		{"omp", []string{"acp"}, false},
		{"omp", nil, false},
		{"claude", []string{"/custom/claude-wrapper.js"}, false},
		{"custom", []string{entry}, false},
	} {
		if got := ManagedLaunch(c.agent, c.args); got != c.want {
			t.Errorf("ManagedLaunch(%s, %v) = %v, want %v", c.agent, c.args, got, c.want)
		}
	}
}
