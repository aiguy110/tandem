package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/elicitation"
)

const (
	// maxInputRounds bounds how often one call may come back with questions.
	maxInputRounds  = 8
	mcpReplyTimeout = 30 * time.Second
	// mcpKeepAlive is shorter than common idle timeouts of HTTP clients.
	mcpKeepAlive = 15 * time.Second
)

var (
	errServerWithdrew = errors.New("the MCP server withdrew its question")
	errAnswerLost     = errors.New("the user's answer could not be delivered to the MCP server")
)

// questions puts MCP servers' questions to one session's user.
type questions struct {
	ask       func(ctx context.Context, reqID string, request elicitation.Request) (elicitation.Answer, error)
	keepAlive time.Duration

	mu    sync.Mutex
	calls map[string]*exchange
}

func (q *questions) track(key string, x *exchange) (release func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.calls == nil {
		q.calls = map[string]*exchange{}
	}
	q.calls[key] = x
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.calls[key] == x {
			delete(q.calls, key)
		}
	}
}

// withdraw takes back the open questions of a call the agent cancelled.
func (q *questions) withdraw(key string) {
	q.mu.Lock()
	x := q.calls[key]
	q.mu.Unlock()
	if x != nil {
		x.log.Info("sandbox MCP call cancelled by the agent")
		x.withdraw()
	}
}

// callKey names a running request. IDs are only unique per client, and one
// sandbox can run several.
func (p *MCPProxy) callKey(header http.Header, id json.RawMessage) string {
	return p.Name + "\x00" + header.Get(headerSession) + "\x00" + string(id)
}

// exchange is one request of the agent, with everything the server asks
// before it answers.
type exchange struct {
	p      *MCPProxy
	log    *slog.Logger
	id     json.RawMessage // the agent's; empty for a notification
	method string
	header http.Header // of requests to the server
	out    *agentReply

	ctx    context.Context
	cancel context.CancelCauseFunc
	// asking ends when the questions are moot but the exchange may go on.
	asking   context.Context
	withdraw context.CancelFunc

	// Used only by the goroutine that reads the server's messages.
	open      map[string]context.CancelCauseFunc
	responded bool
	retried   bool
}

func (p *MCPProxy) exchange(w http.ResponseWriter, r *http.Request, msg rpcRequest, header http.Header, log *slog.Logger) *exchange {
	x := &exchange{p: p, log: log, id: msg.ID, method: msg.Method, header: header, open: map[string]context.CancelCauseFunc{},
		out: &agentReply{w: w, id: msg.ID, events: strings.Contains(r.Header.Get("Accept"), "text/event-stream")}}
	x.ctx, x.cancel = context.WithCancelCause(r.Context())
	x.asking, x.withdraw = context.WithCancel(x.ctx)
	return x
}

type inputRequired struct {
	InputRequests map[string]struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	} `json:"inputRequests"`
	RequestState json.RawMessage `json:"requestState"`
}

// answeredCall repeats a call with the answers to its server's questions.
type answeredCall struct {
	toolCall
	InputResponses map[string]any  `json:"inputResponses,omitempty"`
	RequestState   json.RawMessage `json:"requestState,omitempty"`
}

// run sends msg and gives the agent the outcome. A server of protocol
// 2026-07-28 asks by ending the call with its questions; the call is then
// repeated with the answers until the server is satisfied.
func (x *exchange) run(msg rpcRequest, call toolCall) {
	defer x.cancel(nil)
	if q := x.p.questions; q != nil && len(x.id) > 0 {
		defer q.track(x.p.callKey(x.header, x.id), x)()
		defer x.out.keepAlive(q.keepAlive)()
	}
	for round := 0; ; round++ {
		body, err := json.Marshal(msg)
		if err != nil {
			x.out.abort("request could not be encoded")
			return
		}
		needed := x.send(http.MethodPost, body)
		if needed == nil {
			return
		}
		if round == maxInputRounds {
			x.log.Warn("sandbox MCP server keeps asking", "tool", call.Name, "rounds", round)
			x.out.fail(codeInternal, fmt.Sprintf("the MCP server still asked for input after %d rounds", round))
			return
		}
		responses, err := x.answer(needed)
		if err != nil {
			if x.ctx.Err() == nil {
				x.log.Warn("sandbox MCP call failed for lack of input", "tool", call.Name, "error", err)
				x.out.fail(codeInternal, err.Error())
			}
			return
		}
		// A retry is a request of its own, so it needs its own ID.
		msg.ID, _ = json.Marshal("tandem-" + rand.Text())
		msg.Params, _ = json.Marshal(answeredCall{toolCall: call, InputResponses: responses, RequestState: needed.RequestState})
		x.retried = true
		x.log.Info("sandbox MCP call repeated with input", "tool", call.Name, "round", round+1, "answers", len(responses))
	}
}

