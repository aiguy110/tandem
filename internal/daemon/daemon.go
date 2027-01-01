// Package daemon owns the native Tandem server lifecycle.
package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/agentskills"
	"github.com/aiguy110/tandem/internal/agentupdates"
	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/autotitle"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/bunruntime"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/controlmcp"
	"github.com/aiguy110/tandem/internal/dashboardhost"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/homebase"
	"github.com/aiguy110/tandem/internal/hostmetrics"
	"github.com/aiguy110/tandem/internal/httpserver"
	"github.com/aiguy110/tandem/internal/inbox"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/languagemodel"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/mcpauth"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/rendezvous"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/secretbroker"
	"github.com/aiguy110/tandem/internal/semantic"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/turnread"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/ui"
	"github.com/aiguy110/tandem/internal/updater"
	"github.com/aiguy110/tandem/internal/uploads"
	"github.com/aiguy110/tandem/internal/vault"
	"github.com/aiguy110/tandem/internal/voice"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// RunOptions selects daemon runtime behavior without rewriting the user's
// configuration file. ParentURL makes this daemon a child of that parent,
// overriding settings.federation.parent.url.
type RunOptions struct{ ParentURL string }

// Run loads runtime configuration and serves until SIGINT or SIGTERM.
func Run(stdout io.Writer) error { return RunWithOptions(stdout, RunOptions{}) }

// RunWithOptions is Run with ephemeral command-line options.
func RunWithOptions(stdout io.Writer, opts RunOptions) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dumpGoroutinesOnSignal(ctx, cfg.Home)
	if _, statErr := os.Stat(config.ConfigFilePath(cfg.Home)); os.IsNotExist(statErr) {
		fmt.Fprintf(stdout, "tandem: no configuration found at %s; using defaults. Run 'tandem setup' in a terminal to configure Tandem.\n", config.ConfigFilePath(cfg.Home))
	}
	return ServeWithOptions(ctx, cfg, stdout, opts)
}

// Serve runs the authenticated HTTP and UI surface until ctx is canceled. The
// WebSocket protocol is intentionally not installed until the network phases.
func Serve(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	return ServeWithOptions(ctx, cfg, stdout, RunOptions{})
}

