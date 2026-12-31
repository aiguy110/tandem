package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type catalogGolden struct {
	DefaultAgent   string             `json:"defaultAgent"`
	DefaultHarness string             `json:"defaultHarness,omitempty"`
	Agents         map[string]Agent   `json:"agents"`
	Harnesses      map[string]Harness `json:"harnesses"`
}

func options(t *testing.T, env map[string]string) Options {
	t.Helper()
	home := t.TempDir()
	if env == nil {
		env = map[string]string{}
	}
	env["TANDEM_HOME"] = home
	return Options{Env: env, HomeDir: "/fixtures/user", RuntimeRoot: "/fixtures/tandem/runtime", TandemRoot: "/fixtures/tandem"}
}

func TestDefaultsAndEnvironment(t *testing.T) {
	o := options(t, map[string]string{
		"TANDEM_BUN_CMD": "/fixtures/bin/bun", "TANDEM_BIND": "0.0.0.0", "TANDEM_PORT": "8123", "TANDEM_DASHBOARD_PORT": "8124",
		"TANDEM_UI_DIR": "/ui", "TANDEM_PROJECT_ROOTS": filepath.Join("", "one") + string(os.PathListSeparator) + filepath.Join("", "two"),
		"TANDEM_DIR_SCAN_DEPTH": "3", "TANDEM_BROWSER_DRIVER": "steel", "TANDEM_BROWSER_MCP": "off",
		"TANDEM_CHROMIUM_EXECUTABLE": "/fixtures/bin/chromium",
		"STEEL_BASE_URL":             "https://steel.invalid", "STEEL_API_KEY": "secret", "STEEL_SESSION_OPTIONS": `{"width":1280}`,
		"TANDEM_ACP_CMD": `["mock","--stdio"]`, "TANDEM_ACP_CMD_CODEX": "codex-custom --acp",
		"TANDEM_RESUME_CMD_OMP": `["omp-custom","--resume","{sessionId}"]`,
	})
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "0.0.0.0" || c.Port != 8123 || c.DashboardPort != 8124 || c.DirScanDepth != 3 || c.UIDir != "/ui" {
		t.Fatalf("environment not applied: %+v", c)
	}
	if c.ACP.Default != "claude" || c.SetupAgent != "omp" || len(c.Agents) != 4 || c.Agents["claude"].Name != "Claude" ||
		c.Agents["opencode"].Name != "OpenCode" || c.Agents["omp"].Name != "Oh My Pi" {
		t.Fatalf("shipped catalog not loaded: %+v", c.Agents)
	}
	if c.Agents["claude"].ACP.Cmd != "/fixtures/bin/bun" {
		t.Fatalf("explicit bun launcher = %q", c.Agents["claude"].ACP.Cmd)
	}
	if omp := c.Agents["omp"]; omp.ACP == nil || omp.ACP.Cmd != "/fixtures/bin/bun" || len(omp.ACP.Args) != 4 || omp.ACP.Args[1] != "acp" || omp.ACP.Args[3] != "/fixtures/tandem/runtime/omp/tandem-inference.ts" {
		t.Fatalf("omp launches its built-in ACP server on bun: %+v", omp.ACP)
	}
	if omp := c.Agents["omp"].ACP; !omp.FSReadDisabled || omp.FSWriteDisabled {
		t.Fatalf("omp must read on disk but keep writes routed through Tandem: %+v", omp)
	}
	if claude := c.Agents["claude"].ACP; claude.FSReadDisabled || claude.FSWriteDisabled {
		t.Fatalf("acp.fs defaults to both capabilities: %+v", claude)
	}
	if c.Agents["codex"].ACP.Cmd != "codex-custom" || c.Agents["omp"].Terminal.Cmd != "omp-custom" {
		t.Fatalf("legacy overrides missing: %+v", c.Agents)
	}
	if c.ACP.Override == nil || c.ACP.Override.Cmd != "mock" {
		t.Fatalf("global ACP override missing: %+v", c.ACP.Override)
	}
	if c.Browser.Driver != "steel" || c.Browser.MCPEnabled || c.Browser.SteelSessionOptions["width"] != float64(1280) {
		t.Fatalf("browser env missing: %+v", c.Browser)
	}
	if c.Browser.ChromiumExecutable != "/fixtures/bin/chromium" {
		t.Fatalf("explicit chromium executable missing: %+v", c.Browser)
	}
	if c.Browser.JSRuntime != "/fixtures/bin/bun" || c.Browser.PlaywrightMCPCLI != "/fixtures/tandem/runtime/node_modules/@playwright/mcp/cli.js" {
		t.Fatalf("browser MCP tool runtime missing: %+v", c.Browser)
	}
	if c.DBPath != filepath.Join(c.Home, "tandem.db") || c.TokenPath != filepath.Join(c.Home, "token") {
		t.Fatalf("home derivation incorrect: %+v", c)
	}
}

