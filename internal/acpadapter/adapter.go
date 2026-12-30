package acpadapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aiguy110/tandem/internal/progress"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/terminalhost"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

// AssetStore is the narrow asset-store surface needed to resolve prompt images
// and capture image-bearing tool results before they enter the event log.
type AssetStore interface {
	Get(sessionID, assetID string) (assets.Stored, error)
	Put(sessionID string, data []byte, declaredMIME string) (assets.Stored, error)
}

type MCPServer struct {
	Name    string            `json:"name"`
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     []acp.EnvVariable `json:"env"`
	URL     string            `json:"url,omitempty"`
	Headers []acp.EnvVariable `json:"headers,omitempty"`
}

// MarshalJSON emits the transport-specific shape the ACP schema requires.
// The schema validates mcpServers entries against a union whose stdio branch
// requires `args` and `env` and whose http/sse branches require `headers`, all
// as arrays. Go's `omitempty` drops empty slices entirely, so an HTTP server
// declared without headers (or a stdio server without args) failed every union
// branch and the agent rejected session/new with -32602 Invalid params.
func (s MCPServer) MarshalJSON() ([]byte, error) {
	switch strings.ToLower(s.Type) {
	case "http", "sse":
		return json.Marshal(struct {
			Name    string            `json:"name"`
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers []acp.EnvVariable `json:"headers"`
		}{Name: s.Name, Type: strings.ToLower(s.Type), URL: s.URL, Headers: nonNilEnv(s.Headers)})
	default:
		args := s.Args
		if args == nil {
			args = []string{}
		}
		return json.Marshal(struct {
			Name    string            `json:"name"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     []acp.EnvVariable `json:"env"`
		}{Name: s.Name, Command: s.Command, Args: args, Env: nonNilEnv(s.Env)})
	}
}

func nonNilEnv(in []acp.EnvVariable) []acp.EnvVariable {
	if in == nil {
		return []acp.EnvVariable{}
	}
	return in
}

type AdapterConfig struct {
	Transport       acp.Config
	SessionID       string
	Cwd             string
	ResumeSessionID string
	CaptureReplay   bool
	// Fork starts the adapter on a session/fork of an existing session; the
	// fork's replayed history is suppressed (the daemon copies its own log).
	Fork        *ForkPoint
	MCPServers  []MCPServer
	Assets      AssetStore
	WorkspaceFS *workspacefs.FS
	// Confined marks an agent that must not read host files (a sandboxed
	// one). File references in its output are then resolved only inside Cwd.
	Confined bool
	// AuthLaunch replaces how terminal sign-in methods are launched, given
	// the arguments and environment the agent adds; nil runs Transport's
	// command on the host.
	AuthLaunch func(args []string, env map[string]string) (argv, environ []string, err error)
	// OutsideGrants holds the session's standing approvals for file access
	// outside WorkspaceFS. Nil starts the adapter with none.
	OutsideGrants *OutsideGrants
	// PaddlerFileGrants, when set, lets a paddler's session use and add
	// grants shared by all of that paddler's sessions.
	PaddlerFileGrants PaddlerFileGrants
	Terminals         *terminalhost.Host
	Logger            *log.Logger
	// ParentToolCallIDPath is a dotted path into a session/update's `_meta`
	// whose value is the parent tool call's id (see config.ACPMeta). When set,
	// updates carrying it are annotated with a normalized `parentId`. Empty
	// disables the lookup — the common case for agents without subagent meta.
	ParentToolCallIDPath string
	// FSReadDisabled / FSWriteDisabled withhold the fs.readTextFile /
	// fs.writeTextFile client capability even when WorkspaceFS is set, so the
	// agent reads or writes on disk itself and Tandem raises no
	// outside-the-workspace approval for that operation.
	FSReadDisabled  bool
	FSWriteDisabled bool
	// UploadDir is the session's scratch directory for user uploads, outside
	// the workspace. ACP file access below it needs no approval, and agents
	// advertising `sessionCapabilities.additionalDirectories` get it as an
	// additional root so their own tools may read it too.
	UploadDir string
	// Subagents hosts the agent's subagent sessions (ACP "Subagent Sessions"
	// RFD). When set, the client advertises `subagents` and routes each child
	// session's traffic to it; nil leaves subagent support unadvertised.
	Subagents agentadapter.SubagentRouter
	// SystemPromptAppend is text the agent appends to its system prompt. It is
	// sent as `_meta.systemPrompt.append` on every session start (new, load,
	// fork), since bridges such as claude-agent-acp apply it only when the
	// session is created or adopted. Empty sends no `_meta.systemPrompt`.
	SystemPromptAppend string
}

// ForkPoint names the external session to fork and, optionally, the agent
// message the fork's history ends with. An empty MessageID forks it whole.
type ForkPoint struct {
	SessionID string
	MessageID string
}

type Capabilities struct {
	Structured  bool
	LoadSession bool
	ForkSession bool
	Image       bool
	Steering    bool
}

type PromptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	AssetID  string `json:"assetId,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	Name     string `json:"name,omitempty"`
}

type SessionState struct {
	Modes         json.RawMessage   `json:"modes,omitempty"`
	ConfigOptions []json.RawMessage `json:"configOptions,omitempty"`
}

// Approval is the registry-facing view of an outstanding ACP permission
// request. The wire request ID remains private to the adapter.
type Approval struct {
	ReqID      string           `json:"reqId"`
	ToolCallID string           `json:"toolCallId"`
	Title      string           `json:"title"`
	Options    []ApprovalOption `json:"options"`
	// Elicitation is set when the request is a form instead of options.
	Elicitation *elicitation.Request `json:"elicitation,omitempty"`
}

type ApprovalOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind,omitempty"`
	// Group labels alternatives of one choice: consecutive options sharing it
	// render as a single control (a picker of their names), not as buttons.
	Group string `json:"group,omitempty"`
}

type pendingPermission struct {
	wireID json.RawMessage
	// local is set for approvals Tandem raises itself (outside-workspace file
	// access) instead of the agent: the choice is delivered here, not on the
	// wire.
	local chan<- string
	// sessionID is the ACP session the request addresses; a subagent's
	// request is shown, and resolved, in that child's Tandem session.
	sessionID string
	approval  Approval
}

// OptionalUpdateError is diagnostic only. ACP can add session/update variants;
// clients must ignore those they do not understand.
type OptionalUpdateError struct{ Variant string }

func (e *OptionalUpdateError) Error() string {
	return "acp: ignored optional session update " + e.Variant
}

type Adapter struct {
	cfg    AdapterConfig
	ctx    context.Context
	cancel context.CancelFunc
	tr     *acp.Transport

	events     chan eventlog.Event
	errs       chan error
	done       chan struct{}
	promptGate chan struct{}
	// replayBarrier flushes replayed session/load notifications through readLoop
	// before the replaying gate is cleared (see endReplay).
	replayBarrier chan chan struct{}
	asideBarrier  chan chan struct{}

	mu        sync.RWMutex
	caps      Capabilities
	sessionID string
	// loadingSessionID is the session a session/load in flight is adopting;
	// its replay addresses that id before sessionID is updated.
	loadingSessionID string
	state            SessionState
	replaying        bool
	// loading is set for the whole session/load replay, even when the replay
	// is captured (replaying false), so replayed output never looks live.
	loading     bool
	permissions map[string]pendingPermission
	// cancelledRequests holds withdrawals that arrived before their request.
	cancelledRequests []string
	// mcpTools holds the running tool calls that go to an MCP server.
	mcpTools map[string]mcpToolCall
	// agentName is agentInfo.name from initialize.
	agentName     string
	liveTools     map[string]struct{}
	toolFiles     map[string]string
	toolTerminals map[string]string
	// lastToolUpdate holds the encoded form of the most recent forwarded
	// tool_call_update per live tool call, so byte-identical repeats (omp
	// re-sends unchanged terminal snapshots every 250ms) are dropped.
	lastToolUpdate map[string]string
	serviceCtx     context.Context
	serviceStop    context.CancelFunc
	serviceWG      sync.WaitGroup
	serviceDone    bool
	turnSessionID  string
	turnCancelled  bool
	asideID        string
	asideSessionID string
	// children holds the ACP child session ids announced on this connection
	// and accepted by cfg.Subagents.
	children map[string]*subagentLink
	// childTurns tracks the client turns in flight on each child
	// (PromptSubagent), independently of the main session's turn.
	childTurns map[string]*childTurn
	// subagentSendToParent is set when initialize advertised omp's
	// `_omp/subagent/send_to_parent` (`_meta.omp.subagentSendToParent`).
	subagentSendToParent bool
	// quota is whether the agent answers quota/status.
	quota bool
	// additionalDirs lists the roots, beyond cwd, declared on every session
	// start: the upload directory when the agent supports
	// `additionalDirectories`.
	additionalDirs []string
	// rootHandoff tracks a send_to_parent request that can open a root turn.
	rootHandoff *rootHandoff
	// authMethods are the `terminal` sign-in methods advertised at initialize,
	// resolved to runnable commands (see auth.go).
	authMethods []agentadapter.TerminalAuthMethod
	fatal       error
	closeOnce   sync.Once
	// parentPath is cfg.ParentToolCallIDPath pre-split on "." (nil when unset),
	// used to pull a normalized parentId out of each update's `_meta`.
	parentPath []string
	// auto tracks turns the agent starts on its own (see autonomous.go).
	auto *autonomousTracker
	// outside is cfg.OutsideGrants, or a fresh set when none was supplied.
	outside *OutsideGrants
}

var permissionCounter atomic.Uint64

// StartAdapter launches an ACP process and completes initialize plus either
// session/new or capability-gated session/load before returning. ctx bounds
// startup only: callers pass request- or timeout-scoped contexts, so the
// process lives until Close rather than until ctx ends.
func StartAdapter(ctx context.Context, cfg AdapterConfig) (*Adapter, error) {
	if cfg.SessionID == "" {
		return nil, errors.New("acp adapter: agent ID is required")
	}
	childCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	transportCfg := cfg.Transport
	if transportCfg.Dir == "" {
		transportCfg.Dir = cfg.Cwd
	}
	progress.Report(ctx, "Launching ACP adapter process…")
	tr, err := acp.Start(childCtx, transportCfg)
	if err != nil {
		cancel()
		return nil, err
	}
	if cfg.MCPServers == nil {
		// ACP requires an array; null is not accepted by omp on session/new.
		cfg.MCPServers = []MCPServer{}
	}
	serviceCtx, serviceStop := context.WithCancel(childCtx)
	a := &Adapter{cfg: cfg, ctx: childCtx, cancel: cancel, tr: tr, events: make(chan eventlog.Event, 256), errs: make(chan error, 32), done: make(chan struct{}), permissions: make(map[string]pendingPermission), mcpTools: make(map[string]mcpToolCall), liveTools: make(map[string]struct{}), toolFiles: make(map[string]string), toolTerminals: make(map[string]string), lastToolUpdate: make(map[string]string), serviceCtx: serviceCtx, serviceStop: serviceStop, auto: newAutonomousTracker()}
	if cfg.ParentToolCallIDPath != "" {
		a.parentPath = strings.Split(cfg.ParentToolCallIDPath, ".")
	}
	a.outside = cfg.OutsideGrants
	if a.outside == nil {
		a.outside = &OutsideGrants{}
	}
	a.promptGate = make(chan struct{}, 1)
	a.promptGate <- struct{}{}
	a.replayBarrier = make(chan chan struct{})
	a.asideBarrier = make(chan chan struct{})
	if cfg.Subagents != nil {
		// Bound before any child can be announced, so every child is
		// drivable through this connection from its first update.
		cfg.Subagents.BindSubagentController(a)
	}
	go a.readLoop()

	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession         bool `json:"loadSession"`
			SessionCapabilities struct {
				Fork                  *struct{} `json:"fork"`
				AdditionalDirectories *struct{} `json:"additionalDirectories"`
			} `json:"sessionCapabilities"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			Quota json.RawMessage `json:"quota"`
		} `json:"agentCapabilities"`
		Meta struct {
			Steering struct {
				Supported bool `json:"supported"`
			} `json:"steering"`
			Omp struct {
				SubagentSendToParent bool `json:"subagentSendToParent"`
			} `json:"omp"`
		} `json:"_meta"`
		AuthMethods []json.RawMessage `json:"authMethods"`
		AgentInfo   struct {
			Name string `json:"name"`
		} `json:"agentInfo"`
	}
	progress.Report(ctx, "Waiting for ACP adapter to initialize…")
	if err := tr.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": a.clientCapabilities(),
		"clientInfo":         map[string]string{"name": "tandem", "version": "go"},
	}, &init); err != nil {
		a.Close()
		return nil, fmt.Errorf("acp initialize: %w", err)
	}
	if init.ProtocolVersion != 1 {
		a.Close()
		return nil, fmt.Errorf("acp initialize: unsupported or missing protocolVersion %d", init.ProtocolVersion)
	}
	a.mu.Lock()
	a.caps = Capabilities{Structured: true, LoadSession: init.AgentCapabilities.LoadSession, ForkSession: init.AgentCapabilities.SessionCapabilities.Fork != nil, Image: init.AgentCapabilities.PromptCapabilities.Image, Steering: init.Meta.Steering.Supported}
	a.subagentSendToParent = cfg.Subagents != nil && init.Meta.Omp.SubagentSendToParent
	a.quota = quotaAdvertised(init.AgentCapabilities.Quota)
	a.agentName = init.AgentInfo.Name
	a.authMethods = a.terminalAuthMethods(init.AuthMethods)
	a.mu.Unlock()
	if cfg.UploadDir != "" && init.AgentCapabilities.SessionCapabilities.AdditionalDirectories != nil {
		// The directory must exist for an agent to accept it as a root;
		// it holds nothing until the first upload.
		if err := os.MkdirAll(cfg.UploadDir, 0o700); err != nil {
			slog.Warn("acp upload directory unavailable; not declaring it to the agent", "session", cfg.SessionID, "dir", cfg.UploadDir, "error", err)
		} else {
			a.additionalDirs = []string{cfg.UploadDir}
		}
	}
	if a.subagentSendToParent {
		slog.Info("acp agent can send subagent results to their parent", "session", cfg.SessionID)
	}
	a.emit(map[string]any{"kind": "prompt_capabilities", "image": init.AgentCapabilities.PromptCapabilities.Image})
	a.emit(map[string]any{"kind": "aside_capabilities", "fork": init.AgentCapabilities.SessionCapabilities.Fork != nil})
	a.emit(map[string]any{"kind": "steering_capabilities", "supported": init.Meta.Steering.Supported})

	if cfg.Fork != nil {
		progress.Report(ctx, "Forking agent session…")
		err = a.startFork(ctx, *cfg.Fork, init.AgentCapabilities.LoadSession)
	} else if cfg.ResumeSessionID != "" && init.AgentCapabilities.LoadSession {
		a.mu.Lock()
		a.replaying = !cfg.CaptureReplay
		a.mu.Unlock()
		progress.Report(ctx, "Waiting for agent to load session…")
		err = a.load(ctx, cfg.ResumeSessionID)
		a.endReplay()
	} else {
		progress.Report(ctx, "Waiting for agent harness to create session…")
		err = a.newSession(ctx)
	}
	if err != nil {
		a.Close()
		return nil, a.authRequired(err)
	}
	a.emitConfigIfPresent()
	a.emit(map[string]any{"kind": "status", "status": "idle"})
	return a, nil
}

func (a *Adapter) clientCapabilities() map[string]any {
	caps := make(map[string]any)
	if a.cfg.WorkspaceFS != nil {
		caps["fs"] = map[string]bool{"readTextFile": !a.cfg.FSReadDisabled, "writeTextFile": !a.cfg.FSWriteDisabled}
		if a.cfg.FSReadDisabled || a.cfg.FSWriteDisabled {
			slog.Info("acp withholding fs capabilities", "session", a.cfg.SessionID, "readTextFile", !a.cfg.FSReadDisabled, "writeTextFile", !a.cfg.FSWriteDisabled)
		}
	}
	if a.cfg.Terminals != nil {
		caps["terminal"] = true
	}
	// Opt in to ACP's (unstable) first-class compaction lifecycle. Without it,
	// bridges fall back to a synthetic "Compact conversation" tool call that
	// cannot carry the retained summary.
	caps["session"] = map[string]any{"compaction": map[string]any{}}
	// Opt in to terminal auth methods: on auth_required Tandem runs the
	// method's command in the session's Terminal tab.
	caps["auth"] = map[string]any{"terminal": true}
	// Forms from MCP servers and the agent itself are shown as cards. The url
	// mode is not offered: nothing here opens links on an agent's behalf.
	caps["elicitation"] = map[string]any{"form": map[string]any{}}
	// Opt in to the (unstable) Subagent Sessions RFD only when this adapter
	// can host the child sessions; omp checks `subagents != null`.
	if a.cfg.Subagents != nil {
		caps["subagents"] = map[string]any{}
		slog.Info("acp advertising subagent sessions", "session", a.cfg.SessionID)
	}
	return caps
}

func (a *Adapter) newSession(ctx context.Context) error {
	var raw struct {
		SessionID     string            `json:"sessionId"`
		Modes         json.RawMessage   `json:"modes"`
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	if err := a.tr.Call(ctx, "session/new", a.withSessionParams(map[string]any{"cwd": a.cwd(), "mcpServers": a.cfg.MCPServers}), &raw); err != nil {
		return fmt.Errorf("acp session/new: %w", err)
	}
	if raw.SessionID == "" {
		return errors.New("acp session/new: response is missing sessionId")
	}
	a.mu.Lock()
	a.sessionID, a.state = raw.SessionID, SessionState{Modes: cloneRaw(raw.Modes), ConfigOptions: normalizeConfigOptions(raw.ConfigOptions)}
	a.mu.Unlock()
	return nil
}

// startFork creates the adapter's session as an ACP session/fork of another
// session, cut after point.MessageID when one is given. The fork point uses
// the `_meta.jetbrains.air.fork` extension understood by the Claude and Codex
// bridges; a bridge that ignores it forks the whole conversation, so callers
// only rely on it for bridges known to honor it. The fork is then loaded so
// the bridge adopts it as a live session, with its replay suppressed.
func (a *Adapter) startFork(ctx context.Context, point ForkPoint, loadSession bool) error {
	if !a.Capabilities().ForkSession {
		return errors.New("this agent does not support forking sessions")
	}
	if !loadSession {
		return errors.New("this agent cannot load a forked session")
	}
	params := map[string]any{"sessionId": point.SessionID, "cwd": a.cwd(), "mcpServers": a.cfg.MCPServers}
	if point.MessageID != "" {
		params["_meta"] = map[string]any{"jetbrains": map[string]any{"air": map[string]any{"fork": map[string]any{"version": 1, "messageId": point.MessageID}}}}
	}
	a.withSessionParams(params)
	slog.Info("acp session/fork", "session", a.cfg.SessionID, "source_session", point.SessionID, "message_id", point.MessageID)
	var fork struct {
		SessionID string `json:"sessionId"`
	}
	if err := a.tr.Call(ctx, "session/fork", params, &fork); err != nil {
		return fmt.Errorf("acp session/fork: %w", err)
	}
	if fork.SessionID == "" {
		return errors.New("acp session/fork: response is missing sessionId")
	}
	a.mu.Lock()
	a.replaying = true
	a.mu.Unlock()
	err := a.load(ctx, fork.SessionID)
	a.endReplay()
	if err != nil {
		return err
	}
	slog.Info("acp forked session loaded", "session", a.cfg.SessionID, "source_session", point.SessionID, "fork_session", fork.SessionID)
	return nil
}

func (a *Adapter) load(ctx context.Context, sessionID string) error {
	var raw struct {
		Modes         json.RawMessage   `json:"modes"`
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	// Re-declare MCP servers on resume. ACP runtimes may recreate their backing
	// agent process during session/load and cannot reliably recover subprocess
	// configuration that was supplied only to the original session/new call.
	a.mu.Lock()
	a.loading = true
	a.loadingSessionID = sessionID
	a.mu.Unlock()
	err := a.tr.Call(ctx, "session/load", a.withSessionParams(map[string]any{"sessionId": sessionID, "cwd": a.cwd(), "mcpServers": a.cfg.MCPServers}), &raw)
	a.mu.Lock()
	a.loadingSessionID = ""
	if err == nil {
		a.sessionID, a.state = sessionID, SessionState{Modes: cloneRaw(raw.Modes), ConfigOptions: normalizeConfigOptions(raw.ConfigOptions)}
	}
	a.mu.Unlock()
	if err != nil {
		return fmt.Errorf("acp session/load: %w", err)
	}
	return nil
}

// withSessionParams adds the additional directories and, when the adapter was
// configured with a system prompt append, `_meta.systemPrompt.append` to
// session-start params, keeping any other `_meta` already present. It returns
// params.
func (a *Adapter) withSessionParams(params map[string]any) map[string]any {
	if len(a.additionalDirs) > 0 {
		params["additionalDirectories"] = a.additionalDirs
	}
	if a.cfg.SystemPromptAppend == "" {
		return params
	}
	meta, _ := params["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		params["_meta"] = meta
	}
	meta["systemPrompt"] = map[string]any{"append": a.cfg.SystemPromptAppend}
	return params
}

func (a *Adapter) cwd() string {
	if a.cfg.Cwd != "" {
		return a.cfg.Cwd
	}
	return a.cfg.Transport.Dir
}

func (a *Adapter) Capabilities() Capabilities { a.mu.RLock(); defer a.mu.RUnlock(); return a.caps }
func (a *Adapter) ExternalSessionID() string  { a.mu.RLock(); defer a.mu.RUnlock(); return a.sessionID }
func (a *Adapter) SessionState() SessionState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return SessionState{Modes: cloneRaw(a.state.Modes), ConfigOptions: cloneRaws(a.state.ConfigOptions)}
}
func (a *Adapter) PID() int                      { return a.tr.PID() }
func (a *Adapter) Events() <-chan eventlog.Event { return a.events }
func (a *Adapter) Errors() <-chan error          { return a.errs }
func (a *Adapter) Done() <-chan struct{}         { return a.done }

func (a *Adapter) LoadSession(ctx context.Context, sessionID string, captureReplay bool) error {
	if !a.Capabilities().LoadSession {
		return errors.New("agent does not advertise loadSession")
	}
	a.mu.Lock()
	a.replaying = !captureReplay
	a.mu.Unlock()
	err := a.load(ctx, sessionID)
	// Clear replaying only after readLoop has flushed the replayed history, so
	// the tail of it cannot be re-logged, and so the resumed session_config
	// below is emitted with the gate already down.
	a.endReplay()
	if err != nil {
		return err
	}
	a.emitConfigIfPresent()
	return nil
}

// endReplay drains every session/load replay notification still queued in
// readLoop and only then lowers the replaying gate. The ACP resume contract
// re-streams the whole prior conversation as session/update notifications
// before answering session/load; the transport enqueues all of them before it
// delivers the response that unblocks load(). Clearing the gate directly here
// would race readLoop's consumption of that queue and re-log its tail (the
// agent's last message). Instead we route a barrier through readLoop itself,
// which flushes the queue under the gate before dropping it.
func (a *Adapter) endReplay() {
	done := make(chan struct{})
	select {
	case a.replayBarrier <- done:
		select {
		case <-done:
			return
		case <-a.done:
		case <-a.ctx.Done():
		}
	case <-a.done:
	case <-a.ctx.Done():
	}
	// readLoop has exited (or is exiting); no further notifications will be
	// processed, so clearing the gate directly is safe.
	a.mu.Lock()
	a.replaying, a.loading = false, false
	a.mu.Unlock()
}

func (a *Adapter) Prompt(ctx context.Context, blocks []PromptBlock) (string, error) {
	return a.promptSession(ctx, a.ExternalSessionID(), blocks, true)
}

// Aside forks the current session, runs one isolated prompt, and leaves the
// original session untouched. Updates from the fork are wrapped as aside_event
// records so Tandem can persist and render them inline without treating them as
// parent conversation history.
func (a *Adapter) Aside(ctx context.Context, asideID string, blocks []PromptBlock) (string, error) {
	caps := a.Capabilities()
	if !caps.ForkSession {
		return "", errors.New("this agent does not support context-isolated asides")
	}
	if asideID == "" {
		return "", errors.New("aside id is required")
	}
	var fork struct {
		SessionID string `json:"sessionId"`
	}
	if err := a.tr.Call(ctx, "session/fork", a.withSessionParams(map[string]any{
		"sessionId": a.ExternalSessionID(), "cwd": a.cwd(), "mcpServers": a.cfg.MCPServers,
	}), &fork); err != nil {
		return "", fmt.Errorf("acp session/fork: %w", err)
	}
	if fork.SessionID == "" {
		return "", errors.New("acp session/fork: response is missing sessionId")
	}
	slog.Info("acp aside fork created", "session", a.cfg.SessionID, "aside_id", asideID, "parent_session", a.ExternalSessionID(), "fork_session", fork.SessionID, "load_required", caps.LoadSession)
	a.mu.Lock()
	a.asideID, a.asideSessionID = asideID, fork.SessionID
	a.mu.Unlock()
	defer func() {
		a.flushAsideUpdates()
		a.mu.Lock()
		a.asideID, a.asideSessionID = "", ""
		a.mu.Unlock()
		// session/close is stable in newer agents but may be absent in runtimes
		// that only implemented the fork draft. Best-effort cleanup must not turn
		// a successfully answered aside into an error.
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = a.tr.Call(closeCtx, "session/close", map[string]any{"sessionId": fork.SessionID}, nil)
	}()
	// Some bridges (notably claude-agent-acp) persist session/fork's transcript
	// but do not register the returned ID as a live, promptable session. Adopt
	// the fork with session/load before prompting it. Keep the parent's adapter
	// state intact and suppress the history replay produced by the load.
	if caps.LoadSession {
		a.mu.Lock()
		a.replaying = true
		a.mu.Unlock()
		started := time.Now()
		var loaded struct {
			SessionID string `json:"sessionId"`
		}
		err := a.tr.Call(ctx, "session/load", a.withSessionParams(map[string]any{
			"sessionId": fork.SessionID, "cwd": a.cwd(), "mcpServers": a.cfg.MCPServers,
		}), &loaded)
		a.endReplay()
		if err != nil {
			slog.Warn("acp aside fork load failed", "session", a.cfg.SessionID, "aside_id", asideID, "fork_session", fork.SessionID, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
			return "", fmt.Errorf("acp session/load fork: %w", err)
		}
		slog.Info("acp aside fork loaded", "session", a.cfg.SessionID, "aside_id", asideID, "fork_session", fork.SessionID, "elapsed_ms", time.Since(started).Milliseconds())
	}
	return a.promptSession(ctx, fork.SessionID, blocks, true)
}

func (a *Adapter) flushAsideUpdates() {
	done := make(chan struct{})
	select {
	case a.asideBarrier <- done:
		select {
		case <-done:
		case <-a.done:
		case <-a.ctx.Done():
		}
	case <-a.done:
	case <-a.ctx.Done():
	}
}

func (a *Adapter) promptSession(ctx context.Context, sessionID string, blocks []PromptBlock, emitStatus bool) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-a.ctx.Done():
		return "", errors.New("acp adapter is closed")
	case <-a.promptGate:
	}
	defer func() { a.promptGate <- struct{}{} }()
	if err := a.ctx.Err(); err != nil {
		return "", errors.New("acp adapter is closed")
	}
	if len(blocks) == 0 {
		return "", errors.New("prompt must contain at least one block")
	}
	stopServices := a.resetServiceContext(ctx)
	defer stopServices()
	a.mu.Lock()
	a.turnSessionID = sessionID
	a.turnCancelled = false
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.turnSessionID = ""; a.mu.Unlock() }()
	wire, err := a.resolvePrompt(blocks)
	if err != nil {
		return "", err
	}
	a.autoPromptStarted()
	defer a.autoPromptEnded()
	if emitStatus {
		a.emit(map[string]any{"kind": "status", "status": "working"})
	}
	// Always balance the working transition. Transport failures and cancelled
	// prompt contexts return before a normal ACP response, but the adapter
	// process can remain healthy and accept another turn.
	if emitStatus {
		defer a.emit(map[string]any{"kind": "status", "status": "idle"})
	}
	// The turn is interruptible from the moment it reports "working", which is
	// before session/prompt reaches the agent. ACP cancellation is scoped to a
	// turn the agent has actually started, so an agent rightly ignores a
	// session/cancel that arrives first; sending the prompt anyway would run a
	// turn the user already interrupted. Settle it here instead.
	a.mu.RLock()
	cancelled := a.turnCancelled
	a.mu.RUnlock()
	if cancelled {
		return "cancelled", nil
	}
	var response struct {
		StopReason string `json:"stopReason"`
	}
	if err := a.tr.Call(ctx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": wire}, &response); err != nil {
		return "", a.authRequired(fmt.Errorf("acp session/prompt: %w", err))
	}
	if response.StopReason == "" {
		return "end_turn", nil
	}
	return response.StopReason, nil
}

// Steer injects content into the active ACP turn using the negotiated steering
// extension. Asking for promptRequired on an idle race avoids an unowned,
// detached turn; the caller can leave the draft intact for an explicit send.
func (a *Adapter) Steer(ctx context.Context, blocks []PromptBlock) error {
	if !a.Capabilities().Steering {
		return errors.New("this agent does not support steering")
	}
	wire, err := a.resolvePrompt(blocks)
	if err != nil {
		return err
	}
	a.mu.RLock()
	sessionID := a.sessionID
	a.mu.RUnlock()
	var response struct {
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}
	if err := a.tr.Call(ctx, "_session/steering", map[string]any{
		"sessionId": sessionID,
		"prompt":    wire,
		"_meta":     map[string]any{"steering": map[string]any{"idleBehavior": "promptRequired"}},
	}, &response); err != nil {
		return fmt.Errorf("acp _session/steering: %w", err)
	}
	if response.Outcome == "injected" || response.Outcome == "startedNewTurn" {
		return nil
	}
	if response.Outcome == "promptRequired" {
		return errors.New("the turn finished before it could be steered; send or queue the prompt instead")
	}
	return fmt.Errorf("acp _session/steering: unknown outcome %q", response.Outcome)
}

func (a *Adapter) resetServiceContext(promptCtx context.Context) context.CancelFunc {
	a.mu.Lock()
	a.serviceStop()
	a.serviceCtx, a.serviceStop = context.WithCancel(a.ctx)
	cancel := a.serviceStop
	a.mu.Unlock()
	stopLink := context.AfterFunc(promptCtx, cancel)
	return func() {
		stopLink()
		cancel()
	}
}

func (a *Adapter) resolvePrompt(blocks []PromptBlock) ([]map[string]any, error) {
	return a.resolvePromptFor(a.cfg.SessionID, blocks)
}

// resolvePromptFor converts blocks to ACP content, reading image assets
// uploaded to the Tandem session assetSession (a subagent session's prompt
// carries the child's own uploads).
func (a *Adapter) resolvePromptFor(assetSession string, blocks []PromptBlock) ([]map[string]any, error) {
	images, total := 0, int64(0)
	out := make([]map[string]any, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "text":
			out = append(out, map[string]any{"type": "text", "text": block.Text})
		case "image":
			if !a.Capabilities().Image {
				return nil, errors.New("this agent does not support image prompts")
			}
			if a.cfg.Assets == nil {
				return nil, errors.New("image asset storage is unavailable")
			}
			images++
			if images > assets.MaxPromptImages {
				return nil, fmt.Errorf("prompt may contain at most %d images", assets.MaxPromptImages)
			}
			asset, err := a.cfg.Assets.Get(assetSession, block.AssetID)
			if err != nil {
				return nil, fmt.Errorf("resolve image %s: %w", block.AssetID, err)
			}
			if block.MIMEType != asset.MIMEType {
				return nil, fmt.Errorf("image MIME type does not match uploaded asset: %s", block.AssetID)
			}
			total += asset.Size
			if total > assets.MaxPromptImageBytes {
				return nil, fmt.Errorf("prompt images exceed %d byte limit", assets.MaxPromptImageBytes)
			}
			out = append(out, map[string]any{"type": "image", "mimeType": asset.MIMEType, "data": base64.StdEncoding.EncodeToString(asset.Data)})
		default:
			return nil, fmt.Errorf("invalid prompt block type %q", block.Type)
		}
	}
	return out, nil
}

// ValidatePrompt resolves all referenced assets without starting a turn. The
// WebSocket boundary uses this to reject invalid image prompts synchronously.
func (a *Adapter) ValidatePrompt(blocks []PromptBlock) error {
	_, err := a.resolvePrompt(blocks)
	return err
}

func (a *Adapter) RespondPermission(reqID, optionID string) error {
	a.mu.Lock()
	pending, ok := a.permissions[reqID]
	if ok && pending.approval.Elicitation != nil {
		a.mu.Unlock()
		return fmt.Errorf("%s asks for a form, not a permission", reqID)
	}
	if ok && pending.local != nil && !slices.ContainsFunc(pending.approval.Options, func(o ApprovalOption) bool { return o.OptionID == optionID }) {
		a.mu.Unlock()
		return fmt.Errorf("unknown permission option: %s", optionID)
	}
	if ok {
		delete(a.permissions, reqID)
	}
	a.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown permission request %s", reqID)
	}
	if pending.local != nil {
		pending.local <- optionID
	} else if err := a.tr.Respond(pending.wireID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}); err != nil {
		return err
	}
	a.emitStatusAfter(pending.sessionID)
	return nil
}

func (a *Adapter) PendingApprovals() []Approval {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]Approval, 0, len(a.permissions))
	for _, pending := range a.permissions {
		approval := pending.approval
		approval.Options = append([]ApprovalOption(nil), approval.Options...)
		out = append(out, approval)
	}
	return out
}

func (a *Adapter) Interrupt() error {
	a.mu.Lock()
	// A subagent's permission request is part of the parent's turn unless the
	// user is driving that child's own turn, which the parent's interrupt
	// leaves alone (omp's session/cancel on the root does not stop it).
	permissions := make([]pendingPermission, 0, len(a.permissions))
	for reqID, pending := range a.permissions {
		if turn := a.childTurns[pending.sessionID]; turn != nil && turn.active > 0 {
			continue
		}
		permissions = append(permissions, pending)
		delete(a.permissions, reqID)
	}
	tools := make([]string, 0, len(a.liveTools))
	for id := range a.liveTools {
		tools = append(tools, id)
	}
	a.liveTools = make(map[string]struct{})
	maps.DeleteFunc(a.mcpTools, func(_ string, call mcpToolCall) bool { return call.sessionID == a.sessionID })
	// An aside runs its prompt against the fork returned by session/fork, not
	// the durable parent session. Cancel whichever session currently owns the
	// turn so interrupting /btw reaches the in-flight prompt.
	sessionID := a.turnSessionID
	if sessionID == "" {
		sessionID = a.sessionID
	}
	a.turnCancelled = true
	// Keep the cancelled context installed until the next Prompt resets it.
	// Service requests already emitted by the agent can arrive after the
	// interrupt and must be rejected as part of the interrupted turn.
	a.serviceStop()
	a.mu.Unlock()
	for _, pending := range permissions {
		if err := a.cancelPending(pending); err != nil {
			return err
		}
	}
	for _, id := range tools {
		a.emit(map[string]any{"kind": "tool_call_update", "id": id, "status": "cancelled"})
	}
	a.autoInterrupted()
	if sessionID == "" {
		return nil
	}
	return a.tr.Notify("session/cancel", map[string]any{"sessionId": sessionID})
}

func (a *Adapter) SetMode(ctx context.Context, modeID string) error {
	return a.tr.Call(ctx, "session/set_mode", map[string]any{"sessionId": a.ExternalSessionID(), "modeId": modeID}, nil)
}

func (a *Adapter) SetConfigOption(ctx context.Context, configID string, value any) error {
	params := map[string]any{"sessionId": a.ExternalSessionID(), "configId": configID, "value": value}
	if _, ok := value.(bool); ok {
		params["type"] = "boolean"
	}
	var response struct {
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	if err := a.tr.Call(ctx, "session/set_config_option", params, &response); err != nil {
		return err
	}
	if response.ConfigOptions != nil {
		a.mu.Lock()
		a.state.ConfigOptions = normalizeConfigOptions(response.ConfigOptions)
		a.mu.Unlock()
	}
	a.emitConfigIfPresent()
	return nil
}

func (a *Adapter) Close() error {
	var err error
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.serviceDone = true
		a.serviceStop()
		a.mu.Unlock()
		a.cancel()
		a.autoClose()
		// Transport.Close terminates the owned child, so an exit status caused by
		// that termination is the expected disposal path rather than a close
		// failure to surface through close_agent.
		_ = a.tr.Close()
		a.serviceWG.Wait()
	})
	return err
}

func (a *Adapter) readLoop() {
	defer close(a.done)
	if a.cfg.Subagents != nil {
		defer func() {
			a.mu.RLock()
			children := len(a.children)
			a.mu.RUnlock()
			if children > 0 {
				slog.Info("acp connection ended; detaching subagent sessions", "session", a.cfg.SessionID, "children", children)
			}
			a.cfg.Subagents.SubagentsDetached()
		}()
	}
	requests, notifications, transportErrors := a.tr.Requests(), a.tr.Notifications(), a.tr.Errors()
	for requests != nil || notifications != nil || transportErrors != nil {
		select {
		case req, ok := <-requests:
			if !ok {
				requests = nil
				continue
			}
			// The transport's single reader enqueues messages in wire order, so
			// any notification the agent sent before this request is already
			// buffered. Dispatch those first; otherwise select's random choice
			// can surface a permission request ahead of its own tool_call.
			for draining := notifications != nil; draining; {
				select {
				case note, ok := <-notifications:
					if !ok {
						notifications = nil
						draining = false
						break
					}
					if err := a.dispatchNote(note); err != nil {
						a.fail(err)
						return
					}
				default:
					draining = false
				}
			}
			a.handleRequest(req)
		case note, ok := <-notifications:
			if !ok {
				notifications = nil
				continue
			}
			if err := a.dispatchNote(note); err != nil {
				a.fail(err)
				return
			}
		case done := <-a.replayBarrier:
			// Flush every replay notification already queued (the transport
			// enqueued them all before the session/load response unblocked
			// endReplay) while the gate is still up, then lower it. A default
			// case bounds the drain to what is currently buffered so a racing
			// post-replay live notification is left for the main loop.
			for draining := true; draining; {
				select {
				case note, ok := <-notifications:
					if !ok {
						notifications = nil
						draining = false
						break
					}
					if err := a.dispatchNote(note); err != nil {
						a.fail(err)
						close(done)
						return
					}
				default:
					draining = false
				}
			}
			a.mu.Lock()
			a.replaying, a.loading = false, false
			a.mu.Unlock()
			close(done)
		case done := <-a.asideBarrier:
			for draining := true; draining; {
				select {
				case note, ok := <-notifications:
					if !ok {
						notifications = nil
						draining = false
						break
					}
					if err := a.dispatchNote(note); err != nil {
						a.fail(err)
						close(done)
						return
					}
				default:
					draining = false
				}
			}
			close(done)
		case err, ok := <-transportErrors:
			if !ok {
				transportErrors = nil
				continue
			}
			a.diagnostic(err)
		}
	}
	if err := a.tr.Wait(); err != nil && a.ctx.Err() == nil {
		a.diagnostic(err)
		a.emit(map[string]any{"kind": "status", "status": "error"})
	} else if a.ctx.Err() == nil {
		a.emit(map[string]any{"kind": "status", "status": "idle"})
	}
}

func (a *Adapter) dispatchNote(note acp.Notification) error {
	if note.Method == cancelRequestMethod {
		a.handleCancelRequest(note.Params)
		return nil
	}
	if note.Method != "session/update" {
		a.diagnostic(&OptionalUpdateError{Variant: note.Method})
		return nil
	}
	return a.handleUpdate(note.Params)
}

func (a *Adapter) handleRequest(req acp.Request) {
	if a.withdrawn(req.ID) {
		slog.Info("acp request already withdrawn by the agent", "session", a.cfg.SessionID, "method", req.Method)
		_ = a.tr.RespondError(req.ID, requestCancelled, "request cancelled", nil)
		return
	}
	if req.Method == elicitationMethod {
		a.handleElicitation(req)
		return
	}
	if req.Method != "session/request_permission" {
		a.mu.Lock()
		if a.serviceDone {
			a.mu.Unlock()
			return
		}
		ctx := a.serviceCtx
		a.serviceWG.Add(1)
		a.mu.Unlock()
		go func() {
			defer a.serviceWG.Done()
			a.handleServiceRequest(ctx, req)
		}()
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string `json:"toolCallId"`
			Title      string `json:"title"`
			RawInput   any    `json:"rawInput"`
		} `json:"toolCall"`
		Options []ApprovalOption `json:"options"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.SessionID == "" || p.ToolCall.ToolCallID == "" || len(p.Options) == 0 {
		_ = a.tr.RespondError(req.ID, -32602, "malformed session/request_permission", nil)
		a.fail(errors.New("acp: malformed required session/request_permission"))
		return
	}
	route := a.routeOf(p.SessionID)
	if route == routeUnknown {
		slog.Warn("acp permission request for unknown session cancelled", "session", a.cfg.SessionID, "acp_session", p.SessionID, "main_session", a.ExternalSessionID(), "tool_call", p.ToolCall.ToolCallID)
		_ = a.tr.Respond(req.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		return
	}
	reqID := fmt.Sprintf("perm_%d", permissionCounter.Add(1))
	title := p.ToolCall.Title
	if title == "" {
		title = "(command)"
	}
	// Codex turns an MCP server's form without fields into a permission request
	// titled "Question from MCP server", with the question in the input only.
	if input, ok := p.ToolCall.RawInput.(map[string]any); ok {
		server, _ := input["serverName"].(string)
		message, _ := input["description"].(string)
		if server != "" && message != "" {
			title += " (" + server + ")\n" + message
		}
	}
	a.mu.Lock()
	a.permissions[reqID] = pendingPermission{wireID: cloneRaw(req.ID), sessionID: p.SessionID, approval: Approval{ReqID: reqID, ToolCallID: p.ToolCall.ToolCallID, Title: title, Options: p.Options}}
	a.mu.Unlock()
	ev := map[string]any{"kind": "permission_request", "reqId": reqID, "toolCallId": p.ToolCall.ToolCallID, "title": title, "options": p.Options}
	if route == routeChild {
		slog.Info("acp subagent permission request", "session", a.cfg.SessionID, "acp_session", p.SessionID, "req_id", reqID, "tool_call", p.ToolCall.ToolCallID)
		a.pushChild(p.SessionID, ev)
		return
	}
	a.emit(ev)
}

const (
	methodNotFound = -32601
	invalidParams  = -32602
	internalError  = -32603
)

// maxContextMarkers caps the gauge markers kept from one usage_update; each
// one is persisted with every usage event.
const maxContextMarkers = 32

type rpcCodedError interface{ JSONRPCCode() int }

func (a *Adapter) handleServiceRequest(ctx context.Context, req acp.Request) {
	result, err := a.dispatchService(ctx, req.Method, req.Params)
	if err == nil {
		if respondErr := a.tr.Respond(req.ID, result); respondErr != nil && a.ctx.Err() == nil {
			a.diagnostic(respondErr)
		}
		return
	}
	code := internalError
	var coded rpcCodedError
	if errors.As(err, &coded) {
		code = coded.JSONRPCCode()
	}
	if respondErr := a.tr.RespondError(req.ID, code, err.Error(), nil); respondErr != nil && a.ctx.Err() == nil {
		a.diagnostic(respondErr)
	}
}

type invalidServiceParams struct{ message string }

func (e *invalidServiceParams) Error() string    { return e.message }
func (e *invalidServiceParams) JSONRPCCode() int { return invalidParams }

type unsupportedServiceMethod struct{ method string }

func (e *unsupportedServiceMethod) Error() string {
	return "client does not support method: " + e.method
}
func (e *unsupportedServiceMethod) JSONRPCCode() int { return methodNotFound }

func decodeServiceParams(raw json.RawMessage, method string, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return &invalidServiceParams{message: "malformed " + method + ": params are required"}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &invalidServiceParams{message: "malformed " + method + ": " + err.Error()}
	}
	return nil
}

func (a *Adapter) validateServiceSession(method, sessionID string) error {
	if sessionID == "" {
		return &invalidServiceParams{message: "malformed " + method + ": sessionId is required"}
	}
	a.mu.RLock()
	active := a.turnSessionID
	a.mu.RUnlock()
	if active == "" {
		active = a.ExternalSessionID()
	}
	if sessionID != active {
		return &invalidServiceParams{message: "malformed " + method + ": sessionId does not match the active session"}
	}
	return nil
}

func (a *Adapter) dispatchService(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "fs/read_text_file":
		if a.cfg.WorkspaceFS == nil {
			return nil, errors.New("client filesystem service unavailable")
		}
		var p struct {
			SessionID string `json:"sessionId"`
			Path      string `json:"path"`
			Line      *int   `json:"line"`
			Limit     *int   `json:"limit"`
		}
		if err := decodeServiceParams(raw, method, &p); err != nil {
			return nil, err
		}
		if err := a.validateServiceSession(method, p.SessionID); err != nil {
			return nil, err
		}
		if p.Path == "" {
			return nil, &invalidServiceParams{message: "malformed " + method + ": path is required"}
		}
		if p.Line != nil && *p.Line < 1 {
			return nil, &invalidServiceParams{message: "malformed " + method + ": line must be at least 1"}
		}
		if p.Limit != nil && *p.Limit < 0 {
			return nil, &invalidServiceParams{message: "malformed " + method + ": limit cannot be negative"}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		content, err := a.cfg.WorkspaceFS.ReadTextFile(p.Path, p.Line, p.Limit)
		if workspacefs.IsPathEscape(err) {
			var path string
			if path, err = a.authorizeOutside(ctx, p.SessionID, "read", p.Path); err == nil {
				content, err = workspacefs.ReadTextFileOutside(path, p.Line, p.Limit)
			}
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"content": content}, nil

	case "fs/write_text_file":
		if a.cfg.WorkspaceFS == nil {
			return nil, errors.New("client filesystem service unavailable")
		}
		var p struct {
			SessionID string  `json:"sessionId"`
			Path      string  `json:"path"`
			Content   *string `json:"content"`
		}
		if err := decodeServiceParams(raw, method, &p); err != nil {
			return nil, err
		}
		if err := a.validateServiceSession(method, p.SessionID); err != nil {
			return nil, err
		}
		if p.Path == "" || p.Content == nil {
			return nil, &invalidServiceParams{message: "malformed " + method + ": path and content are required"}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		err := a.cfg.WorkspaceFS.WriteTextFile(p.Path, *p.Content)
		if workspacefs.IsPathEscape(err) {
			path := a.cfg.WorkspaceFS.Abs(p.Path)
			var handled bool
			if handled, err = writeTempFile(path, *p.Content); handled {
				slog.Info("acp temp-dir file write allowed without approval", "session", a.cfg.SessionID, "path", path)
			} else if err == nil {
				if path, err = a.authorizeOutside(ctx, p.SessionID, "write", p.Path); err == nil {
					err = workspacefs.WriteTextFileOutside(path, *p.Content)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{}, nil

	case "terminal/create":
		if a.cfg.Terminals == nil {
			return nil, errors.New("client terminal service unavailable")
		}
		var p struct {
			SessionID       string                     `json:"sessionId"`
			Command         string                     `json:"command"`
			Args            []string                   `json:"args"`
			Cwd             string                     `json:"cwd"`
			Env             []terminalhost.EnvVariable `json:"env"`
			OutputByteLimit *int                       `json:"outputByteLimit"`
		}
		if err := decodeServiceParams(raw, method, &p); err != nil {
			return nil, err
		}
		if err := a.validateServiceSession(method, p.SessionID); err != nil {
			return nil, err
		}
		if p.Command == "" {
			return nil, &invalidServiceParams{message: "malformed " + method + ": command is required"}
		}
		if p.OutputByteLimit != nil && *p.OutputByteLimit < 0 {
			return nil, &invalidServiceParams{message: "malformed " + method + ": outputByteLimit cannot be negative"}
		}
		terminalID, err := a.cfg.Terminals.Create(ctx, terminalhost.CreateOptions{Command: p.Command, Args: p.Args, Cwd: p.Cwd, Env: p.Env, OutputByteLimit: p.OutputByteLimit})
		if err != nil {
			return nil, err
		}
		return map[string]any{"terminalId": terminalID}, nil

	case "terminal/output", "terminal/wait_for_exit", "terminal/kill", "terminal/release":
		if a.cfg.Terminals == nil {
			return nil, errors.New("client terminal service unavailable")
		}
		var p struct {
			SessionID  string `json:"sessionId"`
			TerminalID string `json:"terminalId"`
		}
		if err := decodeServiceParams(raw, method, &p); err != nil {
			return nil, err
		}
		if err := a.validateServiceSession(method, p.SessionID); err != nil {
			return nil, err
		}
		if p.TerminalID == "" {
			return nil, &invalidServiceParams{message: "malformed " + method + ": terminalId is required"}
		}
		switch method {
		case "terminal/output":
			output, err := a.cfg.Terminals.Output(p.TerminalID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"output": output.Output, "truncated": output.Truncated, "exitStatus": output.ExitStatus}, nil
		case "terminal/wait_for_exit":
			exit, err := a.cfg.Terminals.WaitForExit(ctx, p.TerminalID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"exitCode": exit.ExitCode, "signal": exit.Signal}, nil
		case "terminal/kill":
			if err := a.cfg.Terminals.Kill(p.TerminalID); err != nil {
				return nil, err
			}
			return map[string]any{}, nil
		default:
			if err := a.cfg.Terminals.Release(p.TerminalID); err != nil {
				return nil, err
			}
			return map[string]any{}, nil
		}
	default:
		return nil, &unsupportedServiceMethod{method: method}
	}
}

// parentToolCallID resolves the configured `_meta` dotted path (parentPath)
// against a session/update's raw `_meta` object, returning the parent tool
// call's id when present. Returns "" when unconfigured, when `_meta` is absent
// or malformed, or when any path segment is missing — every miss degrades to
// flat (unattributed) rendering rather than erroring. The path may terminate on
// a string or (defensively) a number, matching how vendors stamp ids.
func (a *Adapter) parentToolCallID(meta json.RawMessage) string {
	if len(a.parentPath) == 0 || len(meta) == 0 {
		return ""
	}
	var node any
	if err := json.Unmarshal(meta, &node); err != nil {
		return ""
	}
	for _, seg := range a.parentPath {
		obj, ok := node.(map[string]any)
		if !ok {
			return ""
		}
		node, ok = obj[seg]
		if !ok {
			return ""
		}
	}
	switch v := node.(type) {
	case string:
		return v
	case float64:
		// Numeric ids arrive as float64 from encoding/json; render without a
		// spurious decimal so it matches the string toolCallId it points at.
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

// attachParentID adds the normalized parent attribution to an emitted event
// when one was resolved. Kept separate so every emitting variant opts in with a
// single line and an empty id never writes a noisy `"parentId":""`.
// attachToolIntent copies a tool call's `_meta.intent` — a short
// human-readable statement of what the call is for (omp emits it when intent
// tracing is on) — onto the event, where the transcript shows it like Claude's
// Bash rawInput.description.
func attachToolIntent(ev map[string]any, rawMeta json.RawMessage) {
	if len(rawMeta) == 0 {
		return
	}
	var meta struct {
		Intent string `json:"intent"`
	}
	if json.Unmarshal(rawMeta, &meta) != nil {
		return
	}
	if intent := strings.TrimSpace(meta.Intent); intent != "" {
		ev["intent"] = intent
	}
}

func attachParentID(ev map[string]any, parentID string) {
	if parentID != "" {
		ev["parentId"] = parentID
	}
}

func (a *Adapter) handleUpdate(params json.RawMessage) error {
	var note struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(params, &note); err != nil || note.SessionID == "" || len(note.Update) == 0 {
		return errors.New("acp: malformed required session/update notification")
	}
	var header struct {
		Variant string `json:"sessionUpdate"`
	}
	if err := json.Unmarshal(note.Update, &header); err != nil || header.Variant == "" {
		return errors.New("acp: malformed required session/update payload")
	}
	if header.Variant == "subagent_update" {
		a.handleSubagentUpdate(note.SessionID, note.Update)
		return nil
	}
	route := a.routeOf(note.SessionID)
	if route == routeUnknown {
		slog.Warn("acp update for unknown session dropped", "session", a.cfg.SessionID, "acp_session", note.SessionID, "main_session", a.ExternalSessionID(), "variant", header.Variant)
		return nil
	}
	var u map[string]json.RawMessage
	if err := json.Unmarshal(note.Update, &u); err != nil {
		return fmt.Errorf("acp: malformed %s update: %w", header.Variant, err)
	}
	// Codex ACP streams command output through an extension in the update's
	// _meta object while exposing the command itself as a terminal content
	// block. Those terminal ids do not belong to the client TerminalHost, so
	// normalize the extension into the same durable event vocabulary used by
	// client-owned terminals instead of losing the output at this boundary.
	if output, ok := terminalOutputMeta(u["_meta"]); ok {
		a.pushUpdate(note.SessionID, map[string]any{
			"kind": "terminal_output", "termId": output.TerminalID,
			"chunk": output.Data, "truncated": false,
		})
	}
	// Claude stamps a subagent's updates with the id of the Agent/Task call
	// that launched it and routes them to that child (Subagent Sessions RFD),
	// so inside a child the id names its own launch, a call of the parent's
	// transcript. Only the main stream nests by it (legacy, non-RFD runs).
	parentID := ""
	if route != routeChild {
		parentID = a.parentToolCallID(u["_meta"])
	}
	if a.observeOutOfTurn(note.SessionID, header.Variant, u, parentID) {
		defer a.autoEmitEnded()
	}
	switch header.Variant {
	case "agent_message_chunk", "agent_thought_chunk":
		text, err := textContent(u["content"])
		if err != nil {
			return fmt.Errorf("acp: malformed %s update: %w", header.Variant, err)
		}
		kind := "message_chunk"
		if header.Variant == "agent_thought_chunk" {
			kind = "thought_chunk"
		}
		ev := map[string]any{"kind": kind, "text": text}
		// The ACP message id is the handle a later session/fork uses to cut
		// the conversation after this message (see Registry.Fork).
		if messageID := rawString(u["messageId"]); messageID != "" {
			ev["messageId"] = messageID
		}
		attachParentID(ev, parentID)
		a.pushUpdate(note.SessionID, ev)
	case "tool_call":
		id, err := requiredString(u, "toolCallId")
		if err != nil {
			return err
		}
		title, err := requiredString(u, "title")
		if err != nil {
			return err
		}
		status := toolStatus(rawString(u["status"]))
		fileCandidate := playwrightScreenshotFile(title, u["rawInput"])
		terminalID := terminalIDFromToolContent(u["content"])
		a.mu.Lock()
		if fileCandidate != "" {
			a.toolFiles[id] = fileCandidate
		}
		if status == "pending" || status == "running" {
			// A subagent's tool calls are cancelled by its own lifecycle,
			// not by interrupting the parent's turn.
			if route != routeChild {
				a.liveTools[id] = struct{}{}
			}
			if server := a.mcpServerOf(title, u["rawInput"], u["_meta"]); server != "" {
				a.mcpTools[id] = mcpToolCall{sessionID: note.SessionID, server: server}
			}
			if terminalID != "" {
				a.toolTerminals[id] = terminalID
			}
		} else {
			delete(a.liveTools, id)
			delete(a.mcpTools, id)
			delete(a.toolFiles, id)
			delete(a.toolTerminals, id)
		}
		a.mu.Unlock()
		ev := map[string]any{"kind": "tool_call", "id": id, "title": title, "status": status}
		// A terminal content block is a live reference, rather than the command's
		// result. Preserve its identity so the UI can render output incrementally.
		if terminalID != "" {
			ev["terminalId"] = terminalID
		}
		if content, ok := a.normalizeToolContent(u["content"], finalToolFile(status, fileCandidate)); ok {
			ev["content"] = content
		}
		if terminalID != "" && status != "pending" && status != "running" {
			if content, ok := a.completedTerminalContent(terminalID); ok {
				ev["content"] = content
			}
		}
		copyJSONField(ev, "rawInput", u["rawInput"])
		copyJSONField(ev, "toolKind", u["kind"])
		attachToolIntent(ev, u["_meta"])
		a.attachSubagentRefs(ev, u)
		attachParentID(ev, parentID)
		a.pushUpdate(note.SessionID, ev)
	case "tool_call_update":
		id, err := requiredString(u, "toolCallId")
		if err != nil {
			return err
		}
		ev := map[string]any{"kind": "tool_call_update", "id": id}
		status := ""
		if statusWire := rawString(u["status"]); statusWire != "" {
			status = toolStatus(statusWire)
			ev["status"] = status
		}
		// title/rawInput/kind are optional on an update, but agents that stream
		// tool input incrementally (e.g. Claude refining a Bash command as it
		// parses) send the real values here, after an initial tool_call whose
		// input wasn't fully known yet. Forward them so the transcript picks up
		// the refined command instead of getting stuck on the placeholder.
		if titleWire := rawString(u["title"]); titleWire != "" {
			ev["title"] = titleWire
		}
		copyJSONField(ev, "rawInput", u["rawInput"])
		copyJSONField(ev, "toolKind", u["kind"])
		attachToolIntent(ev, u["_meta"])
		a.attachSubagentRefs(ev, u)
		terminalID := terminalIDFromToolContent(u["content"])
		a.mu.Lock()
		fileCandidate := a.toolFiles[id]
		if terminalID == "" {
			terminalID = a.toolTerminals[id]
		}
		if status != "" && status != "pending" && status != "running" {
			delete(a.liveTools, id)
			delete(a.mcpTools, id)
			delete(a.toolFiles, id)
			delete(a.toolTerminals, id)
		} else if terminalID != "" {
			a.toolTerminals[id] = terminalID
		}
		a.mu.Unlock()
		if terminalID != "" {
			ev["terminalId"] = terminalID
		}
		if content, ok := a.normalizeToolContent(u["content"], finalToolFile(status, fileCandidate)); ok {
			ev["content"] = content
		}
		// Codex exposes execute results as a terminal reference on the initial
		// tool_call, then sends a content-less completion update. Snapshot the
		// daemon-owned terminal here so the durable transcript contains output.
		if _, hasContent := ev["content"]; !hasContent && terminalID != "" && status != "" && status != "pending" && status != "running" {
			if content, ok := a.completedTerminalContent(terminalID); ok {
				ev["content"] = content
			}
		}
		attachParentID(ev, parentID)
		if a.duplicateToolUpdate(id, status, ev) {
			return nil
		}
		a.pushUpdate(note.SessionID, ev)
		if status == "done" && parentID == "" {
			if plan := ompTodoPlan(u["rawOutput"]); plan != nil {
				a.pushUpdate(note.SessionID, plan)
			}
		}
	case "plan", "plan_update":
		var entries []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		}
		if raw, ok := u["entries"]; !ok || json.Unmarshal(raw, &entries) != nil {
			return fmt.Errorf("acp: malformed %s update: entries are required", header.Variant)
		}
		norm := make([]planEntry, len(entries))
		for i, e := range entries {
			if e.Content == "" {
				return fmt.Errorf("acp: malformed %s update: entry content is required", header.Variant)
			}
			norm[i] = planEntry{Label: e.Content, Status: planStatus(e.Status)}
		}
		a.pushUpdate(note.SessionID, map[string]any{"kind": "plan", "entries": norm})
	case "current_mode_update":
		if route == routeChild {
			// A subagent's mode/config is not the parent session's state.
			break
		}
		mode, err := requiredString(u, "currentModeId")
		if err != nil {
			return err
		}
		a.updateCurrentMode(mode)
		a.pushConfig()
	case "config_option_update":
		if route == routeChild {
			break
		}
		var options []json.RawMessage
		if raw, ok := u["configOptions"]; !ok || json.Unmarshal(raw, &options) != nil {
			return errors.New("acp: malformed config_option_update")
		}
		a.mu.Lock()
		a.state.ConfigOptions = normalizeConfigOptions(options)
		a.mu.Unlock()
		a.pushConfig()
	case "available_commands_update":
		var commands []map[string]any
		if raw, ok := u["availableCommands"]; !ok || json.Unmarshal(raw, &commands) != nil {
			return errors.New("acp: malformed available_commands_update")
		}
		norm := make([]map[string]any, 0, len(commands))
		for _, c := range commands {
			name, _ := c["name"].(string)
			if name == "" {
				return errors.New("acp: malformed available_commands_update command")
			}
			out := map[string]any{"name": name}
			if v, ok := c["description"].(string); ok {
				out["description"] = v
			}
			if input, ok := c["input"].(map[string]any); ok {
				if hint, ok := input["hint"].(string); ok {
					out["input"] = hint
				}
			}
			norm = append(norm, out)
		}
		a.pushUpdate(note.SessionID, map[string]any{"kind": "available_commands", "commands": norm})
	case "usage_update":
		var usage struct {
			Used float64         `json:"used"`
			Size float64         `json:"size"`
			Cost json.RawMessage `json:"cost"`
			// omp marks subscription billing, where cost is notional rather than spend.
			Meta struct {
				Omp struct {
					UsingSubscription bool `json:"usingSubscription"`
					// Context gauge markers: compaction thresholds and
					// extension-set points (e.g. self-compact breakpoints).
					ContextMarkers []struct {
						Tokens float64 `json:"tokens"`
						Kind   string  `json:"kind"`
						Label  string  `json:"label"`
					} `json:"contextMarkers"`
				} `json:"omp"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(note.Update, &usage); err != nil || usage.Used < 0 || usage.Size <= 0 {
			return errors.New("acp: malformed usage_update")
		}
		ev := map[string]any{"kind": "usage", "used": usage.Used, "size": usage.Size}
		if usage.Meta.Omp.UsingSubscription {
			ev["subscription"] = true
		}
		var markers []map[string]any
		for _, m := range usage.Meta.Omp.ContextMarkers {
			if len(markers) == maxContextMarkers {
				slog.Warn("acp usage_update context markers truncated", "session", a.cfg.SessionID, "count", len(usage.Meta.Omp.ContextMarkers), "max", maxContextMarkers)
				break
			}
			if m.Tokens <= 0 || m.Tokens > usage.Size || m.Kind == "" {
				continue
			}
			marker := map[string]any{"tokens": m.Tokens, "kind": m.Kind}
			if m.Label != "" {
				marker["label"] = m.Label
			}
			markers = append(markers, marker)
		}
		if len(markers) > 0 {
			ev["markers"] = markers
		}
		if string(usage.Cost) == "null" {
			ev["cost"] = nil
		} else if len(usage.Cost) != 0 {
			var cost struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
			}
			if json.Unmarshal(usage.Cost, &cost) == nil && cost.Currency != "" {
				ev["cost"] = map[string]any{"amount": cost.Amount, "currency": cost.Currency}
			}
		}
		a.pushUpdate(note.SessionID, ev)
	case "compaction_update":
		ev, err := compactionEvent(u)
		if err != nil {
			return err
		}
		slog.Info("acp compaction update", "session", a.cfg.SessionID, "compaction", ev["id"], "status", ev["status"])
		a.pushUpdate(note.SessionID, ev)
	case "compaction_summary_chunk":
		id, err := requiredString(u, "compactionId")
		if err != nil {
			return err
		}
		text, err := textContent(u["content"])
		if err != nil {
			return fmt.Errorf("acp: malformed compaction_summary_chunk update: %w", err)
		}
		a.pushUpdate(note.SessionID, map[string]any{"kind": "compaction_summary_chunk", "id": id, "text": text})
	case "session_message":
		a.handleSessionMessage(note.SessionID, route, u)
	case "user_message_chunk", "plan_removed", "session_info_update":
		// Known optional updates have no normalized Tandem event yet.
	default:
		a.diagnostic(&OptionalUpdateError{Variant: header.Variant})
	}
	return nil
}

// compactionEvent normalizes an ACP compaction_update upsert. The ACP fields
// have patch semantics (absent = unchanged, null = cleared), so summary and
// error are only present on the event when the update carried them, with null
// normalized to "". _meta is a replace-patch; Tandem keeps just the
// provider-neutral contextCompaction facts from it.
func compactionEvent(u map[string]json.RawMessage) (map[string]any, error) {
	id, err := requiredString(u, "compactionId")
	if err != nil {
		return nil, err
	}
	status, err := requiredString(u, "status")
	if err != nil {
		return nil, err
	}
	ev := map[string]any{"kind": "compaction", "id": id, "status": compactionStatus(status)}
	if raw, ok := u["summary"]; ok {
		var blocks []json.RawMessage
		if string(raw) != "null" && json.Unmarshal(raw, &blocks) != nil {
			return nil, errors.New("acp: malformed compaction_update summary")
		}
		var summary strings.Builder
		for _, block := range blocks {
			text, err := textContent(block)
			if err != nil {
				return nil, fmt.Errorf("acp: malformed compaction_update summary: %w", err)
			}
			summary.WriteString(text)
		}
		ev["summary"] = summary.String()
	}
	if raw, ok := u["error"]; ok {
		ev["error"] = rawString(raw)
	}
	var meta struct {
		ContextCompaction *struct {
			Trigger    string   `json:"trigger"`
			PreTokens  *float64 `json:"preTokens"`
			PostTokens *float64 `json:"postTokens"`
			DurationMs *float64 `json:"durationMs"`
		} `json:"contextCompaction"`
	}
	if raw, ok := u["_meta"]; ok && json.Unmarshal(raw, &meta) == nil && meta.ContextCompaction != nil {
		cc := meta.ContextCompaction
		if cc.Trigger != "" {
			ev["trigger"] = cc.Trigger
		}
		if cc.PreTokens != nil {
			ev["preTokens"] = *cc.PreTokens
		}
		if cc.PostTokens != nil {
			ev["postTokens"] = *cc.PostTokens
		}
		if cc.DurationMs != nil {
			ev["durationMs"] = *cc.DurationMs
		}
	}
	return ev, nil
}

// compactionStatus maps ACP's compaction lifecycle onto Tandem's tool status
// vocabulary. The ACP enum is open; an unrecognized status stays in progress.
func compactionStatus(status string) string {
	switch status {
	case "completed":
		return "done"
	case "failed":
		return "error"
	case "cancelled":
		return "cancelled"
	default:
		return "running"
	}
}

func finalToolFile(status, candidate string) string {
	if status == "done" && candidate != "" {
		return candidate
	}
	return ""
}

func playwrightScreenshotFile(title string, raw json.RawMessage) string {
	if !strings.Contains(title, "browser_take_screenshot") || len(raw) == 0 {
		return ""
	}
	var input map[string]any
	if json.Unmarshal(raw, &input) != nil {
		return ""
	}
	if arguments, ok := input["arguments"].(map[string]any); ok {
		input = arguments
	}
	filename, _ := input["filename"].(string)
	return filename
}

// normalizeToolContent moves image bytes out of durable event JSON and into
// Tandem's content-addressed asset store. Unknown ACP blocks are retained so a
// newer agent cannot lose data merely because this client cannot render it yet.
func (a *Adapter) normalizeToolContent(raw json.RawMessage, extraFile string) (any, bool) {
	if len(raw) == 0 && extraFile == "" {
		return nil, false
	}
	var blocks []any
	if len(raw) > 0 && json.Unmarshal(raw, &blocks) != nil {
		var value any
		if json.Unmarshal(raw, &value) == nil {
			return value, true
		}
		return nil, false
	}
	captured := false
	for _, value := range blocks {
		block, ok := value.(map[string]any)
		if !ok || block["type"] != "content" {
			continue
		}
		content, ok := block["content"].(map[string]any)
		if !ok {
			continue
		}
		var stored assets.Stored
		var err error
		switch content["type"] {
		case "image":
			data, _ := content["data"].(string)
			mime, _ := content["mimeType"].(string)
			if data == "" || len(data) > base64.StdEncoding.EncodedLen(assets.MaxAssetBytes) {
				block["content"] = map[string]any{"type": "text", "text": "Image unavailable: invalid or oversized image data"}
				continue
			}
			var decoded []byte
			decoded, err = base64.StdEncoding.DecodeString(data)
			if err == nil && a.cfg.Assets != nil {
				stored, err = a.cfg.Assets.Put(a.cfg.SessionID, decoded, mime)
			}
		case "resource_link":
			uri, _ := content["uri"].(string)
			stored, err = a.captureToolFile(uri)
		default:
			continue
		}
		if err != nil || stored.AssetID == "" {
			if content["type"] == "image" {
				block["content"] = map[string]any{"type": "text", "text": "Image unavailable: tool image could not be stored"}
			}
			continue
		}
		name, _ := content["name"].(string)
		block["content"] = toolImageAsset(stored, name)
		captured = true
	}
	if extraFile != "" && !captured {
		if stored, err := a.captureToolFile(extraFile); err == nil {
			blocks = append(blocks, map[string]any{"type": "content", "content": toolImageAsset(stored, filepath.Base(extraFile))})
		}
	}
	return blocks, true
}

func terminalIDFromToolContent(raw json.RawMessage) string {
	var blocks []struct {
		Type       string `json:"type"`
		TerminalID string `json:"terminalId"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	for _, block := range blocks {
		if block.Type == "terminal" && block.TerminalID != "" {
			return block.TerminalID
		}
	}
	return ""
}

type terminalMetaOutput struct {
	Data       string `json:"data"`
	TerminalID string `json:"terminal_id"`
}

// terminalOutputMeta reads the Codex ACP terminal-output extension. Tandem
// currently negotiates the delta form, but accepting both spellings keeps the
// normalization correct for agents that select the snapshot-named variant.
func terminalOutputMeta(raw json.RawMessage) (terminalMetaOutput, bool) {
	if len(raw) == 0 {
		return terminalMetaOutput{}, false
	}
	var meta struct {
		Output      json.RawMessage `json:"terminal_output"`
		OutputDelta json.RawMessage `json:"terminal_output_delta"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return terminalMetaOutput{}, false
	}
	value := meta.OutputDelta
	if len(value) == 0 {
		value = meta.Output
	}
	var output terminalMetaOutput
	if len(value) == 0 || json.Unmarshal(value, &output) != nil || output.TerminalID == "" || output.Data == "" {
		return terminalMetaOutput{}, false
	}
	return output, true
}

func (a *Adapter) completedTerminalContent(terminalID string) (any, bool) {
	if a.cfg.Terminals == nil {
		return nil, false
	}
	output, err := a.cfg.Terminals.Output(terminalID)
	if err != nil || output.Output == "" {
		return nil, false
	}
	return []any{map[string]any{
		"type":    "content",
		"content": map[string]any{"type": "text", "text": output.Output},
	}}, true
}

func toolImageAsset(stored assets.Stored, name string) map[string]any {
	result := map[string]any{"type": "image", "assetId": stored.AssetID, "mimeType": stored.MIMEType}
	if name != "" {
		result["name"] = name
	}
	return result
}

func (a *Adapter) captureToolFile(raw string) (assets.Stored, error) {
	if raw == "" || a.cfg.Assets == nil {
		return assets.Stored{}, assets.ErrNotFound
	}
	path := raw
	if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" {
		if parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" {
			return assets.Stored{}, assets.ErrNotFound
		}
		path = parsed.Path
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.cfg.Cwd, path)
	}
	var file *os.File
	var err error
	if a.cfg.Confined {
		file, err = openConfined(a.cfg.Cwd, path)
	} else {
		file, err = os.Open(filepath.Clean(path))
	}
	if err != nil {
		return assets.Stored{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, assets.MaxAssetBytes+1))
	if err != nil {
		return assets.Stored{}, err
	}
	return a.cfg.Assets.Put(a.cfg.SessionID, data, "")
}

// openConfined opens a regular file under root, following no symlink out of
// it and not blocking on a FIFO the agent may have planted.
func openConfined(root, path string) (*os.File, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if info, err := dir.Stat(rel); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, assets.ErrNotFound
	}
	return dir.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func (a *Adapter) updateCurrentMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var current map[string]any
	if len(a.state.Modes) != 0 {
		_ = json.Unmarshal(a.state.Modes, &current)
	}
	if current == nil {
		current = map[string]any{"availableModes": []any{}}
	}
	current["currentModeId"] = mode
	a.state.Modes, _ = json.Marshal(current)
}

func (a *Adapter) emitConfigIfPresent() {
	state := a.SessionState()
	if len(state.Modes) != 0 || len(state.ConfigOptions) != 0 {
		a.pushConfig()
	}
}
func (a *Adapter) pushConfig() {
	state := a.SessionState()
	var modes any = nil
	if len(state.Modes) != 0 {
		_ = json.Unmarshal(state.Modes, &modes)
	}
	options := make([]any, 0, len(state.ConfigOptions))
	for _, raw := range state.ConfigOptions {
		var option any
		_ = json.Unmarshal(raw, &option)
		options = append(options, option)
	}
	a.push(map[string]any{"kind": "session_config", "modes": modes, "configOptions": options})
}

func (a *Adapter) push(value map[string]any) {
	a.mu.RLock()
	replaying := a.replaying
	a.mu.RUnlock()
	if !replaying {
		a.emit(value)
	}
}

func (a *Adapter) pushUpdate(sessionID string, value map[string]any) {
	switch a.routeOf(sessionID) {
	case routeAside:
		a.mu.RLock()
		asideID := a.asideID
		a.mu.RUnlock()
		a.push(map[string]any{"kind": "aside_event", "asideId": asideID, "event": value})
	case routeChild:
		a.pushChild(sessionID, value)
	case routeMain:
		a.push(value)
	}
}

// updateRoute is where a session/update or permission request addressed to
// one ACP session id belongs.
type updateRoute int

const (
	routeMain updateRoute = iota
	routeAside
	routeChild
	routeUnknown
)

// routeOf classifies an ACP session id: the active aside fork, the adapter's
// own session (also before session/new answers, and the session a load in
// flight is adopting), a subagent announced on this connection, or unknown.
func (a *Adapter) routeOf(sessionID string) updateRoute {
	a.mu.RLock()
	defer a.mu.RUnlock()
	switch {
	case a.asideID != "" && sessionID == a.asideSessionID:
		return routeAside
	case sessionID == a.sessionID || a.sessionID == "" || sessionID == a.loadingSessionID:
		return routeMain
	}
	if _, ok := a.children[sessionID]; ok {
		return routeChild
	}
	return routeUnknown
}

// pushChild hands a normalized event to the subagent session it addresses.
// Like push, it drops events while a session/load replay is suppressed.
func (a *Adapter) pushChild(sessionID string, value map[string]any) {
	a.mu.RLock()
	replaying := a.replaying
	a.mu.RUnlock()
	if replaying || a.cfg.Subagents == nil {
		return
	}
	b, err := json.Marshal(value)
	if err != nil {
		slog.Warn("acp subagent event encode failed", "session", a.cfg.SessionID, "acp_session", sessionID, "error", err)
		return
	}
	event, err := eventlog.ParseNormalized(b)
	if err != nil {
		slog.Warn("acp subagent event invalid", "session", a.cfg.SessionID, "acp_session", sessionID, "error", err)
		return
	}
	if !a.cfg.Subagents.SubagentEvent(sessionID, event) {
		slog.Warn("acp subagent event dropped: child session not hosted", "session", a.cfg.SessionID, "acp_session", sessionID, "kind", event.Kind)
	}
}

// handleSubagentUpdate applies one `subagent_update` announced on the stream
// of outerSessionID (the child's immediate parent). The update is metadata,
// not transcript, so it is applied even during a suppressed load replay:
// omp re-announces live children while a session is loaded again.
func (a *Adapter) handleSubagentUpdate(outerSessionID string, raw json.RawMessage) {
	var u struct {
		SessionID   string  `json:"sessionId"`
		Title       *string `json:"title"`
		Description *string `json:"description"`
		State       *struct {
			State      string `json:"state"`
			StopReason string `json:"stopReason"`
		} `json:"state"`
		Capabilities json.RawMessage `json:"capabilities"`
		Meta         json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &u); err != nil || u.SessionID == "" {
		slog.Warn("acp malformed subagent_update ignored", "session", a.cfg.SessionID, "acp_session", outerSessionID, "error", err)
		return
	}
	if a.cfg.Subagents == nil {
		a.diagnostic(&OptionalUpdateError{Variant: "subagent_update"})
		return
	}
	a.mu.RLock()
	sendToParent := a.subagentSendToParent
	a.mu.RUnlock()
	update := agentadapter.SubagentUpdate{
		ExternalID: u.SessionID, Title: u.Title, Description: u.Description,
		Capabilities: a.subagentCapabilities(u.Capabilities, u.Meta), SendToParent: sendToParent,
	}
	if u.State != nil {
		switch u.State.State {
		case "running", "requires_action", "idle", "unknown":
			update.State, update.StopReason = u.State.State, u.State.StopReason
		default:
			// The RFD lets agents add states; an unknown one leaves the child's as is.
			slog.Warn("acp subagent_update with unrecognized state ignored", "session", a.cfg.SessionID, "child_session", u.SessionID, "state", u.State.State)
		}
	}
	switch a.routeOf(outerSessionID) {
	case routeMain:
	case routeChild:
		update.ParentExternalID = outerSessionID
	default:
		slog.Warn("acp subagent_update on unknown parent session dropped", "session", a.cfg.SessionID, "acp_session", outerSessionID, "child_session", u.SessionID, "main_session", a.ExternalSessionID())
		return
	}
	if update.Capabilities != nil {
		slog.Debug("acp subagent capabilities", "session", a.cfg.SessionID, "child_session", u.SessionID, "can_prompt", update.Capabilities.Prompt, "can_cancel", update.Capabilities.Cancel, "can_send_to_parent", update.SendToParent)
	}
	// Install the route before handing the announcement to the registry:
	// once it publishes capabilities a client may use the route immediately.
	a.mu.Lock()
	if a.children == nil {
		a.children = make(map[string]*subagentLink)
	}
	prior := a.children[u.SessionID]
	link := &subagentLink{parent: update.ParentExternalID, state: update.State}
	if prior != nil && link.state == "" {
		link.state = prior.state
	}
	a.children[u.SessionID] = link
	a.mu.Unlock()
	if !a.cfg.Subagents.SubagentUpdate(update) {
		a.mu.Lock()
		if prior == nil {
			delete(a.children, u.SessionID)
		} else {
			a.children[u.SessionID] = prior
		}
		a.mu.Unlock()
		slog.Warn("acp subagent_update rejected", "session", a.cfg.SessionID, "parent_session", outerSessionID, "child_session", u.SessionID)
		return
	}
	if text := subagentSpawnPrompt(u.Meta); text != "" {
		slog.Info("acp subagent spawn prompt", "session", a.cfg.SessionID, "child_session", u.SessionID, "chars", len(text))
		a.pushUpdate(u.SessionID, map[string]any{"kind": "spawn_prompt", "text": text})
	}
}

// subagentSpawnPrompt reads omp's `_meta.omp.spawnPrompt`: the per-spawn block
// of a child's system prompt (its role, the parent's shared context, plan and
// completion rules), which the child's transcript otherwise never shows. omp
// sends it once per child stream; it is empty on every other update.
func subagentSpawnPrompt(meta json.RawMessage) string {
	var m struct {
		Omp *struct {
			SpawnPrompt string `json:"spawnPrompt"`
		} `json:"omp"`
	}
	if len(meta) == 0 || json.Unmarshal(meta, &m) != nil || m.Omp == nil {
		return ""
	}
	return m.Omp.SpawnPrompt
}

// subagentCapabilities reads what the client may now do with a child from
// its `subagent_update`: omp's `_meta.omp.{canPrompt,canCancel}`, sent on
// every update, or else the RFD's `capabilities`, where `cancel: {}` grants
// session/cancel (Claude). It is nil when the update says neither.
func (a *Adapter) subagentCapabilities(capabilities, meta json.RawMessage) *agentadapter.SubagentCapabilities {
	var omp struct {
		Omp *struct {
			CanPrompt bool `json:"canPrompt"`
			CanCancel bool `json:"canCancel"`
		} `json:"omp"`
	}
	if len(meta) > 0 && json.Unmarshal(meta, &omp) == nil && omp.Omp != nil {
		return &agentadapter.SubagentCapabilities{Prompt: omp.Omp.CanPrompt, Cancel: omp.Omp.CanCancel}
	}
	if len(capabilities) == 0 {
		return nil
	}
	var rfd struct {
		Cancel *struct{} `json:"cancel"`
	}
	if string(capabilities) != "null" && json.Unmarshal(capabilities, &rfd) != nil {
		slog.Warn("acp malformed subagent capabilities ignored", "session", a.cfg.SessionID, "capabilities", string(capabilities))
		return nil
	}
	return &agentadapter.SubagentCapabilities{Cancel: rfd.Cancel != nil}
}

// handleSessionMessage normalizes an RFD `session_message` on the stream of
// sessionID. The delegation a child's run opens with (omp's assignment,
// Claude's Agent/Task prompt), addressed to the child, is the child's user
// turn. Any other message the stream's session sent or received is a
// `session_message` event naming the peer's ACP session id: Claude replaces
// a launch's Agent/Task tool call in the parent's transcript with the
// delegation it sent and the child's reply, and a SendMessage or hand-back
// call likewise; omp reports agent messaging (IRC) this way.
func (a *Adapter) handleSessionMessage(sessionID string, route updateRoute, u map[string]json.RawMessage) {
	text, err := textContent(u["content"])
	if err != nil || text == "" {
		return
	}
	sender, recipient := rawString(u["senderSessionId"]), rawString(u["recipientSessionId"])
	if route == routeChild && recipient == sessionID {
		a.pushUpdate(sessionID, map[string]any{"kind": "user_message", "text": text, "blocks": []map[string]any{{"type": "text", "text": text}}})
		return
	}
	ev := map[string]any{"kind": "session_message", "text": text}
	switch {
	case sender == sessionID && recipient != "":
		ev["direction"], ev["peer"] = "out", recipient
	case recipient == sessionID && sender != "":
		ev["direction"], ev["peer"] = "in", sender
	default:
		slog.Debug("acp session_message without a peer dropped", "session", a.cfg.SessionID, "acp_session", sessionID, "sender", sender, "recipient", recipient)
		return
	}
	if messageID := rawString(u["messageId"]); messageID != "" {
		ev["messageId"] = messageID
	}
	a.pushUpdate(sessionID, ev)
	if route == routeMain {
		a.noteRootHandoff(sender, recipient, text)
	}
}

// attachSubagentRefs adds `subagents`, the ACP ids of the announced child
// sessions a tool call operates on, so the transcript can link the call to
// them: the RFD's `{"type":"session","sessionId"}` content references
// (Claude adds them to a shown launch, SendMessage, or TaskStop call) and the
// agents in the details of omp's task tool result, whose child sessions are
// `<root session>/<agentId>`.
func (a *Adapter) attachSubagentRefs(ev map[string]any, u map[string]json.RawMessage) {
	if a.cfg.Subagents == nil {
		return
	}
	var candidates []string
	var blocks []struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionId"`
	}
	if len(u["content"]) > 0 && json.Unmarshal(u["content"], &blocks) == nil {
		for _, block := range blocks {
			if block.Type == "session" && block.SessionID != "" {
				candidates = append(candidates, block.SessionID)
			}
		}
	}
	var output struct {
		Details struct {
			Results  []struct{ ID, Agent string } `json:"results"`
			Progress []struct{ ID, Agent string } `json:"progress"`
		} `json:"details"`
	}
	if len(u["rawOutput"]) > 0 && json.Unmarshal(u["rawOutput"], &output) == nil {
		root := a.ExternalSessionID()
		for _, agent := range append(output.Details.Results, output.Details.Progress...) {
			if agent.ID != "" && agent.Agent != "" {
				candidates = append(candidates, root+"/"+agent.ID)
			}
		}
	}
	if len(candidates) == 0 {
		return
	}
	var refs []string
	a.mu.RLock()
	for _, id := range candidates {
		if _, ok := a.children[id]; ok && !slices.Contains(refs, id) {
			refs = append(refs, id)
		}
	}
	a.mu.RUnlock()
	if len(refs) > 0 {
		ev["subagents"] = refs
	}
}

// duplicateToolUpdate reports whether ev is byte-identical to the previous
// forwarded update for the same tool call. ACP tool_call_update merges into
// the existing call, so an identical repeat carries no information. Terminal
// statuses clear the remembered update.
func (a *Adapter) duplicateToolUpdate(id, status string, ev map[string]any) bool {
	encoded, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if status != "" && status != "pending" && status != "running" {
		delete(a.lastToolUpdate, id)
		return false
	}
	if a.lastToolUpdate[id] == string(encoded) {
		return true
	}
	if a.lastToolUpdate == nil {
		a.lastToolUpdate = make(map[string]string)
	}
	a.lastToolUpdate[id] = string(encoded)
	return false
}

func (a *Adapter) emit(value map[string]any) {
	b, err := json.Marshal(value)
	if err != nil {
		a.fail(err)
		return
	}
	event, err := eventlog.ParseNormalized(b)
	if err != nil {
		a.fail(err)
		return
	}
	select {
	case a.events <- event:
	case <-a.ctx.Done():
	}
}
func (a *Adapter) diagnostic(err error) {
	if a.cfg.Logger != nil {
		a.cfg.Logger.Print(err)
	}
	select {
	case a.errs <- err:
	default:
	}
}
func (a *Adapter) fail(err error) {
	a.mu.Lock()
	if a.fatal == nil {
		a.fatal = err
	}
	a.mu.Unlock()
	a.diagnostic(err)
	a.emit(map[string]any{"kind": "error", "message": err.Error()})
	a.emit(map[string]any{"kind": "status", "status": "error"})
	a.cancel()
}

func textContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("content is required")
	}
	var one struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if raw[0] == '[' {
		var many []struct{ Type, Text string }
		if err := json.Unmarshal(raw, &many); err != nil {
			return "", err
		}
		out := ""
		for _, block := range many {
			if block.Type == "text" {
				out += block.Text
			}
		}
		return out, nil
	}
	if err := json.Unmarshal(raw, &one); err != nil {
		return "", err
	}
	if one.Type != "text" {
		return "", nil
	}
	return one.Text, nil
}
func requiredString(m map[string]json.RawMessage, key string) (string, error) {
	value := rawString(m[key])
	if value == "" {
		return "", fmt.Errorf("acp: malformed update: %s is required", key)
	}
	return value, nil
}
func rawString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}
func toolStatus(status string) string {
	switch status {
	case "in_progress":
		return "running"
	case "completed":
		return "done"
	case "failed":
		return "error"
	default:
		return "pending"
	}
}
func planStatus(status string) string {
	if status == "completed" {
		return "done"
	}
	if status == "in_progress" {
		return "in_progress"
	}
	return "pending"
}

type planEntry struct {
	Label  string `json:"label"`
	Status string `json:"status"`
}

// omp sends the phase tree in the todo tool result, then sends the same tasks
// as a standard flat ACP plan. Keep the structured snapshot in the replay log.
func ompTodoPlan(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var output struct {
		Details struct {
			Storage string `json:"storage"`
			Phases  []struct {
				Name  string `json:"name"`
				Tasks []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"tasks"`
			} `json:"phases"`
		} `json:"details"`
	}
	if json.Unmarshal(raw, &output) != nil || output.Details.Phases == nil ||
		(output.Details.Storage != "session" && output.Details.Storage != "memory") {
		return nil
	}
	entries := make([]planEntry, 0)
	for _, phase := range output.Details.Phases {
		if phase.Name == "" || phase.Tasks == nil {
			return nil
		}
		for _, task := range phase.Tasks {
			switch task.Status {
			case "pending", "in_progress", "completed", "abandoned":
				if task.Content == "" {
					return nil
				}
			default:
				return nil
			}
			status := planStatus(task.Status)
			if task.Status == "abandoned" {
				status = "done" // matches omp's standard ACP plan
			}
			entries = append(entries, planEntry{Label: task.Content, Status: status})
		}
	}
	return map[string]any{"kind": "plan", "entries": entries, "phases": output.Details.Phases}
}

func copyJSONField(dst map[string]any, key string, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var value any
	if json.Unmarshal(raw, &value) == nil {
		dst[key] = value
	}
}
func cloneRaw(raw json.RawMessage) json.RawMessage { return append(json.RawMessage(nil), raw...) }
func cloneRaws(raw []json.RawMessage) []json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make([]json.RawMessage, len(raw))
	for i := range raw {
		out[i] = cloneRaw(raw[i])
	}
	return out
}

func normalizeConfigOptions(raws []json.RawMessage) []json.RawMessage {
	if raws == nil {
		return nil
	}
	out := make([]json.RawMessage, 0, len(raws))
	for _, raw := range raws {
		var input map[string]any
		if json.Unmarshal(raw, &input) != nil {
			continue
		}
		id, idOK := input["id"].(string)
		name, nameOK := input["name"].(string)
		if !idOK || id == "" || !nameOK || name == "" {
			continue
		}
		normalized := map[string]any{"id": id, "name": name}
		for _, key := range []string{"description", "category"} {
			if value, ok := input[key].(string); ok && value != "" {
				normalized[key] = value
			}
		}
		if current, ok := input["currentValue"].(bool); ok || input["type"] == "boolean" {
			normalized["type"] = "boolean"
			normalized["currentValue"] = current
		} else {
			normalized["type"] = "select"
			normalized["currentValue"], _ = input["currentValue"].(string)
			flat := make([]any, 0)
			if options, ok := input["options"].([]any); ok {
				for _, item := range options {
					option, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if grouped, ok := option["options"].([]any); ok {
						flat = append(flat, grouped...)
					} else {
						flat = append(flat, option)
					}
				}
			}
			normalized["options"] = flat
		}
		encoded, _ := json.Marshal(normalized)
		out = append(out, encoded)
	}
	return out
}

var _ io.Closer = (*Adapter)(nil)
