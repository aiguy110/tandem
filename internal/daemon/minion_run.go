package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/wsserver"
)

const minionAgent = "minion"

// MinionOptions describes an installation which has the local operator's consent
// to run tools without asking. An empty Phrase reconnects a saved installation.
type MinionOptions struct {
	Home, CWD, Omp, Phrase, ExpectedHomeKey string
	Ready                                   func()
	// PreserveOnCancel is for supervisor shutdown, not an explicit stop.
	PreserveOnCancel func() bool
}

// RunMinion joins a home over Iroh and runs its one local session until the
// connection is ended, expires, or ctx is canceled. The caller owns removal
// of the installation directory, which may also contain the executable.
func RunMinion(ctx context.Context, opts MinionOptions, stdout io.Writer) error {
	if opts.Home == "" || opts.CWD == "" || opts.Omp == "" {
		return errors.New("a minion requires a private home, working directory and prebuilt omp")
	}
	cwd, err := filepath.Abs(opts.CWD)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return fmt.Errorf("minion working directory does not exist: %s", cwd)
	}
	omp, err := filepath.Abs(opts.Omp)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(omp); err != nil {
		return fmt.Errorf("minion omp: %w", err)
	}

	d, err := newMinionServer(opts.Home, omp, stdout)
	if err != nil {
		return err
	}
	// Keep Iroh up long enough to report an explicit stop after the caller
	// cancels, but stop all services before the supervisor removes the files.
	serviceCtx, stopServices := context.WithCancel(context.WithoutCancel(ctx))
	defer func() { stopServices(); d.stop() }()
	if err := d.openMinionServices(serviceCtx); err != nil {
		return err
	}
	connection, err := d.inviteService.MinionJoin(ctx, opts.Phrase, opts.ExpectedHomeKey, minionAgent, minionUser(), d.stdout)
	if ctx.Err() != nil && err != nil {
		return nil
	}
	if errors.Is(err, store.ErrInviteEnded) && opts.Phrase == "" {
		return nil
	}
	if err != nil {
		return err
	}
	active := true
	defer func() {
		// End the agent before a possibly slow notification to the home.
		// Iroh itself stays up for that notice.
		disposeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = d.agents.DisposeAll(disposeCtx)
		cancel()
		if !active || !time.Now().Before(connection.Deadline) ||
			(ctx.Err() != nil && opts.PreserveOnCancel != nil && opts.PreserveOnCancel()) {
			return
		}
		leaveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.inviteService.MinionLeave(leaveCtx, connection.ID); err != nil {
			fmt.Fprintf(d.stdout, "minion: could not notify home of stop: %v\n", err)
		}
	}()
	liveCtx, stopLive := context.WithDeadline(ctx, connection.Deadline)
	defer stopLive()
	if liveCtx.Err() != nil {
		return nil
	}
	if err := writeMinionOMPConfig(d.minionHomeDir(), d.minionAgentDir(), d.origin, connection.ID, connection.Models); err != nil {
		return fmt.Errorf("configure minion omp: %w", err)
	}
	if err := d.openMinionClients(serviceCtx); err != nil {
		return err
	}
	if err := d.startMinionSession(liveCtx, cwd); err != nil {
		if liveCtx.Err() != nil {
			return nil
		}
		return err
	}
	if liveCtx.Err() != nil {
		return nil
	}
	peersDone := make(chan struct{})
	go func() {
		defer close(peersDone)
		d.federationService.RunPeerLinks(liveCtx)
	}()
	defer func() { stopLive(); <-peersDone }()
	if opts.Ready != nil {
		opts.Ready()
	}

	watch := make(chan error, 1)
	go func() { watch <- d.inviteService.MinionWatch(liveCtx, connection.ID) }()
	select {
	case err := <-watch:
		if err == nil || errors.Is(err, store.ErrInviteEnded) {
			active = false
			return nil
		}
		if liveCtx.Err() != nil {
			return nil
		}
		return err
	case err := <-d.serveErr:
		stopLive()
		<-watch
		return err
	}
}