// The database now holds Telegram credentials. SQLite derives permissions of
// new journal files from the database; tighten existing sidecars too.
func protectDatabase(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	err = f.Chmod(0o600)
	closeErr := f.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ServeWithOptions is Serve with ephemeral command-line options.
func ServeWithOptions(ctx context.Context, cfg config.Config, stdout io.Writer, runOpts RunOptions) error {
	boot := newBootTimer()
	token, err := config.EnsureToken(cfg.TokenPath)
	if err != nil {
		return fmt.Errorf("ensure bearer token: %w", err)
	}
	// Scaffold/refresh the per-installation home base. Non-fatal: the daemon
	// must serve even if this hits a snag.
	if err := homebase.Ensure(ctx, cfg, stdout); err != nil {
		fmt.Fprintf(stdout, "tandem: home base setup warning: %v\n", err)
	}
	// Bundled agent skills: rewritten per release, linked into
	// ~/.agents/skills only when that path is free. Non-fatal.
	if err := agentskills.Install(cfg.Home, cfg.AgentSkillsDir); err != nil {
		slog.Warn("agent skill install incomplete", "error", err)
	}
	boot.phase("home_base")
	_, statErr := os.Stat(cfg.DBPath)
	freshInstall := errors.Is(statErr, os.ErrNotExist)
	if err := protectDatabase(cfg.DBPath); err != nil {
		return fmt.Errorf("protect Tandem database: %w", err)
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	var orchRef atomic.Pointer[orchestration.Service]
	var msgRef atomic.Pointer[messaging.Service]
	var attentionEventMu sync.Mutex
	var bootAttentionEvents []attention.Item
	attentionFeed, err := attention.NewFeed(db, func(item attention.Item) {
		attentionEventMu.Lock()
		defer attentionEventMu.Unlock()
		if orch := orchRef.Load(); orch != nil {
			orch.PublishAttention(item)
		} else {
			bootAttentionEvents = append(bootAttentionEvents, item)
		}
	})
	if err != nil {
		return fmt.Errorf("open attention feed: %w", err)
	}
	attentionSources := &attentionProducers{Feed: attentionFeed, db: db}
	attentionSources.turnJudged = func(sessionID, promptID string, needsUser bool) {
		if orch := orchRef.Load(); orch != nil {
			orch.TurnJudged(sessionID, promptID, needsUser)
		}
	}
	attentionSources.turnChanged = func(change attention.TurnChange) {
		if orch := orchRef.Load(); orch != nil {
			orch.PublishTurnChange(change)
		}
	}
	var telegramRef atomic.Pointer[telegram.Manager]
	attentionSources.pushTurn = func(item attention.Item, reply string) {
		if m := telegramRef.Load(); m != nil {
			pushCtx, cancel := context.WithTimeout(ctx, turnPushTimeout)
			defer cancel()
			m.PushTurn(pushCtx, item, attentionSources.proposerName(item.Subject), reply)
		}
	}
	attentionCtx, stopAttention := context.WithCancel(ctx)
	attentionDone := make(chan struct{})
	go func() {
		defer close(attentionDone)
		attentionFeed.Run(attentionCtx)
	}()
	defer func() {
		stopAttention()
		<-attentionDone
	}()
	assetStore, err := assets.Open(cfg.AssetsDir, db)
	if err != nil {
		return err
	}
	boot.phase("store_open")
	metricsMaxBytes := hostmetrics.DefaultMaxBytes
	if raw := strings.TrimSpace(os.Getenv("TANDEM_HOST_METRICS_MAX_BYTES")); raw != "" {
		parsed, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("TANDEM_HOST_METRICS_MAX_BYTES must be a positive integer")
		}
		metricsMaxBytes = parsed
	}
	metricsService := hostmetrics.New(db, cfg.Home, metricsMaxBytes)
	metricsService.Start(ctx)
	warnLowInotifyLimit("/proc/sys/fs/inotify/max_user_instances")
	answers := &answerLog{}
	modelCalls := modelcall.NewRecorder(db, answers.called)
	defer modelCalls.Close()
	var voiceRenderer voice.Renderer
	if cfg.Voice.Enabled {
		languageModel, languageErr := languagemodel.New(cfg.LanguageModel)
		if languageErr != nil {
			return fmt.Errorf("configure language model for voice rendering: %w", languageErr)
		}
		languageModel.Calls = modelCalls
		speech, err := voice.New(cfg.Voice, languageModel)
		if err != nil {
			return fmt.Errorf("configure voice rendering: %w", err)
		}
		speech.Calls = modelCalls
		voiceRenderer = speech
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	displayHost := cfg.Host
	if displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "127.0.0.1"
	}
	origin := "http://" + net.JoinHostPort(displayHost, strconv.Itoa(port))
	bootstrapURL := origin + "/#t=" + token

	var agents *registry.Registry
	var broker *browser.Broker
	var takeovers *browser.Takeovers
	var secrets *secretbroker.Broker
	var factory agentadapter.Factory
	driver, driverErr := browser.NewDriver(browser.DriverConfig{Driver: cfg.Browser.Driver, UserDataRoot: cfg.Browser.UserDataRoot, ChromiumExecutable: cfg.Browser.ChromiumExecutable, SteelBaseURL: cfg.Browser.SteelBaseURL, SteelAPIKey: cfg.Browser.SteelAPIKey, SteelSessionOptions: cfg.Browser.SteelSessionOptions, SessionStore: db})
	if driverErr != nil {
		return driverErr
	}
	broker = browser.NewBroker(driver, browser.BrokerConfig{
		OnGrab:  attentionSources.browserGrabbed,
		OnState: attentionSources.browserState,
		OnRelease: func(key string) {
			if takeovers != nil {
				takeovers.Release(key)
			}
		},
		// Additional browser instances launch only once approved; the
		// registry's instance list is the grant.
		Authorize: func(key string) error {
			if agents == nil {
				return errors.New("agents are not ready")
			}
			return agents.AuthorizeBrowserKey(key)
		},
		// A browser's window mode (mirrored or native desktop window) is
		// persisted with the session's instance list.
		WindowMode: func(key string) bool {
			return agents != nil && agents.BrowserWindowNative(key)
		},
		WatchDialogs: true,
	})
	if err = broker.Start(); err != nil {
		return err
	}
	boot.phase("browser_broker_start", "driver", broker.DriverKind())
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = broker.Stop(stopCtx)
	}()
	takeoverReconcile := newTakeoverReconciler()
	takeovers = browser.NewTakeovers(browser.TakeoverOptions{
		Token:       token,
		AgentExists: func(id string) bool { return agents != nil && agents.Get(id) != nil },
		OnRequest: func(id, browserID, reqID, reason string) {
			takeoverReconcile.track(id, reqID)
			pushAgentEvent(agents, id, map[string]any{"kind": "takeover_request", "reqId": reqID, "reason": reason, "browserId": browserID})
			blockForRequest(agents.Get(id))
			attentionSources.request(attentionTakeover, id, reqID, "Browser takeover requested", reason,
				attentionTakeoverDetails{ReqID: reqID, BrowserID: browserID, Reason: reason})
		},
		OnResolved: func(id, reqID string) {
			attentionSources.resolve(sessionAttentionID(attentionTakeover, id, reqID), "answered")
			takeoverReconcile.forget(reqID)
			// Persist the resolution as well as broadcasting browser_state. A
			// transcript snapshot must be able to distinguish an old, completed
			// takeover from one that is still waiting for the human.
			pushAgentEvent(agents, id, map[string]any{"kind": "takeover_resolved", "reqId": reqID})
			unblockAfterRequest(agents.Get(id), false)
		},
	})
	vaultIdleLock := vault.DefaultIdleLock
	if raw := strings.TrimSpace(os.Getenv("TANDEM_VAULT_IDLE_LOCK")); raw == "off" {
		vaultIdleLock = 0
	} else if raw != "" {
		if parsed, parseErr := time.ParseDuration(raw); parseErr == nil {
			vaultIdleLock = parsed
		} else {
			slog.Warn("ignoring invalid TANDEM_VAULT_IDLE_LOCK", "value", raw, "error", parseErr)
		}
	}
	bitwarden := vault.New(vault.Options{
		AppDataDir: filepath.Join(cfg.Home, "bitwarden"),
		IdleLock:   vaultIdleLock,
		OnLock: func() {
			if secrets != nil {
				secrets.RevokeVaultGrants()
			}
		},
	})
	defer bitwarden.Lock("daemon_stop")
	secrets = secretbroker.New(secretbroker.Options{
		Token: token,
		Vault: bitwarden,
		Fill: func(ctx context.Context, sessionID, browserID, origin string, requirePassword bool, value []byte) error {
			if browserID == "" {
				browserID = browser.DefaultBrowserID
			}
			if !browser.ValidBrowserID(browserID) {
				return errors.New("invalid browserId")
			}
			return broker.FillFocused(ctx, browser.InstanceKey(sessionID, browserID), origin, requirePassword, value)
		},
		Capture: func(ctx context.Context, sessionID, browserID, origin, selector string, copy, probe bool) ([]byte, error) {
			if browserID == "" {
				browserID = browser.DefaultBrowserID
			}
			if !browser.ValidBrowserID(browserID) {
				return nil, errors.New("invalid browserId")
			}
			return broker.Capture(ctx, browser.InstanceKey(sessionID, browserID), browser.CaptureRequest{Origin: origin, Selector: selector, Copy: copy, Probe: probe})
		},
		AgentExists: func(id string) bool { return agents != nil && agents.Get(id) != nil },
		Workspace: func(id string) string {
			if agents == nil {
				return ""
			}
			return agents.CWD(id)
		},
		OnRequest: func(req secretbroker.Request) {
			details := map[string]any{"kind": "secret_request", "requestId": req.RequestID, "service": req.Service, "reason": req.Reason, "usage": req.Usage, "origin": req.Origin, "path": req.Path, "headerName": req.HeaderName}
			if req.Usage == "vault" {
				details["itemId"], details["itemName"], details["username"], details["hosts"], details["fields"], details["hasTotp"], details["hasHidden"] = req.ItemID, req.ItemName, req.Username, req.Hosts, req.Fields, req.HasTOTP, req.HasHidden
			}
			if req.Usage == "vault_create" {
				details["itemName"], details["username"], details["passwordPolicy"], details["existing"] = req.ItemName, req.Username, req.PasswordPolicy, req.Existing
			}
			if req.Usage == "vault_capture" || req.Usage == "vault_file" {
				details["itemId"], details["itemName"], details["username"], details["hosts"], details["field"], details["selector"], details["copy"] = req.ItemID, req.ItemName, req.Username, req.Hosts, req.Field, req.Selector, req.Copy
			}
			pushAgentEvent(agents, req.SessionID, details)
			blockForRequest(agents.Get(req.SessionID))
			attentionSources.request(attentionSecret, req.SessionID, req.RequestID, secretAttentionTitle(req.Usage), "", details)
		},
		OnResolved: func(sessionID, requestID string, granted bool) {
			attentionSources.resolve(sessionAttentionID(attentionSecret, sessionID, requestID), attentionDecision(granted))
			pushAgentEvent(agents, sessionID, map[string]any{"kind": "secret_resolved", "requestId": requestID, "granted": granted})
			unblockAfterRequest(agents.Get(sessionID), false)
		},
	})
	exe, exeErr := os.Executable()
	if exeErr != nil {
		return exeErr
	}
	wiring := browser.MCPWiring{Broker: broker, JSRuntime: cfg.Browser.JSRuntime, PlaywrightCLI: cfg.Browser.PlaywrightMCPCLI, TandemExecutable: exe, ControlURL: origin, Token: token, BrowserEnabled: cfg.Browser.MCPEnabled}
	// wsHandler is set once the browser handler exists; services created
	// before it broadcast through it.
	var wsHandler atomic.Pointer[wsserver.Handler]
	notificationCenter := notifications.NewObserved(attentionSources.centerChanged)
	mcpAuth, err := mcpauth.New(mcpauth.Options{
		Home: cfg.Home, Token: token, ProxyOrigin: origin, Center: notificationCenter,
		Servers: func() (map[string]config.MCPServer, error) { return config.LoadMCPServers(cfg.Home, "") },
		OnChange: func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastMCPServers()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("configure MCP authorization: %w", err)
	}
	// Sessions and script runs reach the fleet's models through this host's
	// /v1 routes with a key scoped to them (docs/inference.md).
	inferenceKeys := inference.NewKeys(token, db)
	inferenceKeys.SessionOpen = func(id string) bool {
		rec, err := db.Session(id)
		return err == nil && rec != nil && rec.ClosedAt == nil
	}
	inferenceURL := origin + "/v1"
	sandboxCards := &sandbox.Cards{Center: notificationCenter, SessionName: func(id string) string {
		if s := agents.Get(id); s != nil {
			return s.DisplayName()
		}
		return id
	}}
	sandboxes := sandbox.New(SandboxOptions(cfg, exe, token, sandbox.Options{
		InferenceKey: inferenceKeys.SessionKey, Ask: sandboxCards.Ask, SignIn: sandboxCards.SignIn,
		Elicit: func(ctx context.Context, id, reqID string, request elicitation.Request) (elicitation.Answer, error) {
			s := agents.Get(id)
			if s == nil {
				return elicitation.Answer{}, errors.New("the session is not open")
			}
			return s.RequestElicitation(ctx, reqID, request)
		},
		Decided: func(id, message string) {
			s := agents.Get(id)
			if s == nil {
				return
			}
			if _, err := s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: message}}); err != nil {
				slog.Warn("sandbox access decision not delivered", "session_id", id, "error", err)
			}
		},
	}))
	sandboxes.Sweep()
	defer sandboxes.Shutdown()
	factory = registry.DefaultFactory{Sandboxes: sandboxes, Assets: assetStore, Config: cfg, OutsideGrants: acpadapter.NewOutsideGrantRegistry(), PaddlerFileGrants: db, MCPServers: func(id, cwd string) ([]browser.MCPServer, error) {
		return configuredMCPServers(wiring, mcpAuth, cfg.Home, id, cwd)
	}, SessionEnv: func(id string) map[string]string {
		return map[string]string{"TANDEM_INFERENCE_URL": inferenceURL, "TANDEM_INFERENCE_KEY": inferenceKeys.SessionKey(id)}
	}}
	audioCache := newMessageAudioCache(ctx, db, voiceRenderer)
	agents, err = registry.New(registry.Options{Store: db, Config: cfg, Assets: assetStore, Factory: factory, Browser: broker, Sandboxes: sandboxes,
		OnSession: audioCache.watch,
		OnAudioPreference: func(s *session.Session, enabled bool) {
			if enabled {
				audioCache.prepare(s)
			}
		},
		OnAudioFocus: audioCache.setFocus,
		// Subagent sessions appear and change state without any browser
		// subscribed to them, so refresh every client's agent list.
		OnSubagentsChanged: func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		},
	})
	if err != nil {
		return err
	}
	if titler := autoTitler(cfg, stdout, modelCalls); titler != nil {
		if closer, ok := titler.Backend.(interface{ Close() }); ok {
			defer closer.Close()
		}
		agents.SetTitler(titler, cfg.AutoTitle.RefreshAfterPrompts, func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		})
		slog.Info("auto title enabled", "backend", cfg.AutoTitle.Backend, "refresh_after_prompts", cfg.AutoTitle.RefreshAfterPrompts)
	}
	boot.phase("registry_init")
	browserInstances := browser.NewInstanceRequests(browser.InstanceRequestOptions{
		Token: token, Service: agents,
		AgentExists: func(id string) bool { return agents.Get(id) != nil },
		AutoApprove: agents.AutoApproveBrowser,
		Grant: func(sessionID, profileID string) error {
			return agents.SetBrowserGrant(sessionID, profileID, true)
		},
		NativeAvailable: func() bool { return broker != nil && broker.NativeWindowAvailable() },
		OnRequest: func(req browser.InstanceRequest) {
			pushAgentEvent(agents, req.SessionID, map[string]any{"kind": "browser_instance_request", "requestId": req.RequestID, "source": req.Source, "reason": req.Reason, "name": req.Name, "window": req.Window})
			blockForRequest(agents.Get(req.SessionID))
			attentionSources.request(attentionInstance, req.SessionID, req.RequestID, "Additional browser requested", req.Reason, req)
		},
		OnResolved: func(sessionID, requestID string, granted bool, browserID string, auto bool) {
			attentionSources.resolve(sessionAttentionID(attentionInstance, sessionID, requestID), attentionDecision(granted))
			pushAgentEvent(agents, sessionID, map[string]any{"kind": "browser_instance_resolved", "requestId": requestID, "granted": granted, "browserId": browserID, "autoApproved": auto})
			unblockAfterRequest(agents.Get(sessionID), false)
		},
	})
	browserDialogs := browser.NewDialogControl(browser.DialogControlOptions{
		Token: token, Broker: broker,
		AgentExists: func(id string) bool { return agents.Get(id) != nil },
	})
	// promptSession queues a daemon-written prompt; it outlives the request
	// that caused it.
	promptSession := func(sessionID, text string) error {
		s := agents.Get(sessionID)
		if s == nil {
			return errors.New("no such session")
		}
		_, err := s.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}})
		return err
	}
	automationService := &automation.Service{
		Store: db, Agents: agents, Token: token,
		Runner: automation.Runner{BunCommand: cfg.Bun.Command, Prepare: func(prepCtx context.Context) error {
			return runtimeinstall.EnsureRuntime(prepCtx, cfg, stdout)
		}},
		RunEnv: func(runID string) []string {
			return []string{"TANDEM_INFERENCE_URL=" + inferenceURL, "TANDEM_INFERENCE_KEY=" + inferenceKeys.RunKey(runID)}
		},
		StateRoot:  filepath.Join(cfg.Home, "script-state"),
		AnswerWait: scriptApprovalWait(agents.Get),
		Notify:     promptSession,
	}
	inferenceKeys.RunActive = func(runID string) bool {
		_, active := automationService.ActiveRun(runID)
		return active
	}
	automationService.CaptureBrowser = func(captureCtx context.Context, runID string) (string, string, func(), error) {
		if !broker.IsProvisioned(runID) {
			return "", "", func() {}, nil
		}
		dest := filepath.Join(cfg.Browser.SnapshotRoot, "automation-transfer", runID)
		_ = os.RemoveAll(dest)
		kind, ref, captureErr := broker.CaptureSnapshot(captureCtx, runID, dest)
		if captureErr != nil {
			return "", "", func() {}, captureErr
		}
		cleanup := func() {}
		if kind == "local" {
			cleanup = func() { _ = os.RemoveAll(dest) }
		}
		return kind, ref, cleanup, nil
	}
	automationService.Tools = func(runCtx context.Context, runID, repoRoot string, requested []string, snapshotRef string) (automation.ToolSession, error) {
		if snapshotRef != "" {
			snapshots, listErr := db.ListBrowserSnapshots()
			if listErr != nil {
				return nil, listErr
			}
			var selected *store.BrowserSnapshot
			for i := range snapshots {
				if snapshots[i].ID == snapshotRef || snapshots[i].Name == snapshotRef {
					selected = &snapshots[i]
					break
				}
			}
			if selected == nil {
				return nil, fmt.Errorf("no such browser snapshot: %s", snapshotRef)
			}
			if selected.Kind != "" && selected.Kind != broker.DriverKind() {
				return nil, fmt.Errorf("browser snapshot %q is for the %s driver, not %s", selected.Name, selected.Kind, broker.DriverKind())
			}
			broker.SeedSnapshot(runID, selected.Kind, selected.Ref)
		}
		// Automation scripts drive exactly one browser through the plain
		// tandem-playwright tools.
		automationWiring := wiring
		automationWiring.ScriptRun = true
		servers, serversErr := configuredMCPServers(automationWiring, mcpAuth, cfg.Home, runID, repoRoot)
		if serversErr != nil {
			return nil, serversErr
		}
		return automation.StartMCPToolSession(runCtx, servers, repoRoot, requested, os.Stderr, func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = broker.Teardown(cleanupCtx, runID)
		})
	}
	if cfg.Bun.Managed {
		// Fetch the managed runtime in the background so the first spawn does
		// not wait on the download. Spawns still ensure it themselves.
		go func() {
			if err := bunruntime.Ensure(ctx, cfg.Bun.Root, cfg.Bun.Version, stdout); err != nil {
				slog.Warn("managed bun runtime warm-up failed; spawns will retry", "version", cfg.Bun.Version, "error", err)
			}
		}()
	}
	// Orchestration is built after messaging and paddlers; runs that finish
	// before then are reported once it exists.
	automationService.Reported = func(reportCtx context.Context, r automation.ScriptReport) error {
		report := orchestration.ScriptReport{RunID: r.RunID, Repo: r.Repo, Script: r.Script, Outcome: r.Outcome, Wake: r.Wake, Context: r.Context, Handoff: r.Handoff, Thread: r.Thread, Chain: r.Chain}
		if host, slug, ok := automation.ParsePaddlerWake(r.Wake); ok && host != "" {
			msgr := msgRef.Load()
			if msgr == nil {
				return errors.New("agent messaging is not running yet")
			}
			nodeID, local, err := msgr.MatchHost(host)
			if err != nil {
				return fmt.Errorf("wake target host %q: %w", host, err)
			}
			if !local {
				return deliverRemoteScriptReport(reportCtx, msgr, nodeID, slug, report)
			}
			report.Wake = "paddler:" + slug
		}
		orch := orchRef.Load()
		if orch == nil {
			return errors.New("orchestration is not running yet")
		}
		return orch.PublishScriptReport(reportCtx, report)
	}
	automationService.Alerted = func(a automation.JobAlert) {
		repo := filepath.Dir(a.Job.RepositoryID)
		if orch := orchRef.Load(); orch != nil {
			orch.PublishAutomationAlert(orchestration.AutomationAlert{Kind: "automation_job_" + a.Kind, Key: a.Key,
				JobID: a.Job.ID, Repo: repo, Script: a.Job.ScriptPath, Detail: a.Detail})
		}
		attentionSources.automationAlert(a, repo)
	}
	automationService.AlertsCleared = attentionSources.automationAlertsCleared
	automationService.WokeSession = func(sessionID string, chain []string) {
		if orch := orchRef.Load(); orch != nil {
			orch.ChainSession(sessionID, chain)
		}
	}
	automationService.SubscriptionsChanged = func() {
		if orch := orchRef.Load(); orch != nil {
			orch.SubscriptionsChanged()
		}
	}
	automationScheduler := &automation.Scheduler{Service: automationService}
	automationScheduler.Start(ctx)
	var historyLifecycle *historyimport.Lifecycle
	for _, definition := range cfg.Agents {
		if definition.History == nil || !definition.History.Enabled {
			continue
		}
		historyRunner, runnerErr := historyimport.New(historyimport.Options{
			Store: db, Bun: cfg.Bun.Command, RuntimeRoot: cfg.RuntimeRoot,
		})
		if runnerErr != nil {
			return fmt.Errorf("configure history importer: %w", runnerErr)
		}
		historyLifecycle, err = historyimport.NewLifecycle(historyimport.LifecycleOptions{
			Store: db, Importer: historyRunner, Agents: cfg.Agents,
			EnsureRuntime: func(scanCtx context.Context) error {
				return runtimeinstall.EnsureHistory(scanCtx, cfg, stdout)
			},
		})
		if err != nil {
			return err
		}
		historyLifecycle.Start(ctx)
		defer historyLifecycle.Close()
		break
	}
	boot.phase("automation_and_history_start")
	defer func() {
		disposeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = agents.DisposeAll(disposeCtx)
	}()
	deferred := newDeferredShutdown(ctx, token, agents)
	loopback, err := federation.NewLoopbackLocal(origin, token, federation.ScopeTree)
	if err != nil {
		return fmt.Errorf("configure federation loopback: %w", err)
	}
	federationName, hostnameErr := os.Hostname()
	if hostnameErr != nil || strings.TrimSpace(federationName) == "" {
		federationName = displayHost
	}
	federationPolicy, err := federationPolicy(cfg.FederationAccess)
	if err != nil {
		return err
	}
	// --parent overrides settings.federation.parent.url.
	parentURL := strings.TrimSpace(runOpts.ParentURL)
	if parentURL == "" {
		parentURL = cfg.ParentURL
	}
	childLinks := make([]federation.ChildLink, 0, len(cfg.FederationChildren))
	for _, child := range cfg.FederationChildren {
		childLinks = append(childLinks, federation.ChildLink{URL: child.URL, Name: child.Name, JoinToken: child.JoinToken, ProxyURL: child.Proxy})
	}
	federationService, err := federation.New(federation.Options{
		Store: db, Notifications: notificationCenter, ParentURL: parentURL, ProxyURL: cfg.ParentProxy,
		Children: childLinks, JoinToken: cfg.FederationJoinToken,
		Name: federationName, Endpoint: origin, Local: loopback, BuildVersion: buildinfo.Version,
		Policy: federationPolicy,
		// Each child that controls this host upstream gets its own private
		// browser socket, so its subscriptions and events stay its own.
		NewLocal: func() (federation.Local, error) {
			return federation.NewLoopbackLocal(origin, token, federation.ScopeTree)
		},
		NewPeerLocal: func() (federation.Local, error) {
			return federation.NewLoopbackLocal(origin, token, federation.ScopeLocal)
		},
	})
	if err != nil {
		return err
	}
	var builtinEmbedders []*inference.Builtin
	if cfg.Inference.SemanticSearch {
		builtin := inference.NewBuiltinCPU(cfg, stdout)
		defer builtin.Close()
		builtinEmbedders = append(builtinEmbedders, builtin)
	}
	inferenceRouter := inference.New(cfg.Inference, federationService, builtinEmbedders...)
	inferenceRouter.Calls = modelCalls
	// Set before any session starts, so before anything reads it.
	if judge := newTurnJudge(cfg.TurnTriage, inferenceRouter, modelCalls); judge != nil {
		attentionSources.judge = judge
	}
	inferenceHTTP := &inference.HTTP{Router: inferenceRouter, Keys: inferenceKeys}
	// semanticIndex stays a nil interface when semantic search is off.
	var semanticIndex wsserver.SemanticIndex
	if cfg.Inference.SemanticSearch {
		indexer := semantic.New(semantic.Options{
			Store: db, Embedder: inferenceRouter, Model: inference.BuiltinModel,
		})
		agents.SetSemantic(indexer)
		semanticIndex = indexer
		go indexer.Run(ctx)
	}
	// Agent messaging reads the registry and federation, and the registry
	// reports back to it (summaries, session close), so the two are joined
	// here.
	paddlerChanged := make(chan struct{}, 1)
	schedulePaddlerBroadcast := func() {
		select {
		case paddlerChanged <- struct{}{}:
		default:
		}
	}
	promptFiles := promptfiles.New(promptfiles.Options{PutAsset: assetStore.Put, SaveUpload: agents.Save, HasUploadDirectory: agents.HasConfiguredDirectory})
	messagingService, err := messaging.New(messaging.Options{
		FilesDir: filepath.Join(cfg.Home, "message-files"), Files: promptFiles,
		Store: db, Sessions: agents, Federation: federationService, LocalName: federationName, Token: token, Notifications: notificationCenter,
		ScriptRun: automationService.ActiveRun, AcceptPeople: cfg.FederationAcceptPeople,
		PushChannel: telegram.PushChannel(db),
		PushFile: func(ctx context.Context, p messaging.FilePush) (string, error) {
			m := telegramRef.Load()
			if m == nil {
				return "", &messaging.Rejection{Code: messaging.ErrRecipientUnavailable, Message: "Telegram is still starting; try again in a moment"}
			}
			return m.SendFile(ctx, p)
		},
		ScriptSending: func(runID, messageID string) func() {
			chain, orch := automationService.RunChain(runID), orchRef.Load()
			if len(chain) == 0 || orch == nil {
				return func() {}
			}
			return orch.ChainMessage(messageID, chain)
		},
		OnSummaryChange: func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		},
		OnLinksChanged: func(sessionID string) {
			if strings.HasPrefix(sessionID, "paddler:") {
				schedulePaddlerBroadcast()
			}
			if h := wsHandler.Load(); h != nil {
				h.BroadcastAgentLinks(sessionID)
			}
		},
		OnStateChanged: func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastMessagingState()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("configure agent messaging: %w", err)
	}
	irohKey, err := db.IrohSecretKey()
	if err != nil {
		return fmt.Errorf("load the Iroh identity: %w", err)
	}
	// Nothing calls OnAddress before invites exist: only they start the endpoint.
	var inviteService *invites.Service
	var heldRef atomic.Pointer[held.Service]
	invitesChanged := func() {
		if h := wsHandler.Load(); h != nil {
			h.BroadcastInvitesChanged()
		}
	}
	irohTransport := iroh.New(iroh.Config{
		SecretKey: irohKey, ALPNs: []string{invites.ALPN, invites.HostALPN}, PublicRelays: cfg.Relays.Public, Relays: cfg.Relays.Custom,
		OnAddress: func(a iroh.Address) { inviteService.AddressChanged(a) },
		OnPath:    func(peer string) { inviteService.PathChanged(peer) },
	})
	inviteService = invites.New(invites.Options{
		Store: db, Messaging: messagingService, Federation: federationService, Notifications: notificationCenter, HostName: federationName,
		Transport:  irohTransport,
		Rendezvous: &rendezvous.Network{DHT: irohTransport, Relays: rendezvous.Relays},
		SaveRelays: func(r config.RelayConfig) (config.RelayConfig, error) { return config.SaveRelays(cfg.Home, r) },
		OnChange: func() {
			invitesChanged()
			if s := heldRef.Load(); s != nil {
				s.Wake()
			}
		},
	})
	messagingService.SetPeers(inviteService)
	federationService.SetPeerTransport(inviteService)
	agents.SetMessaging(messagingService)
	msgRef.Store(messagingService)
	var restored <-chan struct{}
	var orchService *orchestration.Service
	paddlerInbox := inbox.New(inbox.Options{
		Store: db,
		Consume: func(ctx context.Context, item store.PaddlerInboxItem) (bool, error) {
			select {
			case <-ctx.Done():
				return true, ctx.Err()
			case <-restored:
			}
			switch {
			case item.Kind == "message_received":
				return messagingService.ConsumePaddlerMessage(ctx, item)
			case orchestration.HandlesInboxKind(item.Kind):
				return orchService.ConsumeInboxItem(ctx, item)
			}
			return false, fmt.Errorf("unknown paddler inbox item kind %q", item.Kind)
		},
		OnChange: schedulePaddlerBroadcast,
		OnClaimed: func(item store.PaddlerInboxItem) {
			if item.Kind != store.QuickSendKind {
				return
			}
			if h := wsHandler.Load(); h != nil {
				h.BroadcastQuickSendStatus(item.ID, item.Slug, "claimed")
			}
		},
		OnSettled: func(item store.PaddlerInboxItem, outcome string) {
			if item.Kind != store.QuickSendKind {
				return
			}
			if h := wsHandler.Load(); h != nil {
				h.BroadcastQuickSendStatus(item.ID, item.Slug, outcome)
			}
		},
	})
	messagingService.SetInboxWake(func() {
		schedulePaddlerBroadcast()
		paddlerInbox.Wake()
	})
	userHome, _ := os.UserHomeDir()
	paddlerService := paddler.New(paddler.Options{
		Store: db, Sessions: agents, HomeBaseDir: cfg.HomeBaseDir, UserHome: userHome,
		ProjectRoots: cfg.ProjectRoots, DirScanDepth: cfg.DirScanDepth, Token: token,
		HostID: messagingService.SelfID, Ref: messagingService.Ref, LinkRevoker: messagingService.RevokePaddlerLinks,
		EndpointRenamed: messagingService.PaddlerRenamed,
		OnChange: func() {
			schedulePaddlerBroadcast()
			paddlerInbox.Wake()
		},
		OnSessionClosed: func(sessionID string) {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastPaddlerSessionClosed(sessionID)
			}
		},
		ApplyWake:       func(slug string, w orchestration.Wake) error { return orchService.ApplyWake(slug, w) },
		ProposalDecided: func(d orchestration.ProposalDecision) { orchService.PublishProposalDecision(d) },
		ProposalRaised:  attentionSources.paddlerProposal,
	})
	messagingService.SetPaddlers(paddlerService)
	paddlerService.MigrateLegacyHomes(ctx)
	// Inbox lanes follow each paddler.md's session policy; record them
	// before the inbox dispatches anything.
	paddlerService.SyncLanes(ctx)
	go paddlerService.Run(ctx)
	dashboardChanged := make(chan struct{}, 1)
	scheduleDashboardBroadcast := func() {
		select {
		case dashboardChanged <- struct{}{}:
		default:
		}
	}
	artifactRepo, err := artifacts.OpenRepo(filepath.Join(cfg.Home, "artifacts.git"))
	if err != nil {
		// Artifacts are optional: the rest of the daemon works without git.
		slog.Error("artifact revision repository unavailable; artifacts disabled", "error", err)
		artifactRepo = nil
	}
	artifactService := artifacts.New(artifacts.Options{
		Token: token, Repo: artifactRepo, Sessions: artifactSessions{agents},
		ResolvePublisher: func(id string) (artifacts.Publisher, error) {
			return artifactPublisher(db, agents, automationService, id)
		},
		Changed: scheduleDashboardBroadcast,
		SessionName: func(id string) string {
			if sess, lookupErr := db.Session(id); lookupErr == nil && sess != nil {
				return sess.Name
			}
			return ""
		},
	})
	go importLegacyArtifacts(ctx, db, assetStore, artifactService)
	orchestrationChanged := make(chan struct{}, 1)
	hosts := hostClient{messagingService}
	orchService = orchestration.New(orchestration.Options{
		EventLogged: func() {
			if h := wsHandler.Load(); h != nil {
				h.BroadcastEventsLogged()
			}
		},
		MatchHost:        hosts.MatchHost,
		RemoteHosts:      func() []orchestration.RemoteHost { return readableHosts(federationService) },
		ReadRemoteEvents: hosts.readEvents,
		Store:            db, Sessions: agents, Paddlers: paddlerService, Notifications: notificationCenter, Token: token,
		RunScript: func(runCtx context.Context, repo, script string, args, chain []string) error {
			_, runErr := automationService.RunTriggered(runCtx, repo, script, args, chain)
			return runErr
		},
		ScriptEventsQueued: automationScheduler.EventsQueued,
		OnTriggerProposed:  attentionSources.triggerProposal,
		OnProposalDecided:  attentionSources.proposalDecided,
		OnTriggerDeleted: func(id string) {
			attentionSources.resolve("trigger_proposal:"+id, "superseded")
		},
		RunPaddler:          automationService.RunPaddler,
		RunChain:            automationService.RunChain,
		Artifacts:           artifactService,
		DashboardChanged:    scheduleDashboardBroadcast,
		DashboardPinChanged: schedulePaddlerBroadcast,
		QuickSendDir:        filepath.Join(cfg.Home, "quick-send"),
		ResolvePromptSpawns: func(spawnCtx context.Context, sess *session.Session, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, func(), error) {
			h := wsHandler.Load()
			if h == nil {
				return nil, nil, errors.New("the daemon is still starting")
			}
			return h.ResolveQuickSendSpawns(spawnCtx, sess, blocks)
		},
		Files: promptFiles,
		InboxWake: func() {
			schedulePaddlerBroadcast()
			paddlerInbox.Wake()
		},
		OnChange: func() {
			select {
			case orchestrationChanged <- struct{}{}:
			default:
			}
		},
	})
	attentionEventMu.Lock()
	orchRef.Store(orchService)
	defer followHosts(federationService, &orchRef)()
	for _, item := range bootAttentionEvents {
		orchService.PublishAttention(item)
	}
	bootAttentionEvents = nil
	attentionEventMu.Unlock()
	heldMessages := held.New(held.Options{
		Store: db, Invites: inviteService, QuickSend: orchService, OnChange: invitesChanged,
		Prompt: func(ctx context.Context, sessionID, requestID string, blocks []agentadapter.PromptBlock) error {
			// Messages go out once sessions are restored, after the handler is set.
			return wsHandler.Load().PromptOnce(ctx, sessionID, requestID, blocks)
		},
	})
	heldRef.Store(heldMessages)
	if err := attentionSources.restore(notificationCenter); err != nil {
		return fmt.Errorf("reconcile restored attention items: %w", err)
	}
	messagingService.SetMessageObserver(func(env messaging.Envelope, fromLocal bool) {
		fromSession := ""
		if fromLocal && !strings.HasPrefix(env.From.Agent, "paddler:") {
			fromSession = env.From.Agent
		}
		orchService.PublishMessage(orchestration.Message{ID: env.ID, To: messagingService.Ref(env.To), From: messagingService.Ref(env.From),
			ToAgent: env.To.Agent, FromSession: fromSession, Kind: env.Kind, ThreadID: env.ThreadID, Body: env.Body})
	})
	// Every session, restored ones included, feeds the bus.
	agents.OnSessionStarted(orchService.Watch)
	agents.OnSessionStarted(func(s *session.Session) { watchRequests(db, messagingService, s) })
	attentionService, err := attention.New(attention.Options{Token: token, Center: notificationCenter, Store: db, Feed: attentionFeed,
		OnCleared:     attentionSources.requestCleared,
		SessionExists: func(id string) bool { return agents.Get(id) != nil }})
	if err != nil {
		return err
	}
	attentionSources.requests = attentionService
	agents.OnSessionStarted(func(s *session.Session) {
		s.AddPromptNoteSource(func(s *session.Session) string { return attentionService.OpenNote(s.ID) })
		attentionSources.watchSession(s, agents.ReadSeq)
	})
	agents.OnSessionClosed(attentionSources.sessionClosed)
	agents.OnSessionClosed(attentionService.SessionClosed)
	dashboardURL := cfg.DashboardURL
	if dashboardURL != "" && cfg.DashboardPort == 0 {
		slog.Warn("dashboardUrl is set without dashboardPort; Telegram gets no dashboard buttons")
		dashboardURL = ""
	}
	telegramManager := telegram.New(telegram.Options{
		DashboardURL: dashboardURL, PublicURL: cfg.PublicURL,
		Store: db, Messaging: messagingService, PaddlerOfSession: paddlerService.PaddlerOfSession,
		Card: attentionFeed.Get, OpenCards: func() []attention.Item { return attentionFeed.List("open", 0, nil) },
		Approve: func(shown attention.Item, optionID string) error {
			s := agents.Get(shown.Subject)
			if s == nil {
				return errors.New("the session is not open")
			}
			return s.RespondPermission(shown.SourceRef, optionID)
		},
		Answer: func(shown attention.Item, answer elicitation.Answer) error {
			s := agents.Get(shown.Subject)
			if s == nil {
				return errors.New("the session is not open")
			}
			return s.RespondElicitation(shown.SourceRef, answer, "telegram")
		},
		Replied: func(shown attention.Item) error {
			if shown.Kind == attention.TurnKind {
				attentionSources.turnAnswered(shown)
				return nil
			}
			return attentionService.Replied(shown)
		}, Replying: attentionService.Replying, Raise: attentionSources.raise, Token: token,
	})
	telegramRef.Store(telegramManager)
	defer attentionFeed.Subscribe(telegramManager.AttentionChanged)()
	telegramCtx, stopTelegram := context.WithCancel(ctx)
	telegramDone := make(chan struct{})
	go func() {
		defer close(telegramDone)
		telegramManager.Run(telegramCtx)
	}()
	defer func() {
		stopTelegram()
		<-telegramDone
	}()
	httpHandler := httpserver.New(httpserver.Options{
		// A federated agent's images live on the host that owns it; the
		// federated store fetches them over the tunnel on a local miss.
		Token: token, Version: buildinfo.Version, BootstrapURL: bootstrapURL, UIDir: cfg.UIDir, Assets: federatedAssetStore{local: assetStore, federation: federationService},
		Uploads: federatedUploadStore{local: agents, federation: federationService},
		QuickSendUpload: func(reqCtx context.Context, hostID string, body io.Reader) (string, int64, error) {
			if hostID == "" {
				id := orchestration.NewQuickSendUploadID()
				size, err := orchService.WriteQuickSendUpload(id, 0, body)
				return id, size, err
			}
			return remoteQuickSendUpload(reqCtx, federationService, hostID, body)
		},
		Voice: voiceRenderer,
		MessageText: func(sessionID string, seq int64) (string, error) {
			return transcriptMessageText(db, sessionID, seq)
		},
		// A federated agent's transcript lives on the host that owns it, so
		// its clip is rendered there and carried back over the tunnel.
		// A federated session's artifacts live in its host's repository.
		ArtifactContent: func(reqCtx context.Context, sessionID, artifactID, revision string) ([]byte, error) {
			if hostID, _, ok := wsserver.SplitRemoteSessionID(sessionID); ok {
				return remoteArtifactRevision(reqCtx, federationService, hostID, artifactID, revision)
			}
			data, _, err := artifactService.Content(reqCtx, artifactID, revision)
			return data, err
		},
		RenderMessageAudio: func(renderCtx context.Context, sessionID string, seq int64) (voice.Audio, error) {
			if hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID); ok {
				return remoteMessageAudio(renderCtx, federationService, hostID, localID, seq)
			}
			return audioCache.render(renderCtx, sessionID, seq)
		},
		AgentExists: func(id string) bool {
			if hostID, _, ok := wsserver.SplitRemoteSessionID(id); ok {
				// Only the owning host can confirm the agent; accept any ID
				// naming a host we know and let the remote call 404 instead.
				for _, host := range federationService.Hosts() {
					if host.ID == hostID {
						return true
					}
				}
				return false
			}
			agent, lookupErr := db.Session(id)
			return lookupErr == nil && agent != nil
		},
	})
	updateService := updater.NewService(updater.ServiceOptions{
		Updater: updater.Options{CurrentVersion: buildinfo.Version, Log: stdout},
		Home:    cfg.Home, HomeBase: cfg.HomeBaseDir, Center: notificationCenter, Agents: agents, SetupAgent: cfg.SetupAgent, Log: stdout,
		Restart: func() { deferred.Request() },
		Diverged: func(d *updater.DivergedError) {
			orchService.PublishSourceUpdateDiverged(d.Checkout, d.Release, d.Detail)
		},
		AreaInUse: func(area updater.Area) (bool, error) { return areaInUse(cfg.Home, db, automationService, area) },
		ScriptInUse: func(path string) (bool, error) {
			return automationService.ShippedInUse(ctx, cfg.HomeBaseDir, path)
		},
		SessionOpen: func(id string) bool {
			rec, err := db.Session(id)
			return err == nil && rec != nil && rec.ClosedAt == nil
		},
	})
	// A fork rebase is offered as an agent spawn rather than performed by the
	// daemon: deciding between rebasing the fork and retiring it because the
	// change was upstreamed needs judgement about the upstream diff.
	// The profile is read fresh on each use so choosing one in the ACP manager
	// takes effect without a daemon restart.
	rebaseProfile := func() string { return config.CurrentACPForkRebaseProfile(cfg.Home, cfg.ACPForkRebaseProfile) }
	spawnRebase := func(ctx context.Context, u runtimeinstall.UpdateInfo) (string, error) {
		if u.Fork == nil {
			return "", fmt.Errorf("agent %s does not track an ACP fork", u.Agent)
		}
		profile := rebaseProfile()
		if profile == "" {
			return "", fmt.Errorf("no ACP fork rebase agent profile is configured; choose one in Manage ACP adapters")
		}
		clone, err := runtimeinstall.EnsureForkClone(ctx, cfg, u.Agent, *u.Fork, stdout)
		if err != nil {
			return "", err
		}
		slog.Info("spawning ACP fork rebase agent", "agent", u.Agent, "profile", profile, "clone", clone)
		session, err := agents.SpawnProfile(lineage.With(ctx, lineage.Source{Kind: lineage.User}), profile, clone, agentupdates.RebasePrompt(u, clone, exe))
		if err != nil {
			return "", err
		}
		return session.ID, nil
	}
	agentUpdateService := agentupdates.NewService(agentupdates.Options{Config: cfg, Center: notificationCenter, Log: stdout, SpawnRebase: spawnRebase, RebaseProfile: rebaseProfile,
		ApplyDefaultForks: runtimeinstall.EnsureDefaultForks,
		RebaseStatePath:   filepath.Join(cfg.Home, "acp-fork-rebases.json"),
		SessionOpen: func(id string) bool {
			rec, err := db.Session(id)
			return err == nil && rec != nil && rec.ClosedAt == nil
		}})
	attentionFeed.EndedPrompt = func(sessionID string, seq int64) (string, error) {
		return turntriage.EndedPrompt(db, sessionID, seq)
	}
	attentionList := attentionFeed.ListHandler(token, func(ctx context.Context, host string, q attention.ListQuery) (json.RawMessage, bool, error) {
		return hosts.forward(ctx, host, hostReadAttention, q)
	})
	quotaHandler := agents.QuotaHandler(token, func(ctx context.Context, slug string) (registry.AgentQuota, error) {
		repo, profile, err := paddlerService.QuotaLaunch(ctx, slug)
		if err != nil {
			return registry.AgentQuota{}, err
		}
		return agents.PaddlerQuota(ctx, repo, profile)
	})
	turnReader := turnread.Handler(token, db, func(runID string) bool {
		_, active := automationService.ActiveRun(runID)
		return active
	}, func(ctx context.Context, req turnread.Request) (json.RawMessage, bool, error) {
		host := req.Host
		req.Host, req.RunID = "", ""
		return hosts.forward(ctx, host, hostReadTurn, req)
	})
	paddlerName := func(slug string) string {
		for _, p := range paddlerService.ListPaddlers() {
			if p.Slug == slug {
				return cmp.Or(p.Name, slug)
			}
		}
		return slug
	}
	scriptNotifications := scriptNotificationHandler{feed: attentionFeed, db: db, token: token,
		runName: automationService.RunName, runChain: automationService.RunChain}
	handledTurns := turnHandler{attentionProducers: attentionSources, token: token, readSeq: agents.ReadSeq, paddlerName: paddlerName, hosts: hosts,
		caller: func(id string) (attention.HandledBy, bool) {
			if name := automationService.RunName(id); name != "" {
				return attention.HandledBy{Kind: "script", ID: id, Name: name}, true
			}
			slug, ok := paddlerService.PaddlerOfSession(id)
			return attention.HandledBy{Kind: "paddler", ID: slug, Name: paddlerName(slug)}, ok
		}}
	turnCards := turnCardHandler{attentionProducers: attentionSources, token: token, readSeq: agents.ReadSeq,
		runName: automationService.RunName, runChain: automationService.RunChain}
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == attention.TurnCardPath {
			turnCards.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == attention.ListPath {
			attentionList.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == turnread.Path {
			turnReader.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == attention.ScriptNotificationPath {
			scriptNotifications.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == attention.HandledPath {
			handledTurns.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == controlmcp.QuotaPath {
			quotaHandler.ServeHTTP(w, r)
			return
		}
		if inference.Handles(r.URL.Path) {
			inferenceHTTP.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == inference.KeysAdminPath {
			inferenceHTTP.ServeKeysAdmin(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/internal/federation/") {
			federationService.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, artifacts.Path) {
			artifactService.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == attention.Path {
			attentionService.ServeHTTP(w, r)
			return
		}
		if orchestration.HandlesPath(r.URL.Path) {
			orchService.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, paddlermcp.Path) {
			paddlerService.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, messaging.Path) {
			messagingService.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, messaging.ChannelPath) {
			messagingService.ServeChannel(w, r)
			return
		}
		if r.URL.Path == messaging.ChannelAdminPath {
			messagingService.ServeChannelAdmin(w, r)
			return
		}
		if r.URL.Path == messaging.PeopleAdminPath {
			messagingService.ServePeopleAdmin(w, r)
			return
		}
		if r.URL.Path == telegram.Path {
			telegramManager.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, mcpauth.ProxyPrefix) {
			mcpAuth.ServeProxy(w, r)
			return
		}
		if r.URL.Path == mcpauth.CallbackPath {
			mcpAuth.ServeCallback(w, r)
			return
		}
		// The service authenticates and rejects unknown operations itself.
		if strings.HasPrefix(r.URL.Path, "/internal/automation/") {
			automationService.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/internal/shutdown-after-turns":
			deferred.ServeHTTP(w, r)
			return
		case browser.InstanceRequestsPath, browser.InstanceRequestsPath + "/request", browser.InstanceRequestsPath + "/status", browser.InstanceRequestsPath + "/close", browser.InstanceRequestsPath + "/saved-profiles":
			browserInstances.ServeHTTP(w, r)
			return
		case browser.DialogsPath, browser.DialogsPath + "/handle":
			browserDialogs.ServeHTTP(w, r)
			return
		case "/internal/browser/takeover":
			if takeovers != nil {
				takeovers.ServeHTTP(w, r)
				return
			}
		case "/internal/secrets/request", "/internal/secrets/status", "/internal/secrets/proxy", "/internal/secrets/file/read", "/internal/secrets/file/write", "/internal/secrets/redact",
			"/internal/vault/state", "/internal/vault/list", "/internal/vault/request", "/internal/vault/create", "/internal/vault/capture", "/internal/vault/capture/run", "/internal/vault/file", "/internal/vault/fill", "/internal/vault/lock":
			if secrets != nil {
				secrets.ServeHTTP(w, r)
				return
			}
		case "/internal/browser/devnav":
			if broker != nil && os.Getenv("TANDEM_DEV_BROWSER") == "1" {
				if r.Method != http.MethodPost {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				if r.URL.Query().Get("token") != token && r.Header.Get("Authorization") != "Bearer "+token {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				id := r.URL.Query().Get("sessionId")
				if id == "" {
					id = r.URL.Query().Get("agentId")
				}
				if agents.Get(id) == nil {
					http.Error(w, "no such agent", http.StatusNotFound)
					return
				}
				var body struct {
					URL string `json:"url"`
				}
				if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
					http.Error(w, "invalid body", http.StatusBadRequest)
					return
				}
				if body.URL == "" {
					body.URL = "about:blank"
				}
				if err := broker.DevNavigate(r.Context(), id, body.URL); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":true}`)
				return
			}
		}
		httpHandler.ServeHTTP(w, r)
	})
	sandboxes.SetHandlers(fallback, inferenceHTTP)
	notificationAction := func(actionCtx context.Context, id, action string) (string, error) {
		if sessionID, handled, actionErr := federationService.HandleNotificationAction(actionCtx, id, action); handled {
			return sessionID, actionErr
		}
		if action == "keep-control" || action == "ack-takeover" {
			item, found := attentionFeed.Get(id)
			if !found || item.ResolvedAt != 0 {
				return "", errors.New("no pending browser attention item with that id")
			}
			switch {
			case action == "keep-control" && item.Kind == attentionWait:
				broker.KeepControl(browser.InstanceKey(item.Subject, item.SourceRef))
				return "", nil
			case action == "ack-takeover" && item.Kind == attentionTakeover:
				var req attentionTakeoverDetails
				if json.Unmarshal(item.Details, &req) == nil && broker.State(browser.InstanceKey(item.Subject, req.BrowserID)).ControlOwner == browser.ControlUser {
					return "", attentionFeed.Resolve(id, "answered")
				}
			}
			return "", errors.New("browser attention action is not applicable")
		}
		if strings.HasPrefix(id, invites.MovePrefix) || strings.HasPrefix(id, invites.PairPrefix) {
			return "", inviteService.HandleAction(id, action)
		}
		if strings.HasPrefix(id, agentupdates.Prefix) {
			return agentUpdateService.HandleAction(actionCtx, id, action)
		}
		if strings.HasPrefix(id, mcpauth.NotificationPrefix) {
			return mcpAuth.HandleAction(actionCtx, id, action)
		}
		if sandbox.IsNotification(id) {
			return sandboxCards.HandleAction(actionCtx, id, action)
		}
		if attention.IsNotification(id) {
			return attentionService.HandleAction(actionCtx, id, action)
		}
		if messaging.IsLinkRequestNotification(id) {
			return messagingService.HandleLinkCardAction(actionCtx, id, action)
		}
		if messaging.IsUserMessageNotification(id) {
			return messagingService.HandleUserCardAction(actionCtx, id, action)
		}
		if orchestration.IsNotification(id) {
			return orchService.HandleNotificationAction(actionCtx, id, action)
		}
		if telegram.IsStrangerNotice(id) {
			return "", attentionSources.strangerAction(id, action)
		}
		return updateService.HandleAction(actionCtx, id, action)
	}
	hostRequests := hostServer{events: orchService.ReadEvents, turns: db, cards: attentionFeed, marks: handledTurns, selfID: messagingService.SelfID}
	handler := wsserver.New(wsserver.Options{HostRequest: hostRequests.serve, PromptRequests: db, Token: token, Registry: agents, Fallback: fallback, Browser: broker, DismissTakeover: func(sessionID, reqID string) error {
		if agents.Get(sessionID) == nil {
			return errors.New("no such agent")
		}
		if !takeoverReconcile.claim(sessionID, reqID) {
			return errors.New("no pending takeover with that id")
		}
		slog.Info("browser takeover dismissed by user", "session", sessionID, "reqId", reqID, "was_live", takeovers.Dismiss(sessionID, reqID))
		attentionSources.resolve(sessionAttentionID(attentionTakeover, sessionID, reqID), "dismissed")
		takeoverReconcile.resolve(sessionID, reqID)
		return nil
	}, ResolveSecret: secrets.ResolveForSession, ResolveBrowserInstance: func(resolveCtx context.Context, sessionID, requestID string, granted bool, savedProfileID string, always bool) error {
		_, resolveErr := browserInstances.Resolve(resolveCtx, sessionID, requestID, granted, savedProfileID, always)
		return resolveErr
	}, History: historyLifecycle, Semantic: semanticIndex, HostMetrics: metricsService, Automation: automationService, Notifications: notificationCenter, NotificationAction: notificationAction,
		Attention: attentionFeed, UpdateAttention: func(ctx context.Context, u wsserver.AttentionUpdate) error {
			return attentionSources.updateCard(ctx, u, notificationAction)
		}, Telegram: telegramManager, OnSessionRead: attentionSources.readTurn, OnUserPrompt: func(sessionID string) {
			attentionSources.userPrompted(sessionID)
			attentionService.UserPrompted(sessionID)
			messagingService.UserPrompted(sessionID)
		}, AgentDistributions: agentUpdateService.Catalog, InstallAgentDistribution: agentUpdateService.InstallVersion,
		ACPForkRebaseProfile: rebaseProfile,
		SetACPForkRebaseProfile: func(ref string) (string, error) {
			ref = strings.TrimSpace(ref)
			if os.Getenv(config.ACPForkRebaseProfileEnv) != "" {
				return "", fmt.Errorf("the rebase profile is set by %s; change it there", config.ACPForkRebaseProfileEnv)
			}
			stored := ""
			if ref != "" {
				profile, err := agents.ResolveProfile(ref)
				if err != nil {
					return "", err
				}
				// Store the ID: it survives a profile rename, and SpawnProfile
				// resolves IDs before names.
				stored = profile.ID
			}
			if err := config.SaveACPForkRebaseProfile(cfg.Home, stored); err != nil {
				return "", err
			}
			slog.Info("ACP fork rebase profile changed", "profile", stored)
			agentUpdateService.RebaseProfileChanged()
			return stored, nil
		}, Federation: federationService, Messaging: messagingService, Invites: inviteService, Held: heldMessages, Paddlers: paddlerService, Orchestration: orchService, QuickSend: quickSend{orchService, db}, MCPAuth: mcpAuth, AudioReadySeqs: audioCache.readySeqs, AudioReady: audioCache.readyClips, RenderMessageAudio: audioCache.render, Inference: inferenceRouter, InferenceSettings: func(ctx context.Context) any {
			return inferenceSettings(ctx, cfg, inferenceRouter, answers)
		}, Artifacts: artifactService, Dashboards: orchService, Asset: assetStore.Get, PutAsset: assetStore.Put, SaveUpload: agents.Save, HasUploadDirectory: agents.HasConfiguredDirectory})
	wsHandler.Store(handler)
	defer handler.Close()
	// Agents restore in the background so the UI is served immediately; a
	// restoring agent is listed from its durable row and lookups wait for it.
	// Browser re-attach needs the restored agents, so it follows the restore.
	adoptedBrowsers := adoptBrowsers(db, driver, stdout)
	restored, err = agents.StartRestore(ctx, func(string) { schedulePaddlerBroadcast() })
	if err != nil {
		return fmt.Errorf("restore agents: %w", err)
	}
	dashboards := serveDashboards(cfg, dashboardhost.Options{Store: db, Dashboards: orchService, Content: artifactService.Content})
	defer dashboards.Close()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-paddlerChanged:
				handler.BroadcastPaddlers()
				handler.BroadcastAgents()
			case <-orchestrationChanged:
				handler.BroadcastOrchestration()
			case <-dashboardChanged:
				handler.BroadcastDashboardChanged()
				dashboards.Changed()
				telegramManager.DashboardChanged()
			}
		}
	}()
	agents.StartIdleReaper(ctx, cfg.AgentIdleTimeout)
	// Link approvals pending at the last shutdown are re-raised against the
	// restored sessions; timeouts and the outbox resume from the store.
	messagingService.Start(ctx)
	defer messagingService.Close()
	inviteCtx, stopInvites := context.WithCancel(ctx)
	invitesReady, invitesRestored := context.WithCancel(inviteCtx)
	invitesDone, heldDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(invitesDone)
		<-invitesReady.Done()
		inviteService.Run(inviteCtx)
	}()
	go func() {
		defer close(heldDone)
		<-invitesReady.Done()
		heldMessages.Run(inviteCtx)
	}()
	defer func() {
		stopInvites()
		invitesRestored()
		<-invitesDone
		<-heldDone
	}()
	// Script approvals open at the last shutdown are raised again too. They end
	// before the sessions close, so a stop is not taken for a closed session.
	preapproveCtx, cancelPreapprovals := context.WithCancel(ctx)
	stopPreapprovals := func() {
		cancelPreapprovals()
		automationService.WaitPreapprovals()
	}
	defer stopPreapprovals()
	if err := automationService.StartPreapprovals(preapproveCtx); err != nil {
		return fmt.Errorf("resume script approvals: %w", err)
	}
	inboxCtx, stopInbox := context.WithCancel(ctx)
	defer func() {
		stopInbox()
		paddlerInbox.Wait()
	}()
	if err := paddlerInbox.Start(inboxCtx); err != nil {
		return fmt.Errorf("start paddler inbox: %w", err)
	}
	orchCtx, stopOrchestration := context.WithCancel(ctx)
	defer func() {
		stopOrchestration()
		orchService.Wait()
	}()
	if err := orchService.Start(orchCtx); err != nil {
		return fmt.Errorf("start orchestration: %w", err)
	}
	takeoverReconcile.events = db.EventsOfKinds
	takeoverReconcile.live = func(id, reqID string) bool {
		// A takeover blocks its tool call, which blocks the turn. Once the turn
		// has ended (cancelled, crashed, or the harness gave up on the call) the
		// agent can no longer act on the human's answer, even if a stray
		// mcp-control process keeps polling.
		s := agents.Get(id)
		return s != nil && s.ActiveTurn() && takeovers.Live(reqID)
	}
	takeoverReconcile.abandon = takeovers.Abandon
	takeoverReconcile.resolve = func(id, reqID string) {
		attentionSources.resolve(sessionAttentionID(attentionTakeover, id, reqID), "expired")
		pushAgentEvent(agents, id, map[string]any{"kind": "takeover_resolved", "reqId": reqID})
		unblockAfterRequest(agents.Get(id), takeovers.HasLive(id))
	}
	go takeoverReconcile.run(ctx, restored, func() []string {
		sessions := agents.List()
		ids := make([]string, 0, len(sessions))
		for _, s := range sessions {
			ids = append(ids, s.ID)
		}
		return ids
	})
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-restored:
		}
		// Saved attention cards come back for the sessions that did.
		attentionService.Restore()
		telegramManager.AttentionChanged()
		// Peers' messages need the restored sessions.
		invitesRestored()
		messagingService.RestoreUserCards()
		if attentionSources.judge != nil {
			go newTriageBacklog(attentionSources, agents.ReadSeq).run(ctx)
		}
		for _, summary := range agents.List() {
			reconcileOrphanedSecrets(summary.ID, db.EventsOfKinds, func(sessionID, requestID string) {
				pushAgentEvent(agents, sessionID, map[string]any{"kind": "secret_resolved", "requestId": requestID, "granted": false})
			})
			reconcileOrphanedRequests(summary.ID, "browser_instance_request", "browser_instance_resolved", db.EventsOfKinds, func(sessionID, requestID string) {
				if browserInstances.Pending(requestID) {
					return
				}
				pushAgentEvent(agents, sessionID, map[string]any{"kind": "browser_instance_resolved", "requestId": requestID, "granted": false})
			})
		}
	}()
	go func() {
		<-restored
		boot.phase("restore_agents")
		reattachBrowsers(ctx, db, broker, agents, adoptedBrowsers, stdout)
		boot.phase("reattach_browsers")
	}()
	updateService.Start(ctx)
	agentUpdateService.Start(ctx)
	mcpAuth.Start(ctx)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	conflicts := installShippedScripts(ctx, cfg, automationService)
	if found, err := upgradeFindings(cfg.Home, conflicts); err != nil {
		slog.Error("upgrade not checked for a review", "error", err)
	} else {
		updateService.OfferReview(found, freshInstall)
	}
	automationScheduler.StartEvents(ctx)
	// Scan project roots now, not when the spawn palette first asks, so it
	// opens populated; the result is pushed to browsers that are connected.
	handler.WarmDirs()
	if parentURL != "" {
		go func() {
			if federationErr := federationService.RunParentLink(ctx); federationErr != nil && ctx.Err() == nil {
				fmt.Fprintf(stdout, "tandem: federation link to parent stopped: %v\n", federationErr)
			}
		}()
	}
	if len(childLinks) != 0 {
		go federationService.RunChildLinks(ctx)
	}
	go federationService.RunPeerLinks(ctx)

	boot.phase("http_and_services_start")
	boot.done()
	fmt.Fprintf(stdout, "tandem · http on %s:%d · home %s\n", cfg.Host, port, cfg.Home)
	fmt.Fprintln(stdout, "websocket: authenticated subscriptions and replay enabled")
	fmt.Fprintf(stdout, "bootstrap: %s\n", bootstrapURL)
	fmt.Fprintf(stdout, "TANDEM_READY port=%d token=%s\n", port, token)

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	case <-deferred.ready:
	}
	// Calls waiting for the user would hold the server's shutdown back.
	stopPreapprovals()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}
	err = <-serveErr
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// dashboardListener is the running Telegram dashboard listener. A nil one is
// disabled.
type dashboardListener struct {
	*dashboardhost.Server
	http *http.Server
}

