package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
)

const (
	askForm = `{"mode":"form","message":"Delete ticket 7?","requestedSchema":{"type":"object","properties":{"sure":{"type":"boolean"}},"required":["sure"]}}`
	callOne = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"n":7}}}`
	// modernMeta is what an agent of protocol 2026-07-28 sends, claiming more than it may.
	modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"sampling":{},"elicitation":{"url":{}}},"progressToken":"p"}`
)

type mcpMessage struct {
	ID     json.RawMessage            `json:"id"`
	Method string                     `json:"method"`
	Params map[string]json.RawMessage `json:"params"`
	Result map[string]any             `json:"result"`
	Error  *rpcError                  `json:"error"`
	header http.Header
}

// mcpLab runs a gateway in front of an upstream server.
type mcpLab struct {
	t       *testing.T
	url     string
	asked   chan elicitation.Request
	answers chan elicitation.Answer
	expired chan struct{}
	// replies are the JSON-RPC responses the upstream got.
	replies chan mcpMessage
}

func newMCPLab(t *testing.T, serve func(w http.ResponseWriter, r *http.Request, msg mcpMessage)) *mcpLab {
	l := &mcpLab{t: t, asked: make(chan elicitation.Request, 9), answers: make(chan elicitation.Answer, 9),
		expired: make(chan struct{}, 9), replies: make(chan mcpMessage, 9)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var msg mcpMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Errorf("upstream got %s", raw)
		}
		msg.header = r.Header
		if msg.Method == "" {
			w.WriteHeader(http.StatusAccepted)
			l.replies <- msg
			return
		}
		serve(w, r, msg)
	}))
	t.Cleanup(upstream.Close)
	q := &questions{keepAlive: 5 * time.Millisecond, ask: func(ctx context.Context, _ string, request elicitation.Request) (elicitation.Answer, error) {
		l.asked <- request
		select {
		case answer := <-l.answers:
			return answer, nil
		case <-ctx.Done():
			l.expired <- struct{}{}
			return elicitation.Answer{}, ctx.Err()
		}
	}}
	gateway := httptest.NewServer(&Gateway{SessionID: "mine", MCP: map[string]*MCPProxy{"desk": {Name: "desk",
		Server: config.SandboxMCPServer{URL: upstream.URL, Tools: []string{"read"}}, questions: q}}})
	t.Cleanup(gateway.Close)
	l.url = gateway.URL + MCPPath + "desk"
	return l
}

func (l *mcpLab) post(ctx context.Context, body string) *http.Response {
	l.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, l.url, strings.NewReader(body))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", "up-1")
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (l *mcpLab) text(body string) string {
	l.t.Helper()
	raw, err := io.ReadAll(l.post(l.t.Context(), body).Body)
	if err != nil {
		l.t.Fatal(err)
	}
	return string(raw)
}

func next[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func event(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
	_ = http.NewResponseController(w).Flush()
}

func stream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
}