// StopMinion revokes the saved association of a stopped installation, without
// starting its session. The caller must exclude a concurrent RunMinion.
func StopMinion(ctx context.Context, home string) error {
	if home == "" {
		return errors.New("a minion requires a private home")
	}
	if _, err := os.Stat(filepath.Join(home, "tandem.db")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := newMinionServer(home, "", io.Discard)
	if err != nil {
		return err
	}
	defer d.stop()
	if err := d.openStore(ctx); err != nil {
		return err
	}
	minions, err := d.db.Minions()
	if err != nil {
		return err
	}
	for _, minion := range minions {
		if minion.Role == store.PeerLinkImporter && minion.State == store.PeerLinkActive &&
			time.Now().UnixMilli() < minion.Deadline {
			if err := d.startMinionServices(ctx); err != nil {
				return err
			}
			return d.inviteService.MinionLeave(ctx, minion.ID)
		}
	}
	return nil
}

func newMinionServer(home, omp string, stdout io.Writer) (*server, error) {
	home, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(home)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("minion home must be a private directory (mode 0700)")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	return &server{
		runOpts: RunOptions{minion: true}, stdout: stdout, token: rand.Text(),
		cfg: config.Config{
			Home: home, Host: "127.0.0.1", Relays: config.RelayConfig{Public: true},
			DBPath: filepath.Join(home, "tandem.db"), AssetsDir: filepath.Join(home, "assets"),
			UploadsDir: filepath.Join(home, "uploads"), WorktreesDir: filepath.Join(home, "worktrees"),
			Agents: map[string]config.Agent{"omp": {Name: "omp", ACP: &config.Launch{Cmd: omp, Args: []string{
				"--mode", "acp", "--approval-mode", "yolo", "--untrusted-project", "--no-extensions",
				"--no-skills", "--no-rules", "--no-context-files", "--no-lsp", "--no-judge", "--no-spotlight",
			}}}},
		},
	}, nil
}

func (d *server) openMinionServices(ctx context.Context) error {
	if err := d.openStore(ctx); err != nil {
		return err
	}
	return d.startMinionServices(ctx)
}

func (d *server) startMinionServices(ctx context.Context) error {
	d.notificationCenter = notifications.NewObserved(nil)
	for _, step := range []func(context.Context) error{
		d.openAssets, d.listen, d.openInferenceKeys, d.openFederation,
	} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	if err := d.openMinionSessionServices(); err != nil {
		return err
	}
	for _, step := range []func(context.Context) error{
		d.openInvites, d.connectMessaging, d.startMessaging,
	} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	inviteCtx, stopInvites := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.inviteService.Run(inviteCtx)
	}()
	d.onStop(func() { stopInvites(); <-done })
	return nil
}

func (d *server) openMinionSessionServices() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	msgToken := rand.Text()
	factory := registry.DefaultFactory{
		Assets: d.assetStore, Config: d.cfg, StandaloneACPDir: d.minionHomeDir(),
		SessionEnv: func(id string) map[string]string {
			env := minionOMPEnvironment(d.minionHomeDir(), d.minionAgentDir())
			env["TANDEM_INFERENCE_KEY"] = d.inferenceKeys.SessionKey(id)
			return env
		},
		MCPServers: func(id, cwd string) ([]browser.MCPServer, error) {
			return []browser.MCPServer{{Name: "tandem-messages", Command: exe, Args: []string{"mcp-messages"}, Env: []browser.MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: d.origin}, {Name: "TANDEM_TOKEN", Value: msgToken},
				{Name: "TANDEM_AGENT_ID", Value: id}, {Name: "TANDEM_WORKSPACE_CWD", Value: cwd},
			}}}, nil
		},
	}
	d.agents, err = registry.New(registry.Options{Store: d.db, Config: d.cfg, Assets: d.assetStore, Factory: factory})
	if err != nil {
		return err
	}
	d.promptFiles = promptfiles.New(promptfiles.Options{PutAsset: d.assetStore.Put, SaveUpload: d.agents.Save, HasUploadDirectory: d.agents.HasConfiguredDirectory})
	d.messagingService, err = messaging.New(messaging.Options{
		FilesDir: filepath.Join(d.cfg.Home, "message-files"), Files: d.promptFiles,
		Store: d.db, Sessions: d.agents, Federation: d.federationService, LocalName: d.federationName,
		Token: msgToken, Notifications: d.notificationCenter,
		OnSummaryChange: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		},
	})
	if err != nil {
		return err
	}
	d.routes.prefix(messaging.Path, d.messagingService.ServeHTTP)
	return nil
}

