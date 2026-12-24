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
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
)

const (
	// KindChat is a Chat Completions model.
	KindChat = "chat"

	// MaxChatRequestBytes bounds one chat request body, local or remote, so
	// it fits comfortably in a federation command.
	MaxChatRequestBytes = 16 << 20
	// maxChatResponseBytes bounds a complete (non-streamed) chat response.
	maxChatResponseBytes = 16 << 20
	// maxErrorBodyBytes bounds an endpoint's error body kept for relaying.
	maxErrorBodyBytes = 64 << 10

	// ChatRemoteTimeout bounds a chat completion served by another host. The
	// whole reply crosses the tunnel at once, so it covers the generation.
	ChatRemoteTimeout = 10 * time.Minute
)

// EndpointError is a model endpoint's non-2xx answer, kept so it can be
// relayed to the caller with its status and body.
type EndpointError struct {
	Status int
	Body   []byte
}

func (e *EndpointError) Error() string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &envelope) == nil && strings.TrimSpace(envelope.Error.Message) != "" {
		return fmt.Sprintf("model endpoint returned HTTP %d: %s", e.Status, strings.TrimSpace(envelope.Error.Message))
	}
	return fmt.Sprintf("model endpoint returned HTTP %d", e.Status)
}

// clientFault reports whether err is the request's own fault (a 4xx other
// than a timeout or rate limit). Another provider would refuse it too, so it
// is returned at once and never marks the provider down.
func clientFault(err error) bool {
	var ee *EndpointError
	return errors.As(err, &ee) && ee.Status >= 400 && ee.Status < 500 && ee.Status != http.StatusRequestTimeout && ee.Status != http.StatusTooManyRequests
}

// ChatReply is one chat completion and the provider that produced it.
type ChatReply struct {
	Provider string
	// Stream is the endpoint's text/event-stream body when the request asked
	// to stream and a provider on this host served it; the caller closes it.
	Stream io.ReadCloser
	// Body is the complete chat.completion JSON when Stream is nil. Requests
	// served by another host always arrive complete.
	Body json.RawMessage
}

// chatRequest is a Chat Completions request body: its fields are forwarded
// untouched except model and the streaming switches.
type chatRequest struct {
	fields map[string]json.RawMessage
	model  string
	stream bool
}

func parseChatRequest(raw []byte) (chatRequest, error) {
	if len(raw) > MaxChatRequestBytes {
		return chatRequest{}, fmt.Errorf("%w: %d-byte chat request exceeds the limit of %d", ErrInvalidRequest, len(raw), MaxChatRequestBytes)
	}
	req := chatRequest{}
	if err := json.Unmarshal(raw, &req.fields); err != nil || req.fields == nil {
		return chatRequest{}, fmt.Errorf("%w: chat request must be a JSON object", ErrInvalidRequest)
	}
	if err := json.Unmarshal(req.fields["model"], &req.model); err != nil || req.model == "" {
		return chatRequest{}, fmt.Errorf("%w: model is required", ErrInvalidRequest)
	}
	if s, ok := req.fields["stream"]; ok {
		if err := json.Unmarshal(s, &req.stream); err != nil {
			return chatRequest{}, fmt.Errorf("%w: stream must be a boolean", ErrInvalidRequest)
		}
	}
	if _, ok := req.fields["messages"]; !ok {
		return chatRequest{}, fmt.Errorf("%w: messages is required", ErrInvalidRequest)
	}
	return req, nil
}

// body renders the request for an endpoint that knows the model as model.
func (c chatRequest) body(model string, stream bool) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(c.fields)+1)
	for k, v := range c.fields {
		out[k] = v
	}
	out["model"], _ = json.Marshal(model)
	out["stream"], _ = json.Marshal(stream)
	if !stream {
		delete(out, "stream_options")
	}
	return json.Marshal(out)
}

