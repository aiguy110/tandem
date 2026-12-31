package autotitle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sidecar"
)

// The local slug model: LFM2.5-230M fine-tuned on Tandem session names,
// exported to q4 ONNX in transformers.js layout and hosted as assets of the
// slug-model-v1 GitHub prerelease.
const (
	ModelName    = "slug-lfm230m-v1"
	modelBaseURL = "https://github.com/aiguy110/tandem/releases/download/slug-model-v1/"
)

var modelFiles = []sidecar.ModelFile{
	{URL: modelBaseURL + "chat_template.jinja", Rel: "chat_template.jinja", SHA256: "6d65c8804847ad74eea912dd7eca3dc1cf7a457b53a77f47d841a14121910963", Size: -1},
	{URL: modelBaseURL + "config.json", Rel: "config.json", SHA256: "c09361ba08a21a464011710ade1bab1dbe7a9c43eadb70cae04ebb4825ff8233", Size: -1},
	{URL: modelBaseURL + "generation_config.json", Rel: "generation_config.json", SHA256: "85fa3172f3838eefa602843e3d97fbf532aeb585e0d7fb869dcd17c268e77f45", Size: -1},
	{URL: modelBaseURL + "tokenizer_config.json", Rel: "tokenizer_config.json", SHA256: "c46e3f5715c73f7ae9beeeebad8f7187fd647d2de352c3cd01fe250c88d2f960", Size: -1},
	{URL: modelBaseURL + "tokenizer.json", Rel: "tokenizer.json", SHA256: "df1d8d5ec5d091b460562ffd545e4a5e91d17d4a0db7ebe733be34ed374377bd", Size: -1},
	{URL: modelBaseURL + "model_q4.onnx", Rel: filepath.Join("onnx", "model_q4.onnx"), SHA256: "495ede94f597f61ad9acf31a819010318ca3ea2e1506983f54b13983fa7207af", Size: 168683},
	{URL: modelBaseURL + "model_q4.onnx_data", Rel: filepath.Join("onnx", "model_q4.onnx_data"), SHA256: "4c7f0f4b3844e41b20bf2b8f9e9ee533f35db3bc13b5ec28654779b5d747baa3", Size: 204787712},
}

const (
	// localIdleTimeout stops the sidecar (and frees its ~1 GB) after this long
	// without a request.
	localIdleTimeout = 10 * time.Minute
	maxTitleTokens   = 16

	// RequestTimeout bounds one title from the local model.
	RequestTimeout = time.Minute
)

// Local runs the slug model in a Bun sidecar (runtime/slugger/server.ts) on
// this host's CPU. The model and transformers.js are provisioned on first use;
// the sidecar starts on demand and exits when idle or on Close.
type Local struct {
	// Calls, when set, records each request.
	Calls *modelcall.Recorder
	mu    sync.Mutex // one generation at a time
	proc  *sidecar.Process
}

// NewLocal returns a lazily provisioned local backend. log receives install
// and sidecar output.
func NewLocal(cfg config.Config, log io.Writer) *Local {
	modelDir := filepath.Join(cfg.Home, "models", ModelName)
	return &Local{proc: sidecar.New(sidecar.Options{
		Name:   "autotitle",
		Socket: filepath.Join(cfg.Home, "slugger.sock"),
		Provision: func(ctx context.Context) (string, string, error) {
			if err := sidecar.EnsureModel(ctx, modelDir, modelFiles); err != nil {
				return "", "", fmt.Errorf("autotitle: %w", err)
			}
			bun, script, err := runtimeinstall.EnsureSlugger(ctx, cfg, log)
			if err != nil {
				return "", "", fmt.Errorf("autotitle: provision sidecar runtime: %w", err)
			}
			return bun, script, nil
		},
		Env: []string{
			"TANDEM_SLUGGER_MODEL_DIR=" + modelDir,
			"TANDEM_SLUGGER_SOCKET=" + filepath.Join(cfg.Home, "slugger.sock"),
			fmt.Sprintf("TANDEM_SLUGGER_THREADS=%d", min(4, runtime.NumCPU())),
		},
		IdleTimeout: localIdleTimeout,
		Log:         log,
	})}
}

// Complete implements languagemodel.Completer.
func (l *Local) Complete(ctx context.Context, instructions, input string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	started := time.Now()
	out, err := l.request(ctx, instructions, input)
	if err != nil {
		slog.Warn("autotitle local request failed", "elapsed", time.Since(started), "error", err)
		return "", err
	}
	slog.Debug("autotitle local request completed", "elapsed", time.Since(started))
	return out, nil
}

// Close stops the sidecar; later Completes fail.
func (l *Local) Close() {
	l.proc.Close()
}

func (l *Local) request(ctx context.Context, instructions, input string) (text string, err error) {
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
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://slugger/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	call := l.Calls.Begin(ctx, modelcall.Builtin("chat", ModelName))
	var parsed struct {
		modelcall.Reply
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	defer func() { call.Done(parsed.Reply, err) }()
	resp, err := l.proc.Do(req)
	if err != nil {
		return "", fmt.Errorf("autotitle: sidecar request: %w", err)
	}
	defer resp.Body.Close()
	call.Response(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("autotitle: sidecar returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("autotitle: malformed sidecar response")
	}
	return parsed.Choices[0].Message.Content, nil
}
