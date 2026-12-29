package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Sandbox is one entry of the operator config's top-level `sandboxes` map: the
// environment a session's agent runs in instead of the host. Only the global
// config defines sandboxes; a project file cannot, since the agents confined
// by one can write to their project (docs/sandboxes.md).
type Sandbox struct {
	// Image is the container image sessions run in.
	Image string `yaml:"image"`
	// Env adds plain variables to every process in the sandbox.
	Env map[string]string `yaml:"env,omitempty"`
	// SecretEnv adds variables whose values are read from host files. The
	// agent can read these; prefer MCP secretHeaders, which it cannot.
	SecretEnv map[string]string `yaml:"secretEnv,omitempty"`
	// Shared lists home-relative directories all sessions of the sandbox
	// share, such as a harness's login. The rest of the home is per session.
	Shared []string `yaml:"shared,omitempty"`
	// Private lists directories inside a shared one that stay per session,
	// such as a harness's transcripts.
	Private []string `yaml:"private,omitempty"`
	// ReadOnly lists host directories every container of the sandbox sees
	// but cannot change, such as reference material.
	ReadOnly []SandboxReadOnly `yaml:"readOnly,omitempty"`
	// Artifacts lets the paddler's sessions publish static artifacts and read
	// its own.
	Artifacts bool `yaml:"artifacts,omitempty"`

	Network   SandboxNetwork              `yaml:"network,omitempty"`
	MCP       map[string]SandboxMCPServer `yaml:"mcp,omitempty"`
	Tailscale *SandboxTailscale           `yaml:"tailscale,omitempty"`
	SSH       SandboxSSH                  `yaml:"ssh,omitempty"`
	// Access maps a group name to the targets a session may reach once a
	// user approves that group for it. A session can hold one group.
	Access map[string]SandboxAccessGroup `yaml:"access,omitempty"`
}

// SandboxReadOnly shows host directory From at To in the container.
type SandboxReadOnly struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`
}

// SandboxNetwork is the outbound policy. The sandbox has no network of its
// own: web requests go through the daemon, which permits only these hosts.
type SandboxNetwork struct {
	// Allow lists host names, optionally with a port (default 443). A
	// leading "*." matches any subdomain.
	Allow []string `yaml:"allow,omitempty"`
}

// SandboxMCPServer is a remote MCP server the daemon calls for the sandbox.
type SandboxMCPServer struct {
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers,omitempty"`
	// SecretHeaders are added on the host and never enter the sandbox.
	SecretHeaders map[string]SecretHeader `yaml:"secretHeaders,omitempty"`
	// Tools lists the only tools the sandbox can see and call.
	Tools []string `yaml:"tools"`
}

// SecretHeader is a header value read from a host file.
type SecretHeader struct {
	File   string `yaml:"file"`
	Prefix string `yaml:"prefix,omitempty"`
}

// SandboxTailscale gives the sandbox its own tailnet identity, held by a
// client the daemon runs outside it.
type SandboxTailscale struct {
	LoginServer string   `yaml:"loginServer,omitempty"`
	AuthKeyFile string   `yaml:"authKeyFile,omitempty"`
	Hostname    string   `yaml:"hostname,omitempty"`
	Tags        []string `yaml:"tags,omitempty"`
}

// SandboxSSH sets defaults for the SSH client config written for targets.
type SandboxSSH struct {
	User string `yaml:"user,omitempty"`
}

// SandboxAccessGroup is a set of targets approved together.
type SandboxAccessGroup struct {
	// Label is the name shown on the approval card; default the group name.
	Label string `yaml:"label,omitempty"`
	// Targets maps the alias used inside the sandbox to a host:port.
	Targets map[string]string `yaml:"targets"`
}

// Directories in the container that Tandem's own mounts use.
const (
	SandboxHomeDir   = "/home/agent"
	SandboxTandemDir = "/tandem"
	SandboxSSHConfig = "/etc/ssh/ssh_config"
)

