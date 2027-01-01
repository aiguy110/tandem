package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/modelcall"
)

var inferenceCommands = commands{
	// Listing fallback hosts may wait for one that does not answer.
	"inference_settings": {run: (*connection).inferenceSettings, background: true, parallelForward: true},
	"inference_usage":    {run: (*connection).inferenceUsage, background: true, parallelForward: true},
	// The rest wait on a model endpoint.
	"list_inference_models": {run: (*connection).handleInference, background: true},
	"inference_embed":       {run: (*connection).handleInference, background: true, remoteTimeout: within(2 * time.Minute)},
	// The whole reply is generated before it crosses back.
	"inference_chat":   {run: (*connection).handleInference, background: true, remoteTimeout: within(inference.ChatRemoteTimeout)},
	"inference_decide": {run: (*connection).handleInference, background: true, remoteTimeout: within(inference.ChatRemoteTimeout)},
}

type inferenceFields struct {
	Days    int    `json:"days,omitempty"`
	GroupBy string `json:"groupBy,omitempty"`
	// inference_embed: the model and the texts to embed. inference_chat and
	// inference_decide: the model, the request body, and how long the
	// requester waits for the reply. The hostRequests also have their body in
	// request.
	Model     string   `json:"model,omitempty"`
	Texts     []string `json:"texts,omitempty"`
	TimeoutMS int64    `json:"timeoutMs,omitempty"`
	// Feature is what the requester wants the model for, and RequestID ties
	// this host's calls to its request.
	Feature string `json:"feature,omitempty"`
}

//wire:command inference_usage
type inferenceUsageCommand struct {
	Days    int    `json:"days" ts:"7 | 30 | 90 | 365"`
	GroupBy string `json:"groupBy" ts:"'feature' | 'session'"`
	hostCommand
}

// Inference is the part of inference.Router that answers remote requests.
type Inference interface {
	SharedModels(origin string) []inference.Model
	ServeEmbed(ctx context.Context, origin, model string, texts []string) ([][]float32, string, error)
	ServeChat(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error)
	ServeDecide(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error)
}

// inferenceSettings describes which models this host's features use.
func (c *connection) inferenceSettings(m clientMessage) {
	if c.server.opts.InferenceSettings == nil {
		c.commandError(m, errors.New("inference settings are unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.send(inferenceSettingsMessage{reply: replyTo(m), Settings: c.server.opts.InferenceSettings(ctx)})
}

func (c *connection) inferenceUsage(m clientMessage) {
	db := c.server.opts.PromptRequests
	if db == nil {
		c.commandError(m, errors.New("inference usage is unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	usage, err := db.InferenceUsage(ctx, m.Days, m.GroupBy)
	if err != nil {
		slog.Warn("inference usage could not be read", "connection_id", c.id, "days", m.Days, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(inferenceUsageMessage{reply: replyTo(m), Usage: usage})
}

// handleInference answers another host's (or the local user's) inference
// request from this host's own model endpoints.
func (c *connection) handleInference(m clientMessage) {
	replyType := map[string]string{"list_inference_models": "inference_models", "inference_embed": "inference_embeddings", "inference_chat": "inference_chat_completion", "inference_decide": "inference_decision"}[m.T]
	reply := func(envelope hostMessage) {
		envelope["t"] = replyType
		c.sendHost(envelope.answering(m.CorrID))
	}
	svc := c.server.opts.Inference
	if svc == nil {
		reply(hostMessage{"error": "inference is unavailable on this host"})
		return
	}
	if m.T == "list_inference_models" {
		reply(hostMessage{"models": svc.SharedModels(m.FederationOrigin)})
		return
	}
	if m.T == "inference_chat" || m.T == "inference_decide" {
		timeout := inference.ChatRemoteTimeout
		if m.TimeoutMS > 0 && m.TimeoutMS < timeout.Milliseconds() {
			timeout = time.Duration(m.TimeoutMS) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		ctx = modelcall.ForHost(ctx, m.FederationOrigin, m.Feature, m.RequestID)
		serve := svc.ServeChat
		if m.T == "inference_decide" {
			serve = svc.ServeDecide
		}
		response, provider, err := serve(ctx, m.FederationOrigin, m.InferenceRequest)
		var endpointErr *inference.EndpointError
		switch {
		case errors.As(err, &endpointErr):
			// The endpoint's own answer is relayed so the caller sees the
			// status and message it would have seen calling it directly.
			reply(hostMessage{"model": m.Model, "error": err.Error(), "status": endpointErr.Status, "errorBody": string(endpointErr.Body)})
		case err != nil:
			reply(hostMessage{"model": m.Model, "error": err.Error()})
		default:
			reply(hostMessage{"model": m.Model, "response": response, "provider": provider})
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx = modelcall.ForHost(ctx, m.FederationOrigin, m.Feature, m.RequestID)
	vectors, provider, err := svc.ServeEmbed(ctx, m.FederationOrigin, m.Model, m.Texts)
	if err != nil {
		reply(hostMessage{"model": m.Model, "error": err.Error()})
		return
	}
	encoded := make([]string, len(vectors))
	for i, v := range vectors {
		encoded[i] = inference.EncodeVector(v)
	}
	reply(hostMessage{"model": m.Model, "vectors": encoded, "provider": provider})
}
