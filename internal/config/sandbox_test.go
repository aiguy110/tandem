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
    readOnly: [{from: ~/src/v8/, to: /opt/src/v8/}, {from: /srv/v8b, to: /opt/src/v8b}]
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
	if s.ReadOnly[0] != (SandboxReadOnly{From: "/home/u/src/v8", To: "/opt/src/v8"}) {
		t.Fatalf("readOnly = %+v", s.ReadOnly)
	}
	if s.Access["acme"].Label != "acme" || s.Shared[0] != ".agent" {
		t.Fatalf("defaults not applied: %+v", s)
	}
}

func TestLoadSandboxesRejectsUnsafeDefinitions(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"misspelled restriction":    {"image: x\n    netwrok: {allow: []}", "netwrok"},
		"no image":                  {"env: {A: b}", "image is required"},
		"IP in allowlist":           {"image: x\n    network: {allow: [10.0.0.1]}", "not a host name"},
		"bare wildcard":             {"image: x\n    network: {allow: ['*']}", "not a host name"},
		"shared escapes home":       {"image: x\n    shared: [../other]", "inside the sandbox home"},
		"private outside shared":    {"image: x\n    private: [a/b]", "not inside a shared"},
		"read-only relative source": {"image: x\n    readOnly: [{from: src, to: /opt/a}]", "absolute or ~/"},
		"read-only relative target": {"image: x\n    readOnly: [{from: /src, to: opt/a}]", "absolute path in the container"},
		"read-only over home":       {"image: x\n    readOnly: [{from: /src, to: /home/agent/.agents}]", "overlaps /home/agent"},
		"read-only above home":      {"image: x\n    readOnly: [{from: /src, to: /home}]", "overlaps /home/agent"},
		"read-only over root":       {"image: x\n    readOnly: [{from: /src, to: /opt/..}]", "overlaps"},
		"read-only over helper":     {"image: x\n    readOnly: [{from: /src, to: /opt/../tandem/bin}]", "overlaps /tandem"},
		"read-only over ssh config": {"image: x\n    readOnly: [{from: /src, to: /etc/ssh}]", "overlaps /etc/ssh"},
		"read-only targets nested":  {"image: x\n    readOnly: [{from: /a, to: /opt/a}, {from: /b, to: /opt/a/b}]", "overlaps /opt/a"},
		"mcp without tools":         {"image: x\n    mcp: {d: {url: 'https://d.example.com'}}", "at least one tool"},
		"alias in two groups":       {"image: x\n    tailscale: {}\n    access: {a: {targets: {box: '1.2.3.4:22'}}, b: {targets: {box: '1.2.3.5:22'}}}", "both"},
		"access without route":      {"image: x\n    access: {a: {targets: {box: '1.2.3.4:22'}}}", "needs tailscale"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadSandboxText(t, "sandboxes:\n  s:\n    "+tc.body+"\n")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReadOnlyTargetMustNotCoverTandemHome(t *testing.T) {
	home := t.TempDir()
	text := "sandboxes:\n  s:\n    image: x\n    readOnly: [{from: /src, to: " + home + "/sandboxes/s/sessions}]\n"
	if err := os.WriteFile(ConfigFilePath(home), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSandboxes(home); err == nil || !strings.Contains(err.Error(), "overlaps "+home) {
		t.Fatalf("err = %v", err)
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