func TestPublicURL(t *testing.T) {
	o := options(t, nil)
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte("settings:\n  publicUrl: https://host.example/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil || c.PublicURL != "https://host.example" {
		t.Fatalf("got %q, %v", c.PublicURL, err)
	}
	o.Env["TANDEM_PUBLIC_URL"] = "http://host.example"
	if _, err := LoadWithOptions(o); err == nil || !strings.Contains(err.Error(), "publicUrl") {
		t.Fatalf("plain HTTP: %v", err)
	}
}

func TestDashboardURL(t *testing.T) {
	for raw, want := range map[string]string{
		"": "", "https://host.example:8455/": "https://host.example:8455", "https://host.example": "https://host.example",
	} {
		c, err := LoadWithOptions(options(t, map[string]string{"TANDEM_DASHBOARD_URL": raw}))
		if err != nil || c.DashboardURL != want {
			t.Errorf("%q: got %q, %v; want %q", raw, c.DashboardURL, err, want)
		}
	}
	for _, raw := range []string{"http://host.example", "host.example", "https://", "https://host.example/sub", "https://host.example?x=1", "https://me@host.example"} {
		if _, err := LoadWithOptions(options(t, map[string]string{"TANDEM_DASHBOARD_URL": raw})); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
}

func TestDefaultVoicePreparationInstructionsExpandTechnicalNotation(t *testing.T) {
	instructions := DefaultVoicePreparationInstructions
	if len(strings.Fields(instructions)) >= 160 {
		t.Fatalf("default voice instructions should remain concise: %d words", len(strings.Fields(instructions)))
	}
	for _, want := range []string{
		"symbols, and compact technical notation as their natural spoken forms",
		"MiB/token",
		"megabytes per token",
		"never respond to it",
		"Do not summarize, shorten, expand, or reorder",
	} {
		if !strings.Contains(instructions, want) {
			t.Errorf("default voice instructions missing %q: %q", want, instructions)
		}
	}
}

func TestSettingsFilePrecedence(t *testing.T) {
	o := options(t, nil)
	home := o.Env["TANDEM_HOME"]
	s := Settings{
		ProjectRoots:  []string{"/work/a", "/work/b"},
		Bind:          "0.0.0.0",
		Port:          9000,
		BrowserDriver: "steel",
		SteelBaseURL:  "https://steel.example",
		SteelAPIKey:   "file-secret",
		Bun:           BunSettings{Mode: "managed", Version: "1.3.20"},
		LanguageModel: LanguageModelSettings{Endpoint: "http://clean/v1/chat/completions", APIKey: "clean-secret", Model: "cleaner"},
		Voice:         VoiceSettings{Enabled: true, TTSEndpoint: "http://speak/v1/audio/speech", TTSAPIKey: "tts-secret", TTSModel: "speaker", TTSVoice: "voice", TTSFormat: "wav"},
	}
	if err := SaveSettings(home, s); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ConfigFilePath(home))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %o, want 600", info.Mode().Perm())
	}
	got, err := LoadSettings(home)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, s) {
		t.Fatalf("round-trip settings = %+v, want %+v", got, s)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "0.0.0.0" || c.Port != 9000 || c.Browser.Driver != "steel" || c.Browser.SteelBaseURL != "https://steel.example" || c.Browser.SteelAPIKey != "file-secret" {
		t.Fatalf("settings not applied: host=%q port=%d browser=%+v", c.Host, c.Port, c.Browser)
	}
	if !reflect.DeepEqual(c.ProjectRoots, []string{"/work/a", "/work/b", c.HomeBaseDir}) {
		t.Fatalf("project roots = %v", c.ProjectRoots)
	}
	if c.LanguageModel.Model != "cleaner" || c.LanguageModel.Endpoint != "http://clean/v1/chat/completions" || !c.Voice.Enabled || c.Voice.TTSVoice != "voice" || c.Voice.TTSFormat != "wav" {
		t.Fatalf("language/voice settings not applied: language=%+v voice=%+v", c.LanguageModel, c.Voice)
	}
	redacted := Redacted(c)
	if redacted.LanguageModel.APIKey != "[REDACTED]" || redacted.Voice.TTSAPIKey != "[REDACTED]" {
		t.Fatalf("language/voice credentials not redacted: language=%+v voice=%+v", redacted.LanguageModel, redacted.Voice)
	}
	wantBun := ManagedBunPath(filepath.Join(home, "bun"))
	if !c.Bun.Managed || c.Bun.Version != "1.3.20" || c.Bun.Command != wantBun {
		t.Fatalf("managed bun not resolved: %+v", c.Bun)
	}
	if c.Agents["claude"].ACP.Cmd != wantBun {
		t.Fatalf("managed bun not fed into acp {bun}: %q", c.Agents["claude"].ACP.Cmd)
	}
}