func TestMCPQuestionInStream(t *testing.T) {
	for _, answer := range []elicitation.Answer{
		{Action: elicitation.ActionAccept, Content: map[string]any{"sure": true}},
		{Action: elicitation.ActionDecline},
	} {
		t.Run(answer.Action, func(t *testing.T) {
			var l *mcpLab
			answered := make(chan mcpMessage, 1)
			l = newMCPLab(t, func(w http.ResponseWriter, r *http.Request, msg mcpMessage) {
				stream(w)
				event(w, `{"jsonrpc":"2.0","id":"q1","method":"elicitation/create","params":`+askForm+`}`)
				event(w, `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"still here"}}`)
				answered <- next(t, l.replies, "the answer")
				event(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
			})
			body := strings.Replace(callOne, `"name"`, `"_meta":{"progressToken":"p"},"name"`, 1)
			lines := bufio.NewScanner(l.post(t.Context(), body).Body)
			seen := ""
			until := func(want string) {
				t.Helper()
				for !strings.Contains(seen, want) {
					if !lines.Scan() {
						t.Fatalf("no %s in %s", want, seen)
					}
					seen += lines.Text() + "\n"
				}
			}
			// The stream keeps flowing, and alive, while the user is asked.
			until("still here")
			until(`"progressToken":"p"`)
			request := next(t, l.asked, "the question")
			if request.Server != "desk" || request.Inferred || request.Message != "Delete ticket 7?" || len(request.Fields) != 1 {
				t.Errorf("asked %+v", request)
			}
			l.answers <- answer
			until(`"result"`)
			for lines.Scan() {
				seen += lines.Text() + "\n"
			}
			if strings.Contains(seen, "elicitation") || strings.Contains(seen, "Delete ticket") {
				t.Errorf("the agent saw the question: %s", seen)
			}
			got := <-answered
			if string(got.ID) != `"q1"` || got.Result["action"] != answer.Action || got.header.Get("Mcp-Session-Id") != "up-1" || got.header.Get("Mcp-Protocol-Version") != "2025-11-25" {
				t.Errorf("upstream got %+v", got)
			}
			content, _ := got.Result["content"].(map[string]any)
			if (answer.Action == elicitation.ActionAccept) != (content["sure"] == true) {
				t.Errorf("content = %v", got.Result["content"])
			}
		})
	}
}

func TestMCPServerRequestsThatAreRefused(t *testing.T) {
	for request, code := range map[string]int{
		`"method":"elicitation/create","params":{"mode":"url","message":"Sign in","url":"https://example.com"}`:                           codeInvalidParams,
		`"method":"elicitation/create","params":{"message":"m","requestedSchema":{"type":"object","properties":{"a":{"type":"object"}}}}`: codeInvalidParams,
		`"method":"elicitation/create","params":{"requestedSchema":{"type":"object","properties":{}}}`:                                    codeInvalidParams,
		`"method":"sampling/createMessage","params":{}`:                                                                                   codeUnknownMethod,
	} {
		var l *mcpLab
		l = newMCPLab(t, func(w http.ResponseWriter, _ *http.Request, _ mcpMessage) {
			stream(w)
			event(w, `{"jsonrpc":"2.0","id":5,`+request+`}`)
			if got := next(t, l.replies, "the refusal"); got.Error == nil || got.Error.Code != code {
				t.Errorf("%s: upstream got %+v", request, got)
			}
			event(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		})
		if body := l.text(callOne); !strings.Contains(body, `"result"`) || strings.Contains(body, `"method"`) {
			t.Errorf("%s: agent got %s", request, body)
		}
		if len(l.asked) != 0 {
			t.Errorf("%s: the user was asked", request)
		}
	}
}

func TestMCPQuestionEndsWithTheCall(t *testing.T) {
	setup := func(t *testing.T) (*mcpLab, context.CancelFunc) {
		l := newMCPLab(t, func(w http.ResponseWriter, r *http.Request, msg mcpMessage) {
			if msg.Method != "tools/call" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			stream(w)
			event(w, `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":`+askForm+`}`)
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(t.Context())
		l.post(ctx, callOne)
		next(t, l.asked, "the question")
		return l, cancel
	}
	check := func(t *testing.T, l *mcpLab) {
		next(t, l.expired, "the card's withdrawal")
		if got := next(t, l.replies, "the cancellation"); got.Result["action"] != "cancel" || string(got.ID) != "9" {
			t.Errorf("upstream got %+v", got)
		}
	}
	t.Run("agent disconnects", func(t *testing.T) {
		l, disconnect := setup(t)
		disconnect()
		check(t, l)
	})
	t.Run("agent cancels", func(t *testing.T) {
		l, disconnect := setup(t)
		defer disconnect()
		l.text(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
		check(t, l)
	})
}

func TestMCPServerWithdrawsQuestion(t *testing.T) {
	var l *mcpLab
	l = newMCPLab(t, func(w http.ResponseWriter, _ *http.Request, _ mcpMessage) {
		stream(w)
		event(w, `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":`+askForm+`}`)
		next(t, l.asked, "the question")
		event(w, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}`)
		next(t, l.expired, "the card's withdrawal")
	})
	if body := l.text(callOne); strings.Contains(body, "cancelled") || !strings.Contains(body, "without a result") {
		t.Errorf("agent got %s", body)
	}
	if len(l.replies) != 0 {
		t.Error("answered a cancelled request")
	}
}

func TestMCPAgentCannotAnswer(t *testing.T) {
	l := newMCPLab(t, func(w http.ResponseWriter, _ *http.Request, msg mcpMessage) {
		t.Errorf("reached the server: %+v", msg)
	})
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":"q1","result":{"action":"accept","content":{"sure":true}}}`,
		`{"jsonrpc":"2.0","id":"q1","error":{"code":1,"message":"no"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","inputResponses":{"q":{"action":"accept"}}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","RequestState":"s"}}`,
	} {
		if got := l.text(body); !strings.Contains(got, "refused") {
			t.Errorf("%s answered %s", body, got)
		}
	}
	if len(l.replies) != 0 {
		t.Error("a reply reached the server")
	}
}

func TestMCPDeclaresOnlyItsOwnCapabilities(t *testing.T) {
	const own = `{"elicitation":{"form":{}}}`
	l := newMCPLab(t, func(w http.ResponseWriter, r *http.Request, msg mcpMessage) {
		got := string(msg.Params["capabilities"])
		if msg.Method != "initialize" {
			var meta map[string]json.RawMessage
			_ = json.Unmarshal(msg.Params["_meta"], &meta)
			got = string(meta[metaCapabilities])
			if r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" || r.Header.Get("Mcp-Method") != msg.Method {
				t.Errorf("%s headers = %v", msg.Method, r.Header)
			}
		}
		if got != own {
			t.Errorf("%s declared %s", msg.Method, got)
		}
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"tools":{"listChanged":true},"resources":{}},"tools":[]}}`)
	})
	l.text(`{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"sampling":{},"roots":{}},"Capabilities":{"sampling":{}}}}`)
	l.text(`{"id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	if got := l.text(`{"id":1,"method":"server/discover","params":{` + modernMeta + `}}`); !strings.Contains(got, `"capabilities":{"tools":{}}`) {
		t.Errorf("discovered %s", got)
	}
}

func TestMCPInputRequired(t *testing.T) {
	round := 0
	ids := map[string]bool{}
	l := newMCPLab(t, func(w http.ResponseWriter, r *http.Request, msg mcpMessage) {
		round++
		if ids[string(msg.ID)] {
			t.Errorf("ID %s used twice", msg.ID)
		}
		ids[string(msg.ID)] = true
		if r.Header.Get("Mcp-Name") != "read" || r.Header.Get("Mcp-Method") != "tools/call" || string(msg.Params["arguments"]) != `{"n":7}` {
			t.Errorf("round %d: headers %v, params %s", round, r.Header, msg.Params)
		}
		reply := func(result string) { fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result) }
		answers, state := string(msg.Params["inputResponses"]), string(msg.Params["requestState"])
		w.Header().Set("Content-Type", "application/json")
		switch round {
		case 1:
			if answers != "" || state != "" {
				t.Errorf("first round carries %s %s", answers, state)
			}
			reply(`{"resultType":"input_required","requestState":"opaque","inputRequests":{"a":{"method":"elicitation/create","params":` + askForm + `},"b":{"method":"elicitation/create","params":` + askForm + `}}}`)
		case 2:
			if answers != `{"a":{"action":"accept","content":{"sure":true}},"b":{"action":"decline"}}` || state != `"opaque"` {
				t.Errorf("second round carries %s %s", answers, state)
			}
			reply(`{"resultType":"input_required","inputRequests":{"c":{"method":"elicitation/create","params":` + askForm + `}}}`)
		default:
			if answers != `{"c":{"action":"cancel"}}` || state != "" {
				t.Errorf("third round carries %s %s", answers, state)
			}
			reply(`{"resultType":"complete","content":[{"type":"text","text":"done"}]}`)
		}
	})
	l.answers <- elicitation.Answer{Action: elicitation.ActionAccept, Content: map[string]any{"sure": true}}
	l.answers <- elicitation.Answer{Action: elicitation.ActionDecline}
	l.answers <- elicitation.Answer{Action: elicitation.ActionCancel}
	got := l.text(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"n":7},` + modernMeta + `}}`)
	if round != 3 || !strings.Contains(got, `"done"`) || !strings.Contains(got, `"id":1`) {
		t.Errorf("after %d rounds the agent got %s", round, got)
	}
	for _, hidden := range []string{"input_required", "elicitation", "Delete", "opaque", "tandem-"} {
		if strings.Contains(got, hidden) {
			t.Errorf("the agent saw %s: %s", hidden, got)
		}
	}
}

func TestMCPInputThatCannotBeGiven(t *testing.T) {
	for result, want := range map[string]string{
		`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":` + askForm + `},"b":{"method":"sampling/createMessage"}}}`: "sampling/createMessage",
		`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":{"mode":"url","message":"m"}}}}`:                            "cannot be shown",
		`{"resultType":"input_required"}`:                    "without saying which",
		`{"resultType":"input_required","requestState":"s"}`: "after 8 rounds",
	} {
		l := newMCPLab(t, func(w http.ResponseWriter, _ *http.Request, _ mcpMessage) {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
		})
		if got := l.text(callOne); !strings.Contains(got, `error"`) || !strings.Contains(got, want) {
			t.Errorf("%s: agent got %s", result, got)
		}
		if len(l.asked) != 0 {
			t.Errorf("%s: the user was asked in vain", result)
		}
	}
}
