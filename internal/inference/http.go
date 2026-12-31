package inference

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
)

// KeysAdminPath manages named inference keys with the daemon token.
const KeysAdminPath = "/internal/inference/keys"

// HTTP serves the OpenAI-compatible /v1 routes on the daemon listener:
// GET /v1/models, POST /v1/embeddings and POST /v1/chat/completions. It also
// serves decision models at POST /v1/systemone, which OpenAI has no format for.
type HTTP struct {
	Router *Router
	Keys   *Keys
	// Answered, when set, is told the provider and model of each successful
	// request.
	Answered func(provider, model string)
}

// Handles reports whether path is served by ServeHTTP.
func Handles(path string) bool { return strings.HasPrefix(path, "/v1/") }

// apiError is OpenAI's error envelope.
type apiError struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Code    *string `json:"code"`
	} `json:"error"`
}

func writeAPIError(w http.ResponseWriter, status int, typ, code, message string) {
	var e apiError
	e.Error.Message, e.Error.Type = message, typ
	if code != "" {
		e.Error.Code = &code
	}
	writeJSONResponse(w, status, e)
}

func writeJSONResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// requestLog accumulates one request's log fields.
type requestLog struct {
	caller   Caller
	path     string
	model    string
	provider string
	stream   bool
	status   int
	err      error
	started  time.Time
	answered func(provider, model string)
}

func (l *requestLog) emit() {
	attrs := []any{"path", l.path, "caller_kind", l.caller.Kind, "status", l.status, "duration_ms", time.Since(l.started).Milliseconds()}
	if l.caller.ID != "" {
		attrs = append(attrs, "caller_id", l.caller.ID)
	}
	if l.model != "" {
		attrs = append(attrs, "model", l.model, "stream", l.stream)
	}
	if l.provider != "" {
		attrs = append(attrs, "provider", l.provider)
	}
	if l.err != nil {
		attrs = append(attrs, "error", l.err)
		slog.Warn("inference request failed", attrs...)
		return
	}
	if l.provider != "" && l.answered != nil {
		l.answered(l.provider, l.model)
	}
	slog.Info("inference request", attrs...)
}

func (h *HTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log := &requestLog{path: r.URL.Path, started: time.Now(), answered: h.Answered}
	defer log.emit()
	credential, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	caller, ok := h.Keys.Authenticate(strings.TrimSpace(credential))
	if !ok {
		log.status, log.err = http.StatusUnauthorized, errors.New("invalid or missing key")
		writeAPIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "Missing or invalid Tandem inference key.")
		return
	}
	log.caller = caller
	route := map[string]struct {
		method string
		serve  func(http.ResponseWriter, *http.Request, *requestLog)
	}{
		"/v1/models":           {http.MethodGet, h.models},
		"/v1/embeddings":       {http.MethodPost, h.embeddings},
		"/v1/chat/completions": {http.MethodPost, h.chat},
		"/v1/systemone":        {http.MethodPost, h.decide},
	}[r.URL.Path]
	switch {
	case route.serve == nil:
		log.status = http.StatusNotFound
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "unknown_url", "Unknown route "+r.URL.Path+".")
	case r.Method != route.method:
		log.status = http.StatusMethodNotAllowed
		w.Header().Set("Allow", route.method)
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", r.Method+" is not allowed on "+r.URL.Path+".")
	default:
		route.serve(w, r, log)
	}
}

type modelEntry struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	OwnedBy string   `json:"owned_by"`
	Kind    string   `json:"kind"`
	Hosts   []string `json:"hosts"`
}

func (h *HTTP) models(w http.ResponseWriter, r *http.Request, log *requestLog) {
	index := map[[2]string]int{}
	data := []modelEntry{}
	for _, m := range h.Router.Models(r.Context()) {
		host := m.HostID
		if host == "" {
			host = "local"
		}
		key := [2]string{m.Kind, m.ID}
		if i, ok := index[key]; ok {
			data[i].Hosts = append(data[i].Hosts, host)
			continue
		}
		index[key] = len(data)
		data = append(data, modelEntry{ID: m.ID, Object: "model", OwnedBy: "tandem", Kind: m.Kind, Hosts: []string{host}})
	}
	log.status = http.StatusOK
	writeJSONResponse(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxChatRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, fmt.Errorf("%w: request body exceeds %d bytes", ErrInvalidRequest, MaxChatRequestBytes)
		}
		return nil, fmt.Errorf("%w: read request body: %v", ErrInvalidRequest, err)
	}
	return data, nil
}

