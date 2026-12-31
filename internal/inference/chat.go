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
	"github.com/aiguy110/tandem/internal/modelcall"
)

const (
	// KindChat is a Chat Completions model.
	KindChat = "chat"
	// KindDecision is a decision model: typed questions about a state,
	// answered with probabilities (a /v1/systemone route).
	KindDecision = "decision"

	// MaxChatRequestBytes bounds one chat or decision request body, local or
	// remote, so it fits comfortably in a federation command.
	MaxChatRequestBytes = 16 << 20
	// maxChatResponseBytes bounds a complete (non-streamed) chat response.
	maxChatResponseBytes = 16 << 20
	// maxErrorBodyBytes bounds an endpoint's error body kept for relaying.
	maxErrorBodyBytes = 64 << 10

	// ChatRemoteTimeout bounds a chat completion or decision served by another
	// host. The whole reply crosses the tunnel at once, so it covers the
	// generation and any wait for a GPU.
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

// remoteCommands names the federation command that serves each kind of request.
var remoteCommands = map[string]string{KindChat: "inference_chat", KindDecision: "inference_decide"}

// Reply is one chat completion or decision and the provider that produced it.
type Reply struct {
	Provider string
	// Stream is the endpoint's text/event-stream body when the request asked
	// to stream and a provider on this host served it; the caller closes it.
	Stream io.ReadCloser
	// Body is the complete response JSON when Stream is nil. Requests served
	// by another host always arrive complete.
	Body json.RawMessage
}

// modelRequest is a Chat Completions or decision request body: its fields are
// forwarded untouched except model and, for chat, the streaming switches.
type modelRequest struct {
	kind   string
	fields map[string]json.RawMessage
	model  string
	stream bool
}

func parseRequest(kind string, raw []byte) (modelRequest, error) {
	if len(raw) > MaxChatRequestBytes {
		return modelRequest{}, fmt.Errorf("%w: %d-byte %s request exceeds the limit of %d", ErrInvalidRequest, len(raw), kind, MaxChatRequestBytes)
	}
	req := modelRequest{kind: kind}
	if err := json.Unmarshal(raw, &req.fields); err != nil || req.fields == nil {
		return modelRequest{}, fmt.Errorf("%w: %s request must be a JSON object", ErrInvalidRequest, kind)
	}
	if err := json.Unmarshal(req.fields["model"], &req.model); err != nil || req.model == "" {
		return modelRequest{}, fmt.Errorf("%w: model is required", ErrInvalidRequest)
	}
	required := "messages"
	if kind == KindDecision {
		required = "questions"
	} else if s, ok := req.fields["stream"]; ok {
		if err := json.Unmarshal(s, &req.stream); err != nil {
			return modelRequest{}, fmt.Errorf("%w: stream must be a boolean", ErrInvalidRequest)
		}
	}
	if _, ok := req.fields[required]; !ok {
		return modelRequest{}, fmt.Errorf("%w: %s is required", ErrInvalidRequest, required)
	}
	return req, nil
}

// body renders the request for an endpoint that knows the model as model.
func (c modelRequest) body(model string, stream bool) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(c.fields)+1)
	for k, v := range c.fields {
		out[k] = v
	}
	out["model"], _ = json.Marshal(model)
	// Decision endpoints reject fields they don't know, "stream" included.
	if c.kind == KindChat {
		out["stream"], _ = json.Marshal(stream)
		if !stream {
			delete(out, "stream_options")
		}
	}
	return json.Marshal(out)
}

func (e *upstream) complete(ctx context.Context, calls *modelcall.Recorder, req modelRequest, stream bool) (reply *Reply, err error) {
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
	e.setHeaders(httpReq)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	target := e.target(req.kind)
	target.Stream = stream
	call := calls.Begin(ctx, target)
	var used modelcall.Reply
	defer func() {
		// A stream finishes its call when it ends.
		if reply == nil || reply.Stream == nil {
			call.Done(used, err)
		}
	}()
	resp, err := e.do(httpReq)
	if err != nil {
		slog.Warn("model endpoint request failed", "kind", req.kind, "model", e.model, "provider", e.tag, "error", err)
		return nil, fmt.Errorf("request %s model: %w", req.kind, err)
	}
	call.Response(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		slog.Warn("model endpoint returned an error", "kind", req.kind, "model", e.model, "provider", e.tag, "status", resp.StatusCode)
		return nil, &EndpointError{Status: resp.StatusCode, Body: data}
	}
	provider := e.tag
	if served := resp.Header.Get(modelcall.ServedByHeader); served != "" {
		provider += "/" + served
	}
	if stream {
		return &Reply{Provider: provider, Stream: call.Stream(resp.Body)}, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChatResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", req.kind, err)
	}
	if len(data) > maxChatResponseBytes {
		return nil, fmt.Errorf("%s response is too large", req.kind)
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("%s endpoint returned invalid JSON", req.kind)
	}
	used = modelcall.ParseReply(data)
	if req.kind == KindDecision {
		data = nameModel(data, resp.Header.Get(modelcall.ServedModelHeader))
	}
	return &Reply{Provider: provider, Body: data}, nil
}

