package peerinference

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	gatewayStartupTimeout = 60 * time.Second
	gatewayReloadTimeout  = 15 * time.Second // omp polls its clients file every 10 s.
	gatewayStopTimeout    = 5 * time.Second
)

type GatewayOptions struct {
	Directory  string
	Command    string
	WrapBroker func(upstream *url.URL) (local *url.URL, close func(), err error)
}

type GatewayClient struct {
	Token  string
	Models []string
}

// GatewayClients is an immutable snapshot of the desired clients.
type GatewayClients map[string]GatewayClient

// Gateway owns a loopback omp gateway and, when omp has no broker configured,
// a loopback broker serving the local omp credential store.
type Gateway struct {
	opts   GatewayOptions
	life   context.Context
	cancel context.CancelFunc
	gate   chan struct{}

	// All mutable process and file state is serialized by gate.
	dir          string
	clients      []byte
	configured   *GatewayClients
	probeToken   string
	gateway      *gatewayProcess
	broker       *gatewayProcess
	brokerEnv    []string
	closeWrapper func()
}

func NewGateway(opts GatewayOptions) *Gateway {
	if opts.Command == "" {
		opts.Command = "omp"
	}
	life, cancel := context.WithCancel(context.Background())
	return &Gateway{opts: opts, life: life, cancel: cancel, gate: make(chan struct{}, 1)}
}