func (l *dashboardListener) Changed() {
	if l != nil {
		l.Server.Changed()
	}
}

func (l *dashboardListener) Close() {
	if l != nil {
		_ = l.http.Close()
	}
}

// serveDashboards starts the Telegram dashboard listener if it is configured.
// It binds only loopback: Telegram opens nothing but HTTPS, so a proxy such as
// `tailscale serve` always sits in front. Tandem runs without it if it fails.
func serveDashboards(cfg config.Config, opts dashboardhost.Options) *dashboardListener {
	if cfg.DashboardPort == 0 {
		return nil
	}
	const dir = "dashboard-host"
	var err error
	if cfg.UIDir != "" {
		opts.Files = os.DirFS(filepath.Join(cfg.UIDir, dir))
	} else if files, ok := ui.Filesystem(); ok {
		opts.Files, err = fs.Sub(files, dir)
	} else {
		err = errors.New("this build has no embedded UI")
	}
	var listener net.Listener
	if err == nil {
		listener, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.DashboardPort)))
	}
	if err != nil {
		slog.Error("dashboard listener unavailable", "port", cfg.DashboardPort, "error", err)
		return nil
	}
	server := dashboardhost.New(opts)
	l := &dashboardListener{Server: server, http: &http.Server{Handler: server, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}}
	slog.Info("dashboard listener started", "address", listener.Addr().String())
	go func() {
		if err := l.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("dashboard listener stopped", "error", err)
		}
	}()
	return l
}

