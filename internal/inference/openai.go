package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/modelcall"
)

// maxEmbeddingResponseBytes fits a full batch of large (3072-dimension)
// vectors as JSON numbers.
const maxEmbeddingResponseBytes = 64 << 20

// downBackoff is how long a provider that failed is skipped before it is
// tried again.
const downBackoff = 30 * time.Second

// upstream calls one OpenAI-compatible endpoint: a /v1/embeddings route for an
// embedding model, a /v1/chat/completions route for a chat model, a
// /v1/systemone route for a decision model.
type upstream struct {
	model         string // fleet-wide model ID
	tag           string // names the provider in vectors' provenance
	builtin       bool   // Tandem runs the model itself
	billing       string
	price         *config.ModelPrice
	endpoint      string
	endpointModel string
	apiKey        string
	headers       map[string]string
	shareWith     []string
	do            func(*http.Request) (*http.Response, error)

	mu        sync.Mutex
	downUntil time.Time
}

func newUpstream(p config.ModelProvider, kind string) *upstream {
	tag := p.Endpoint
	if u, err := url.Parse(p.Endpoint); err == nil {
		tag = u.Host
	}
	// A chat completion may stream for many minutes and a decision may wait
	// for a busy GPU; the caller's context bounds them instead.
	client := &http.Client{}
	if kind == KindEmbedding {
		client.Timeout = 2 * time.Minute
	}
	return &upstream{
		model: p.Model, tag: "endpoint:" + tag, endpoint: p.Endpoint, endpointModel: p.EndpointModel,
		billing: p.Billing, price: p.Price, apiKey: p.APIKey, headers: p.Headers, shareWith: p.ShareWith, do: client.Do,
	}
}

// setHeaders adds the configured headers, then the ones Tandem controls.
func (e *upstream) setHeaders(req *http.Request) {
	for name, value := range e.headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
}

func (e *upstream) up() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Now().After(e.downUntil)
}

func (e *upstream) markDown() {
	e.mu.Lock()
	e.downUntil = time.Now().Add(downBackoff)
	e.mu.Unlock()
	slog.Warn("inference provider skipped after failure", "model", e.model, "provider", e.tag, "for", downBackoff)
}

func (e *upstream) target(kind string) modelcall.Target {
	if e.builtin {
		return modelcall.Builtin(kind, e.model)
	}
	t := modelcall.Endpoint(kind, e.model, e.endpoint, e.billing, e.price)
	t.EndpointModel = e.endpointModel
	return t
}

func (e *upstream) embed(ctx context.Context, calls *modelcall.Recorder, texts []string) (vectors [][]float32, err error) {
	model := e.endpointModel
	if model == "" {
		model = e.model
	}
	body, err := json.Marshal(map[string]any{"model": model, "input": texts, "encoding_format": "float"})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	e.setHeaders(req)
	started := time.Now()
	call := calls.Begin(ctx, e.target(KindEmbedding))
	var response struct {
		modelcall.Reply
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	defer func() { call.Done(response.Reply, err) }()
	resp, err := e.do(req)
	if err != nil {
		slog.Warn("embedding endpoint request failed", "model", e.model, "texts", len(texts), "error", err)
		return nil, fmt.Errorf("request embeddings: %w", err)
	}
	defer resp.Body.Close()
	call.Response(resp)
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbeddingResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read embeddings response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("embedding endpoint returned an error", "model", e.model, "status", resp.StatusCode, "texts", len(texts))
		return nil, endpointError(resp.StatusCode, data)
	}
	if len(data) > maxEmbeddingResponseBytes {
		return nil, errors.New("embeddings response is too large")
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("decode embeddings response: %w", err)
	}
	if len(response.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings endpoint returned %d vectors for %d texts", len(response.Data), len(texts))
	}
	vectors = make([][]float32, len(texts))
	for _, d := range response.Data {
		if d.Index < 0 || d.Index >= len(texts) || vectors[d.Index] != nil {
			return nil, fmt.Errorf("embeddings endpoint returned invalid index %d", d.Index)
		}
		if len(d.Embedding) == 0 {
			return nil, errors.New("embeddings endpoint returned an empty vector")
		}
		vectors[d.Index] = d.Embedding
	}
	dims := len(vectors[0])
	for _, v := range vectors {
		if len(v) != dims {
			return nil, errors.New("embeddings endpoint returned vectors of inconsistent size")
		}
	}
	slog.Debug("embedded texts", "model", e.model, "provider", e.tag, "texts", len(texts), "dims", dims, "duration_ms", time.Since(started).Milliseconds())
	return vectors, nil
}

func endpointError(status int, body []byte) error {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && strings.TrimSpace(envelope.Error.Message) != "" {
		return fmt.Errorf("embeddings endpoint returned HTTP %d: %s", status, strings.TrimSpace(envelope.Error.Message))
	}
	return fmt.Errorf("embeddings endpoint returned HTTP %d", status)
}