// send makes one request and passes the answer on, unless that is a demand
// for input, which it returns.
func (x *exchange) send(method string, body []byte) *inputRequired {
	resp, err := x.p.do(x.ctx, method, body, x.header, x.log)
	if err != nil {
		x.out.abort(err.Error())
		return nil
	}
	defer resp.Body.Close()
	if session := resp.Header.Get(headerSession); session != "" {
		x.out.w.Header().Set(headerSession, session)
		x.header.Set(headerSession, session)
	}
	contentType := resp.Header.Get("Content-Type")
	if media, _, _ := mime.ParseMediaType(contentType); media == "text/event-stream" {
		return x.stream(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponse+1))
	if err == nil && len(raw) > maxMCPResponse {
		err = errors.New("response is too large")
	}
	if err != nil {
		if x.ctx.Err() == nil {
			x.log.Warn("sandbox MCP response unreadable", "error", err)
		}
		x.out.abort("MCP server's response could not be read")
		return nil
	}
	if resp.StatusCode >= 300 && x.retried {
		// Neither the status nor the retry's ID means anything to the agent.
		var msg map[string]json.RawMessage
		if json.Unmarshal(raw, &msg) == nil && bytes.HasPrefix(msg["error"], []byte("{")) {
			x.out.message(rpcReply(x.id, "error", msg["error"]))
			return nil
		}
		x.out.fail(codeInternal, fmt.Sprintf("MCP server answered with status %d", resp.StatusCode))
		return nil
	}
	if len(x.id) == 0 || resp.StatusCode >= 300 || len(bytes.TrimSpace(raw)) == 0 {
		x.out.raw(resp.StatusCode, contentType, raw)
		return nil
	}
	forward, needed, err := x.receive(raw)
	if err == nil && needed == nil && !x.responded {
		err = errors.New("not a response")
	}
	if err != nil {
		x.log.Warn("sandbox MCP response unreadable", "method", x.method, "error", err)
		x.out.abort("MCP server returned an unusable response: " + err.Error())
		return nil
	}
	if needed == nil {
		x.out.message(forward)
	}
	return needed
}

// stream passes a server's event stream on, message by message. Questions in
// it are asked on the side, so other messages keep flowing.
func (x *exchange) stream(resp *http.Response) (needed *inputRequired) {
	x.out.begin(resp.StatusCode)
	var problem error
	err := readEvents(resp.Body, func(data []byte) bool {
		if data == nil {
			x.out.comment()
			return true
		}
		messages := []json.RawMessage{data}
		if data[0] == '[' { // a batch, which protocol 2025-03-26 allows
			if problem = json.Unmarshal(data, &messages); problem != nil {
				return false
			}
		}
		for _, raw := range messages {
			var forward []byte
			if forward, needed, problem = x.receive(raw); problem != nil || needed != nil {
				return false
			}
			if forward != nil {
				x.out.message(forward)
			}
		}
		return true
	})
	switch {
	case needed != nil || len(x.id) == 0:
	case problem != nil:
		x.log.Warn("sandbox MCP response unreadable", "method", x.method, "error", problem)
		x.out.fail(codeInternal, "MCP server returned an unusable response: "+problem.Error())
	case x.responded:
	case errors.Is(context.Cause(x.ctx), errAnswerLost):
		x.out.fail(codeInternal, errAnswerLost.Error())
	case x.ctx.Err() != nil: // the agent hung up
	default:
		x.log.Warn("sandbox MCP stream ended without a result", "method", x.method, "error", err)
		x.out.fail(codeInternal, "the MCP server closed the stream without a result")
	}
	return needed
}

