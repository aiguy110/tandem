package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
)

const (
	// Paths inside the container.
	homeDir       = config.SandboxHomeDir
	controlDir    = config.SandboxTandemDir + "/run"
	binaryPath    = config.SandboxTandemDir + "/bin/tandem"
	socketName    = "gateway.sock"
	sshConfigName = "ssh_config"

	// ControlURL is where processes in the container reach the gateway: the
	// helper listens there and forwards to the session's socket.
	ControlURL = "http://" + controlAddress

	controlAddress = "127.0.0.1:7717"
	envVariable    = "TANDEM_SANDBOX_ENV"
	labelHome      = "tandem.sandbox.home"
	labelSession   = "tandem.sandbox.session"
	podmanTimeout  = 20 * time.Second
)

// Options configures a Manager.
type Options struct {
	// Home is TANDEM_HOME; sandbox files live under Home/sandboxes.
	Home string
	// Executable is the tandem binary, which is also the in-container helper.
	Executable string
	// ReadOnly lists host paths every container sees read-only at the same
	// path: the harness runtimes.
	ReadOnly []string
	// Uploads returns a session's upload directory, shown read-only.
	Uploads func(sessionID string) string
	Token   string
	// InferenceKey returns the key the gateway adds to a session's /v1 calls.
	InferenceKey func(sessionID string) string
	// Ask puts an access request to the user (see Access.Ask).
	Ask func(ctx context.Context, req AccessRequest) (bool, error)
	// Elicit puts an MCP server's question to the session's user and waits for
	// the answer. Without it, servers are told that nobody can be asked.
	Elicit func(ctx context.Context, sessionID, reqID string, request elicitation.Request) (elicitation.Answer, error)
	// Decided reports an answer that arrived after the agent stopped waiting.
	Decided func(sessionID, message string)
	// SignIn asks the user to sign the sandbox's Tailscale client in at url,
	// or withdraws that request when url is empty.
	SignIn func(sandbox, url string)
	// CLIs returns commands to add to the containers' PATH, by name.
	CLIs func() map[string][]string
	// Standalone leaves the sandbox's Tailscale client to the daemon, for a
	// manager running beside it.
	Standalone bool
	// Podman overrides the podman executable.
	Podman string
}

// Manager runs sessions' processes in containers. Files of a session live in
// Home/sandboxes/<name>/sessions/<id>; only its home and work directories are
// writable from inside.
type Manager struct {
	opts Options
	ctx  context.Context
	stop context.CancelFunc

	api       atomic.Pointer[http.Handler]
	inference atomic.Pointer[http.Handler]

	mu       sync.Mutex
	sessions map[string]*instance
	nodes    map[string]*node
	launches atomic.Uint64
}

// instance is a session's gateway, open from its first launch until it closes.
type instance struct {
	sandbox string
	dir     string // host state directory of the session
	run     string // host directory mounted at controlDir
	server  *http.Server
	gateway atomic.Pointer[Gateway]
	access  *Access
	// questions outlives a gateway, so calls started on an earlier one can
	// still be cancelled.
	questions *questions
	ctx       context.Context
	stop      context.CancelFunc
}

