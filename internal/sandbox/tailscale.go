package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
)

// readyWait is how long a connection waits for a client that is starting.
const readyWait = 8 * time.Second

// node is a sandbox's own Tailscale client: a userspace process on the host
// with its own identity and state, apart from any the host itself runs. The
// container never sees it; only granted target connections pass through.
type node struct {
	sandbox string
	dir     string
	def     config.SandboxTailscale
	ctx     context.Context
	signIn  func(sandbox, url string)

	once sync.Once
	done chan struct{}

	mu      sync.Mutex
	running bool
	problem string
}

func (m *Manager) nodeLocked(name string, def config.SandboxTailscale) *node {
	n := m.nodes[name]
	if n == nil {
		n = &node{sandbox: name, dir: filepath.Join(m.root(name), "tailscale"), def: def, ctx: m.ctx, signIn: m.opts.SignIn,
			done: make(chan struct{}), problem: "its Tailscale client is starting"}
		m.nodes[name] = n
	}
	return n
}

func (m *Manager) dialTarget(ctx context.Context, sandbox, address string) (net.Conn, error) {
	m.mu.Lock()
	n := m.nodes[sandbox]
	m.mu.Unlock()
	if n == nil {
		return nil, errors.New("this sandbox has no Tailscale client")
	}
	return n.dial(ctx, address)
}

func (n *node) start() { n.once.Do(func() { go n.supervise() }) }

// wait returns once the client stopped, after the manager's context ended.
func (n *node) wait() {
	n.once.Do(func() { close(n.done) })
	select {
	case <-n.done:
	case <-time.After(5 * time.Second):
		slog.Warn("sandbox tailscale client did not stop in time", "sandbox", n.sandbox)
	}
}

func (n *node) set(running bool, problem string) {
	n.mu.Lock()
	changed := n.running != running || n.problem != problem
	n.running, n.problem = running, problem
	n.mu.Unlock()
	if changed {
		slog.Info("sandbox tailscale state", "sandbox", n.sandbox, "running", running, "problem", problem)
	}
}

// supervise keeps the client running until the manager stops.
func (n *node) supervise() {
	defer close(n.done)
	delay := time.Second
	for n.ctx.Err() == nil {
		started := time.Now()
		err := n.run()
		if n.ctx.Err() != nil {
			return
		}
		n.set(false, "its Tailscale client failed: "+err.Error())
		slog.Error("sandbox tailscale client stopped", "sandbox", n.sandbox, "error", err, "retry_in", delay)
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		select {
		case <-n.ctx.Done():
		case <-time.After(delay):
		}
		delay = min(2*delay, 5*time.Minute)
	}
}