// Configure reads the desired client snapshot after entering the gate, so a
// queued caller cannot replace the configuration with an older snapshot.
// The request's context bounds readiness, not child lifetime.
func (g *Gateway) Configure(ctx context.Context, current func() *GatewayClients) (*url.URL, error) {
	select {
	case g.gate <- struct{}{}:
		defer func() { <-g.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-g.life.Done():
		return nil, errors.New("omp gateway is closed")
	}
	if g.life.Err() != nil {
		return nil, errors.New("omp gateway is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayStartupTimeout)
	defer cancel()
	stop := context.AfterFunc(g.life, cancel)
	defer stop()

	if g.broker != nil && !g.broker.running() {
		// The replacement broker will bind a new port. Its former gateway
		// and optional reverse proxy must not outlive it.
		g.stop()
	}
	if g.gateway != nil && !g.gateway.running() {
		g.gateway = nil
	}
	clients := current()
	if g.gateway == nil || clients != g.configured {
		entries, err := makeGatewayClientEntries(*clients)
		if err != nil {
			return nil, err
		}
		config, err := json.Marshal(entries)
		if err != nil {
			return nil, err
		}
		if g.gateway == nil {
			if err := g.start(ctx, config); err != nil {
				g.stop()
				return nil, err
			}
		} else if !bytes.Equal(config, g.clients) {
			// An unshared, model-less token proves omp applied this entire
			// replacement, including removals or changes to existing tokens.
			// No restart is needed and in-flight requests can finish.
			probe := rand.Text()
			name := "tandem-reload-check"
			for {
				if _, exists := entries[name]; !exists {
					break
				}
				name += "_"
			}
			entries[name] = gatewayClientEntry{TokenSHA256: gatewayTokenHash(probe), Models: []string{}}
			text, err := json.Marshal(entries)
			if err != nil {
				return nil, err
			}
			if err := writeGatewayClients(g.dir, text); err != nil {
				return nil, err
			}
			g.clients, g.probeToken = config, probe
		}
		g.configured = clients
	}
	if g.probeToken != "" {
		if err := g.gateway.awaitReload(ctx, g.probeToken); err != nil {
			return nil, err
		}
		g.probeToken = ""
	}
	endpoint := *g.gateway.url
	return &endpoint, nil
}

// ValidateModels checks exact chat model selections against the live catalog
// without installing a temporary client or calling any provider.
func (g *Gateway) ValidateModels(ctx context.Context, current func() *GatewayClients, models []string) error {
	if len(models) == 0 {
		return errors.New("select at least one minion model")
	}
	for _, model := range models {
		provider, id, ok := strings.Cut(model, "/")
		if !ok || provider == "" || id == "" || strings.TrimSpace(provider) != provider ||
			strings.TrimSpace(id) != id || strings.Contains(model, "*") {
			return fmt.Errorf("minion model %q must be an exact provider/model ID", model)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayStartupTimeout)
	defer cancel()
	target, err := g.Configure(ctx, current)
	if err != nil {
		return err
	}
	out, err := g.commandJSON(ctx, "auth-gateway", "token")
	var result struct {
		Token string `json:"token"`
	}
	if err != nil || json.Unmarshal(out, &result) != nil || !validGatewayToken(result.Token) {
		return errors.New("could not read the local omp gateway bearer token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.ResolveReference(&url.URL{Path: modelsPath}).String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+result.Token)
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("omp gateway catalog returned HTTP %d", res.StatusCode)
	}
	type catalogModel struct {
		Provider string `json:"provider"`
		ID       string `json:"id"`
		Kind     string `json:"kind"`
	}
	var catalog struct {
		Models []catalogModel `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&catalog); err != nil {
		return fmt.Errorf("read omp gateway catalog: %w", err)
	}
	for _, model := range models {
		provider, id, _ := strings.Cut(model, "/")
		if !slices.ContainsFunc(catalog.Models, func(m catalogModel) bool {
			return m.Provider == provider && m.ID == id && (m.Kind == "" || m.Kind == "chat")
		}) {
			return fmt.Errorf("minion model %q is not in the omp gateway chat catalog", model)
		}
	}
	return nil
}

// Close prevents future starts and stops the gateway before its broker path.
func (g *Gateway) Close() {
	g.cancel()
	g.gate <- struct{}{}
	defer func() { <-g.gate }()
	g.stop()
}

func (g *Gateway) stop() {
	if g.gateway != nil {
		g.gateway.stop()
		g.gateway = nil
	}
	if g.closeWrapper != nil {
		g.closeWrapper()
		g.closeWrapper = nil
	}
	if g.broker != nil {
		g.broker.stop()
		g.broker = nil
	}
	if g.dir != "" {
		if err := os.RemoveAll(g.dir); err != nil {
			slog.Warn("Could not remove omp peer inference runtime directory")
		}
		g.dir = ""
	}
	g.clients, g.configured, g.probeToken, g.brokerEnv = nil, nil, "", nil
}

func (g *Gateway) start(ctx context.Context, config []byte) error {
	if g.dir == "" {
		if g.opts.Directory != "" {
			if err := os.MkdirAll(g.opts.Directory, 0o700); err != nil {
				return fmt.Errorf("create omp runtime parent: %w", err)
			}
		}
		dir, err := os.MkdirTemp(g.opts.Directory, "peer-inference-")
		if err != nil {
			return fmt.Errorf("create omp runtime directory: %w", err)
		}
		g.dir = dir
		if err := g.prepareBroker(ctx); err != nil {
			return err
		}
	}
	if err := writeGatewayClients(g.dir, config); err != nil {
		return err
	}
	p, err := startGatewayProcess(ctx, g.opts.Command, "auth-gateway", g.brokerEnv, "--clients="+gatewayClientsPath(g.dir))
	if err != nil {
		return err
	}
	g.gateway, g.clients, g.probeToken = p, config, ""
	return nil
}

func (g *Gateway) prepareBroker(ctx context.Context) error {
	// Let omp resolve its own profile, dotenv, YAML and !command references.
	// A failed health check still reports the configured URL; it is not a
	// reason to substitute the credentials from this machine's local store.
	out, err := g.commandJSON(ctx, "auth-broker", "status")
	if ctx.Err() != nil {
		return fmt.Errorf("resolve omp broker configuration: %w", ctx.Err())
	}
	var status struct {
		URL    string `json:"url"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(out, &status) != nil || (status.URL == "" && (err != nil || status.Reason != "not_configured")) {
		return errors.New("could not resolve omp broker configuration (check omp auth-broker status)")
	}
	var upstream *url.URL
	g.brokerEnv = []string{"OMP_AUTH_BROKER_SNAPSHOT_CACHE=" + filepath.Join(g.dir, "snapshot.cache")}
	if status.URL == "" {
		// omp has no option for placing its master bearer files outside its
		// config root. Keep them under the normal private omp home/profile
		// so credential/keyring paths and settings do not change.
		out, err := g.commandJSON(ctx, "auth-broker", "token")
		if ctx.Err() != nil {
			return fmt.Errorf("read the local omp broker bearer token: %w", ctx.Err())
		}
		var brokerToken struct {
			Token string `json:"token"`
		}
		if err != nil || json.Unmarshal(out, &brokerToken) != nil || !validGatewayToken(brokerToken.Token) {
			return errors.New("could not read the local omp broker bearer token")
		}
		g.broker, err = startGatewayProcess(ctx, g.opts.Command, "auth-broker", []string{"OMP_LOG_LEVEL=info"})
		if err != nil {
			return err
		}
		upstream = g.broker.url
		g.brokerEnv = append(g.brokerEnv, "OMP_AUTH_BROKER_TOKEN="+brokerToken.Token)
	} else {
		upstream = parseGatewayURL(status.URL)
		if upstream == nil {
			return errors.New("omp configured an invalid broker URL")
		}
	}
	if g.opts.WrapBroker != nil {
		copy := *upstream
		local, closeWrapper, err := g.opts.WrapBroker(&copy)
		g.closeWrapper = closeWrapper
		if err != nil || !isLoopbackGatewayURL(local) {
			return errors.New("could not start a loopback omp broker usage proxy")
		}
		upstream = local
	}
	if g.broker != nil || g.opts.WrapBroker != nil {
		// Override only the URL for a configured broker; omp must still
		// resolve its bearer from the user's original environment/settings.
		g.brokerEnv = append(g.brokerEnv, "OMP_AUTH_BROKER_URL="+upstream.String())
	}
	return nil
}

func (g *Gateway) commandJSON(ctx context.Context, service, action string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, g.opts.Command, service, action, "--json")
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

type gatewayClientEntry struct {
	TokenSHA256 string   `json:"tokenSha256"`
	Models      []string `json:"models"`
}

func gatewayTokenHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func validGatewayToken(token string) bool {
	return token != "" && strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) < 0
}

func makeGatewayClientEntries(clients map[string]GatewayClient) (map[string]gatewayClientEntry, error) {
	entries := make(map[string]gatewayClientEntry, len(clients))
	seen := make(map[string]bool, len(clients))
	for link, client := range clients {
		if link == "" || !utf8.ValidString(link) || strings.IndexFunc(link, func(r rune) bool { return r < ' ' || r == 127 }) >= 0 || !validGatewayToken(client.Token) {
			return nil, errors.New("invalid omp gateway client lease")
		}
		if seen[client.Token] {
			return nil, errors.New("duplicate omp gateway client bearer token")
		}
		seen[client.Token] = true
		models := append(make([]string, 0, len(client.Models)), client.Models...)
		for _, model := range models {
			provider, id, ok := strings.Cut(model, "/")
			if !ok || provider == "" || id == "" || strings.TrimSpace(provider) != provider || strings.TrimSpace(id) != id || (strings.Contains(id, "*") && id != "*") {
				return nil, errors.New("omp gateway model grants must use provider/model or provider/*")
			}
		}
		slices.Sort(models)
		entries[link] = gatewayClientEntry{TokenSHA256: gatewayTokenHash(client.Token), Models: slices.Compact(models)}
	}
	return entries, nil
}

func gatewayClientsPath(dir string) string { return filepath.Join(dir, "clients.json") }

func writeGatewayClients(dir string, data []byte) error {
	f, err := os.CreateTemp(dir, "clients-*.json") // 0600, even with a permissive umask.
	if err != nil {
		return fmt.Errorf("create omp clients file: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), gatewayClientsPath(dir))
	}
	if err != nil {
		return fmt.Errorf("replace omp clients file: %w", err)
	}
	return nil
}

func parseGatewayURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil
	}
	return u
}

func isLoopbackGatewayURL(u *url.URL) bool {
	if u == nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return net.ParseIP(u.Hostname()).IsLoopback() && err == nil && port != 0
}

type gatewayProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	url  *url.URL
}

func startGatewayProcess(ctx context.Context, command, kind string, env []string, extra ...string) (*gatewayProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start omp %s: %w", kind, err)
	}
	args := append([]string{kind, "serve", "--bind=127.0.0.1:0"}, extra...)
	cmd := exec.Command(command, args...)
	cmd.Env = append(cmd.Environ(), env...)
	ready := make(chan *url.URL, 1)
	cmd.Stdout = &gatewayReadyOutput{kind: kind, ready: ready}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start omp %s: %w", kind, err)
	}
	p := &gatewayProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
		slog.Debug("omp peer inference child exited", "component", kind, "exit_code", cmd.ProcessState.ExitCode())
	}()
	select {
	case p.url = <-ready:
		if p.url != nil && p.running() {
			slog.Debug("omp peer inference child ready", "component", kind)
			return p, nil
		}
	case <-p.done:
	case <-ctx.Done():
		p.stop()
		return nil, fmt.Errorf("wait for omp %s readiness: %w", kind, ctx.Err())
	}
	p.stop()
	return nil, fmt.Errorf("omp %s did not report a valid loopback listener", kind)
}