// writeRouterError answers a failed request with the status its error
// implies, relaying an endpoint's own answer unchanged.
func writeRouterError(w http.ResponseWriter, err error, log *requestLog) {
	log.err = err
	var endpoint *EndpointError
	switch {
	case errors.As(err, &endpoint):
		log.status = endpoint.Status
		if json.Valid(endpoint.Body) {
			w.Header().Set("Content-Type", "application/json")
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		w.WriteHeader(endpoint.Status)
		_, _ = w.Write(endpoint.Body)
	case errors.Is(err, ErrInvalidRequest):
		log.status = http.StatusBadRequest
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "", err.Error())
	case errors.Is(err, ErrModelUnavailable):
		log.status = http.StatusNotFound
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", err.Error())
	default:
		log.status = http.StatusBadGateway
		writeAPIError(w, http.StatusBadGateway, "api_error", "", err.Error())
	}
}

func (h *HTTP) embeddings(w http.ResponseWriter, r *http.Request, log *requestLog) {
	body, err := readBody(w, r)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	var req struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		EncodingFormat string          `json:"encoding_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeRouterError(w, fmt.Errorf("%w: request must be a JSON object", ErrInvalidRequest), log)
		return
	}
	log.model = req.Model
	var texts []string
	var one string
	if json.Unmarshal(req.Input, &one) == nil {
		texts = []string{one}
	} else if json.Unmarshal(req.Input, &texts) != nil {
		writeRouterError(w, fmt.Errorf("%w: input must be a string or an array of strings", ErrInvalidRequest), log)
		return
	}
	if req.EncodingFormat != "" && req.EncodingFormat != "float" && req.EncodingFormat != "base64" {
		writeRouterError(w, fmt.Errorf("%w: encoding_format must be float or base64", ErrInvalidRequest), log)
		return
	}
	vectors, provider, err := h.Router.Embed(r.Context(), req.Model, texts)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	log.provider = provider
	type item struct {
		Object    string `json:"object"`
		Index     int    `json:"index"`
		Embedding any    `json:"embedding"`
	}
	data := make([]item, len(vectors))
	for i, v := range vectors {
		data[i] = item{Object: "embedding", Index: i, Embedding: v}
		if req.EncodingFormat == "base64" {
			raw := make([]byte, 4*len(v))
			for j, f := range v {
				binary.LittleEndian.PutUint32(raw[4*j:], math.Float32bits(f))
			}
			data[i].Embedding = base64.StdEncoding.EncodeToString(raw)
		}
	}
	log.status = http.StatusOK
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"object": "list", "data": data, "model": req.Model,
		"usage": map[string]int{"prompt_tokens": 0, "total_tokens": 0},
	})
}

func (h *HTTP) chat(w http.ResponseWriter, r *http.Request, log *requestLog) {
	body, err := readBody(w, r)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	var req struct {
		Model         string `json:"model"`
		Stream        bool   `json:"stream"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	// Router.Chat validates the request; this only reads what the reply's
	// framing depends on.
	_ = json.Unmarshal(body, &req)
	log.model, log.stream = req.Model, req.Stream
	reply, err := h.Router.Chat(r.Context(), body)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	log.provider, log.status = reply.Provider, http.StatusOK
	if reply.Stream != nil {
		defer reply.Stream.Close()
		writeEventStreamHeaders(w)
		if _, err := io.Copy(flushWriter{w, http.NewResponseController(w)}, reply.Stream); err != nil {
			log.err = fmt.Errorf("relay chat stream: %w", err)
		}
		return
	}
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(reply.Body)
		return
	}
	var stream bytes.Buffer
	if err := writeCompletionAsStream(&stream, reply.Body, req.StreamOptions.IncludeUsage); err != nil {
		log.status, log.err = http.StatusBadGateway, err
		writeAPIError(w, http.StatusBadGateway, "api_error", "", err.Error())
		return
	}
	writeEventStreamHeaders(w)
	_, _ = w.Write(stream.Bytes())
}

func (h *HTTP) decide(w http.ResponseWriter, r *http.Request, log *requestLog) {
	body, err := readBody(w, r)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &req) // Router.Decide validates the request
	log.model = req.Model
	reply, err := h.Router.Decide(r.Context(), body)
	if err != nil {
		writeRouterError(w, err, log)
		return
	}
	log.provider, log.status = reply.Provider, http.StatusOK
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(reply.Body)
}

func writeEventStreamHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

