package autotitle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
)

// The local slug model: LFM2.5-230M fine-tuned on Tandem session names,
// exported to q4 ONNX in transformers.js layout and hosted as assets of the
// slug-model-v1 GitHub prerelease.
const (
	ModelName    = "slug-lfm230m-v1"
	modelBaseURL = "https://github.com/aiguy110/tandem/releases/download/slug-model-v1/"
)

type modelFile struct {
	asset, rel, sha256 string
	size               int64
}

var modelFiles = []modelFile{
	{"chat_template.jinja", "chat_template.jinja", "6d65c8804847ad74eea912dd7eca3dc1cf7a457b53a77f47d841a14121910963", -1},
	{"config.json", "config.json", "c09361ba08a21a464011710ade1bab1dbe7a9c43eadb70cae04ebb4825ff8233", -1},
	{"generation_config.json", "generation_config.json", "85fa3172f3838eefa602843e3d97fbf532aeb585e0d7fb869dcd17c268e77f45", -1},
	{"tokenizer_config.json", "tokenizer_config.json", "c46e3f5715c73f7ae9beeeebad8f7187fd647d2de352c3cd01fe250c88d2f960", -1},
	{"tokenizer.json", "tokenizer.json", "df1d8d5ec5d091b460562ffd545e4a5e91d17d4a0db7ebe733be34ed374377bd", -1},
	{"model_q4.onnx", filepath.Join("onnx", "model_q4.onnx"), "495ede94f597f61ad9acf31a819010318ca3ea2e1506983f54b13983fa7207af", 168683},
	{"model_q4.onnx_data", filepath.Join("onnx", "model_q4.onnx_data"), "4c7f0f4b3844e41b20bf2b8f9e9ee533f35db3bc13b5ec28654779b5d747baa3", 204787712},
}

const (
	// localIdleTimeout stops the sidecar (and frees its ~1 GB) after this long
	// without a request.
	localIdleTimeout = 10 * time.Minute
	startTimeout     = time.Minute
	requestTimeout   = time.Minute
	maxTitleTokens   = 16
)

// Local runs the slug model in a Bun sidecar (runtime/slugger/server.ts) on
// this host's CPU. The model and transformers.js are provisioned on first use;
// the sidecar starts on demand and exits when idle or on Close.
type Local struct {
	cfg config.Config
	log io.Writer

	mu       sync.Mutex // serializes provisioning, start/stop and requests
	ready    bool       // model and runtime provisioned
	bun      string
	script   string
	modelDir string
	socket   string
	proc     *sidecar
	idle     *time.Timer
	client   *http.Client
	closed   bool
}

type sidecar struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
}

// NewLocal returns a lazily provisioned local backend. log receives install
// and sidecar output.
func NewLocal(cfg config.Config, log io.Writer) *Local {
	l := &Local{
		cfg:      cfg,
		log:      log,
		modelDir: filepath.Join(cfg.Home, "models", ModelName),
		socket:   filepath.Join(cfg.Home, "slugger.sock"),
	}
	l.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", l.socket)
		},
	}}
	return l
}

// Complete implements languagemodel.Completer.
func (l *Local) Complete(ctx context.Context, instructions, input string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return "", errors.New("autotitle: local backend closed")
	}
	if !l.ready {
		if err := l.provision(ctx); err != nil {
			return "", err
		}
		l.ready = true
	}
	if err := l.start(ctx); err != nil {
		return "", err
	}
	started := time.Now()
	out, err := l.request(ctx, instructions, input)
	l.resetIdle()
	if err != nil {
		slog.Warn("autotitle local request failed", "elapsed", time.Since(started), "error", err)
		return "", err
	}
	slog.Debug("autotitle local request completed", "elapsed", time.Since(started))
	return out, nil
}

// Close stops the sidecar; later Completes fail.
func (l *Local) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.stop("daemon shutdown")
}