// readEvents calls visit with the data of each server-sent event, or nil for
// one without any (a sign of life), until it returns false. The data is only
// valid during the call.
func readEvents(body io.Reader, visit func(data []byte) bool) error {
	scan := bufio.NewScanner(body)
	scan.Buffer(nil, maxMCPResponse)
	var data []byte
	flush := func() bool {
		message := bytes.TrimSpace(data)
		data = data[:0]
		if len(message) == 0 {
			return visit(nil)
		}
		return visit(message)
	}
	for scan.Scan() {
		line := scan.Bytes()
		if len(line) == 0 {
			if !flush() {
				return nil
			}
		} else if line[0] == ':' {
			if !visit(nil) {
				return nil
			}
		} else if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(data)+len(value) > maxMCPResponse {
				return bufio.ErrTooLong
			}
			// The newline that joins data lines is whitespace in JSON.
			data = append(append(data, value...), '\n')
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if len(data) > 0 {
		flush()
	}
	return nil
}

// receive handles one message from the server and returns what of it the
// agent may see, if anything.
func (x *exchange) receive(raw []byte) (forward []byte, needed *inputRequired, err error) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, nil, err
	}
	if msg["method"] != nil {
		var method string
		if err := json.Unmarshal(msg["method"], &method); err != nil {
			return nil, nil, err
		}
		if id := msg["id"]; id != nil {
			x.request(id, method, msg["params"])
			return nil, nil, nil
		}
		if x.notified(method, msg["params"]) {
			return nil, nil, nil
		}
		return raw, nil, nil
	}
	if msg["result"] == nil && msg["error"] == nil {
		return nil, nil, errors.New("neither a request nor a response")
	}
	x.responded = true
	var result struct {
		ResultType string `json:"resultType"`
	}
	if msg["result"] != nil && json.Unmarshal(msg["result"], &result) == nil && result.ResultType == "input_required" {
		if x.method != methodCall {
			return nil, nil, fmt.Errorf("it asks for input on %s", x.method)
		}
		needed = &inputRequired{}
		if err := json.Unmarshal(msg["result"], needed); err != nil {
			return nil, nil, errors.New("it asks for input in an unknown form")
		}
		if string(needed.RequestState) == "null" {
			needed.RequestState = nil
		}
		if len(needed.InputRequests) == 0 && needed.RequestState == nil {
			return nil, nil, errors.New("it asks for input without saying which")
		}
		x.responded = false
		return nil, needed, nil
	}
	x.withdraw()
	filtered := msg["result"] != nil && (x.method == methodList || x.method == methodDiscover)
	if !filtered && !x.retried {
		return raw, nil, nil
	}
	if filtered {
		if x.method == methodList {
			err = x.p.filterTools(msg)
		} else {
			err = filterDiscovery(msg)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	msg["id"] = x.id
	forward, err = json.Marshal(msg)
	return forward, nil, err
}

// request answers a request of the server's. None reaches the agent.
func (x *exchange) request(id json.RawMessage, method string, params json.RawMessage) {
	header := http.Header{"Accept": {"application/json, text/event-stream"}}
	for _, name := range []string{headerSession, headerVersion} {
		if value := x.header.Get(name); value != "" {
			header.Set(name, value)
		}
	}
	switch {
	case method == "ping":
		go x.reply(header, id, "result", struct{}{})
	case method == methodElicit && x.p.questions != nil:
		request, err := x.p.question(params)
		if err != nil {
			x.log.Warn("sandbox MCP question refused", "error", err)
			go x.reply(header, id, "error", rpcError{codeInvalidParams, err.Error()})
			return
		}
		ctx, cancel := context.WithCancelCause(x.asking)
		x.open[string(id)] = cancel
		go func() {
			defer cancel(nil)
			answer, err := x.ask(ctx, request)
			if errors.Is(context.Cause(ctx), errServerWithdrew) {
				return // a cancelled request gets no response
			}
			if err != nil {
				answer = elicitation.Answer{Action: elicitation.ActionCancel}
			}
			if !x.reply(header, id, "result", answer.Result()) && err == nil {
				// The server would go on waiting for it.
				x.cancel(errAnswerLost)
			}
		}()
	default:
		x.log.Warn("sandbox MCP server request refused", "method", method)
		go x.reply(header, id, "error", rpcError{codeUnknownMethod, "method not supported by this client"})
	}
}

// reply sends the server a response. It outlives the agent's request, so that
// a question gets its `cancel` when the agent is gone.
func (x *exchange) reply(header http.Header, id json.RawMessage, key string, value any) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(x.ctx), mcpReplyTimeout)
	defer cancel()
	resp, err := x.p.do(ctx, http.MethodPost, rpcReply(id, key, value), header, x.log)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 300
}