func (e *upstream) chat(ctx context.Context, req chatRequest, stream bool) (*ChatReply, error) {
	model := e.endpointModel
	if model == "" {
		model = e.model
	}
	body, err := req.body(model, stream)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	if e.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	resp, err := e.do(httpReq)
	if err != nil {
		slog.Warn("chat endpoint request failed", "model", e.model, "provider", e.tag, "error", err)
		return nil, fmt.Errorf("request chat completion: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		slog.Warn("chat endpoint returned an error", "model", e.model, "provider", e.tag, "status", resp.StatusCode)
		return nil, &EndpointError{Status: resp.StatusCode, Body: data}
	}
	if stream {
		return &ChatReply{Provider: e.tag, Stream: resp.Body}, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChatResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read chat completion: %w", err)
	}
	if len(data) > maxChatResponseBytes {
		return nil, errors.New("chat completion response is too large")
	}
	if !json.Valid(data) {
		return nil, errors.New("chat endpoint returned invalid JSON")
	}
	return &ChatReply{Provider: e.tag, Body: data}, nil
}

// Chat runs an OpenAI Chat Completions request (the raw request body) on the
// model it names. It tries this host's endpoints, streaming when asked, then
// the nearest hosts sharing the model, whose replies arrive complete. An
// endpoint's error is returned as an *EndpointError.
func (r *Router) Chat(ctx context.Context, request []byte) (*ChatReply, error) {
	req, err := parseChatRequest(request)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	var lastErr error
	for _, e := range r.chat[req.model] {
		if !e.up() {
			continue
		}
		reply, err := e.chat(ctx, req, req.stream)
		if err == nil {
			logChat("chat completion served locally", req, reply, "", started)
			return reply, nil
		}
		if ctx.Err() != nil || clientFault(err) {
			return nil, err
		}
		e.markDown()
		lastErr = err
	}
	for _, host := range r.hostsServing(ctx, KindChat, req.model) {
		reply, err := r.chatRemote(ctx, host, req)
		if err == nil {
			logChat("chat completion served by host", req, reply, host.ID, started)
			return reply, nil
		}
		if ctx.Err() != nil || clientFault(err) {
			return nil, err
		}
		lastErr = err
	}
	if lastErr == nil {
		return nil, fmt.Errorf("%w: %s", ErrModelUnavailable, req.model)
	}
	return nil, lastErr
}

// ServeChat answers another host's chat request from this host's own
// providers only, never relaying onward. The reply is always complete.
func (r *Router) ServeChat(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error) {
	req, err := parseChatRequest(request)
	if err != nil {
		return nil, "", err
	}
	servers := r.servers(KindChat, req.model, origin)
	if len(servers) == 0 {
		if len(r.chat[req.model]) > 0 {
			slog.Warn("inference request refused: model not shared with host", "origin", origin, "model", req.model)
		}
		return nil, "", fmt.Errorf("%w: %s is not served to this host here", ErrModelUnavailable, req.model)
	}
	started := time.Now()
	var lastErr error
	for _, e := range servers {
		if !e.up() {
			continue
		}
		reply, err := e.chat(ctx, req, false)
		if err == nil {
			logChat("serving chat completion", req, reply, origin, started)
			return reply.Body, reply.Provider, nil
		}
		if ctx.Err() != nil || clientFault(err) {
			return nil, "", err
		}
		e.markDown()
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: %s: every provider recently failed", ErrModelUnavailable, req.model)
	}
	return nil, "", lastErr
}

func (r *Router) chatRemote(ctx context.Context, host federation.Host, req chatRequest) (*ChatReply, error) {
	body, err := req.body(req.model, false)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{"t": "inference_chat", "model": req.model, "request": json.RawMessage(body)})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ChatRemoteTimeout)
	defer cancel()
	raw, err := r.fleet.Call(ctx, host.ID, payload)
	if err != nil {
		slog.Warn("remote chat completion failed", "host_id", host.ID, "host_name", host.Name, "model", req.model, "error", err)
		r.forget(host.ID)
		return nil, fmt.Errorf("inference on %s: %w", host.Name, err)
	}
	var response struct {
		Error     string          `json:"error"`
		Status    int             `json:"status"`
		ErrorBody string          `json:"errorBody"`
		Response  json.RawMessage `json:"response"`
		Provider  string          `json:"provider"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("inference on %s: invalid response: %w", host.Name, err)
	}
	if response.Status != 0 {
		return nil, &EndpointError{Status: response.Status, Body: []byte(response.ErrorBody)}
	}
	if response.Error != "" {
		slog.Warn("remote chat completion refused", "host_id", host.ID, "model", req.model, "error", response.Error)
		r.forget(host.ID)
		return nil, fmt.Errorf("inference on %s: %s", host.Name, response.Error)
	}
	if len(response.Response) == 0 {
		return nil, fmt.Errorf("inference on %s: empty chat completion", host.Name)
	}
	provider := host.Name
	if response.Provider != "" {
		provider += "/" + response.Provider
	}
	return &ChatReply{Provider: provider, Body: response.Response}, nil
}

func logChat(msg string, req chatRequest, reply *ChatReply, peer string, started time.Time) {
	attrs := []any{"model", req.model, "provider", reply.Provider, "stream", reply.Stream != nil, "duration_ms", time.Since(started).Milliseconds()}
	if peer != "" {
		attrs = append(attrs, "peer", peer)
	}
	if reply.Body != nil {
		var usage struct {
			Usage struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(reply.Body, &usage) == nil {
			attrs = append(attrs, "prompt_tokens", usage.Usage.Prompt, "completion_tokens", usage.Usage.Completion)
		}
	}
	slog.Info(msg, attrs...)
}
