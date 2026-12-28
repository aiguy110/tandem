package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadSandboxText(t *testing.T, text string) (map[string]Sandbox, error) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(ConfigFilePath(home), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadSandboxes(home)
}

func TestLoadSandboxesNormalizes(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	got, err := loadSandboxText(t, `
sandboxes:
  support:
    image: example/agent:1
    shared: [.agent/]
    private: [.agent/sessions]
    network: {allow: [API.example.com, "*.example.org:8443"]}
    mcp:
      desk:
        url: https://desk.example.com/mcp
        secretHeaders: {Authorization: {file: ~/s/token, prefix: "Bearer "}}
        tools: [read]
    tailscale: {authKeyFile: ~/s/key}
    access:
      acme: {targets: {acme-main: "100.64.0.1:22"}}
`)
	if err != nil {
		t.Fatal(err)
	}
	s := got["support"]
	if strings.Join(s.Network.Allow, " ") != "api.example.com:443 *.example.org:8443" {
		t.Fatalf("allow = %v", s.Network.Allow)
	}
	if s.MCP["desk"].SecretHeaders["Authorization"].File != "/home/u/s/token" || s.Tailscale.AuthKeyFile != "/home/u/s/key" {
		t.Fatalf("secret paths not expanded: %+v %+v", s.MCP, s.Tailscale)
	}
	if s.Access["acme"].Label != "acme" || s.Shared[0] != ".agent" {
		t.Fatalf("defaults not applied: %+v", s)
	}
}

func TestLoadSandboxesRejectsUnsafeDefinitions(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"misspelled restriction": {"image: x\n    netwrok: {allow: []}", "netwrok"},
		"no image":               {"env: {A: b}", "image is required"},
		"IP in allowlist":        {"image: x\n    network: {allow: [10.0.0.1]}", "not a host name"},
		"bare wildcard":          {"image: x\n    network: {allow: ['*']}", "not a host name"},
		"shared escapes home":    {"image: x\n    shared: [../other]", "inside the sandbox home"},
		"private outside shared": {"image: x\n    private: [a/b]", "not inside a shared"},
		"mcp without tools":      {"image: x\n    mcp: {d: {url: 'https://d.example.com'}}", "at least one tool"},
		"alias in two groups":    {"image: x\n    tailscale: {}\n    access: {a: {targets: {box: '1.2.3.4:22'}}, b: {targets: {box: '1.2.3.5:22'}}}", "both"},
		"access without route":   {"image: x\n    access: {a: {targets: {box: '1.2.3.4:22'}}}", "needs tailscale"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadSandboxText(t, "sandboxes:\n  s:\n    "+tc.body+"\n")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReadSecretFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("hush\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile(file); err != nil || got != "hush" {
		t.Fatalf("got %q, %v", got, err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(file); err == nil || strings.Contains(err.Error(), "hush") {
		t.Fatalf("err = %v, want a permission refusal without the value", err)
	}
}