// SandboxOptions fills in the options every sandbox manager shares.
func SandboxOptions(cfg config.Config, exe, token string, o sandbox.Options) sandbox.Options {
	o.Home, o.Executable, o.Token = cfg.Home, exe, token
	o.ReadOnly = []string{cfg.RuntimeRoot}
	if cfg.Bun.Managed {
		o.ReadOnly = append(o.ReadOnly, cfg.Bun.Root)
	} else if bun, err := exec.LookPath(cfg.Bun.Command); err == nil {
		o.ReadOnly = append(o.ReadOnly, bun)
	}
	o.Uploads = func(id string) string { return uploads.SessionDir(cfg.UploadsDir, id) }
	o.CLIs = func() map[string][]string { return runtimeinstall.CLIs(cfg) }
	return o
}

// configuredMCPServers combines Tandem's built-ins with the live global and
// project-local server configuration. This is intentionally evaluated per
// session creation, so changes made by `tandem mcp add` are available to new
// agents immediately without restarting the daemon.
//
// HTTP servers pass through mcpAuth: one Tandem holds an OAuth authorization
// for is rewritten to the daemon's authenticating proxy, and one that needs
// sign-in Tandem lacks is marked AuthRequired so callers withhold it.
func configuredMCPServers(wiring browser.MCPWiring, mcpAuth *mcpauth.Service, home, sessionID, cwd string) ([]browser.MCPServer, error) {
	servers := browser.BuildMCPServers(wiring, sessionID, cwd)
	used := make(map[string]bool, len(servers))
	for _, server := range servers {
		used[server.Name] = true
	}
	configured, err := config.LoadMCPServers(home, cwd)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if used[name] {
			return nil, fmt.Errorf("mcp server %q conflicts with a Tandem-provided server", name)
		}
		definition := configured[name]
		authRequired, authKey := false, ""
		if mcpAuth != nil {
			resolved := mcpAuth.Resolve(context.Background(), name, definition, sessionID)
			definition.URL, definition.Headers = resolved.URL, resolved.Headers
			authRequired, authKey = resolved.AuthRequired, resolved.Key
		}
		keys := make([]string, 0, len(definition.Env))
		for key := range definition.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		env := make([]browser.MCPEnvVariable, 0, len(keys))
		for _, key := range keys {
			env = append(env, browser.MCPEnvVariable{Name: key, Value: definition.Env[key]})
		}
		headerKeys := make([]string, 0, len(definition.Headers))
		for key := range definition.Headers {
			headerKeys = append(headerKeys, key)
		}
		sort.Strings(headerKeys)
		headers := make([]browser.MCPEnvVariable, 0, len(headerKeys))
		for _, key := range headerKeys {
			headers = append(headers, browser.MCPEnvVariable{Name: key, Value: definition.Headers[key]})
		}
		servers = append(servers, browser.MCPServer{Name: name, Type: definition.Type, Command: definition.Command, Args: definition.Args, Env: env, URL: definition.URL, Headers: headers, AuthRequired: authRequired, AuthKey: authKey})
		used[name] = true
	}
	return servers, nil
}