func New(opts Options) *Manager {
	if opts.Podman == "" {
		opts.Podman = "podman"
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Manager{opts: opts, ctx: ctx, stop: stop, sessions: map[string]*instance{}, nodes: map[string]*node{}}
}

// SetHandlers installs the daemon routes the gateways forward to.
func (m *Manager) SetHandlers(api, inference http.Handler) {
	m.api.Store(&api)
	m.inference.Store(&inference)
}

// Definition returns the named sandbox from the current configuration.
func (m *Manager) Definition(name string) (config.Sandbox, error) {
	all, err := config.LoadSandboxes(m.opts.Home)
	if err != nil {
		return config.Sandbox{}, err
	}
	def, ok := all[name]
	if !ok {
		return config.Sandbox{}, fmt.Errorf("sandbox %q is not defined in %s", name, config.ConfigFilePath(m.opts.Home))
	}
	return def, nil
}

// Command is a host command that runs a process in a session's container.
type Command struct {
	Path string
	Args []string
	Env  []string
	// Container is the container's name, for Remove.
	Container string
}

// Argv is the whole command line.
func (c Command) Argv() []string { return append([]string{c.Path}, c.Args...) }

// Launch describes a process to run in a sandbox.
type Launch struct {
	Sandbox   string
	SessionID string
	// CWD is the session's work directory (see workspace.KindSandbox).
	CWD  string
	Argv []string
	// Env is added to the container's environment; the daemon's own
	// environment never is.
	Env map[string]string
	TTY bool
}

// Command prepares l's container and opens the session's gateway. Any failure
// means the process must not run: there is no fallback to the host.
func (m *Manager) Command(l Launch) (Command, error) {
	if len(l.Argv) == 0 {
		return Command{}, errors.New("sandbox process has no command")
	}
	def, err := m.Definition(l.Sandbox)
	if err != nil {
		return Command{}, err
	}
	podman, err := exec.LookPath(m.opts.Podman)
	if err != nil {
		return Command{}, errors.New("sandboxes need podman, which is not installed on this host")
	}
	in, err := m.open(l.Sandbox, l.SessionID, l.CWD, def)
	if err != nil {
		return Command{}, err
	}
	env, err := containerEnv(def, l)
	if err != nil {
		return Command{}, err
	}
	mounts, err := m.mounts(def, l, in)
	if err != nil {
		return Command{}, err
	}
	name := fmt.Sprintf("tandem-sbx-%d-%d", os.Getpid(), m.launches.Add(1))
	uid, gid := os.Getuid(), os.Getgid()
	args := []string{
		"--events-backend", "none", "run", "--rm", "--replace", "--interactive", "--name", name,
		"--label", labelHome + "=" + m.opts.Home, "--label", labelSession + "=" + l.SessionID,
		"--network", "none",
		"--userns", "keep-id", "--user", fmt.Sprintf("%d:%d", uid, gid),
		"--passwd-entry", fmt.Sprintf("agent:*:%d:%d:agent:%s:/bin/sh", uid, gid, homeDir),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		// SELinux would otherwise deny the mounts. Isolation rests on the
		// namespaces and the mount list.
		"--security-opt", "label=disable",
		"--read-only", "--pids-limit", "4096", "--hostname", "sandbox",
		"--http-proxy=false", "--log-driver", "none", "--image-volume", "ignore",
		"--stop-timeout", "2", "--entrypoint", "",
	}
	if l.TTY {
		args = append(args, "--tty")
	}
	for _, mount := range mounts {
		args = append(args, "--mount", mount)
	}
	// Values travel in podman's environment, not its visible arguments.
	args = append(args, "--env", envVariable, "--workdir", l.CWD, def.Image, binaryPath, "sandbox-exec", "--")
	args = append(args, m.guestProgram(l.Argv[0]))
	args = append(args, l.Argv[1:]...)
	raw, err := json.Marshal(env)
	if err != nil {
		return Command{}, err
	}
	slog.Info("sandbox process prepared", "session_id", l.SessionID, "sandbox", l.Sandbox, "container", name, "image", def.Image, "tty", l.TTY)
	return Command{Path: podman, Args: args, Env: append(os.Environ(), envVariable+"="+string(raw)), Container: name}, nil
}

// guestProgram names program as the container should look it up. Configured
// commands arrive resolved against the host's PATH; one that is not mounted is
// found by name in the image instead.
func (m *Manager) guestProgram(program string) string {
	if !filepath.IsAbs(program) {
		return program
	}
	for _, path := range m.opts.ReadOnly {
		if program == path || strings.HasPrefix(program, strings.TrimSuffix(path, "/")+"/") {
			return program
		}
	}
	if _, err := os.Stat(program); err != nil {
		return program // a path in the image
	}
	return filepath.Base(program)
}

func containerEnv(def config.Sandbox, l Launch) (map[string]string, error) {
	env := map[string]string{
		"HOME": homeDir, "LANG": "C.UTF-8",
		"HTTPS_PROXY": ControlURL, "https_proxy": ControlURL,
		"HTTP_PROXY": ControlURL, "http_proxy": ControlURL,
		"NO_PROXY": "127.0.0.1,localhost", "no_proxy": "127.0.0.1,localhost",
		"NODE_USE_ENV_PROXY":   "1",
		"TANDEM_CONTROL_URL":   ControlURL,
		"TANDEM_INFERENCE_URL": ControlURL + "/v1",
		// The gateway authenticates the session by its socket and adds the
		// real credentials; clients only need these to be non-empty.
		"TANDEM_INFERENCE_KEY": "sandbox",
		"TANDEM_SANDBOX":       l.Sandbox,
	}
	if l.TTY {
		env["TERM"] = "xterm-256color"
	}
	for _, extra := range []map[string]string{l.Env, def.Env} {
		for key, value := range extra {
			env[key] = value
		}
	}
	for key, file := range def.SecretEnv {
		value, err := config.ReadSecretFile(file)
		if err != nil {
			return nil, fmt.Errorf("sandbox %s: secretEnv.%s: %w", l.Sandbox, key, err)
		}
		env[key] = value
	}
	return env, nil
}

// mounts lists the container's only views of the host. Sources of shared and
// private directories have flat names, so no source path runs through a
// directory the agent can write (and plant a symlink in).
func (m *Manager) mounts(def config.Sandbox, l Launch, in *instance) ([]string, error) {
	type mount struct {
		source, target string
		readOnly       bool
	}
	list := []mount{
		{in.run, controlDir, true},
		{filepath.Join(in.run, sshConfigName), config.SandboxSSHConfig, true},
		{m.opts.Executable, binaryPath, true},
		{filepath.Join(in.dir, "home"), homeDir, false},
		{l.CWD, l.CWD, false},
	}
	for _, path := range m.opts.ReadOnly {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue // not installed
		}
		list = append(list, mount{real, path, true})
		if real != path {
			list = append(list, mount{real, real, true})
		}
	}
	if m.opts.Uploads != nil {
		dir := m.opts.Uploads(l.SessionID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("sandbox uploads: %w", err)
		}
		list = append(list, mount{dir, dir, true})
	}
	// The configuration checked these against the fixed mounts; the runtimes'
	// paths are only known here.
	for _, dir := range def.ReadOnly {
		for _, other := range list {
			if config.PathsOverlap(dir.To, other.target) {
				return nil, fmt.Errorf("sandbox %s: readOnly: %s overlaps %s, which Tandem mounts", l.Sandbox, dir.To, other.target)
			}
		}
	}
	external := make([]string, 0, len(def.ReadOnly))
	for _, dir := range def.ReadOnly {
		source, err := m.readOnlySource(dir.From)
		if err != nil {
			return nil, fmt.Errorf("sandbox %s: readOnly: %w", l.Sandbox, err)
		}
		if strings.ContainsAny(source, ",\"\n") {
			return nil, fmt.Errorf("sandbox cannot mount %q: unsupported character in the path", source)
		}
		slog.Info("sandbox read-only directory", "session_id", l.SessionID, "sandbox", l.Sandbox, "from", dir.From, "source", source, "to", dir.To)
		// Read-only does not extend to other filesystems mounted below the
		// source, so those must not come along.
		external = append(external, "type=bind,source="+source+",target="+dir.To+",readonly,bind-nonrecursive")
	}
	add := func(root string, dirs []string) {
		dirs = append([]string{}, dirs...)
		sort.Strings(dirs) // a directory before those inside it
		for _, dir := range dirs {
			list = append(list, mount{filepath.Join(root, url.PathEscape(dir)), homeDir + "/" + dir, false})
		}
	}
	add(filepath.Join(m.root(l.Sandbox), "shared"), def.Shared)
	add(filepath.Join(in.dir, "private"), def.Private)
	out := make([]string, len(list), len(list)+len(external))
	for i, mt := range list {
		if strings.ContainsAny(mt.source+mt.target, ",\"\n") {
			return nil, fmt.Errorf("sandbox cannot mount %q: unsupported character in the path", mt.source)
		}
		if !mt.readOnly {
			if err := os.MkdirAll(mt.source, 0o700); err != nil {
				return nil, fmt.Errorf("sandbox directory: %w", err)
			}
		}
		if inHome, ok := strings.CutPrefix(mt.target, homeDir+"/"); ok {
			if err := makeParents(filepath.Join(in.dir, "home"), inHome); err != nil {
				return nil, fmt.Errorf("sandbox home: %w", err)
			}
		}
		out[i] = "type=bind,source=" + mt.source + ",target=" + mt.target
		if mt.readOnly {
			out[i] += ",readonly"
		}
	}
	return append(out, external...), nil
}