func (p *gatewayProcess) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *gatewayProcess) stop() {
	if !p.running() {
		return
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err == nil {
		timer := time.NewTimer(gatewayStopTimeout)
		defer timer.Stop()
		select {
		case <-p.done:
			return
		case <-timer.C:
		}
	}
	_ = p.cmd.Process.Kill()
	<-p.done
}

func (p *gatewayProcess) awaitReload(ctx context.Context, token string) error {
	ctx, cancel := context.WithTimeout(ctx, gatewayReloadTimeout)
	defer cancel()
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	endpoint := p.url.ResolveReference(&url.URL{Path: "/v1/models"}).String()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return errors.New("invalid omp gateway reload probe endpoint")
		}
		request.Header.Set("Authorization", "Bearer "+token)
		if response, err := client.Do(request); err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-p.done:
			return errors.New("omp gateway exited while reloading client grants")
		case <-ctx.Done():
			return fmt.Errorf("wait for omp gateway client reload: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// Only the readiness message escapes the stdout drain, never child logs.
// A cap keeps even an unusually large unrelated log line out of memory.
type gatewayReadyOutput struct {
	kind     string
	ready    chan<- *url.URL
	line     []byte
	tooLarge bool
}

func (w *gatewayReadyOutput) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && w.ready != nil {
		part, rest, end := bytes.Cut(p, []byte{'\n'})
		if len(part)+len(w.line) > 16*1024 {
			w.tooLarge = true
		}
		if !w.tooLarge {
			w.line = append(w.line, part...)
		}
		if end {
			if !w.tooLarge {
				w.parseLine()
			}
			w.line = w.line[:0]
			w.tooLarge = false
		}
		p = rest
	}
	return n, nil
}

func (w *gatewayReadyOutput) parseLine() {
	var raw string
	if w.kind == "auth-gateway" {
		var found bool
		raw, found = strings.CutPrefix(string(w.line), "auth-gateway listening on ")
		if !found {
			return
		}
	} else {
		var event struct {
			Message string `json:"message"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(w.line, &event) != nil || event.Message != "auth-broker listening" {
			return
		}
		raw = event.URL
	}
	u := parseGatewayURL(strings.TrimSpace(raw))
	if !isLoopbackGatewayURL(u) || (u.Path != "" && u.Path != "/") {
		u = nil
	}
	w.ready <- u
	w.ready = nil
}