// notified handles the notifications meant for the gateway and reports
// whether the agent should not get this one.
func (x *exchange) notified(method string, raw json.RawMessage) bool {
	switch method {
	case methodCancelled:
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(raw, &params) != nil {
			return false
		}
		cancel := x.open[string(params.RequestID)]
		if cancel == nil {
			return false
		}
		x.log.Info("sandbox MCP question withdrawn by the server")
		cancel(errServerWithdrew)
		return true
	case methodProgress:
		x.out.progressed(raw)
	}
	return false
}

// question reads the params of an elicitation/create request.
func (p *MCPProxy) question(raw json.RawMessage) (elicitation.Request, error) {
	var params struct {
		Mode            string          `json:"mode"`
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requestedSchema"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return elicitation.Request{}, errors.New("invalid elicitation/create params")
	}
	if params.Mode != "" && params.Mode != "form" {
		return elicitation.Request{}, fmt.Errorf("elicitation mode %q is not supported", params.Mode)
	}
	if params.Message == "" {
		return elicitation.Request{}, errors.New("elicitation/create has no message")
	}
	fields, err := elicitation.ParseSchema(params.RequestedSchema)
	if err != nil {
		return elicitation.Request{}, err
	}
	return elicitation.Request{Server: p.Name, Message: params.Message, Fields: fields}, nil
}

func (x *exchange) ask(ctx context.Context, request elicitation.Request) (elicitation.Answer, error) {
	reqID := "mcp-" + strings.ToLower(rand.Text())
	log := x.log.With("req_id", reqID)
	started := time.Now()
	x.out.wait(1)
	defer x.out.wait(-1)
	log.Info("sandbox MCP question raised", "fields", len(request.Fields))
	answer, err := x.p.questions.ask(ctx, reqID, request)
	waited := time.Since(started).Milliseconds()
	if err != nil {
		log.Warn("sandbox MCP question ended without an answer", "error", err, "cause", context.Cause(ctx), "waited_ms", waited)
		return answer, err
	}
	log.Info("sandbox MCP question answered", "action", answer.Action, "waited_ms", waited)
	return answer, nil
}

// answer gets the input a server demands, one question at a time. Nothing is
// asked unless all of it can be provided.
func (x *exchange) answer(needed *inputRequired) (map[string]any, error) {
	names := slices.Sorted(maps.Keys(needed.InputRequests))
	requests := make([]elicitation.Request, len(names))
	for i, name := range names {
		input := needed.InputRequests[name]
		if input.Method != methodElicit || x.p.questions == nil {
			return nil, fmt.Errorf("the MCP server asked for input this sandbox cannot give: %s", input.Method)
		}
		var err error
		if requests[i], err = x.p.question(input.Params); err != nil {
			return nil, fmt.Errorf("the MCP server asked a question that cannot be shown: %w", err)
		}
	}
	if len(names) > 0 && x.out.events {
		x.out.begin(http.StatusOK) // the keepalives need a stream
	}
	responses := make(map[string]any, len(names))
	for i, name := range names {
		answer, err := x.ask(x.asking, requests[i])
		if err != nil {
			return nil, errors.New("the MCP server's question to the user ended without an answer")
		}
		responses[name] = answer.Result()
	}
	return responses, nil
}