// readOnlySource resolves a configured host directory. Resolving on every
// launch lets the host switch a symlink to a new version. Links inside the
// directory are resolved in the container, where they cannot lead out of it.
func (m *Manager) readOnlySource(from string) (string, error) {
	source, err := filepath.EvalSymlinks(from)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", from)
	}
	// Agents write below this directory, so a path through it could be
	// redirected, and one above it would show sessions each other's files.
	state, err := filepath.EvalSymlinks(filepath.Join(m.opts.Home, "sandboxes"))
	if err != nil {
		return "", err
	}
	if config.PathsOverlap(source, state) {
		return "", fmt.Errorf("%s overlaps %s, which holds the sandboxes' own files", from, state)
	}
	return source, nil
}

// makeParents creates the directories above rel in home, which would otherwise
// be made by the container runtime and not belong to the agent. The agent can
// write home, so nothing here may follow a symlink out of it.
func makeParents(home, rel string) error {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	for i, c := range rel {
		if c == '/' {
			if err := root.Mkdir(rel[:i], 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) root(sandbox string) string {
	return filepath.Join(m.opts.Home, "sandboxes", sandbox)
}

// open returns the session's instance, creating it on first use and applying
// the current definition.
func (m *Manager) open(name, id, cwd string, def config.Sandbox) (*instance, error) {
	dir := filepath.Dir(cwd)
	if filepath.Dir(dir) != filepath.Join(m.root(name), "sessions") {
		return nil, fmt.Errorf("session %s does not have a work directory of sandbox %q", id, name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return nil, errors.New("the daemon is stopping")
	}
	in := m.sessions[id]
	if in != nil && in.sandbox != name {
		return nil, fmt.Errorf("session %s already runs in sandbox %q", id, in.sandbox)
	}
	if in == nil {
		var err error
		if in, err = m.listen(name, id, dir); err != nil {
			return nil, fmt.Errorf("open sandbox: %w", err)
		}
		m.sessions[id] = in
	}
	in.access.setGroups(def.Access)
	if err := os.WriteFile(filepath.Join(in.run, sshConfigName), sshConfig(def), 0o644); err != nil {
		return nil, fmt.Errorf("open sandbox: %w", err)
	}
	if err := m.writeCLIs(in.run); err != nil {
		return nil, fmt.Errorf("open sandbox: %w", err)
	}
	mcp := make(map[string]*MCPProxy, len(def.MCP))
	for server, spec := range def.MCP {
		mcp[server] = &MCPProxy{Name: server, Server: spec, questions: in.questions}
	}
	gateway := &Gateway{SessionID: id, Token: m.opts.Token, Allow: def.Network.Allow, MCP: mcp, Target: in.access.Connect, Artifacts: def.Artifacts}
	if api := m.api.Load(); api != nil {
		gateway.API = *api
	}
	if inference := m.inference.Load(); inference != nil && m.opts.InferenceKey != nil {
		gateway.Inference, gateway.InferenceKey = *inference, m.opts.InferenceKey(id)
	}
	if len(def.Access) > 0 {
		gateway.AccessTools = &accessTools{access: in.access, ctx: in.ctx, decided: m.opts.Decided}
	}
	in.gateway.Store(gateway)
	if def.Tailscale != nil && !m.opts.Standalone {
		m.nodeLocked(name, *def.Tailscale).start()
	}
	return in, nil
}

func (m *Manager) listen(name, id, dir string) (*instance, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	access, err := OpenAccess(filepath.Join(dir, "grant.json"), &Access{SessionID: id, Sandbox: name, Ask: m.opts.Ask,
		Dial: func(ctx context.Context, address string) (net.Conn, error) { return m.dialTarget(ctx, name, address) }})
	if err != nil {
		return nil, err
	}
	// Unix socket paths are limited to about 100 bytes, so the socket is not
	// kept with the session's other files.
	run, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "tandem-sbx-")
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", filepath.Join(run, socketName))
	if err != nil {
		os.RemoveAll(run)
		return nil, err
	}
	ctx, stop := context.WithCancel(m.ctx)
	in := &instance{sandbox: name, dir: dir, run: run, access: access, ctx: ctx, stop: stop}
	if m.opts.Elicit != nil {
		in.questions = &questions{keepAlive: mcpKeepAlive, ask: func(ctx context.Context, reqID string, request elicitation.Request) (elicitation.Answer, error) {
			return m.opts.Elicit(ctx, id, reqID, request)
		}}
	}
	in.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { in.gateway.Load().ServeHTTP(w, r) })}
	go func() {
		if err := in.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("sandbox gateway stopped", "session_id", id, "sandbox", name, "error", err)
		}
	}()
	slog.Info("sandbox opened", "session_id", id, "sandbox", name)
	return in, nil
}

