package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/ptyadapter"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/terminalhost"
	"github.com/aiguy110/tandem/internal/uploads"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

type DefaultFactory struct {
	Assets     *assets.Store
	Config     config.Config
	MCPServers func(sessionID, workspaceCWD string) ([]browser.MCPServer, error)
	// OutsideGrants keeps each session's approvals for file access outside
	// its workspace across agent relaunches. Nil scopes them to one launch.
	OutsideGrants *acpadapter.OutsideGrantRegistry
	// PaddlerFileGrants persists outside-workspace grants shared by all
	// sessions of a paddler. Nil offers no paddler-wide option.
	PaddlerFileGrants acpadapter.PaddlerFileGrants
	// SessionEnv adds variables to every agent process a session launches
	// (its inference credentials). Configured agent env wins on conflict.
	SessionEnv func(sessionID string) map[string]string
	// StandaloneACPDir runs a prebuilt ACP process without the managed runtime
	// or inherited host environment. It changes the subprocess startup
	// directory only: ACP still receives the session's workspace.
	StandaloneACPDir string
	// Sandboxes runs the sessions whose workspace is a sandbox. Without it
	// those sessions cannot start.
	Sandboxes *sandbox.Manager
}

// sandboxCommand wraps argv to run in the session's container.
func sandboxCommand(m *sandbox.Manager, ws workspace.Workspace, sessionID, cwd string, argv []string, env map[string]string, tty bool) (sandbox.Command, error) {
	if m == nil {
		return sandbox.Command{}, errors.New("sandboxes are not available on this host")
	}
	return m.Command(sandbox.Launch{Sandbox: ws.Sandbox, SessionID: sessionID, CWD: cwd, Argv: argv, Env: env, TTY: tty})
}

// startSandboxed launches a sandboxed session's agent. The agent gets none of
// the host-side services an ordinary one does: no filesystem or terminal
// calls, no configured MCP servers, and none of the daemon's environment.
func (f DefaultFactory) startSandboxed(ctx context.Context, req agentadapter.StartRequest, launch *agentadapter.Launch, env map[string]string) (agentadapter.Adapter, error) {
	ws := req.Spec.Workspace
	progress.Report(ctx, "Starting sandbox "+ws.Sandbox+"…")
	argv := append([]string{launch.Cmd}, launch.Args...)
	cmd, err := sandboxCommand(f.Sandboxes, ws, req.SessionID, req.CWD, argv, env, false)
	if err != nil {
		return nil, err
	}
	servers, err := f.Sandboxes.MCPServers(ws.Sandbox, req.SessionID, req.CWD)
	if err != nil {
		return nil, err
	}
	a, err := acpadapter.StartAdapter(ctx, acpadapter.AdapterConfig{
		SessionID: req.SessionID, Cwd: req.CWD, ResumeSessionID: req.ResumeSessionID, CaptureReplay: req.CaptureReplay,
		MCPServers: servers, Assets: f.Assets, Confined: true,
		UploadDir:            uploads.SessionDir(f.Config.UploadsDir, req.SessionID),
		ParentToolCallIDPath: launch.ParentToolCallIDPath, Subagents: req.Subagents,
		SystemPromptAppend: agentadapter.PaddlerSystemPrompt(req.Spec),
		AuthLaunch: func(args []string, extra map[string]string) ([]string, []string, error) {
			merged := maps.Clone(env)
			maps.Copy(merged, extra)
			signIn, err := sandboxCommand(f.Sandboxes, ws, req.SessionID, req.CWD, append(append([]string{}, argv...), args...), merged, true)
			return signIn.Argv(), signIn.Env, err
		},
		Transport: acp.Config{Command: cmd.Path, Args: cmd.Args, Env: cmd.Env, Stderr: os.Stderr},
	})
	if err != nil {
		f.Sandboxes.Remove(cmd.Container)
		return nil, fmt.Errorf("start in sandbox %s: %w", ws.Sandbox, err)
	}
	go func() {
		<-a.Done()
		f.Sandboxes.Remove(cmd.Container)
	}()
	wrapped := &acpAdapter{Adapter: a, appender: &eventAppender{fallback: req.Log}, events: make(chan eventlog.Event, 256)}
	go wrapped.forwardEvents()
	return wrapped, nil
}