func (d *server) openMinionClients(ctx context.Context) error {
	d.routes.rest = http.NotFoundHandler()
	d.handler = wsserver.New(wsserver.Options{
		AllowCommand: minionCommandAllowed, Token: d.token, Registry: d.agents, PromptRequests: d.db,
		Fallback: &d.routes, Messaging: d.messagingService, Notifications: d.notificationCenter,
		Asset: d.assetStore.Get, PutAsset: d.assetStore.Put,
		SaveUpload: d.agents.Save, HasUploadDirectory: d.agents.HasConfiguredDirectory,
		OnUserPrompt: d.messagingService.UserPrompted,
	})
	d.wsHandler.Store(d.handler)
	d.onStop(d.handler.Close)
	if err := d.serve(ctx); err != nil {
		return err
	}
	d.onStop(func() { _ = d.httpServer.Close() })
	return nil
}

// Paired hosts already need permission for each command. Apply a second,
// positive allowlist at the minion's local protocol boundary: no session
// creation, tree access, harness changes, host administration, or local UI.
func minionCommandAllowed(command string) bool {
	switch command {
	case "ping", "list_agents", "list_system_notifications", "subscribe", "unsubscribe",
		"prompt", "steer", "aside", "interrupt", "interrupt_and_clear_queue", "remove_queued_prompt", "clear_prompt_queue",
		"permission_response", "elicitation_response", "set_config_option", "set_mode", "mark_session_read",
		"get_asset", "put_asset", "save_upload", "has_upload_directory",
		"get_messaging_state", "list_agent_links":
		return true
	default:
		return false
	}
}

func (d *server) startMinionSession(ctx context.Context, cwd string) error {
	rows, err := d.db.AllSessions()
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		_, err := d.agents.Spawn(ctx, agentadapter.Spec{Agent: "omp", Name: minionAgent,
			Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
		return err
	}
	if len(rows) != 1 || rows[0].ID != minionAgent || rows[0].CWD != cwd || rows[0].ClosedAt != nil {
		return errors.New("private minion state does not match this session and working directory")
	}
	if err := d.agents.RestoreAll(ctx); err != nil {
		return err
	}
	s := d.agents.Get(minionAgent)
	if s == nil {
		return errors.New("could not restore the minion session")
	}
	return s.Wake(ctx)
}

func (d *server) minionHomeDir() string  { return filepath.Join(d.cfg.Home, "omp-home") }
func (d *server) minionAgentDir() string { return filepath.Join(d.cfg.Home, "omp-agent") }

func minionOMPEnvironment(home, agentDir string) map[string]string {
	env := map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "config"), "XDG_DATA_HOME": filepath.Join(home, "data"),
		"XDG_STATE_HOME": filepath.Join(home, "state"), "XDG_CACHE_HOME": filepath.Join(home, "cache"),
		"PI_CODING_AGENT_DIR": agentDir, "OMP_UNTRUSTED_PROJECT": "1", "OMP_AUTH_ENCRYPT": "false",
	}
	for _, name := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}

func writeMinionOMPConfig(homeDir, agentDir, origin, grant string, models []string) error {
	if grant == "" || len(models) == 0 {
		return errors.New("the home granted no models")
	}
	baseURL := origin + peerInferencePrefix + url.PathEscape(grant)
	type provider struct {
		Transport string `json:"transport"`
		BaseURL   string `json:"baseUrl"`
		APIKey    string `json:"apiKey"`
	}
	providers := make(map[string]provider)
	for _, model := range models {
		id, name, ok := strings.Cut(model, "/")
		if !ok || id == "" || name == "" {
			return fmt.Errorf("expected a provider-qualified model, got %q", model)
		}
		// pi-native keeps gateway models under their original provider IDs.
		providers[id] = provider{Transport: "pi-native", BaseURL: baseURL, APIKey: "TANDEM_INFERENCE_KEY"}
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return err
	}
	// JSON is a YAML subset; this also quotes every model and provider ID.
	for name, config := range map[string]any{
		"models.yml": map[string]any{"providers": providers},
		"config.yml": map[string]any{"enabledModels": models},
	} {
		raw, err := json.Marshal(config)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(agentDir, name), raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func minionUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return strconv.Itoa(os.Getuid())
}