// writeCLIs puts a launcher script for each configured command in run/bin.
func (m *Manager) writeCLIs(run string) error {
	if m.opts.CLIs == nil {
		return nil
	}
	dir := filepath.Join(run, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, argv := range m.opts.CLIs() {
		quoted := make([]string, len(argv))
		for i, arg := range argv {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		script := "#!/bin/sh\nexec " + strings.Join(quoted, " ") + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (in *instance) close() {
	in.stop()
	in.access.Close()
	_ = in.server.Close()
	_ = os.RemoveAll(in.run)
}

// sshConfig is the container's /etc/ssh/ssh_config: each target alias is a
// host reached through the gateway, which holds it to the session's grant.
func sshConfig(def config.Sandbox) []byte {
	var names []string
	for _, group := range def.Access {
		names = append(names, aliases(group)...)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by Tandem. Other hosts are not reachable from this sandbox.\n")
	if len(names) > 0 {
		b.WriteString("Host " + strings.Join(names, " ") + "\n")
		b.WriteString("  ProxyCommand " + binaryPath + " sandbox-connect %n\n")
		if def.SSH.User != "" {
			b.WriteString("  User " + def.SSH.User + "\n")
		}
		// The tailnet authenticates the target; its SSH host key is only
		// remembered.
		b.WriteString("  StrictHostKeyChecking accept-new\n  ServerAliveInterval 30\n")
	}
	return []byte(b.String())
}

// Remove force-removes a container whose process ended or was killed.
func (m *Manager) Remove(container string) {
	m.podman("rm", "--force", "--ignore", "--time", "0", container)
}

// Close ends a session's processes, gateway and target connections. Its files
// stay, as its grant must if it is ever reopened.
func (m *Manager) Close(id string) {
	m.mu.Lock()
	in := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if in == nil {
		return
	}
	in.close()
	m.sweep(labelSession + "=" + id)
	slog.Info("sandbox closed", "session_id", id, "sandbox", in.sandbox)
}

// CloseWork closes the session whose work directory is cwd.
func (m *Manager) CloseWork(cwd string) {
	m.mu.Lock()
	id := ""
	for sid, in := range m.sessions {
		if in.dir == filepath.Dir(cwd) {
			id = sid
		}
	}
	m.mu.Unlock()
	if id != "" {
		m.Close(id)
	}
}

// MCPServers returns the only MCP servers a sandboxed session's agent gets.
// cwd is the session's work directory.
func (m *Manager) MCPServers(name, sessionID, cwd string) ([]acpadapter.MCPServer, error) {
	def, err := m.Definition(name)
	if err != nil {
		return nil, err
	}
	var out []acpadapter.MCPServer
	type builtin struct{ name, command string }
	builtins := []builtin{{"tandem-control", "mcp-control"}, {"tandem-messages", "mcp-messages"}, {"tandem-paddlers", "mcp-paddlers"}}
	if def.Artifacts {
		builtins = append(builtins, builtin{"tandem-artifacts", "mcp-artifacts"})
	}
	for _, server := range builtins {
		out = append(out, acpadapter.MCPServer{Name: server.name, Command: binaryPath, Args: []string{server.command}, Env: []acp.EnvVariable{
			{Name: "TANDEM_CONTROL_URL", Value: ControlURL}, {Name: "TANDEM_TOKEN", Value: "sandbox"},
			{Name: "TANDEM_AGENT_ID", Value: sessionID}, {Name: "TANDEM_BROWSER_ENABLED", Value: "false"},
			{Name: "TANDEM_WORKSPACE_CWD", Value: cwd}, {Name: "TANDEM_SANDBOX", Value: name},
		}})
	}
	if len(def.Access) > 0 {
		out = append(out, acpadapter.MCPServer{Name: AccessServerName, Type: "http", URL: ControlURL + AccessPath})
	}
	names := make([]string, 0, len(def.MCP))
	for server := range def.MCP {
		names = append(names, server)
	}
	sort.Strings(names)
	for _, server := range names {
		out = append(out, acpadapter.MCPServer{Name: server, Type: "http", URL: ControlURL + MCPPath + url.PathEscape(server)})
	}
	return out, nil
}

// Sweep removes containers a previous daemon run left behind.
func (m *Manager) Sweep() {
	if _, err := os.Stat(filepath.Join(m.opts.Home, "sandboxes")); err == nil {
		m.sweep("")
	}
}

func (m *Manager) sweep(label string) {
	args := []string{"ps", "--all", "--quiet", "--filter", "label=" + labelHome + "=" + m.opts.Home}
	if label != "" {
		args = append(args, "--filter", "label="+label)
	}
	for _, container := range strings.Fields(m.podman(args...)) {
		slog.Info("removing leftover sandbox container", "container", container)
		m.Remove(container)
	}
}

func (m *Manager) podman(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), podmanTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, m.opts.Podman, args...).Output()
	if err != nil {
		var exit *exec.ExitError
		detail := ""
		if errors.As(err, &exit) {
			detail = strings.TrimSpace(string(exit.Stderr))
		}
		slog.Warn("podman command failed", "command", args[0], "error", err, "detail", detail)
	}
	return string(out)
}

// Shutdown closes every session's gateway and the Tailscale clients.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.stop()
	sessions, nodes := m.sessions, m.nodes
	m.sessions, m.nodes = map[string]*instance{}, map[string]*node{}
	m.mu.Unlock()
	for _, in := range sessions {
		in.close()
	}
	for _, n := range nodes {
		n.wait()
	}
}