func TestHomeBaseRootAlwaysSurfaced(t *testing.T) {
	o := options(t, map[string]string{"TANDEM_PROJECT_ROOTS": "/env/root"})
	home := o.Env["TANDEM_HOME"]
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	wantHomeBase := filepath.Join(home, "home-base")
	if c.HomeBaseDir != wantHomeBase {
		t.Fatalf("HomeBaseDir = %q, want %q", c.HomeBaseDir, wantHomeBase)
	}
	if !reflect.DeepEqual(c.ProjectRoots, []string{"/env/root", wantHomeBase}) {
		t.Fatalf("home base not appended to roots: %v", c.ProjectRoots)
	}
	// The home base is registered by its exact path, never TANDEM_HOME, so the
	// spawn-palette scan can never reach the daemon's own worktrees dir.
	for _, root := range c.ProjectRoots {
		if root == home || root == c.WorktreesDir {
			t.Fatalf("scan root %q would expose internal $TANDEM_HOME contents", root)
		}
	}
}

func TestHomeBaseRootDeduped(t *testing.T) {
	o := options(t, nil)
	home := o.Env["TANDEM_HOME"]
	homeBase := filepath.Join(home, "home-base")
	// A user who already lists the home base must not get it twice.
	o.Env["TANDEM_PROJECT_ROOTS"] = homeBase
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.ProjectRoots, []string{homeBase}) {
		t.Fatalf("home base duplicated in roots: %v", c.ProjectRoots)
	}
}