func transcriptMessageText(db *store.Store, sessionID string, seq int64) (string, error) {
	after := seq - 2
	if after < 0 {
		after = 0
	}
	rows, err := db.RangeEvents(sessionID, after)
	if err != nil {
		return "", err
	}
	start := 0
	if len(rows) > 0 && rows[0].Seq == seq-1 {
		if rows[0].Kind == "message_chunk" {
			return "", httpserver.ErrMessageNotFound
		}
		start = 1
	}
	if start >= len(rows) || rows[start].Seq != seq || rows[start].Kind != "message_chunk" {
		return "", httpserver.ErrMessageNotFound
	}
	var text strings.Builder
	for _, row := range rows[start:] {
		// Audio state changes are emitted asynchronously while an agent may
		// still be streaming its reply. They do not create a new transcript
		// row in the UI, so they must not split the text supplied to speech.
		if !messageBlockContinuation(row.Kind) {
			break
		}
		if row.Kind != "message_chunk" {
			continue
		}
		var event struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(row.Payload), &event); err != nil {
			return "", err
		}
		text.WriteString(event.Text)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", httpserver.ErrMessageNotFound
	}
	return text.String(), nil
}

// remoteMessageAudio renders one federated agent's clip on the host that owns
// its transcript. The tunnel carries browser-protocol JSON only, so the bytes
// come back base64-encoded and are decoded here for the ordinary audio route.
func remoteMessageAudio(ctx context.Context, svc *federation.Service, hostID, sessionID string, seq int64) (voice.Audio, error) {
	if svc == nil {
		return voice.Audio{}, errors.New("remote hosts are unavailable")
	}
	payload, err := json.Marshal(map[string]any{"t": "render_message_audio", "sessionId": sessionID, "seq": seq})
	if err != nil {
		return voice.Audio{}, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		return voice.Audio{}, err
	}
	var envelope struct {
		Error    string `json:"error"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return voice.Audio{}, fmt.Errorf("remote host returned invalid audio response: %w", err)
	}
	if envelope.Error != "" {
		return voice.Audio{}, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return voice.Audio{}, fmt.Errorf("remote host returned undecodable audio: %w", err)
	}
	if len(data) == 0 {
		return voice.Audio{}, errors.New("remote host returned no audio")
	}
	return voice.Audio{Data: data, MIMEType: envelope.MIMEType}, nil
}

// importLegacyArtifacts gives artifacts published before revisions existed a
// history in the revision repository (see artifacts.Service.ImportLegacy).
func importLegacyArtifacts(ctx context.Context, db *store.Store, assetStore *assets.Store, svc *artifacts.Service) {
	events, err := db.EventsOfKindAcrossSessions(artifacts.EventKind, 100000)
	if err != nil {
		slog.Warn("legacy artifact scan failed", "error", err)
		return
	}
	legacy := make([]artifacts.LegacyEvent, 0)
	// Oldest first, so an artifact's first publisher owns its revision.
	for i := len(events) - 1; i >= 0; i-- {
		if !strings.Contains(events[i].Payload, `"revision"`) {
			legacy = append(legacy, artifacts.LegacyEvent{SessionID: events[i].SessionID, Payload: []byte(events[i].Payload)})
		}
	}
	if len(legacy) == 0 {
		return
	}
	svc.ImportLegacy(ctx, legacy, func(sessionID, assetID string) ([]byte, error) {
		stored, err := assetStore.Get(sessionID, assetID)
		return stored.Data, err
	})
}

func artifactPublisher(db *store.Store, agents *registry.Registry, scripts *automation.Service, id string) (artifacts.Publisher, error) {
	var publisher artifacts.Publisher
	slug, run := scripts.ActiveRun(id)
	if !run {
		sess := agents.Get(id)
		if sess == nil {
			return publisher, errors.New("invalid: no such session or active script run")
		}
		publisher.Sandboxed = sess.Spec.Workspace.Kind == workspace.KindSandbox
		publisher.Transcript = id
		var err error
		slug, err = db.PaddlerSlugForSession(id)
		if err != nil {
			return publisher, err
		}
	}
	if slug != "" {
		row, err := db.PaddlerByRef(slug)
		if err != nil {
			return publisher, err
		}
		if row == nil || row.Status == "archived" {
			return publisher, errors.New("invalid: publishing paddler is not registered or is archived")
		}
		publisher.Owner = artifacts.PaddlerOwner(row.Slug, row.CreatedAt)
		former, err := db.FormerPaddlerSlugs(row.Slug)
		if err != nil {
			return publisher, err
		}
		for _, slug := range former {
			publisher.FormerOwners = append(publisher.FormerOwners, artifacts.PaddlerOwner(slug, row.CreatedAt))
		}
	}
	return publisher, nil
}

// artifactSessions appends artifact events to live sessions' transcripts.
type artifactSessions struct{ agents *registry.Registry }

func (s artifactSessions) AppendEvent(sessionID string, ev eventlog.Event) error {
	sess := s.agents.Get(sessionID)
	if sess == nil {
		return errors.New("invalid: no such session " + sessionID)
	}
	_, err := sess.AppendEvent(ev)
	return err
}

// federatedAssetStore serves local assets directly and routes assets for a
// namespaced session to the daemon that owns it.
type federatedAssetStore struct {
	local      *assets.Store
	federation *federation.Service
}

type federatedUploadStore struct {
	local      *registry.Registry
	federation *federation.Service
}

func (s federatedUploadStore) Save(sessionID, name string, data []byte) (string, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return s.local.Save(sessionID, name, data)
	}
	var envelope struct {
		Error string `json:"error"`
		Path  string `json:"path"`
	}
	err := remoteUploadCall(s.federation, hostID, map[string]any{
		"t": "save_upload", "sessionId": localID, "name": name,
		"bytesB64": base64.StdEncoding.EncodeToString(data),
	}, &envelope)
	if err != nil {
		slog.Warn("remote workspace upload failed", "host_id", hostID, "session_id", localID, "name", name, "bytes", len(data), "error", err)
		return "", err
	}
	return envelope.Path, nil
}

func (s federatedUploadStore) HasConfiguredDirectory(sessionID string) (bool, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return s.local.HasConfiguredDirectory(sessionID)
	}
	var envelope struct {
		Error      string `json:"error"`
		Configured bool   `json:"configured"`
	}
	err := remoteUploadCall(s.federation, hostID, map[string]any{
		"t": "has_upload_directory", "sessionId": localID,
	}, &envelope)
	if err != nil {
		slog.Warn("remote upload settings lookup failed", "host_id", hostID, "session_id", localID, "error", err)
		return false, err
	}
	return envelope.Configured, nil
}

// quickSendUploadChunk keeps each relayed quick_send_upload, base64 in JSON,
// well under a host's WebSocket read limit.
const quickSendUploadChunk = 8 << 20

// remoteQuickSendUpload relays a quick-send attachment to the paddler's host
// in chunks, so its size is not bounded by one federation message.
func remoteQuickSendUpload(ctx context.Context, svc *federation.Service, hostID string, body io.Reader) (string, int64, error) {
	id := orchestration.NewQuickSendUploadID()
	buf := make([]byte, quickSendUploadChunk)
	var offset int64
	for {
		n, readErr := io.ReadFull(body, buf)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return "", 0, fmt.Errorf("read quick-send upload: %w", readErr)
		}
		if n > 0 || offset == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
			var envelope struct {
				Size int64 `json:"size"`
			}
			err := remoteUploadCall(svc, hostID, map[string]any{
				"t": "quick_send_upload", "uploadId": id, "offset": offset,
				"bytesB64": base64.StdEncoding.EncodeToString(buf[:n]),
			}, &envelope)
			if err != nil {
				slog.Warn("remote quick-send upload failed", "host_id", hostID, "upload_id", id, "offset", offset, "error", err)
				return "", 0, err
			}
			offset = envelope.Size
		}
		if readErr != nil {
			return id, offset, nil
		}
	}
}

func remoteUploadCall(svc *federation.Service, hostID string, payload any, envelope any) error {
	if svc == nil {
		return errors.New("remote hosts are unavailable")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	response, err := svc.Call(ctx, hostID, raw)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(response, envelope); err != nil {
		return fmt.Errorf("remote host returned an invalid upload response: %w", err)
	}
	var status struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(response, &status); err != nil {
		return err
	}
	if status.Error != "" {
		return errors.New(status.Error)
	}
	return nil
}

func remotePutAsset(_ context.Context, svc *federation.Service, hostID, sessionID string, data []byte, declaredMIME string) (assets.Stored, error) {
	var envelope struct {
		Error    string `json:"error"`
		AssetID  string `json:"assetId"`
		MIMEType string `json:"mimeType"`
		Size     int64  `json:"size"`
	}
	err := remoteUploadCall(svc, hostID, map[string]any{
		"t": "put_asset", "sessionId": sessionID, "mimeType": declaredMIME,
		"bytesB64": base64.StdEncoding.EncodeToString(data),
	}, &envelope)
	if err != nil {
		slog.Warn("remote asset upload failed", "host_id", hostID, "session_id", sessionID, "mime_type", declaredMIME, "bytes", len(data), "error", err)
		return assets.Stored{}, err
	}
	return assets.Stored{AssetID: envelope.AssetID, MIMEType: envelope.MIMEType, Size: envelope.Size}, nil
}

func (s federatedAssetStore) Put(sessionID string, data []byte, declaredMIME string) (assets.Stored, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if ok {
		return remotePutAsset(context.Background(), s.federation, hostID, localID, data, declaredMIME)
	}
	return s.local.Put(sessionID, data, declaredMIME)
}

func (s federatedAssetStore) Get(sessionID, assetID string) (assets.Stored, error) {
	stored, err := s.local.Get(sessionID, assetID)
	if err == nil {
		return stored, nil
	}
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return assets.Stored{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stored, err = remoteAsset(ctx, s.federation, hostID, localID, assetID)
	if err != nil {
		slog.Warn("remote asset fetch failed", "host_id", hostID, "session_id", localID, "asset_id", assetID, "error", err)
		return assets.Stored{}, err
	}
	slog.Debug("remote asset fetched", "host_id", hostID, "session_id", localID, "asset_id", assetID, "bytes", stored.Size)
	return stored, nil
}

// remoteArtifactRevision fetches one artifact revision from the host that
// owns it, base64-encoded over the tunnel like remoteAsset.
func remoteArtifactRevision(ctx context.Context, svc *federation.Service, hostID, artifactID, revision string) ([]byte, error) {
	if svc == nil {
		return nil, errors.New("remote hosts are unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	payload, err := json.Marshal(map[string]any{"t": "get_artifact_revision", "artifactId": artifactID, "revision": revision})
	if err != nil {
		return nil, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		slog.Warn("remote artifact revision fetch failed", "host_id", hostID, "artifact_id", artifactID, "revision", revision, "error", err)
		return nil, err
	}
	var envelope struct {
		Error string `json:"error"`
		Data  string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return nil, fmt.Errorf("remote host returned invalid artifact response: %w", err)
	}
	if envelope.Error != "" {
		return nil, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return nil, fmt.Errorf("remote host returned undecodable artifact: %w", err)
	}
	slog.Debug("remote artifact revision fetched", "host_id", hostID, "artifact_id", artifactID, "revision", revision, "bytes", len(data))
	return data, nil
}

// remoteAsset fetches one stored image from the host that owns a federated
// session. The tunnel carries browser-protocol JSON only, so the bytes come
// back base64-encoded, as with remoteMessageAudio.
func remoteAsset(ctx context.Context, svc *federation.Service, hostID, sessionID, assetID string) (assets.Stored, error) {
	if svc == nil {
		return assets.Stored{}, errors.New("remote hosts are unavailable")
	}
	payload, err := json.Marshal(map[string]any{"t": "get_asset", "sessionId": sessionID, "assetId": assetID})
	if err != nil {
		return assets.Stored{}, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		return assets.Stored{}, err
	}
	var envelope struct {
		Error    string `json:"error"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return assets.Stored{}, fmt.Errorf("remote host returned invalid asset response: %w", err)
	}
	if envelope.Error != "" {
		return assets.Stored{}, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return assets.Stored{}, fmt.Errorf("remote host returned undecodable asset: %w", err)
	}
	if len(data) == 0 || envelope.MIMEType == "" {
		return assets.Stored{}, errors.New("remote host returned an empty asset")
	}
	return assets.Stored{AssetID: assetID, MIMEType: envelope.MIMEType, Size: int64(len(data)), Data: data}, nil
}