// flushWriter sends each chunk of a relayed event stream as it arrives.
type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

// writeCompletionAsStream renders a complete chat.completion as the event
// stream a streaming request expects: the whole message as one delta per
// choice, then each choice's finish_reason, then usage when requested, then
// [DONE]. Every event is one JSON-encoded line, so nothing in the model's
// text can end the stream early or forge an event.
func writeCompletionAsStream(w io.Writer, completion []byte, includeUsage bool) error {
	var c struct {
		ID                string          `json:"id"`
		Created           int64           `json:"created"`
		Model             string          `json:"model"`
		SystemFingerprint json.RawMessage `json:"system_fingerprint,omitempty"`
		Choices           []struct {
			Index        int                        `json:"index"`
			Message      map[string]json.RawMessage `json:"message"`
			Logprobs     json.RawMessage            `json:"logprobs,omitempty"`
			FinishReason json.RawMessage            `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage,omitempty"`
	}
	if err := json.Unmarshal(completion, &c); err != nil {
		return fmt.Errorf("chat completion is not a JSON object: %w", err)
	}
	type choice struct {
		Index        int                        `json:"index"`
		Delta        map[string]json.RawMessage `json:"delta"`
		Logprobs     json.RawMessage            `json:"logprobs,omitempty"`
		FinishReason json.RawMessage            `json:"finish_reason"`
	}
	null := json.RawMessage("null")
	event := func(choices []choice, usage json.RawMessage) error {
		chunk := map[string]any{"id": c.ID, "object": "chat.completion.chunk", "created": c.Created, "model": c.Model, "choices": choices}
		if len(c.SystemFingerprint) > 0 {
			chunk["system_fingerprint"] = c.SystemFingerprint
		}
		if includeUsage {
			chunk["usage"] = usage
		}
		data, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "data: %s\n\n", data)
		return err
	}
	deltas := make([]choice, len(c.Choices))
	finishes := make([]choice, len(c.Choices))
	for i, ch := range c.Choices {
		delta := make(map[string]json.RawMessage, len(ch.Message))
		for k, v := range ch.Message {
			if string(v) != "null" {
				delta[k] = v
			}
		}
		// A streamed tool call carries its position in the message.
		if raw, ok := delta["tool_calls"]; ok {
			var calls []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &calls); err != nil {
				return fmt.Errorf("chat completion tool_calls: %w", err)
			}
			for j := range calls {
				calls[j]["index"], _ = json.Marshal(j)
			}
			delta["tool_calls"], _ = json.Marshal(calls)
		}
		deltas[i] = choice{Index: ch.Index, Delta: delta, Logprobs: ch.Logprobs, FinishReason: null}
		finish := ch.FinishReason
		if len(finish) == 0 {
			finish = null
		}
		finishes[i] = choice{Index: ch.Index, Delta: map[string]json.RawMessage{}, FinishReason: finish}
	}
	if err := event(deltas, null); err != nil {
		return err
	}
	if err := event(finishes, null); err != nil {
		return err
	}
	if includeUsage {
		usage := c.Usage
		if len(usage) == 0 {
			usage = null
		}
		if err := event([]choice{}, usage); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "data: [DONE]\n\n")
	return err
}

// ServeKeysAdmin manages named keys (daemon token): GET lists them, POST
// {"name"} creates one and returns its secret once, DELETE ?name= revokes.
func (h *HTTP) ServeKeysAdmin(w http.ResponseWriter, r *http.Request) {
	credential, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if caller, ok := h.Keys.Authenticate(credential); !ok || caller.Kind != "daemon" {
		writeJSONResponse(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := h.Keys.List()
		if err != nil {
			slog.Error("inference key list failed", "error", err)
			writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if list == nil {
			list = []KeyInfo{}
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{"keys": list})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		info, secret, err := h.Keys.Create(req.Name)
		if err != nil {
			status := http.StatusBadRequest
			if !errors.Is(err, ErrKeyExists) && keyName.MatchString(req.Name) {
				status = http.StatusInternalServerError
				slog.Error("inference key create failed", "key", req.Name, "error", err)
			}
			writeJSONResponse(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{"key": info, "secret": secret})
	case http.MethodDelete:
		ok, err := h.Keys.Revoke(r.URL.Query().Get("name"))
		if err != nil {
			slog.Error("inference key revoke failed", "error", err)
			writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSONResponse(w, http.StatusNotFound, map[string]string{"error": "no such key"})
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]bool{"revoked": true})
	default:
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