func TestEnvOverridesSettings(t *testing.T) {
	o := options(t, map[string]string{
		"TANDEM_PORT": "7000", "TANDEM_BIND": "10.0.0.1",
		"TANDEM_PROJECT_ROOTS": "/env/root", "TANDEM_BUN_CMD": "/env/bin/bun",
		"TANDEM_VOICE_ENABLED": "true", "TANDEM_LANGUAGE_MODEL_ENDPOINT": "http://env/clean",
		"TANDEM_LANGUAGE_MODEL_MODEL": "env-cleaner", "TANDEM_VOICE_TTS_ENDPOINT": "http://env/speak",
		"TANDEM_VOICE_TTS_MODEL": "env-tts", "TANDEM_VOICE_TTS_VOICE": "env-voice",
	})
	home := o.Env["TANDEM_HOME"]
	if err := SaveSettings(home, Settings{Port: 9000, Bind: "0.0.0.0", ProjectRoots: []string{"/file/root"}, Bun: BunSettings{Mode: "managed"}}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 7000 || c.Host != "10.0.0.1" {
		t.Fatalf("env did not override settings: port=%d host=%q", c.Port, c.Host)
	}
	if !reflect.DeepEqual(c.ProjectRoots, []string{"/env/root", c.HomeBaseDir}) {
		t.Fatalf("env roots not applied: %v", c.ProjectRoots)
	}
	if c.Bun.Managed || c.Bun.Command != "/env/bin/bun" {
		t.Fatalf("TANDEM_BUN_CMD should force system bun: %+v", c.Bun)
	}
	if !c.Voice.Enabled || c.LanguageModel.Model != "env-cleaner" || c.Voice.TTSModel != "env-tts" || c.Voice.TTSVoice != "env-voice" {
		t.Fatalf("language/voice environment overrides missing: language=%+v voice=%+v", c.LanguageModel, c.Voice)
	}
}

func TestLegacyVoiceCleanupSettingsMigrateToSharedLanguageModel(t *testing.T) {
	o := options(t, nil)
	home := o.Env["TANDEM_HOME"]
	if err := SaveSettings(home, Settings{Voice: VoiceSettings{
		Enabled: true, LegacyCleanupEndpoint: "http://legacy/clean", LegacyCleanupAPIKey: "legacy-key", LegacyCleanupModel: "legacy-model",
		TTSEndpoint: "http://legacy/speech", TTSModel: "tts", TTSVoice: "voice",
	}}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.LanguageModel.Endpoint != "http://legacy/clean" || c.LanguageModel.APIKey != "legacy-key" || c.LanguageModel.Model != "legacy-model" {
		t.Fatalf("legacy language model = %+v", c.LanguageModel)
	}
}

func TestOverlayExpansionProfilesAndPartialAgentMerge(t *testing.T) {
	o := options(t, map[string]string{"TANDEM_BUN_CMD": "/fixtures/bin/bun"})
	config := `
defaults: {agent: custom, harness: custom-fast, setupAgent: claude}
agents:
  claude:
    name: Renamed Claude
  custom:
    name: Custom Agent
    acp:
      command: "{node}"
      args: ["{runtimeRoot}/mock.mjs", "{tandemRoot}"]
      env: {HOME_PATH: "{home}"}
    history:
      parser: "{runtimeRoot}/history/custom.ts"
      args: ["--root", "{home}"]
      env: {CUSTOM_TOKEN: "secret"}
      resume: terminal
harnesses:
  custom-fast:
    agent: custom
    name: Custom Fast
    acpArgs: [--fast]
    terminalArgs: []
`
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.ACP.Default != "custom" || c.DefaultHarness != "custom-fast" || c.SetupAgent != "claude" {
		t.Fatalf("defaults = %q/%q/%q", c.ACP.Default, c.DefaultHarness, c.SetupAgent)
	}
	if c.Agents["claude"].ACP == nil || c.Agents["claude"].Terminal == nil || c.Agents["claude"].Name != "Renamed Claude" {
		t.Fatalf("partial overlay did not inherit: %+v", c.Agents["claude"])
	}
	custom := c.Agents["custom"].ACP
	if custom.Cmd != "/fixtures/bin/bun" || custom.Args[0] != "/fixtures/tandem/runtime/mock.mjs" || custom.Env["HOME_PATH"] != c.Home {
		t.Fatalf("placeholders not expanded: %+v", custom)
	}
	history := c.Agents["custom"].History
	if history == nil || history.Parser != "/fixtures/tandem/runtime/history/custom.ts" ||
		!history.Enabled || history.Resume != "terminal" ||
		!reflect.DeepEqual(history.Args, []string{"--root", c.Home}) ||
		history.Env["CUSTOM_TOKEN"] != "secret" {
		t.Fatalf("history config not resolved: %+v", history)
	}
	if got := Redacted(c).Agents["custom"].History.Env["CUSTOM_TOKEN"]; got != "[REDACTED]" {
		t.Fatalf("history environment not redacted: %q", got)
	}
	if !reflect.DeepEqual(c.Harnesses["custom-fast"].ACPArgs, []string{"--fast"}) {
		t.Fatalf("harness not loaded: %+v", c.Harnesses)
	}
}

func TestDisabledAgentIsRemovedFromCatalog(t *testing.T) {
	o := options(t, map[string]string{"TANDEM_BUN_CMD": "/fixtures/bin/bun"})
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte("agents:\n  pi:\n    enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Agents["pi"]; ok {
		t.Fatal("disabled agent still in catalog")
	}
	if _, ok := c.Agents["omp"]; !ok {
		t.Fatal("other shipped agents should remain")
	}
}

func TestInvalidConfiguration(t *testing.T) {
	tests := []struct{ name, body, contains string }{
		{"malformed YAML", "agents: [", "invalid"},
		{"missing command", "agents:\n  broken:\n    acp:\n      args: []\n", "agents.broken.acp.command must be a non-empty string"},
		{"non-boolean enabled", "agents:\n  pi:\n    enabled: nope\n", "agents.pi.enabled must be a boolean"},
		{"bad argument list", "agents:\n  broken:\n    terminal:\n      command: node\n      startArgs: nope\n", "agents.broken.terminal.startArgs must be an array of strings"},
		{"bad environment", "agents:\n  broken:\n    acp:\n      command: node\n      env: {COUNT: 3}\n", "agents.broken.acp.env must be a mapping of string values"},
		{"non-boolean acp fs", "agents:\n  broken:\n    acp:\n      command: node\n      fs: {readTextFile: \"no\"}\n", "agents.broken.acp.fs.readTextFile must be a boolean"},
		{"unknown acp fs key", "agents:\n  broken:\n    acp:\n      command: node\n      fs: {readTextFiles: false}\n", `agents.broken.acp.fs has unknown key "readTextFiles"`},
		{"relative history parser", "agents:\n  broken:\n    terminal: {command: x}\n    history: {parser: relative.ts}\n", "history.parser must resolve to an absolute path"},
		{"bad history resume", "agents:\n  broken:\n    terminal: {command: x}\n    history: {parser: /tmp/x.ts, resume: magic}\n", "history.resume must be auto, acp, or terminal"},
		{"bad history enabled", "agents:\n  broken:\n    terminal: {command: x}\n    history: {parser: /tmp/x.ts, enabled: yes-please}\n", "history.enabled must be a boolean"},
		{"unknown harness agent", "harnesses:\n  bad: {agent: missing}\n", "harnesses.bad references unknown agent: missing"},
		{"unknown default harness", "defaults: {harness: absent}\n", "defaults.harness references unknown harness: absent"},
		{"unknown setup agent", "defaults: {setupAgent: absent}\n", "defaults.setupAgent references unknown agent: absent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := options(t, nil)
			if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte(tt.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadWithOptions(o)
			if err == nil || !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("error = %v, want containing %q", err, tt.contains)
			}
		})
	}
	for _, env := range []map[string]string{{"TANDEM_PORT": "nope"}, {"STEEL_SESSION_OPTIONS": "[]"}} {
		o := options(t, env)
		if _, err := LoadWithOptions(o); err == nil {
			t.Fatalf("LoadWithOptions(%v) succeeded", env)
		}
	}
}

func TestExecutableResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable mode test")
	}
	bin := t.TempDir()
	executable := filepath.Join(bin, "agent-cli")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := options(t, map[string]string{"PATH": bin, "TANDEM_BUN_CMD": "agent-cli"})
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Agents["claude"].ACP.Cmd; got != executable {
		t.Fatalf("resolved command = %q, want %q", got, executable)
	}
}

func TestEnsureTokenCreationReuseAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "token")
	token, err := EnsureToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 64 {
		t.Fatalf("token length = %d, want 64", len(token))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode = %o", info.Mode().Perm())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := EnsureToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if again != token {
		t.Fatalf("token was not reused")
	}
	info, _ = os.Stat(path)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("reused token mode = %o", info.Mode().Perm())
	}
}