// withSessionEnv overlays configured onto the session's own variables.
func (f DefaultFactory) withSessionEnv(sessionID string, configured map[string]string) map[string]string {
	if f.SessionEnv == nil {
		return maps.Clone(configured)
	}
	env := f.SessionEnv(sessionID)
	maps.Copy(env, configured)
	return env
}

func (f DefaultFactory) Start(ctx context.Context, req agentadapter.StartRequest) (agentadapter.Adapter, error) {
	launch := req.Spec.ResolvedLaunch
	if launch == nil {
		return nil, errors.New("adapter launch was not resolved")
	}
	if req.Spec.Adapter == "pty" {
		if launch.Terminal == nil {
			return nil, errors.New("terminal launch is missing")
		}
		progress.Report(ctx, "Launching terminal process…")
		a := ptyadapter.New(req.SessionID)
		if req.Spec.Workspace.Kind == workspace.KindSandbox {
			cmd, err := sandboxCommand(f.Sandboxes, req.Spec.Workspace, req.SessionID, req.CWD, append([]string{launch.Terminal.Cmd}, launch.Terminal.StartArgs...), launch.Terminal.Env, true)
			if err != nil {
				return nil, err
			}
			if err := a.Spawn(ctx, ptyadapter.SpawnOptions{Command: cmd.Path, Args: cmd.Args, Env: envMap(cmd.Env)}); err != nil {
				return nil, err
			}
			go func() {
				<-a.Done()
				f.Sandboxes.Remove(cmd.Container)
			}()
			return &ptyAdapter{Adapter: a}, nil
		}
		if err := a.Spawn(ctx, ptyadapter.SpawnOptions{Command: launch.Terminal.Cmd, Args: launch.Terminal.StartArgs, Dir: req.CWD, Env: f.withSessionEnv(req.SessionID, launch.Terminal.Env)}); err != nil {
			return nil, err
		}
		return &ptyAdapter{Adapter: a}, nil
	}
	if launch.ACP == nil {
		return nil, errors.New("ACP launch is missing")
	}
	if f.StandaloneACPDir != "" {
		return f.startStandaloneACP(ctx, req, launch.ACP)
	}
	// The pinned distribution says nothing about whether the JS runtime it runs
	// on (or the shared browser MCP server) is present on this host yet.
	progress.Report(ctx, "Checking JavaScript runtime…")
	if err := runtimeinstall.EnsureRuntime(ctx, f.Config, os.Stderr); err != nil {
		return nil, fmt.Errorf("provision runtime for %s: %w", req.Spec.Agent, err)
	}
	if launch.Distribution == nil {
		if runtimeinstall.ManagedLaunch(req.Spec.Agent, launch.ACP.Args) {
			progress.Report(ctx, "Checking "+req.Spec.Agent+" agent runtime install…")
			if err := runtimeinstall.EnsureAgent(ctx, f.Config, req.Spec.Agent, os.Stderr); err != nil {
				return nil, fmt.Errorf("provision agent %s: %w", req.Spec.Agent, err)
			}
		}
	} else if entry, ok := runtimeinstall.EntryPoint(req.Spec.Agent, launch.Distribution); !ok || launch.ACP == nil || len(launch.ACP.Args) == 0 || launch.ACP.Args[0] != entry {
		return nil, fmt.Errorf("managed agent %s has an invalid pinned distribution", req.Spec.Agent)
	}
	if req.Spec.Workspace.Kind == workspace.KindSandbox {
		env := maps.Clone(launch.ACP.Env)
		if env == nil {
			env = map[string]string{}
		}
		if err := seedCodexModel(req, env); err != nil {
			return nil, err
		}
		return f.startSandboxed(ctx, req, launch.ACP, env)
	}
	env := f.withSessionEnv(req.SessionID, launch.ACP.Env)
	if env == nil {
		env = map[string]string{}
	}
	if err := seedCodexModel(req, env); err != nil {
		return nil, err
	}
	fs, err := workspacefs.Open(req.CWD)
	if err != nil {
		return nil, err
	}
	proxy := &eventAppender{fallback: req.Log}
	var terminalEnv map[string]string
	if f.SessionEnv != nil {
		terminalEnv = f.SessionEnv(req.SessionID)
	}
	host, err := terminalhost.New(terminalhost.Options{DefaultCwd: req.CWD, EventLog: proxy, Env: terminalEnv})
	if err != nil {
		fs.Close()
		return nil, err
	}
	mcpServers, notices, err := f.acpMCPServers(ctx, req)
	if err != nil {
		fs.Close()
		host.Close(context.Background())
		return nil, err
	}
	var grants *acpadapter.OutsideGrants
	if f.OutsideGrants != nil {
		grants = f.OutsideGrants.For(req.SessionID)
	}
	a, err := acpadapter.StartAdapter(ctx, acpadapter.AdapterConfig{SessionID: req.SessionID, Cwd: req.CWD, ResumeSessionID: req.ResumeSessionID, CaptureReplay: req.CaptureReplay, Fork: acpFork(req.Fork), MCPServers: mcpServers, Assets: f.Assets, WorkspaceFS: fs, OutsideGrants: grants, PaddlerFileGrants: f.PaddlerFileGrants, UploadDir: uploads.SessionDir(f.Config.UploadsDir, req.SessionID), Terminals: host, ParentToolCallIDPath: launch.ACP.ParentToolCallIDPath, FSReadDisabled: launch.ACP.FSReadDisabled, FSWriteDisabled: launch.ACP.FSWriteDisabled, Subagents: req.Subagents, SystemPromptAppend: agentadapter.PaddlerSystemPrompt(req.Spec), Transport: acp.Config{Command: launch.ACP.Cmd, Args: launch.ACP.Args, Dir: req.CWD, Env: envList(env), Stderr: os.Stderr}})
	if err != nil {
		host.Close(context.Background())
		fs.Close()
		return nil, err
	}
	wrapped := &acpAdapter{Adapter: a, fs: fs, host: host, appender: proxy, events: make(chan eventlog.Event, 256)}
	for _, notice := range notices {
		wrapped.events <- notice
	}
	go wrapped.forwardEvents()
	return wrapped, nil
}