// agentReply is the HTTP response to the agent: plain until something needs
// a stream.
type agentReply struct {
	w      http.ResponseWriter
	id     json.RawMessage
	token  json.RawMessage // the agent's progress token, if any
	events bool            // the agent accepts a stream

	mu       sync.Mutex
	begun    bool
	waiting  int // open questions
	progress float64
}

// begin starts an event stream, unless one is open.
func (a *agentReply) begin(status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun {
		return
	}
	a.begun = true
	a.w.Header().Set("Content-Type", "text/event-stream")
	a.w.WriteHeader(status)
	_ = http.NewResponseController(a.w).Flush()
}

// message sends a JSON-RPC message, which ends a plain response.
func (a *agentReply) message(raw []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.begun {
		a.w.Header().Set("Content-Type", "application/json")
		_, _ = a.w.Write(raw)
		return
	}
	a.eventLocked(raw)
}

func (a *agentReply) eventLocked(raw []byte) {
	var event bytes.Buffer
	event.Grow(len(raw) + 32)
	event.WriteString("event: message\ndata: ")
	if json.Compact(&event, raw) != nil {
		return // not reached: every message was decoded or encoded here
	}
	event.WriteString("\n\n")
	_, _ = a.w.Write(event.Bytes())
	_ = http.NewResponseController(a.w).Flush()
}

// raw passes a response on that is no message for the agent to act on.
func (a *agentReply) raw(status int, contentType string, body []byte) {
	if contentType != "" {
		a.w.Header().Set("Content-Type", contentType)
	}
	a.w.WriteHeader(status)
	_, _ = a.w.Write(body)
}

// fail ends the request with a JSON-RPC error.
func (a *agentReply) fail(code int, message string) {
	if len(a.id) > 0 {
		a.message(rpcReply(a.id, "error", rpcError{code, message}))
	}
}

// abort ends the request with an HTTP error while that is still possible.
func (a *agentReply) abort(message string) {
	a.mu.Lock()
	begun := a.begun
	a.mu.Unlock()
	if begun {
		a.fail(codeInternal, message)
		return
	}
	writeError(a.w, http.StatusBadGateway, message)
}

func (a *agentReply) comment() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.commentLocked()
}

func (a *agentReply) commentLocked() {
	_, _ = io.WriteString(a.w, ": keepalive\n\n")
	_ = http.NewResponseController(a.w).Flush()
}

func (a *agentReply) wait(change int) {
	a.mu.Lock()
	a.waiting += change
	a.mu.Unlock()
}

func (a *agentReply) progressed(raw json.RawMessage) {
	var params struct {
		Progress float64 `json:"progress"`
	}
	if json.Unmarshal(raw, &params) == nil {
		a.mu.Lock()
		a.progress = max(a.progress, params.Progress)
		a.mu.Unlock()
	}
}

// keepAlive keeps the agent's client waiting while the user is asked, until
// the returned function is called.
func (a *agentReply) keepAlive(every time.Duration) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				a.pulse()
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// pulse shows the connection is alive and, if the agent asked for progress,
// that the call is: many clients restart their deadline on that.
func (a *agentReply) pulse() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == 0 || !a.begun {
		return
	}
	a.commentLocked()
	if len(a.token) == 0 {
		return
	}
	// Progress must grow, and the server's own next step must exceed this.
	a.progress = math.Nextafter(a.progress, math.Inf(1))
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": methodProgress, "params": map[string]any{
		"progressToken": a.token, "progress": a.progress, "message": "Waiting for the user"}})
	if err == nil {
		a.eventLocked(raw)
	}
}