func findTool(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	// Service environments often lack the sbin directories.
	for _, dir := range []string{"/usr/sbin", "/usr/local/sbin", "/sbin"} {
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s is not installed on this host", name)
}

func (n *node) socket() string { return filepath.Join(n.dir, "tailscaled.sock") }

func (n *node) run() error {
	daemon, err := findTool("tailscaled")
	if err != nil {
		return err
	}
	cli, err := findTool("tailscale")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(n.dir, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(n.dir, "tailscaled.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, daemon, "--tun=userspace-networking", "--port=0", "--no-logs-no-support",
		"--statedir="+n.dir, "--socket="+n.socket())
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	slog.Info("sandbox tailscale client started", "sandbox", n.sandbox, "pid", cmd.Process.Pid)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	var login sync.WaitGroup
	login.Add(1)
	go func() { defer login.Done(); n.watch(ctx, cli) }()
	err = <-exited
	cancel()
	login.Wait()
	if err == nil {
		err = errors.New("it exited")
	}
	return err
}

// watch signs the client in when needed and tracks whether it is connected.
func (n *node) watch(ctx context.Context, cli string) {
	var up chan error
	asked := ""
	withdraw := func() {
		if asked != "" && n.signIn != nil {
			n.signIn(n.sandbox, "")
		}
		asked = ""
	}
	defer withdraw()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var retry time.Time
	upProblem := ""
	for {
		status, err := n.status(ctx)
		switch {
		case err != nil:
		case status.BackendState == "Running":
			withdraw()
			upProblem = ""
			n.set(true, "")
		case status.AuthURL != "":
			n.set(false, "its Tailscale client is waiting for the user to sign it in")
			if status.AuthURL != asked && n.signIn != nil {
				asked = status.AuthURL
				n.signIn(n.sandbox, asked)
			}
		case status.BackendState == "NeedsMachineAuth":
			n.set(false, "its Tailscale client is waiting for approval by the tailnet's admin")
		default:
			problem := "its Tailscale client is connecting"
			if upProblem != "" {
				problem = "its Tailscale client could not sign in: " + upProblem
			}
			n.set(false, problem)
		}
		// `up` also applies changed settings to a client already signed in.
		if err == nil && up == nil && time.Now().After(retry) && (retry.IsZero() || status.BackendState != "Running") {
			up = make(chan error, 1)
			go func(result chan<- error) { result <- n.up(ctx, cli) }(up)
			retry = time.Now().Add(time.Minute)
		}
		select {
		case <-ctx.Done():
			return
		case err := <-up:
			up = nil
			if err != nil && ctx.Err() == nil {
				upProblem = err.Error()
				slog.Warn("sandbox tailscale sign-in failed", "sandbox", n.sandbox, "error", err)
			}
		case <-tick.C:
		}
	}
}

func (n *node) up(ctx context.Context, cli string) error {
	hostname := n.def.Hostname
	if hostname == "" {
		hostname = "tandem-" + n.sandbox
	}
	args := []string{"--socket=" + n.socket(), "up", "--reset", "--hostname=" + hostname,
		// Nothing may connect in, and the sandbox takes no routes or DNS.
		"--shields-up", "--accept-routes=false", "--accept-dns=false"}
	if n.def.LoginServer != "" {
		args = append(args, "--login-server="+n.def.LoginServer)
	}
	if len(n.def.Tags) > 0 {
		args = append(args, "--advertise-tags="+strings.Join(n.def.Tags, ","))
	}
	if file := n.def.AuthKeyFile; file != "" {
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
			slog.Info("sandbox tailscale auth key file is missing; asking the user to sign in", "sandbox", n.sandbox, "file", file)
		} else if _, err := config.ReadSecretFile(file); err != nil {
			return err
		} else {
			args = append(args, "--auth-key=file:"+file)
		}
	}
	out, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%s (%w)", lines[len(lines)-1], err)
	}
	return nil
}

type nodeStatus struct {
	BackendState string
	AuthURL      string
}

func (n *node) status(ctx context.Context) (nodeStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", n.socket())
	}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status?peers=false", nil)
	if err != nil {
		return nodeStatus{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nodeStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nodeStatus{}, errors.New(resp.Status)
	}
	var status nodeStatus
	err = json.NewDecoder(resp.Body).Decode(&status)
	return status, err
}

// dial opens address through the client's local API, as `tailscale nc` does.
func (n *node) dial(ctx context.Context, address string) (net.Conn, error) {
	// A client that was just started connects within seconds.
	for deadline := time.Now().Add(readyWait); ; {
		n.mu.Lock()
		running, problem := n.running, n.problem
		n.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			return nil, &NotReadyError{Problem: problem}
		}
		select {
		case <-ctx.Done():
			return nil, &NotReadyError{Problem: problem}
		case <-time.After(200 * time.Millisecond):
		}
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", n.socket())
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	reader := bufio.NewReader(conn)
	resp, err := requestDial(conn, reader, host, port)
	if err == nil && resp.StatusCode != http.StatusSwitchingProtocols {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		err = fmt.Errorf("tailscale: %s: %s", resp.Status, strings.TrimSpace(string(detail)))
	}
	if !stop() {
		err = context.Cause(ctx) // the failure above is only our own close
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &bufferedConn{UnixConn: conn.(*net.UnixConn), reader: reader}, nil
}

func requestDial(conn net.Conn, reader *bufio.Reader, host, port string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, "http://local-tailscaled.sock/localapi/v0/dial", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "upgrade")
	req.Header.Set("Upgrade", "ts-dial")
	req.Header.Set("Dial-Host", host)
	req.Header.Set("Dial-Port", port)
	req.Header.Set("Dial-Network", "tcp")
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	return http.ReadResponse(reader, req)
}

// NotReadyError says why the sandbox's Tailscale client cannot connect yet.
type NotReadyError struct{ Problem string }

func (e *NotReadyError) Error() string { return "this sandbox is not on the tailnet: " + e.Problem }

type bufferedConn struct {
	*net.UnixConn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