func (l *Local) provision(ctx context.Context) error {
	if err := ensureModel(ctx, l.modelDir); err != nil {
		return err
	}
	bun, script, err := runtimeinstall.EnsureSlugger(ctx, l.cfg, l.log)
	if err != nil {
		return fmt.Errorf("autotitle: provision sidecar runtime: %w", err)
	}
	l.bun, l.script = bun, script
	return nil
}

func (l *Local) start(ctx context.Context) error {
	if l.proc != nil {
		select {
		case <-l.proc.done:
			l.proc = nil
		default:
			return nil
		}
	}
	threads := min(4, runtime.NumCPU())
	cmd := exec.Command(l.bun, l.script)
	cmd.Dir = filepath.Dir(filepath.Dir(l.script))
	cmd.Env = append(os.Environ(),
		"TANDEM_SLUGGER_SOCKET="+l.socket,
		"TANDEM_SLUGGER_MODEL_DIR="+l.modelDir,
		fmt.Sprintf("TANDEM_SLUGGER_THREADS=%d", threads),
	)
	cmd.Stdout = l.log
	cmd.Stderr = l.log
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("autotitle: start sidecar: %w", err)
	}
	p := &sidecar{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	pid := cmd.Process.Pid
	go func() {
		err := cmd.Wait()
		slog.Info("autotitle sidecar exited", "pid", pid, "uptime", time.Since(started), "error", err)
		close(p.done)
	}()
	l.proc = p
	slog.Info("autotitle sidecar starting", "pid", pid, "threads", threads, "model", ModelName)

	deadline := time.Now().Add(startTimeout)
	for {
		hctx, cancel := context.WithTimeout(ctx, time.Second)
		req, _ := http.NewRequestWithContext(hctx, http.MethodGet, "http://slugger/health", nil)
		resp, err := l.client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				slog.Info("autotitle sidecar ready", "pid", pid, "elapsed", time.Since(started))
				return nil
			}
		}
		select {
		case <-p.done:
			l.proc = nil
			return errors.New("autotitle: sidecar exited during startup")
		case <-ctx.Done():
			l.stop("startup canceled")
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			l.stop("startup timeout")
			return fmt.Errorf("autotitle: sidecar not ready after %s", startTimeout)
		}
	}
}

func (l *Local) request(ctx context.Context, instructions, input string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"messages": []map[string]string{
			{"role": "system", "content": instructions},
			{"role": "user", "content": input},
		},
		"max_tokens": maxTitleTokens,
	})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://slugger/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("autotitle: sidecar request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("autotitle: sidecar returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("autotitle: malformed sidecar response")
	}
	return parsed.Choices[0].Message.Content, nil
}

func (l *Local) resetIdle() {
	if l.idle != nil {
		l.idle.Stop()
	}
	l.idle = time.AfterFunc(localIdleTimeout, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.stop("idle")
	})
}

// stop asks the sidecar to exit by closing its stdin, killing it if it does
// not. Callers hold l.mu.
func (l *Local) stop(reason string) {
	if l.idle != nil {
		l.idle.Stop()
		l.idle = nil
	}
	p := l.proc
	if p == nil {
		return
	}
	l.proc = nil
	slog.Info("autotitle sidecar stopping", "pid", p.cmd.Process.Pid, "reason", reason)
	p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.done
	}
}

// ensureModel downloads any missing or truncated model file into dir,
// verifying each download against its pinned SHA-256.
func ensureModel(ctx context.Context, dir string) error {
	for _, f := range modelFiles {
		path := filepath.Join(dir, f.rel)
		if info, err := os.Stat(path); err == nil && (f.size < 0 || info.Size() == f.size) {
			continue
		}
		if err := download(ctx, modelBaseURL+f.asset, path, f.sha256); err != nil {
			return fmt.Errorf("autotitle: download model file %s: %w", f.asset, err)
		}
	}
	return nil
}

func download(ctx context.Context, url, path, wantSHA string) error {
	started := time.Now()
	slog.Info("autotitle model download starting", "url", url)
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
		return fmt.Errorf("checksum mismatch: got %s, want %s", got, wantSHA)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	slog.Info("autotitle model download completed", "url", url, "bytes", n, "elapsed", time.Since(started))
	return nil
}