func (f DefaultFactory) acpMCPServers(ctx context.Context, req agentadapter.StartRequest) ([]acpadapter.MCPServer, []eventlog.Event, error) {
	if f.MCPServers == nil {
		return nil, nil, nil
	}
	progress.Report(ctx, "Preparing MCP servers…")
	configured, err := f.MCPServers(req.SessionID, req.CWD)
	if err != nil {
		return nil, nil, fmt.Errorf("load MCP servers: %w", err)
	}
	servers := make([]acpadapter.MCPServer, 0, len(configured))
	var notices []eventlog.Event
	for _, server := range configured {
		if server.AuthRequired {
			// Withhold unreachable servers instead of sending the agent
			// to a harness-specific sign-in dead end.
			notice, err := eventlog.Encode(mcpAuthRequiredEvent{Server: server.Name, ServerKey: server.AuthKey})
			if err != nil {
				slog.Error("MCP sign-in notice not recorded", "session_id", req.SessionID, "server", server.Name, "error", err)
				continue
			}
			notices = append(notices, notice)
			continue
		}
		env := make([]acp.EnvVariable, len(server.Env))
		for i, variable := range server.Env {
			env[i] = acp.EnvVariable{Name: variable.Name, Value: variable.Value}
		}
		headers := make([]acp.EnvVariable, len(server.Headers))
		for i, header := range server.Headers {
			headers[i] = acp.EnvVariable{Name: header.Name, Value: header.Value}
		}
		servers = append(servers, acpadapter.MCPServer{Name: server.Name, Type: server.Type, Command: server.Command, Args: server.Args, Env: env, URL: server.URL, Headers: headers})
	}
	return servers, notices, nil
}