// messageAudioCache owns all provider work and retained clips. The browser
// never receives provider credentials or performs provider requests; it only
// asks Tandem for a message's already-cached (or manually requested) audio.
type messageAudioCache struct {
	ctx      context.Context
	db       *store.Store
	renderer voice.Renderer
	mu       sync.Mutex
	flights  map[string]chan struct{}
	focuses  map[string]map[string]struct{}
	prepared map[string]struct{}
}

func newMessageAudioCache(ctx context.Context, db *store.Store, renderer voice.Renderer) *messageAudioCache {
	return &messageAudioCache{
		ctx: ctx, db: db, renderer: renderer,
		flights: make(map[string]chan struct{}), focuses: make(map[string]map[string]struct{}), prepared: make(map[string]struct{}),
	}
}

func audioKey(sessionID string, seq int64) string {
	return sessionID + "/" + strconv.FormatInt(seq, 10)
}

func (c *messageAudioCache) render(ctx context.Context, sessionID string, seq int64) (voice.Audio, error) {
	if c.renderer == nil {
		return voice.Audio{}, errors.New("voice rendering is not configured; run tandem setup")
	}
	if cached, err := c.db.MessageAudio(sessionID, seq); err != nil {
		return voice.Audio{}, err
	} else if cached != nil {
		c.backfillDuration(sessionID, seq, cached)
		slog.Info("voice clip cache hit", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(cached.SourceText)), "prepared_chars", len([]rune(cached.PreparedText)), "source_sha256", voiceTextDigest(cached.SourceText), "prepared_sha256", voiceTextDigest(cached.PreparedText))
		return voice.Audio{Data: cached.Data, MIMEType: cached.MIMEType, PreparationInstructions: cached.PreparationInstructions, PreparedText: cached.PreparedText}, nil
	}
	key := audioKey(sessionID, seq)
	c.mu.Lock()
	if done := c.flights[key]; done != nil {
		c.mu.Unlock()
		select {
		case <-done:
			return c.render(ctx, sessionID, seq)
		case <-ctx.Done():
			return voice.Audio{}, ctx.Err()
		}
	}
	done := make(chan struct{})
	c.flights[key] = done
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.flights, key); close(done); c.mu.Unlock() }()
	text, err := transcriptMessageText(c.db, sessionID, seq)
	if err != nil {
		return voice.Audio{}, err
	}
	slog.Info("voice preparation started", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(text)), "source_sha256", voiceTextDigest(text))
	audio, err := c.renderer.Render(modelcall.WithCaller(ctx, modelcall.CallerSession, sessionID), text)
	if err != nil {
		slog.Error("voice preparation failed", "session_id", sessionID, "seq", seq, "source_sha256", voiceTextDigest(text), "error", err)
		return voice.Audio{}, err
	}
	slog.Info("voice preparation completed", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(text)), "prepared_chars", len([]rune(audio.PreparedText)), "source_sha256", voiceTextDigest(text), "prepared_sha256", voiceTextDigest(audio.PreparedText))
	durationMs, _ := voice.Duration(audio.MIMEType, audio.Data) // best effort; 0 means unknown
	if err := c.db.PutMessageAudio(store.MessageAudio{SessionID: sessionID, Seq: seq, MIMEType: audio.MIMEType, Data: audio.Data, DurationMs: durationMs, SourceText: text, PreparationInstructions: audio.PreparationInstructions, PreparedText: audio.PreparedText}); err != nil {
		return voice.Audio{}, err
	}
	slog.Info("voice clip persisted", "session_id", sessionID, "seq", seq, "audio_bytes", len(audio.Data), "duration_ms", durationMs, "prepared_sha256", voiceTextDigest(audio.PreparedText))
	return audio, nil
}