func TestResolveTurnTriage(t *testing.T) {
	shared := LanguageModelConfig{Endpoint: "https://openrouter.ai/api/v1/chat/completions", APIKey: "k"}
	got, err := resolveTurnTriage(TurnTriageSettings{Enabled: true}, shared, Sources{})
	if err != nil || got.Backend != TurnTriageEndpoint || got.APIKey != "k" || got.Model != "baseten/elephant-1" || got.Timeout != 0 {
		t.Fatalf("default = %+v, %v", got, err)
	}
	got, err = resolveTurnTriage(TurnTriageSettings{Backend: "inference", Model: "elephant-1"}, shared, Sources{})
	if err != nil || got.Endpoint != "" || got.APIKey != "" || got.Timeout != 5*time.Minute {
		t.Fatalf("inference = %+v, %v", got, err)
	}
	if got, err = resolveTurnTriage(TurnTriageSettings{Timeout: "3m"}, shared, Sources{}); err != nil || got.Timeout != 3*time.Minute {
		t.Fatalf("timeout = %+v, %v", got, err)
	}
	for name, s := range map[string]TurnTriageSettings{
		"unknown backend":         {Backend: "local"},
		"inference without model": {Backend: "inference"},
		"inference with endpoint": {Backend: "inference", Model: "m", Endpoint: "http://gpu"},
		"inference with billing":  {Backend: "inference", Model: "m", Billing: "local"},
		"unparsable timeout":      {Timeout: "3"},
		"timeout too short":       {Timeout: "0s"},
		"timeout too long":        {Timeout: "11m"},
	} {
		if _, err := resolveTurnTriage(s, shared, Sources{}); err == nil {
			t.Errorf("%s: accepted %+v", name, s)
		}
	}
	c := Config{Inference: InferenceConfig{Decisions: []ModelProvider{{Model: "m", APIKey: "secret", Headers: map[string]string{"X-Key": "secret"}}}}}
	redacted, original := Redacted(c).Inference.Decisions[0], c.Inference.Decisions[0]
	if redacted.APIKey != "[REDACTED]" || redacted.Headers["X-Key"] != "[REDACTED]" || original.APIKey != "secret" || original.Headers["X-Key"] != "secret" {
		t.Error("inference keys and headers must be redacted in the copy only")
	}
}

func TestBillingIsValidatedWhereverItIsSet(t *testing.T) {
	for _, setting := range []string{
		"languageModel: {billing: %s}",
		"voice: {ttsBilling: %s}",
		"turnTriage: {billing: %s}",
		"inference: {embeddings: [{model: m, endpoint: 'http://gpu/v1', billing: %s}]}",
	} {
		for billing, valid := range map[string]bool{"local": true, "subscription": true, "payPerUse": true, "free": false} {
			o := options(t, nil)
			yaml := "settings:\n  " + strings.ReplaceAll(setting, "%s", billing) + "\n"
			if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadWithOptions(o); (err == nil) != valid || (err != nil && !strings.Contains(err.Error(), "illing")) {
				t.Errorf("%s: err = %v", yaml, err)
			}
		}
	}
}