// startStandaloneACP leaves filesystem and shell tools to the agent. It
// deliberately does not offer host-side terminal or child-session services.
func (f DefaultFactory) startStandaloneACP(ctx context.Context, req agentadapter.StartRequest, launch *agentadapter.Launch) (agentadapter.Adapter, error) {
	env := f.withSessionEnv(req.SessionID, launch.Env)
	servers, notices, err := f.acpMCPServers(ctx, req)
	if err != nil {
		return nil, err
	}
	a, err := acpadapter.StartAdapter(ctx, acpadapter.AdapterConfig{
		SessionID: req.SessionID, Cwd: req.CWD, ResumeSessionID: req.ResumeSessionID, CaptureReplay: req.CaptureReplay,
		MCPServers: servers, Assets: f.Assets, UploadDir: uploads.SessionDir(f.Config.UploadsDir, req.SessionID),
		Transport: acp.Config{Command: launch.Cmd, Args: launch.Args, Dir: f.StandaloneACPDir, Env: envListFrom([]string{}, env), Stderr: os.Stderr},
	})
	if err != nil {
		return nil, err
	}
	wrapped := &acpAdapter{Adapter: a, appender: &eventAppender{fallback: req.Log}, events: make(chan eventlog.Event, 256)}
	for _, notice := range notices {
		wrapped.events <- notice
	}
	go wrapped.forwardEvents()
	return wrapped, nil
}

// seedCodexModel supplies the saved model before session/load can emit a
// mismatch warning. Each adapter owns its bridge process; no global config is
// changed. Keep applying the full saved session configuration after load too.
func seedCodexModel(req agentadapter.StartRequest, env map[string]string) error {
	if req.Spec.Agent != "codex" || len(req.Spec.SessionConfig) == 0 {
		return nil
	}
	var saved persistedSessionConfig
	if err := json.Unmarshal(req.Spec.SessionConfig, &saved); err != nil {
		return fmt.Errorf("decode Codex session settings: %w", err)
	}
	model, ok := saved.ConfigOptions["model"].(string)
	if !ok || model == "" {
		return nil
	}
	raw, exists := env["CODEX_CONFIG"]
	if !exists && req.Spec.Workspace.Kind != workspace.KindSandbox {
		raw = os.Getenv("CODEX_CONFIG")
	}
	config := map[string]json.RawMessage{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			return fmt.Errorf("decode CODEX_CONFIG for saved model: %w", err)
		}
	}
	if config == nil {
		config = map[string]json.RawMessage{}
	}
	config["model"], _ = json.Marshal(model)
	merged, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("encode Codex startup settings: %w", err)
	}
	env["CODEX_CONFIG"] = string(merged)
	slog.Info("seeded Codex startup model", "session_id", req.SessionID, "model", model, "resume", req.ResumeSessionID != "")
	return nil
}