func voiceTextDigest(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum)
}

// backfillDuration computes and persists duration for a cached clip that
// predates duration computation (DurationMs == 0). It is a best-effort,
// read-triggered upgrade: any failure to parse or persist just leaves the
// clip's duration unknown for this read, to be retried on a later read.
func (c *messageAudioCache) backfillDuration(sessionID string, seq int64, cached *store.MessageAudio) int64 {
	if cached.DurationMs > 0 {
		return cached.DurationMs
	}
	durationMs, ok := voice.Duration(cached.MIMEType, cached.Data)
	if !ok || durationMs <= 0 {
		return 0
	}
	if err := c.db.UpdateMessageAudioDuration(sessionID, seq, durationMs); err != nil {
		return 0
	}
	cached.DurationMs = durationMs
	return durationMs
}

func (c *messageAudioCache) watch(s *session.Session) {
	s.OnEvent(func(le eventlog.LoggedEvent) {
		// An assistant message is a contiguous run of message_chunk events. It
		// becomes safe to render as soon as the agent moves on to another output
		// block; waiting for status=idle makes speech lag behind tool work (and
		// sometimes an entire long-running turn). The trailing run still waits
		// for idle, because it may continue streaming.
		if messageBlockBoundary(le.Event.Kind) || (le.Event.Kind == "status" && s.Status() == session.Idle) {
			c.prepare(s)
		}
	})
	c.prepare(s)
}

// isTurnStartEvent is a user_message, or a message from another agent (which
// starts or steers a turn just as a user message does).
func isTurnStartEvent(ev eventlog.Event) bool {
	switch ev.Kind {
	case "user_message":
		return true
	case "agent_message":
		var p struct {
			Direction string `json:"direction"`
		}
		return json.Unmarshal(ev.Payload, &p) == nil && p.Direction == "in"
	}
	return false
}

func messageBlockBoundary(kind string) bool {
	switch kind {
	case "thought_chunk", "tool_call", "tool_call_update", "compaction", "compaction_summary_chunk", "plan", "terminal_output", "permission_request", "elicitation_request", "error", "user_message", "agent_message", "session_message":
		return true
	default:
		return false
	}
}

func (c *messageAudioCache) setFocus(s *session.Session, clientID string, focused bool) {
	c.mu.Lock()
	if focused {
		clients := c.focuses[s.ID]
		if clients == nil {
			clients = make(map[string]struct{})
			c.focuses[s.ID] = clients
		}
		clients[clientID] = struct{}{}
	} else if clients := c.focuses[s.ID]; clients != nil {
		delete(clients, clientID)
		if len(clients) == 0 {
			delete(c.focuses, s.ID)
		}
	}
	c.mu.Unlock()
	if focused {
		c.prepare(s)
	}
}

