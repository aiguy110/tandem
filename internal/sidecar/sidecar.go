// Package sidecar runs a model server on this host's CPU: a Bun script that
// serves HTTP over a Unix socket, provisioned on first use, started on demand,
// and stopped when idle. It also downloads pinned model files.
package sidecar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const startTimeout = time.Minute

// Options describe one sidecar.
type Options struct {
	// Name labels log lines ("autotitle", "embedder").
	Name string
	// Socket is the Unix socket path the script listens on.
	Socket string
	// Provision installs what the sidecar needs and returns the Bun executable
	// and the script path. It runs until it first succeeds.
	Provision func(ctx context.Context) (bun, script string, err error)
	// Env is appended to the daemon's environment for the script.
	Env []string
	// IdleTimeout stops the sidecar after this long without a request.
	IdleTimeout time.Duration
	// Log receives the script's output.
	Log io.Writer
}

// Process is a lazily started sidecar. Requests may run concurrently; the
// script decides how to schedule them.
type Process struct {
	opts   Options
	client *http.Client

	mu       sync.Mutex // guards everything below; held while provisioning and starting
	ready    bool
	bun      string
	script   string
	proc     *process
	inflight int
	idle     *time.Timer
	closed   bool
}

type process struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
}

// New returns a sidecar that starts on its first request.
func New(opts Options) *Process {
	p := &Process{opts: opts}
	p.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", opts.Socket)
		},
	}}
	return p
}

// Do sends req (whose URL host is ignored) to the running sidecar, starting it
// first if needed. The caller closes the response body.
func (p *Process) Do(req *http.Request) (*http.Response, error) {
	if err := p.acquire(req.Context()); err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	p.release()
	return resp, err
}

func (p *Process) acquire(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("%s: sidecar closed", p.opts.Name)
	}
	if !p.ready {
		bun, script, err := p.opts.Provision(ctx)
		if err != nil {
			return err
		}
		p.bun, p.script, p.ready = bun, script, true
	}
	if err := p.start(ctx); err != nil {
		return err
	}
	p.inflight++
	if p.idle != nil {
		p.idle.Stop()
		p.idle = nil
	}
	return nil
}

func (p *Process) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	if p.inflight > 0 || p.proc == nil || p.opts.IdleTimeout <= 0 {
		return
	}
	p.idle = time.AfterFunc(p.opts.IdleTimeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.inflight == 0 {
			p.stop("idle")
		}
	})
}

// Close stops the sidecar; later requests fail.
func (p *Process) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.stop("daemon shutdown")
}

// start launches the script unless it is running. Callers hold p.mu.
func (p *Process) start(ctx context.Context) error {
	if p.proc != nil {
		select {
		case <-p.proc.done:
			p.proc = nil
		default:
			return nil
		}
	}
	cmd := exec.Command(p.bun, p.script)
	cmd.Dir = filepath.Dir(filepath.Dir(p.script))
	cmd.Env = append(os.Environ(), p.opts.Env...)
	cmd.Stdout = p.opts.Log
	cmd.Stderr = p.opts.Log
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: start sidecar: %w", p.opts.Name, err)
	}
	proc := &process{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	pid := cmd.Process.Pid
	name := p.opts.Name
	go func() {
		err := cmd.Wait()
		slog.Info("sidecar exited", "sidecar", name, "pid", pid, "uptime", time.Since(started), "error", err)
		close(proc.done)
	}()
	p.proc = proc
	slog.Info("sidecar starting", "sidecar", name, "pid", pid)

	deadline := time.Now().Add(startTimeout)
	for {
		hctx, cancel := context.WithTimeout(ctx, time.Second)
		req, _ := http.NewRequestWithContext(hctx, http.MethodGet, "http://sidecar/health", nil)
		resp, err := p.client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				slog.Info("sidecar ready", "sidecar", name, "pid", pid, "elapsed", time.Since(started))
				return nil
			}
		}
		select {
		case <-proc.done:
			p.proc = nil
			return fmt.Errorf("%s: sidecar exited during startup", name)
		case <-ctx.Done():
			p.stop("startup canceled")
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			p.stop("startup timeout")
			return fmt.Errorf("%s: sidecar not ready after %s", name, startTimeout)
		}
	}
}

// stop asks the script to exit by closing its stdin, killing it if it does
// not. Callers hold p.mu.
func (p *Process) stop(reason string) {
	if p.idle != nil {
		p.idle.Stop()
		p.idle = nil
	}
	proc := p.proc
	if proc == nil {
		return
	}
	p.proc = nil
	slog.Info("sidecar stopping", "sidecar", p.opts.Name, "pid", proc.cmd.Process.Pid, "reason", reason)
	proc.stdin.Close()
	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		proc.cmd.Process.Kill()
		<-proc.done
	}
}

// ModelFile is one pinned file of a model. Size, when positive, lets an
// existing file be accepted without rehashing it.
type ModelFile struct {
	URL, Rel, SHA256 string
	Size             int64
}

// EnsureModel downloads any missing or truncated file into dir, verifying
// each download against its pinned SHA-256.
func EnsureModel(ctx context.Context, dir string, files []ModelFile) error {
	for _, f := range files {
		path := filepath.Join(dir, f.Rel)
		if info, err := os.Stat(path); err == nil && (f.Size <= 0 || info.Size() == f.Size) {
			continue
		}
		if err := download(ctx, f.URL, path, f.SHA256); err != nil {
			return fmt.Errorf("download model file %s: %w", f.Rel, err)
		}
	}
	return nil
}

func download(ctx context.Context, url, path, wantSHA string) error {
	started := time.Now()
	slog.Info("model download starting", "url", url)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return errors.New("checksum mismatch: got " + got + ", want " + wantSHA)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	slog.Info("model download completed", "url", url, "bytes", n, "elapsed", time.Since(started))
	return nil
}