// nameModel puts model in a decision response that doesn't name one, so the
// caller, possibly on another host, can tell which weights answered.
func nameModel(body []byte, model string) []byte {
	var fields map[string]json.RawMessage
	if model == "" || json.Unmarshal(body, &fields) != nil || fields == nil {
		return body
	}
	var named string
	if json.Unmarshal(fields["model"], &named) == nil && named != "" {
		return body
	}
	fields["model"], _ = json.Marshal(model)
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

// Chat runs an OpenAI Chat Completions request (the raw request body) on the
// model it names. It tries this host's endpoints, streaming when asked, then
// the nearest hosts sharing the model, whose replies arrive complete. An
// endpoint's error is returned as an *EndpointError.
func (r *Router) Chat(ctx context.Context, request []byte) (*Reply, error) {
	return r.route(ctx, KindChat, request)
}

// Decide runs a decision request (the raw /v1/systemone request body) on the
// model it names, choosing a provider the way Chat does. The reply is always
// complete.
func (r *Router) Decide(ctx context.Context, request []byte) (*Reply, error) {
	return r.route(ctx, KindDecision, request)
}

func (r *Router) route(ctx context.Context, kind string, request []byte) (*Reply, error) {
	req, err := parseRequest(kind, request)
	if err != nil {
		return nil, err
	}
	ctx = modelcall.WithRequest(ctx)
	started := time.Now()
	var lastErr error
	for _, e := range r.configured(kind, req.model) {
		if !e.up() {
			continue
		}
		reply, err := e.complete(ctx, r.Calls, req, req.stream)
		if err == nil {
			logReply("inference served locally", req, reply, "", started)
			return reply, nil
		}
		if ctx.Err() != nil || clientFault(err) {
			return nil, err
		}
		e.markDown()
		lastErr = err
	}
	for _, host := range r.hostsServing(ctx, kind, req.model) {
		reply, err := r.completeRemote(ctx, host, req)
		if err == nil {
			logReply("inference served by host", req, reply, host.ID, started)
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
	return r.serve(ctx, KindChat, origin, request)
}

// ServeDecide is ServeChat for a decision request.
func (r *Router) ServeDecide(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error) {
	return r.serve(ctx, KindDecision, origin, request)
}

func (r *Router) serve(ctx context.Context, kind, origin string, request []byte) (json.RawMessage, string, error) {
	req, err := parseRequest(kind, request)
	if err != nil {
		return nil, "", err
	}
	servers := r.servers(kind, req.model, origin)
	if len(servers) == 0 {
		if len(r.configured(kind, req.model)) > 0 {
			slog.Warn("inference request refused: model not shared with host", "origin", origin, "kind", kind, "model", req.model)
		}
		return nil, "", fmt.Errorf("%w: %s is not served to this host here", ErrModelUnavailable, req.model)
	}
	started := time.Now()
	var lastErr error
	for _, e := range servers {
		if !e.up() {
			continue
		}
		reply, err := e.complete(ctx, r.Calls, req, false)
		if err == nil {
			logReply("inference served for host", req, reply, origin, started)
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

func (r *Router) completeRemote(ctx context.Context, host federation.Host, req modelRequest) (reply *Reply, err error) {
	body, err := req.body(req.model, false)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ChatRemoteTimeout)
	defer cancel()
	// Giving up here does not cancel the command there, so the serving host
	// is told how long the reply is worth waiting for.
	deadline, _ := ctx.Deadline()
	feature, requestID := modelcall.Forwarded(ctx)
	payload, err := json.Marshal(map[string]any{"t": remoteCommands[req.kind], "model": req.model, "request": json.RawMessage(body),
		"feature": feature, "requestId": requestID, "timeoutMs": max(time.Until(deadline).Milliseconds(), 1)})
	if err != nil {
		return nil, err
	}
	call := r.Calls.Begin(ctx, modelcall.Target{Kind: req.kind, Model: req.model, Provider: host.Name, ServedOn: host.ID})
	var used modelcall.Reply
	defer func() { call.Done(used, err) }()
	raw, err := r.fleet.Call(ctx, host.ID, payload)
	if err != nil {
		slog.Warn("remote inference failed", "kind", req.kind, "host_id", host.ID, "host_name", host.Name, "model", req.model, "error", err)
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
		call.Status(response.Status)
		return nil, &EndpointError{Status: response.Status, Body: []byte(response.ErrorBody)}
	}
	if response.Error != "" {
		slog.Warn("remote inference refused", "kind", req.kind, "host_id", host.ID, "model", req.model, "error", response.Error)
		r.forget(host.ID)
		return nil, fmt.Errorf("inference on %s: %s", host.Name, response.Error)
	}
	if len(response.Response) == 0 {
		return nil, fmt.Errorf("inference on %s: empty %s response", host.Name, req.kind)
	}
	provider := host.Name
	if response.Provider != "" {
		provider += "/" + response.Provider
	}
	call.Served(provider)
	used = modelcall.ParseReply(response.Response)
	return &Reply{Provider: provider, Body: response.Response}, nil
}

func logReply(msg string, req modelRequest, reply *Reply, peer string, started time.Time) {
	attrs := []any{"kind", req.kind, "model", req.model, "provider", reply.Provider, "stream", reply.Stream != nil, "duration_ms", time.Since(started).Milliseconds()}
	if peer != "" {
		attrs = append(attrs, "peer", peer)
	}
	if reply.Body != nil && req.kind == KindChat {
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