func TestConfiguredEndpointPrice(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, setting string
	}{
		{"valid", `
  inference: {chat: [{model: m, endpoint: "https://gpu/v1", price: {input: 2, output: 4, cacheRead: 0, cacheWrite: 3}}]}
  languageModel: {price: {input: 1}}
  turnTriage: {price: {output: 1}}
  voice: {ttsPrice: {characters: 15}}
`, ""},
		{"negative price", "  inference: {chat: [{model: m, endpoint: 'https://gpu/v1', price: {input: -1}}]}\n", "inference.chat[0].price.input"},
		{"unknown rates", "  languageModel: {price: {}}\n", "languageModel.price"},
		{"not finite", "  voice: {ttsPrice: {characters: .inf}}\n", "voice.ttsPrice.characters"},
		{"price belongs on inference-routed endpoint", "  turnTriage: {backend: inference, model: m, price: {input: 1}}\n", "turnTriage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := options(t, nil)
			if err := os.WriteFile(ConfigFilePath(o.Env["TANDEM_HOME"]), []byte("settings:\n"+tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadWithOptions(o)
			if tc.setting != "" {
				if err == nil || !strings.Contains(err.Error(), tc.setting) {
					t.Fatalf("want error for %s, got %v", tc.setting, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(c.Inference.Chat) != 1 || c.Inference.Chat[0].Price == nil {
				t.Fatalf("resolved chat endpoints: %+v", c.Inference.Chat)
			}
			chat := c.Inference.Chat[0].Price
			for field, want := range map[string]struct {
				got *float64
				n   float64
			}{
				"input": {chat.Input, 2}, "output": {chat.Output, 4},
				"cacheRead": {chat.CacheRead, 0}, "cacheWrite": {chat.CacheWrite, 3},
			} {
				if want.got == nil || *want.got != want.n {
					t.Errorf("expected chat price %s of %g", field, want.n)
				}
			}
			if c.LanguageModel.Price == nil || c.LanguageModel.Price.Input == nil || *c.LanguageModel.Price.Input != 1 ||
				c.TurnTriage.Price == nil || c.TurnTriage.Price.Output == nil || *c.TurnTriage.Price.Output != 1 ||
				c.Voice.TTSPrice == nil || c.Voice.TTSPrice.Characters == nil || *c.Voice.TTSPrice.Characters != 15 {
				t.Error("a direct endpoint price was not resolved")
			}
		})
	}
}

func TestDebugJSONIsDeterministicAndRedacted(t *testing.T) {
	o := options(t, map[string]string{"TANDEM_PARENT_PROXY": "socks5://operator:proxy-secret@127.0.0.1:1080", "STEEL_API_KEY": "steel-secret", "STEEL_SESSION_OPTIONS": `{"nested":{"apiKey":"option-secret"}}`, "TANDEM_ACP_CMD": `["mock"]`})
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte("agents:\n  custom:\n    acp:\n      command: custom\n      env: {PASSWORD: hidden}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	one, err := DebugJSON(c)
	if err != nil {
		t.Fatal(err)
	}
	two, _ := DebugJSON(c)
	if string(one) != string(two) {
		t.Fatal("debug JSON is not deterministic")
	}
	if strings.Contains(string(one), "steel-secret") || strings.Contains(string(one), "option-secret") || strings.Contains(string(one), "hidden") || strings.Contains(string(one), "proxy-secret") || !strings.Contains(string(one), "[REDACTED]") {
		t.Fatalf("debug JSON did not redact secrets: %s", one)
	}
	var decoded Config
	if err := json.Unmarshal(one, &decoded); err != nil {
		t.Fatalf("invalid debug JSON: %v", err)
	}
}

func TestCatalogMatchesPhaseZeroGolden(t *testing.T) {
	fixturePath := filepath.Join("testdata", "config-examples.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var examples struct {
		Overlay json.RawMessage `json:"overlay"`
	}
	if err := json.Unmarshal(raw, &examples); err != nil {
		t.Fatal(err)
	}
	o := options(t, map[string]string{"TANDEM_BUN_CMD": "/fixtures/bin/bun"})
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), examples.Overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	// Normalize the one intentionally runtime-specific placeholder.
	custom := c.Agents["custom"]
	custom.ACP.Env["FIXTURE_HOME"] = "{home}"
	c.Agents["custom"] = custom
	actual, err := json.MarshalIndent(catalogGolden{c.ACP.Default, c.DefaultHarness, c.Agents, c.Harnesses}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	actual = append(actual, '\n')
	wantPath := filepath.Join("testdata", "config-normalized.json")
	want, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, want) {
		t.Fatalf("normalized catalog differs from golden\nactual:\n%s\nwant:\n%s", actual, want)
	}
}

func TestCheckCompatibilityAt(t *testing.T) {
	err := CheckCompatibilityAt(Settings{ConfigVersion: 0}, 1)
	var compatibilityErr *CompatibilityError
	if !errors.As(err, &compatibilityErr) {
		t.Fatalf("CheckCompatibilityAt error = %v, want CompatibilityError", err)
	}
	if compatibilityErr.Have != 0 || compatibilityErr.Need != 1 {
		t.Fatalf("CompatibilityError = %+v", compatibilityErr)
	}
	if err := CheckCompatibilityAt(Settings{ConfigVersion: 1}, 1); err != nil {
		t.Fatalf("current config rejected: %v", err)
	}
}

// A recorded system-bun path can go stale (a version manager's per-shell shim
// directory is deleted when that shell exits). Spawns must fall back to PATH,
// not fail.
func TestStaleSystemBunPathFallsBackToPath(t *testing.T) {
	bin := t.TempDir()
	bunPath := filepath.Join(bin, "bun")
	if err := os.WriteFile(bunPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := options(t, map[string]string{"PATH": bin})
	settings := "version: 1\nsettings:\n  bun:\n    mode: system\n    command: /run/user/1000/shims/gone/bin/bun\n"
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.Bun.Command != bunPath {
		t.Fatalf("stale bun path should fall back to PATH bun, got %q", c.Bun.Command)
	}
}

// Configs written before Bun replaced Node still parse; their node block is
// ignored and the managed Bun runtime is used.
func TestLegacyNodeSettingsIgnored(t *testing.T) {
	o := options(t, nil)
	settings := "version: 1\nsettings:\n  node:\n    mode: system\n    command: /usr/bin/node\n"
	if err := os.WriteFile(filepath.Join(o.Env["TANDEM_HOME"], "config.yml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Bun.Managed || c.Bun.Command != ManagedBunPath(filepath.Join(c.Home, "bun")) {
		t.Fatalf("legacy node settings should leave the managed bun default: %+v", c.Bun)
	}
}

func TestStableExecutablePathResolvesEphemeralShims(t *testing.T) {
	real := filepath.Join(t.TempDir(), "node")
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StableExecutablePath(real); got != real {
		t.Fatalf("durable path should be left alone, got %q", got)
	}
	shim := filepath.Join(t.TempDir(), "node")
	if err := os.Symlink(real, shim); err != nil {
		t.Fatal(err)
	}
	// t.TempDir() lives under /tmp, which counts as ephemeral.
	if got := StableExecutablePath(shim); got != real {
		t.Fatalf("ephemeral shim should resolve to %q, got %q", real, got)
	}
}

func TestMCPServersMergeGlobalAndProjectOverrides(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	if err := os.WriteFile(ConfigFilePath(home), []byte("mcpServers:\n  global:\n    command: global-command\n  overridden:\n    command: global-version\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := ProjectMCPConfigPath(project)
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("mcpServers:\n  local:\n    command: local-command\n  overridden:\n    command: project-version\n    args: [--fast]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, err := LoadMCPServers(home, project)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 3 || servers["global"].Command != "global-command" || servers["local"].Command != "local-command" || servers["overridden"].Command != "project-version" || !reflect.DeepEqual(servers["overridden"].Args, []string{"--fast"}) {
		t.Fatalf("resolved MCP servers = %#v", servers)
	}
}

func TestMCPServersSupportsHTTPTransport(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigFilePath(home), []byte("mcpServers:\n  mem0:\n    type: http\n    url: http://localhost:8081/mcp\n    headers:\n      Authorization: Bearer token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, err := LoadMCPServers(home, "")
	if err != nil || servers["mem0"].Type != "http" || servers["mem0"].URL != "http://localhost:8081/mcp" || servers["mem0"].Headers["Authorization"] != "Bearer token" {
		t.Fatalf("HTTP MCP configuration = %#v, %v", servers, err)
	}
}

func TestAddMCPServerPreservesGlobalConfiguration(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigFilePath(home), []byte("settings:\n  port: 7718\nagents:\n  example: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := AddMCPServer(home, "", "files", MCPServer{Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-filesystem"}}, false)
	if err != nil || path != ConfigFilePath(home) {
		t.Fatalf("AddMCPServer = %q, %v", path, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "settings:") || !strings.Contains(string(b), "agents:") {
		t.Fatalf("unrelated config was lost: %s", b)
	}
	servers, err := LoadMCPServers(home, "")
	if err != nil || servers["files"].Command != "npx" {
		t.Fatalf("stored MCP server = %#v, %v", servers, err)
	}
}

// The federation proxy is deployment configuration, not a setting: it must come
// from the environment and leave every other daemon dial untouched.
func TestParentProxyFromEnvironment(t *testing.T) {
	c, err := LoadWithOptions(options(t, map[string]string{"TANDEM_PARENT_PROXY": " socks5://127.0.0.1:1080 "}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ParentProxy != "socks5://127.0.0.1:1080" {
		t.Fatalf("ParentProxy = %q", c.ParentProxy)
	}
	bare, err := LoadWithOptions(options(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if bare.ParentProxy != "" {
		t.Fatalf("unset ParentProxy = %q", bare.ParentProxy)
	}
	// TANDEM_MASTER_PROXY is the pre-0.19 name and still works.
	legacy, err := LoadWithOptions(options(t, map[string]string{"TANDEM_MASTER_PROXY": "socks5://127.0.0.1:1081"}))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ParentProxy != "socks5://127.0.0.1:1081" {
		t.Fatalf("legacy ParentProxy = %q", legacy.ParentProxy)
	}
}

// A checkout binary run from outside the checkout must still resolve the
// checkout, or its CLI reads and builds into a different runtime root than the
// daemon it controls.
func TestResolveTandemRoot(t *testing.T) {
	checkout := t.TempDir()
	if err := os.WriteFile(filepath.Join(checkout, "config.yml.example"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	otherCheckout := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherCheckout, "config.yml.example"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, cwd, exeDir, root string
		managed                 bool
	}{
		{"cwd checkout", checkout, other, checkout, false},
		{"exe checkout from elsewhere", other, checkout, checkout, false},
		{"cwd checkout wins over exe checkout", otherCheckout, checkout, otherCheckout, false},
		{"release install", other, other, other, true},
		{"unknown cwd", "", checkout, checkout, false},
	}
	for _, tc := range cases {
		root, managed := resolveTandemRoot(tc.cwd, tc.exeDir)
		if root != tc.root || managed != tc.managed {
			t.Errorf("%s: got (%s, %v), want (%s, %v)", tc.name, root, managed, tc.root, tc.managed)
		}
	}
}

func TestSaveACPForkRebaseProfilePreservesOtherSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv(ACPForkRebaseProfileEnv, "")
	initial := "agents: {}\nsettings:\n    bind: 127.0.0.1\n    futureSetting: keep-me\n    acpForkRebaseProfile: old\n"
	if err := os.WriteFile(ConfigFilePath(home), []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveACPForkRebaseProfile(home, " prof-123 "); err != nil {
		t.Fatal(err)
	}
	if got := CurrentACPForkRebaseProfile(home, ""); got != "prof-123" {
		t.Fatalf("profile=%q", got)
	}
	b, _ := os.ReadFile(ConfigFilePath(home))
	for _, want := range []string{"futureSetting: keep-me", "bind: 127.0.0.1", "agents: {}"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("lost %q:\n%s", want, b)
		}
	}
	if err := SaveACPForkRebaseProfile(home, ""); err != nil {
		t.Fatal(err)
	}
	if got := CurrentACPForkRebaseProfile(home, "fallback"); got != "" {
		t.Fatalf("cleared profile=%q", got)
	}
	t.Setenv(ACPForkRebaseProfileEnv, "from-env")
	if got := CurrentACPForkRebaseProfile(home, ""); got != "from-env" {
		t.Fatalf("env override=%q", got)
	}
}

func TestResolveInferenceRejectsInvalidProviders(t *testing.T) {
	good := ModelProvider{Model: "gemma", Endpoint: "http://gpu:8080/v1/embeddings", ShareWith: []string{"ancestors", "laptop-*"}}
	if got, err := resolveInference(nil, InferenceSettings{Embeddings: []ModelProvider{good, good}}, Sources{}); err != nil || len(got.Embeddings) != 2 || !got.SemanticSearch {
		t.Fatalf("resolveInference(valid) = %v, %v", got, err)
	}
	if got, err := resolveInference(map[string]string{"TANDEM_SEMANTIC_SEARCH": "off"}, InferenceSettings{}, Sources{}); err != nil || got.SemanticSearch {
		t.Fatalf("TANDEM_SEMANTIC_SEARCH=off: %v, %v", got, err)
	}
	if _, err := resolveInference(map[string]string{"TANDEM_SEMANTIC_SEARCH": "maybe"}, InferenceSettings{}, Sources{}); err == nil {
		t.Fatal("TANDEM_SEMANTIC_SEARCH=maybe accepted")
	}
	for name, p := range map[string][]ModelProvider{
		"missing model":    {{Endpoint: good.Endpoint}},
		"relative URL":     {{Model: "gemma", Endpoint: "gpu:8080/v1/embeddings"}},
		"bad header name":  {{Model: "gemma", Endpoint: good.Endpoint, Headers: map[string]string{"X Key": "v"}}},
		"bad header value": {{Model: "gemma", Endpoint: good.Endpoint, Headers: map[string]string{"X-Key": "a\nb"}}},
		"bad share glob":   {{Model: "gemma", Endpoint: good.Endpoint, ShareWith: []string{"laptop-["}}},
		"blank share glob": {{Model: "gemma", Endpoint: good.Endpoint, ShareWith: []string{" "}}},
	} {
		if _, err := resolveInference(nil, InferenceSettings{Embeddings: p}, Sources{}); err == nil {
			t.Errorf("%s: resolveInference accepted %+v", name, p)
		}
	}
}

func TestSaveRelaysKeepsOtherSettings(t *testing.T) {
	home := t.TempDir()
	path := ConfigFilePath(home)
	if err := os.WriteFile(path, []byte("settings:\n  federation:\n    joinToken: keep\n    relays: {public: true, custom: [https://old.example]}\nother: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveRelays(home, RelayConfig{Custom: []string{"nonsense"}}); err == nil {
		t.Error("saved a relay that is no URL")
	}
	if got, err := SaveRelays(home, RelayConfig{Custom: []string{" https://new.example "}}); err != nil || got.Public || len(got.Custom) != 1 || got.Custom[0] != "https://new.example" {
		t.Fatalf("saved %+v, %v", got, err)
	}
	var doc struct {
		Settings struct {
			Federation struct {
				JoinToken string        `yaml:"joinToken"`
				Relays    RelaySettings `yaml:"relays"`
			}
		}
		Other int
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	f := doc.Settings.Federation
	if f.JoinToken != "keep" || doc.Other != 1 || f.Relays.Public == nil || *f.Relays.Public || len(f.Relays.Custom) != 1 || f.Relays.Custom[0] != "https://new.example" {
		t.Errorf("config is now:\n%s", b)
	}
	// A host without a config file gets one.
	if _, err := SaveRelays(t.TempDir(), RelayConfig{Public: true}); err != nil {
		t.Error(err)
	}
}

func TestFederationRelays(t *testing.T) {
	off := false
	if got, err := resolveRelays(RelaySettings{}); err != nil || !got.Public || got.Custom != nil {
		t.Errorf("default = %+v, %v", got, err)
	}
	if got, err := resolveRelays(RelaySettings{Public: &off, Custom: []string{" https://relay.example/ "}}); err != nil || got.Public || len(got.Custom) != 1 || got.Custom[0] != "https://relay.example/" {
		t.Errorf("own relay = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "relay.example", "ws://relay.example", "https://"} {
		if _, err := resolveRelays(RelaySettings{Custom: []string{bad}}); err == nil {
			t.Errorf("accepted relay %q", bad)
		}
	}
}