func envMap(list []string) map[string]string {
	out := make(map[string]string, len(list))
	for _, entry := range list {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

func envList(m map[string]string) []string {
	return envListFrom(os.Environ(), m)
}

func envListFrom(out []string, m map[string]string) []string {
	positions := make(map[string]int, len(out))
	for i, entry := range out {
		key, _, _ := strings.Cut(entry, "=")
		positions[key] = i
	}
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry := key + "=" + m[key]
		if i, ok := positions[key]; ok {
			out[i] = entry
		} else {
			positions[key] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

type acpAdapter struct {
	*acpadapter.Adapter
	fs       *workspacefs.FS
	host     *terminalhost.Host
	appender *eventAppender
	events   chan eventlog.Event
}

func (a *acpAdapter) Events() <-chan eventlog.Event { return a.events }
func (a *acpAdapter) forwardEvents() {
	defer close(a.events)
	for {
		select {
		case ev, ok := <-a.Adapter.Events():
			if !ok {
				return
			}
			select {
			case a.events <- ev:
			case <-a.Adapter.Done():
				a.drainEvents()
				return
			}
		case <-a.Adapter.Done():
			a.drainEvents()
			return
		}
	}
}

func (a *acpAdapter) drainEvents() {
	for {
		select {
		case ev, ok := <-a.Adapter.Events():
			if !ok {
				return
			}
			select {
			case a.events <- ev:
			default:
			}
		default:
			return
		}
	}
}

type eventAppender struct {
	mu       sync.RWMutex
	sink     func(eventlog.Event) (eventlog.LoggedEvent, error)
	fallback *eventlog.Log
}

func (a *eventAppender) Append(ev eventlog.Event) (eventlog.LoggedEvent, error) {
	a.mu.RLock()
	sink := a.sink
	a.mu.RUnlock()
	if sink != nil {
		return sink(ev)
	}
	return a.fallback.Append(ev)
}
func (a *eventAppender) bind(sink func(eventlog.Event) (eventlog.LoggedEvent, error)) {
	a.mu.Lock()
	a.sink = sink
	a.mu.Unlock()
}
func (a *acpAdapter) BindEventSink(sink func(eventlog.Event) (eventlog.LoggedEvent, error)) {
	a.appender.bind(sink)
}

func (a *acpAdapter) Capabilities() agentadapter.Capabilities {
	c := a.Adapter.Capabilities()
	return agentadapter.Capabilities{Structured: c.Structured, Terminals: a.host != nil, LoadSession: c.LoadSession, ForkSession: c.ForkSession, FS: a.fs != nil, Image: c.Image, Steering: c.Steering}
}
func (a *acpAdapter) Steer(ctx context.Context, b []agentadapter.PromptBlock) error {
	in := make([]acpadapter.PromptBlock, len(b))
	for i, x := range b {
		in[i] = acpadapter.PromptBlock{Type: x.Type, Text: x.Text, AssetID: x.AssetID, MIMEType: x.MIMEType, Name: x.Name}
	}
	return a.Adapter.Steer(ctx, in)
}
func (a *acpAdapter) Prompt(ctx context.Context, b []agentadapter.PromptBlock) (string, error) {
	in := make([]acpadapter.PromptBlock, len(b))
	for i, x := range b {
		in[i] = acpadapter.PromptBlock{Type: x.Type, Text: x.Text, AssetID: x.AssetID, MIMEType: x.MIMEType, Name: x.Name}
	}
	return a.Adapter.Prompt(ctx, in)
}
func (a *acpAdapter) Aside(ctx context.Context, id string, b []agentadapter.PromptBlock) (string, error) {
	in := make([]acpadapter.PromptBlock, len(b))
	for i, x := range b {
		in[i] = acpadapter.PromptBlock{Type: x.Type, Text: x.Text, AssetID: x.AssetID, MIMEType: x.MIMEType, Name: x.Name}
	}
	return a.Adapter.Aside(ctx, id, in)
}
func (a *acpAdapter) ValidatePrompt(b []agentadapter.PromptBlock) error {
	in := make([]acpadapter.PromptBlock, len(b))
	for i, x := range b {
		in[i] = acpadapter.PromptBlock{Type: x.Type, Text: x.Text, AssetID: x.AssetID, MIMEType: x.MIMEType, Name: x.Name}
	}
	return a.Adapter.ValidatePrompt(in)
}
func (a *acpAdapter) SendInput([]byte) error {
	return errors.New("ACP adapter does not accept raw input")
}
func (a *acpAdapter) Resize(uint16, uint16) error {
	return errors.New("ACP adapter does not support resize")
}
func (a *acpAdapter) Close(ctx context.Context) error {
	err := a.Adapter.Close()
	if a.host == nil { // sandboxed: no host-side services
		return err
	}
	if e := a.host.Close(ctx); err == nil {
		err = e
	}
	if e := a.fs.Close(); err == nil {
		err = e
	}
	return err
}

type ptyAdapter struct{ *ptyadapter.Adapter }

func (a *ptyAdapter) Capabilities() agentadapter.Capabilities { return agentadapter.Capabilities{} }
func (a *ptyAdapter) ExternalSessionID() string               { return "" }
func (a *ptyAdapter) Prompt(context.Context, []agentadapter.PromptBlock) (string, error) {
	return "", errors.New("PTY adapter does not support structured prompts")
}
func (a *ptyAdapter) RespondElicitation(string, elicitation.Answer) error {
	return errors.New("PTY adapter does not support forms")
}
func (a *ptyAdapter) RespondPermission(string, string) error {
	return errors.New("PTY adapter does not support permissions")
}
func (a *ptyAdapter) Close(ctx context.Context) error { return a.Dispose(ctx) }

func acpFork(point *agentadapter.ForkPoint) *acpadapter.ForkPoint {
	if point == nil {
		return nil
	}
	return &acpadapter.ForkPoint{SessionID: point.SessionID, MessageID: point.MessageID}
}