var (
	sandboxNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	targetAliasPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	hostNamePattern    = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	envNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// LoadSandboxes reads the sandbox definitions. Unknown fields are errors: a
// misspelled restriction must not be ignored.
func LoadSandboxes(home string) (map[string]Sandbox, error) {
	file := ConfigFilePath(home)
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Sandbox{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Sandboxes yaml.Node `yaml:"sandboxes"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", file, err)
	}
	out := map[string]Sandbox{}
	if doc.Sandboxes.IsZero() {
		return out, nil
	}
	section, err := yaml.Marshal(&doc.Sandboxes)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: sandboxes: %w", file, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(section))
	dec.KnownFields(true)
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("invalid %s: sandboxes: %w", file, err)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	for name, sandbox := range out {
		if err := sandbox.normalize(name, home, userHome); err != nil {
			return nil, fmt.Errorf("invalid %s: sandboxes.%s: %w", file, name, err)
		}
		out[name] = sandbox
	}
	return out, nil
}

func (s *Sandbox) normalize(name, home, userHome string) error {
	if !sandboxNamePattern.MatchString(name) {
		return errors.New("a sandbox name has lowercase letters, digits and hyphens only")
	}
	if strings.TrimSpace(s.Image) == "" || strings.HasPrefix(s.Image, "-") {
		return errors.New("image is required")
	}
	for key := range s.Env {
		if !envNamePattern.MatchString(key) {
			return fmt.Errorf("env: invalid variable name %q", key)
		}
	}
	for key, file := range s.SecretEnv {
		if !envNamePattern.MatchString(key) {
			return fmt.Errorf("secretEnv: invalid variable name %q", key)
		}
		if _, dup := s.Env[key]; dup {
			return fmt.Errorf("%s is set in both env and secretEnv", key)
		}
		resolved, err := hostPath(file, userHome)
		if err != nil {
			return fmt.Errorf("secretEnv.%s: %w", key, err)
		}
		s.SecretEnv[key] = resolved
	}
	for i, dir := range s.Shared {
		clean, err := homeRelative(dir)
		if err != nil {
			return fmt.Errorf("shared: %w", err)
		}
		s.Shared[i] = clean
	}
	for i, dir := range s.Private {
		clean, err := homeRelative(dir)
		if err != nil {
			return fmt.Errorf("private: %w", err)
		}
		inside := false
		for _, shared := range s.Shared {
			inside = inside || strings.HasPrefix(clean, shared+"/")
		}
		if !inside {
			return fmt.Errorf("private: %s is not inside a shared directory", dir)
		}
		s.Private[i] = clean
	}
	// Session work directories and uploads appear under home at their host paths.
	reserved := []string{SandboxHomeDir, SandboxTandemDir, SandboxSSHConfig, "/proc", "/sys", "/dev", home}
	for i, dir := range s.ReadOnly {
		from, err := hostPath(dir.From, userHome)
		if err != nil {
			return fmt.Errorf("readOnly: from: %w", err)
		}
		if !path.IsAbs(dir.To) || strings.ContainsAny(dir.To, ",\"\r\n\x00") {
			return fmt.Errorf("readOnly: to: %q must be an absolute path in the container", dir.To)
		}
		to := path.Clean(dir.To)
		for _, other := range reserved {
			if PathsOverlap(to, other) {
				return fmt.Errorf("readOnly: to: %s overlaps %s, which is already used in the container", to, other)
			}
		}
		reserved = append(reserved, to)
		s.ReadOnly[i] = SandboxReadOnly{From: from, To: to}
	}
	for i, entry := range s.Network.Allow {
		clean, err := normalizeAllow(entry)
		if err != nil {
			return fmt.Errorf("network.allow: %w", err)
		}
		s.Network.Allow[i] = clean
	}
	for id, server := range s.MCP {
		if strings.TrimSpace(id) == "" || strings.ContainsAny(id, "./") {
			return fmt.Errorf("mcp: invalid server name %q", id)
		}
		u, err := url.Parse(server.URL)
		if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
			return fmt.Errorf("mcp.%s: url must be an http or https URL", id)
		}
		if len(server.Tools) == 0 {
			return fmt.Errorf("mcp.%s: tools must list at least one tool", id)
		}
		for header, secret := range server.SecretHeaders {
			if secret.File, err = hostPath(secret.File, userHome); err != nil {
				return fmt.Errorf("mcp.%s.secretHeaders.%s: %w", id, header, err)
			}
			server.SecretHeaders[header] = secret
		}
	}
	if t := s.Tailscale; t != nil && t.AuthKeyFile != "" {
		resolved, err := hostPath(t.AuthKeyFile, userHome)
		if err != nil {
			return fmt.Errorf("tailscale.authKeyFile: %w", err)
		}
		t.AuthKeyFile = resolved
	}
	if strings.ContainsAny(s.SSH.User, " \t\r\n\"") {
		return errors.New("ssh.user is invalid")
	}
	if len(s.Access) > 0 && s.Tailscale == nil {
		return errors.New("access needs tailscale, which its targets are reached through")
	}
	aliases := map[string]string{}
	groups := make([]string, 0, len(s.Access))
	for group := range s.Access {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	for _, group := range groups {
		def := s.Access[group]
		if !sandboxNamePattern.MatchString(group) {
			return fmt.Errorf("access: invalid group name %q", group)
		}
		if strings.ContainsAny(def.Label, "\r\n") {
			return fmt.Errorf("access.%s: label must be one line", group)
		}
		if def.Label == "" {
			def.Label = group
		}
		if len(def.Targets) == 0 {
			return fmt.Errorf("access.%s: targets is required", group)
		}
		for alias, address := range def.Targets {
			if !targetAliasPattern.MatchString(alias) {
				return fmt.Errorf("access.%s: invalid target alias %q", group, alias)
			}
			// One alias must not mean different targets by group: the
			// approval card names aliases.
			if other, dup := aliases[alias]; dup {
				return fmt.Errorf("target alias %q is in both access.%s and access.%s", alias, other, group)
			}
			aliases[alias] = group
			host, port, err := net.SplitHostPort(address)
			if err != nil || host == "" || !validPort(port) {
				return fmt.Errorf("access.%s.%s: %q is not a host:port", group, alias, address)
			}
		}
		s.Access[group] = def
	}
	return nil
}

func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536
}

// normalizeAllow returns entry as a lowercase host:port. IP addresses are
// refused so every permitted destination is a name the operator can read.
func normalizeAllow(entry string) (string, error) {
	host, port := strings.ToLower(strings.TrimSpace(entry)), "443"
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	if net.ParseIP(host) != nil || !hostNamePattern.MatchString(host) || !validPort(port) {
		return "", fmt.Errorf("%q is not a host name with an optional port", entry)
	}
	return net.JoinHostPort(host, port), nil
}

// PathsOverlap reports whether one of two clean absolute paths is the other or
// contains it.
func PathsOverlap(a, b string) bool {
	within := func(child, parent string) bool {
		return child == parent || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
	}
	return within(a, b) || within(b, a)
}

func homeRelative(dir string) (string, error) {
	clean := path.Clean(dir)
	if dir == "" || clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsAny(clean, ":,\x00") {
		return "", fmt.Errorf("%q must be a directory inside the sandbox home", dir)
	}
	return clean, nil
}

func hostPath(file, userHome string) (string, error) {
	if rest, ok := strings.CutPrefix(file, "~/"); ok {
		file = filepath.Join(userHome, rest)
	}
	if !filepath.IsAbs(file) {
		return "", fmt.Errorf("%q must be an absolute or ~/ path", file)
	}
	return filepath.Clean(file), nil
}

// ReadSecretFile returns a secret file's value without its trailing newline.
// The error names the path only, never the content.
func ReadSecretFile(file string) (string, error) {
	info, err := os.Stat(file)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("secret file %s is readable by other users; run chmod 600 on it", file)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("secret file %s must hold one non-empty line", file)
	}
	return value, nil
}