func (c *messageAudioCache) focused(sessionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.focuses[sessionID]) > 0
}

func (c *messageAudioCache) readySeqs(sessionID string) []int64 {
	seqs, err := c.db.MessageAudioSeqs(sessionID)
	if err != nil {
		return nil
	}
	return seqs
}

// readyClips is readySeqs plus each clip's known duration, for the WS
// snapshot's audioReady field. It does not itself trigger backfill (that
// happens lazily off the render/HTTP audio-serving path, which already has
// the bytes in hand); rows not yet read through render carry durationMs=0.
func (c *messageAudioCache) readyClips(sessionID string) []store.MessageAudioClip {
	clips, err := c.db.MessageAudioClips(sessionID)
	if err != nil {
		return nil
	}
	return clips
}

// claimPreparation makes automatic rendering and its ready notification a
// once-per-process operation for each message. Turn completion, focus changes,
// reconnects, and multiple browser clients can all request preparation at the
// same time; render's flight map deduplicates provider work, but without this
// claim every caller would still emit a separate ready event and autoplay the
// same clip again.
func (c *messageAudioCache) claimPreparation(sessionID string, seq int64) bool {
	key := audioKey(sessionID, seq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.prepared[key]; exists {
		return false
	}
	c.prepared[key] = struct{}{}
	return true
}

func (c *messageAudioCache) releasePreparation(sessionID string, seq int64) {
	c.mu.Lock()
	delete(c.prepared, audioKey(sessionID, seq))
	c.mu.Unlock()
}

func (c *messageAudioCache) prepare(s *session.Session) {
	if c.renderer == nil {
		return
	}
	enabled, enabledAfterSeq, err := c.db.SessionAudioEnabled(s.ID)
	if err != nil || !enabled {
		return
	}
	seqs, err := turnMessageSeqs(s, c.focused(s.ID), enabledAfterSeq)
	if err != nil || len(seqs) == 0 {
		return
	}
	pending := make([]int64, 0, len(seqs))
	for _, seq := range seqs {
		if c.claimPreparation(s.ID, seq) {
			pending = append(pending, seq)
		}
	}
	if len(pending) == 0 {
		return
	}
	go func(seqs []int64) {
		for _, seq := range seqs {
			// A retained clip was already announced (snapshots list it). Browsers
			// autoplay on a live ready event, so announcing it again after a daemon
			// restart would replay a reply the user has heard.
			if cached, err := c.db.MessageAudio(s.ID, seq); err == nil && cached != nil {
				continue
			}
			emitAudioState(s, "rendering", seq, "", 0)
			if _, err := c.render(c.ctx, s.ID, seq); err != nil {
				slog.Warn("automatic reply audio failed", "session_id", s.ID, "seq", seq, "error", err)
				c.releasePreparation(s.ID, seq)
				emitAudioState(s, "error", seq, err.Error(), 0)
				continue
			}
			durationMs := int64(0)
			if cached, err := c.db.MessageAudio(s.ID, seq); err == nil && cached != nil {
				durationMs = cached.DurationMs
			}
			emitAudioState(s, "ready", seq, "", durationMs)
		}
	}(pending)
}

func turnMessageSeqs(s *session.Session, all bool, enabledAfterSeq int64) ([]int64, error) {
	history, err := s.Log.FullHistory()
	if err != nil {
		return nil, err
	}
	return completedMessageSeqs(history, all, enabledAfterSeq, s.Status() == session.Idle), nil
}

// completedMessageSeqs returns the first sequence number of each finished
// contiguous message_chunk block that was still open when audio was enabled or
// came later. A trailing block is only finished when the session is idle;
// otherwise it is still receiving streamed text. When idle, the turn's last
// message is included even if it predates enabling, so turning audio on speaks
// the reply the user is looking at.
func completedMessageSeqs(history []eventlog.LoggedEvent, all bool, enabledAfterSeq int64, idle bool) []int64 {
	start := 0
	for i := len(history) - 1; i >= 0; i-- {
		if isTurnStartEvent(history[i].Event) {
			start = i + 1
			break
		}
	}
	var seqs []int64
	var last int64 // the turn's final block, whether or not it was selected
	for i := start; i < len(history); {
		if history[i].Event.Kind != "message_chunk" {
			i++
			continue
		}
		// A following event closes this block. If there isn't one, the caller
		// must explicitly know the agent is idle before we speak it.
		end := i + 1
		for end < len(history) && messageBlockContinuation(history[end].Event.Kind) {
			end++
		}
		if end == len(history) && !idle {
			break
		}
		last = messageBlockSeq(history[i])
		if history[end-1].Seq > enabledAfterSeq {
			seqs = append(seqs, last)
		}
		i = end
	}
	if idle && last != 0 && (len(seqs) == 0 || seqs[len(seqs)-1] != last) {
		seqs = append(seqs, last)
	}
	if !all && len(seqs) > 1 {
		return seqs[len(seqs)-1:]
	}
	return seqs
}

// messageBlockSeq returns the sequence of a message's first chunk, which
// identifies its clip. History merges streamed chunks into one event that
// carries the last chunk's sequence and records the first as startSeq.
func messageBlockSeq(le eventlog.LoggedEvent) int64 {
	var payload struct {
		StartSeq int64 `json:"startSeq"`
	}
	if json.Unmarshal(le.Event.Payload, &payload) == nil && payload.StartSeq > 0 {
		return payload.StartSeq
	}
	return le.Seq
}

// messageBlockContinuation identifies events that are transparent inside a
// streamed assistant message: an earlier clip can finish, or the user can
// toggle audio, while the agent is still writing the current reply.
func messageBlockContinuation(kind string) bool {
	return kind == "message_chunk" || kind == "audio_state" || kind == "audio_preference"
}

func emitAudioState(s *session.Session, state string, seq int64, message string, durationMs int64) {
	fields := map[string]any{"kind": "audio_state", "state": state, "seq": seq, "message": message}
	if durationMs > 0 {
		fields["durationMs"] = durationMs
	}
	payload, _ := json.Marshal(fields)
	s.PushEvent(eventlog.Event{Kind: "audio_state", Payload: payload})
}

// reattachBrowsers re-connects to externalized (Steel) browser sessions that
// outlived a daemon restart, so their agents' Browser tabs light up with the
// live page instead of showing "no browser yet". A session the Steel server has
// since reclaimed fails to re-provision and is forgotten (its row removed); a
// row whose agent no longer exists is dropped too.
// bootTimer logs how long each daemon startup phase took so slow boots can be
// attributed from the journal without a profiler.
type bootTimer struct {
	mu          sync.Mutex
	start, last time.Time
}

func newBootTimer() *bootTimer {
	now := time.Now()
	return &bootTimer{start: now, last: now}
}

func (b *bootTimer) phase(name string, attrs ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	args := append([]any{"phase", name, "duration_ms", now.Sub(b.last).Milliseconds(), "elapsed_ms", now.Sub(b.start).Milliseconds()}, attrs...)
	slog.Info("daemon startup phase", args...)
	b.last = now
}

func (b *bootTimer) done() {
	slog.Info("daemon serving", "total_ms", time.Since(b.start).Milliseconds())
}

// adoptBrowsers hands persisted Steel sessions of live agents back to the
// driver. It runs before the daemon serves clients so an early browser request
// reuses the agent's existing Steel session instead of provisioning a new one.
// It returns the adopted sessions for reattachBrowsers to connect.
func adoptBrowsers(db *store.Store, driver browser.Driver, stdout io.Writer) []store.BrowserSession {
	adopter, ok := driver.(*browser.SteelDriver)
	if !ok {
		return nil
	}
	sessions, err := db.ListBrowserSessions()
	if err != nil {
		fmt.Fprintf(stdout, "browser re-attach: list sessions: %v\n", err)
		return nil
	}
	adopted := sessions[:0]
	for _, ps := range sessions {
		if rec, lookupErr := db.Session(ps.SessionID); lookupErr != nil || rec == nil || rec.ClosedAt != nil {
			_ = db.DeleteBrowserSession(ps.SessionID)
			continue
		}
		adopter.Adopt(ps.SessionID, ps.DriverSessionID, ps.ProfileID, ps.CDPURL)
		adopted = append(adopted, ps)
	}
	return adopted
}

// reattachBrowsers connects adopted Steel sessions once agent restore is done,
// dropping those whose agent failed to come back.
func reattachBrowsers(ctx context.Context, db *store.Store, broker *browser.Broker, agents *registry.Registry, adopted []store.BrowserSession, stdout io.Writer) {
	if broker == nil {
		return
	}
	for _, ps := range adopted {
		if agents.Get(ps.SessionID) == nil {
			_ = db.DeleteBrowserSession(ps.SessionID)
			continue
		}
		attachStarted := time.Now()
		attachCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := broker.EnsureProvisioned(attachCtx, ps.SessionID)
		cancel()
		slog.Info("browser re-attach attempted", "session_id", ps.SessionID, "duration_ms", time.Since(attachStarted).Milliseconds(), "ok", err == nil)
		if err != nil {
			// EnsureProvisioned already tore the dead session down (which forgets
			// the persisted row); just note it.
			fmt.Fprintf(stdout, "browser re-attach failed for %s: %v\n", ps.SessionID, err)
		}
	}
}

func pushAgentEvent(agents *registry.Registry, id string, value any) {
	if agents == nil {
		return
	}
	s := agents.Get(id)
	if s == nil {
		return
	}
	payload, err := json.Marshal(value)
	kind := ""
	if object, ok := value.(map[string]any); ok {
		kind, _ = object["kind"].(string)
	}
	if err == nil {
		s.PushEvent(eventlog.Event{Kind: kind, Payload: payload})
	}
}

// federationPolicy converts config.yml's settings.federation.access rules.
func federationPolicy(rules []config.FederationAccessRule) (federation.Policy, error) {
	policy := make(federation.Policy, 0, len(rules))
	for i, rule := range rules {
		level, err := federation.ParseLevel(rule.Level)
		if err != nil {
			return nil, fmt.Errorf("settings.federation.access rule %d: %w", i+1, err)
		}
		policy = append(policy, federation.AccessRule{From: strings.TrimSpace(rule.From), Level: level})
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("settings.federation.access: %w", err)
	}
	return policy, nil
}

// minInotifyInstances is the per-user inotify instance count below which a
// handful of agents (each ACP bridge opens several watchers) exhausts the
// limit and their settings watchers fail with EMFILE.
const minInotifyInstances = 512

func warnLowInotifyLimit(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return // Not Linux, or /proc unavailable.
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || limit >= minInotifyInstances {
		return
	}
	slog.Warn("inotify instance limit is low; agents may fail to watch files with EMFILE",
		"max_user_instances", limit, "recommended", minInotifyInstances,
		"fix", "echo 'fs.inotify.max_user_instances = 1024' | sudo tee /etc/sysctl.d/60-tandem-inotify.conf && sudo sysctl --system")
}

// autoTitler builds the configured session-title backend, or nil when auto
// titles are off or misconfigured (a bad backend must not stop the daemon).
func autoTitler(cfg config.Config, log io.Writer, calls *modelcall.Recorder) *autotitle.Service {
	if !cfg.AutoTitle.Enabled {
		return nil
	}
	switch cfg.AutoTitle.Backend {
	case config.AutoTitleLocal:
		local := autotitle.NewLocal(cfg, log)
		local.Calls = calls
		return &autotitle.Service{Backend: local}
	case config.AutoTitleLanguageModel:
		model, err := languagemodel.New(cfg.LanguageModel)
		if err != nil {
			slog.Warn("auto title disabled: language model unavailable", "error", err)
			return nil
		}
		model.Calls = calls
		return &autotitle.Service{Backend: model}
	default:
		slog.Warn("auto title disabled: unknown backend", "backend", cfg.AutoTitle.Backend)
		return nil
	}
}

// codexApprovalWait stays under Codex's default 60s MCP tool timeout
// (tool_timeout_sec), past which Codex abandons the call itself.
const codexApprovalWait = 50 * time.Second

// scriptApprovalWait picks how long a scripts_preapprove call blocks: below the
// harness's own MCP tool-call timeout, so the agent reads "pending" rather
// than a timeout error.
func scriptApprovalWait(get func(string) *session.Session) func(string) time.Duration {
	return func(sessionID string) time.Duration {
		if s := get(sessionID); s != nil && strings.EqualFold(strings.TrimSpace(s.Spec.Agent), "codex") {
			return codexApprovalWait
		}
		return automation.DefaultAnswerWait
	}
}
