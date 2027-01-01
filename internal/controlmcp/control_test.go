package controlmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
)

func TestMCPHandshakeAndTakeoverBlocksUntilRelease(t *testing.T) {
	var released atomic.Bool
	var posted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", 401)
			return
		}
		switch r.Method {
		case http.MethodPost:
			if r.URL.Query().Get("sessionId") != "api-58" {
				http.Error(w, "agent", 400)
				return
			}
			posted.Store(true)
			_, _ = io.WriteString(w, `{"reqId":"tk_1"}`)
		case http.MethodGet:
			fmt.Fprintf(w, `{"resolved":%t}`, released.Load())
		}
	}))
	defer server.Close()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, inR, outW, Config{ControlURL: server.URL, Token: "secret", SessionID: "api-58", BrowserEnabled: true, PollInterval: 10 * time.Millisecond})
	}()
	responses := make(chan map[string]any, 8)
	go func() {
		s := bufio.NewScanner(outR)
		for s.Scan() {
			var v map[string]any
			if json.Unmarshal(s.Bytes(), &v) == nil {
				responses <- v
			}
		}
	}()
	send := func(line string) { _, _ = io.WriteString(inW, line+"\n") }
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	for range 2 {
		select {
		case <-responses:
		case <-time.After(time.Second):
			t.Fatal("MCP handshake timed out")
		}
	}
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"browser_request_takeover","arguments":{"reason":"log in"}}}`)
	deadline := time.Now().Add(time.Second)
	for !posted.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !posted.Load() {
		t.Fatal("takeover was not registered")
	}
	select {
	case got := <-responses:
		t.Fatalf("tool resolved before release: %#v", got)
	case <-time.After(50 * time.Millisecond):
	}
	released.Store(true)
	select {
	case got := <-responses:
		data, _ := json.Marshal(got)
		if !strings.Contains(string(data), "handed control back") {
			t.Fatalf("tool response = %s", data)
		}
	case <-time.After(time.Second):
		t.Fatal("tool did not resolve after release")
	}
	_ = inW.Close()
	_ = outW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not stop")
	}
}

// startTakeover runs the MCP server against a daemon stub whose GET status
// body comes from status, and issues one takeover call with id 7.
func startTakeover(t *testing.T, status func() string) (send func(string), responses chan map[string]any, polls *atomic.Int64) {
	t.Helper()
	polls = &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"reqId":"tk_1"}`)
			return
		}
		polls.Add(1)
		_, _ = io.WriteString(w, status())
	}))
	t.Cleanup(server.Close)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); _ = inW.Close(); _ = outW.Close() })
	go func() {
		_ = Run(ctx, inR, outW, Config{ControlURL: server.URL, Token: "secret", SessionID: "s", BrowserEnabled: true, PollInterval: 5 * time.Millisecond})
	}()
	responses = make(chan map[string]any, 8)
	go func() {
		s := bufio.NewScanner(outR)
		for s.Scan() {
			var v map[string]any
			if json.Unmarshal(s.Bytes(), &v) == nil {
				responses <- v
			}
		}
	}()
	send = func(line string) { _, _ = io.WriteString(inW, line+"\n") }
	send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"browser_request_takeover","arguments":{"reason":"log in"}}}`)
	return send, responses, polls
}

func TestTakeoverStopsPollingWhenClientCancels(t *testing.T) {
	send, responses, polls := startTakeover(t, func() string { return `{"resolved":false}` })
	deadline := time.Now().Add(time.Second)
	for polls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"reason":"turn cancelled"}}`)
	select {
	case <-responses:
	case <-time.After(time.Second):
		t.Fatal("cancelled takeover call did not finish")
	}
	settled := polls.Load()
	time.Sleep(50 * time.Millisecond)
	if polls.Load() != settled {
		t.Fatal("takeover kept polling after cancellation")
	}
}

func TestTakeoverReportsDismissal(t *testing.T) {
	_, responses, _ := startTakeover(t, func() string { return `{"resolved":true,"dismissed":true}` })
	select {
	case got := <-responses:
		data, _ := json.Marshal(got)
		if !strings.Contains(string(data), "dismissed") || !strings.Contains(string(data), `"error"`) {
			t.Fatalf("tool response = %s, want dismissal error", data)
		}
	case <-time.After(time.Second):
		t.Fatal("dismissed takeover did not finish")
	}
}

func TestRequestAttentionListedAndPostsSessionCard(t *testing.T) {
	type posted struct {
		path, auth string
		body       map[string]string
	}
	posts := make(chan posted, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := posted{path: r.URL.Path, auth: r.Header.Get("Authorization")}
		_ = json.NewDecoder(r.Body).Decode(&p.body)
		posts <- p
		_, _ = io.WriteString(w, `{"notificationId":"attention:api-58"}`)
	}))
	defer server.Close()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"request_attention","arguments":{"key":"aws-sso","title":"AWS SSO expired","message":"Run aws sso login."}}}` + "\n")
	var out strings.Builder
	// Browser tools are off: request_attention is listed regardless.
	if err := Run(context.Background(), in, &out, Config{ControlURL: server.URL, Token: "secret", SessionID: "api-58"}); err != nil {
		t.Fatal(err)
	}
	listed, called := false, ""
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Tools   []struct{ Name string } `json:"tools"`
				Content []struct{ Text string } `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("bad response %q: %v", line, err)
		}
		for _, tool := range resp.Result.Tools {
			listed = listed || tool.Name == AttentionTool
		}
		if resp.ID == 2 && len(resp.Result.Content) == 1 {
			called = resp.Result.Content[0].Text
		}
	}
	if !listed {
		t.Fatal("tools/list does not include request_attention")
	}
	if !strings.Contains(called, "notified") {
		t.Fatalf("tool result = %q", called)
	}
	got := <-posts
	if got.path != "/internal/attention" || got.auth != "Bearer secret" ||
		got.body["sessionId"] != "api-58" || got.body["key"] != "aws-sso" || got.body["title"] != "AWS SSO expired" || got.body["message"] != "Run aws sso login." {
		t.Fatalf("daemon got %+v", got)
	}
}

func TestRequestAttentionRefusesQuestions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a card was raised without its questions")
	}))
	defer server.Close()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_attention","arguments":{"title":"Pick","questions":[{"prompt":"Which?","options":["a","b"]}]}}}` + "\n")
	var out strings.Builder
	if err := Run(context.Background(), in, &out, Config{ControlURL: server.URL, Token: "secret", SessionID: "api-58"}); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out.String()), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error.Code != -32602 || !strings.Contains(resp.Error.Message, "question tool") {
		t.Fatalf("result = %s", out.String())
	}
}

func TestAttentionListTool(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != attention.ListPath || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("expected authenticated GET to %s, got %s %s", attention.ListPath, r.Method, r.URL)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		switch r.URL.RawQuery {
		case "":
			_, _ = io.WriteString(w, `{"items":[]}`)
		case "blocking=false&since=1734000000000&state=resolved":
			_, _ = io.WriteString(w, `{"items":[{"id":"session-card","kind":"request_attention","resolution":"dismissed"}]}`)
		default:
			t.Errorf("unexpected query %q", r.URL.RawQuery)
			http.Error(w, "invalid query", http.StatusBadRequest)
		}
	}))
	defer daemon.Close()

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"attention_list"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"attention_list","arguments":{"state":"resolved","since":1734000000000,"blocking":false}}}` + "\n" +
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"attention_list","arguments":{"blocking":"false"}}}` + "\n")
	var out strings.Builder
	if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	listed := false
	calls := map[int]string{}
	errorCode := 0
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Tools   []struct{ Name string } `json:"tools"`
				Content []struct{ Text string } `json:"content"`
			} `json:"result"`
			Error struct{ Code int } `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("bad response %q: %v", line, err)
		}
		switch resp.ID {
		case 1:
			for _, tool := range resp.Result.Tools {
				listed = listed || tool.Name == AttentionListTool
			}
		case 2, 3:
			if len(resp.Result.Content) != 1 {
				t.Fatalf("want one text result, got %s", line)
			}
			calls[resp.ID] = resp.Result.Content[0].Text
		case 4:
			errorCode = resp.Error.Code
		}
	}
	if !listed {
		t.Error("tools/list does not include attention_list without browser tools")
	}
	if calls[2] != `{"items":[]}` || calls[3] != `{"items":[{"id":"session-card","kind":"request_attention","resolution":"dismissed"}]}` {
		t.Errorf("MCP did not return daemon summaries: %v", calls)
	}
	if errorCode != -32602 {
		t.Errorf("invalid tool arguments got error %d, want -32602", errorCode)
	}
}

func TestVaultCreateTool(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/vault/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"status":"unlocked","requestId":"sr_1","login":{"name":"Shop","fields":["username","password"]}}`)
		case "/internal/secrets/status":
			_, _ = io.WriteString(w, `{"done":true,"denied":false,"grantId":"sg_1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	call := func(args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"vault_create","arguments":` + args + `}}` + "\n"
	}
	in := strings.NewReader(call(`{"origin":"https://shop.example","name":"Shop","username":"me","reason":"r"}`) +
		call(`{"origin":"https://shop.example","name":"Shop","username":"me","reason":"r","passwordLength":12,"passwordSymbols":""}`) +
		call(`{"origin":"https://shop.example","name":"Shop","reason":"r"}`))
	var out strings.Builder
	if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok", SessionID: "a1", BrowserEnabled: true, PollInterval: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, "sg_1") != 2 || strings.Count(got, "-32602") != 1 {
		t.Fatalf("replies = %s", got)
	}
	if len(bodies) != 2 {
		t.Fatalf("daemon saw %v", bodies)
	}
	// Calls run concurrently, so tell them apart by the rules they set. An
	// empty symbol list must arrive as one, not as "use the default".
	for _, body := range bodies {
		symbols, set := body["passwordSymbols"]
		if body["sessionId"] != "a1" || body["username"] != "me" || set != (body["passwordLength"] == float64(12)) || (set && symbols != "") {
			t.Errorf("body = %v", body)
		}
	}
}

func TestVaultCaptureAndFileTools(t *testing.T) {
	var mu sync.Mutex
	runs := 0
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/internal/vault/capture":
			if body["selector"] != "#copy" || body["copy"] != true || body["field"] != "Cert ID" {
				t.Errorf("capture body = %v", body)
			}
			_, _ = io.WriteString(w, `{"requestId":"sr_1","login":{"name":"Shop"}}`)
		case "/internal/vault/capture/run":
			mu.Lock()
			runs++
			first := runs == 1
			mu.Unlock()
			if body["grantId"] != "sg_1" {
				t.Errorf("run body = %v", body)
			}
			if first {
				_, _ = io.WriteString(w, `{"status":"locked","unlockRequestId":"sr_2"}`)
				return
			}
			_, _ = io.WriteString(w, `{"bytes":36}`)
		case "/internal/vault/file":
			_, _ = io.WriteString(w, `{"requestId":"sr_3","login":{"name":"Shop"}}`)
		case "/internal/secrets/status":
			_, _ = io.WriteString(w, `{"done":true,"grantId":"sg_1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"vault_capture","arguments":{"origin":"https://shop.example","itemId":"i1","field":"Cert ID","selector":"#copy","copy":true,"reason":"r"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"vault_file_request","arguments":{"origin":"https://shop.example","itemId":"i1","field":"Cert ID","path":".env","reason":"r"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vault_capture","arguments":{"origin":"https://shop.example","itemId":"i1","field":"Cert ID","reason":"r"}}}` + "\n")
	var out strings.Builder
	if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok", SessionID: "a1", BrowserEnabled: true, PollInterval: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if runs != 2 || !strings.Contains(got, "36-byte") || !strings.Contains(got, "{{TANDEM_SECRET:sg_1}}") || strings.Count(got, "-32602") != 1 {
		t.Fatalf("runs = %d, replies = %s", runs, got)
	}
}

func TestTurnReadIsOnlyForScriptRuns(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/internal/turns/read" || req["runId"] != "run-1" || req["sessionId"] != "s" || req["toolChars"] != float64(0) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"turn not found"}`)
			return
		}
		_, _ = io.WriteString(w, `{"sessionId":"s","promptId":"p","finalReply":"Done.","entries":[{"type":"reply","text":"Done."}]}`)
	}))
	defer daemon.Close()
	call := func(script bool, method, params string) string {
		var out strings.Builder
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}` + "\n")
		if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok", SessionID: "run-1", ScriptRun: script}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if strings.Contains(call(false, "tools/list", `{}`), `"turn_read"`) || !strings.Contains(call(true, "tools/list", `{}`), `"turn_read"`) {
		t.Error("turn_read must be listed for script runs only")
	}
	// A caller cannot pose as another run.
	if got := call(true, "tools/call", `{"name":"turn_read","arguments":{"runId":"run-2","sessionId":"s","promptId":"p","toolChars":0}}`); !strings.Contains(got, `"structuredContent":{`) || !strings.Contains(got, `"finalReply":"Done."`) {
		t.Errorf("turn_read = %s", got)
	}
	if got := call(true, "tools/call", `{"name":"turn_read","arguments":{"sessionId":"x","promptId":"p"}}`); !strings.Contains(got, "turn not found") || !strings.Contains(got, `"error"`) {
		t.Errorf("unknown turn = %s", got)
	}
	if got := call(true, "tools/call", `{"name":"turn_read","arguments":{"sessionId":1}}`); !strings.Contains(got, "-32602") {
		t.Errorf("bad arguments = %s", got)
	}
}

func TestNotificationPostUsesActiveScriptIdentity(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req attention.ScriptNotificationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
			r.URL.Path != attention.ScriptNotificationPath || req.RunID != "real-run" || req.Link.Dashboard != "ops" {
			http.Error(w, "wrong script or notification", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"id":"card"}`)
	}))
	defer daemon.Close()
	call := func(script bool, payload string) string {
		t.Helper()
		var out strings.Builder
		if err := Run(context.Background(), strings.NewReader(payload+"\n"), &out,
			Config{ControlURL: daemon.URL, Token: "token", SessionID: "real-run", ScriptRun: script}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	if strings.Contains(call(false, list), `"notification_post"`) || !strings.Contains(call(true, list), `"notification_post"`) {
		t.Fatal("notification_post must be listed for scripts only")
	}
	post := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"notification_post","arguments":{"runId":"forged","key":"digest","title":"Updates","link":{"dashboard":"ops"}}}}`
	if got := call(false, post); !strings.Contains(got, `"error"`) {
		t.Fatalf("agent could post a script notification: %s", got)
	}
	if got := call(true, post); !strings.Contains(got, `"structuredContent":{"id":"card"}`) {
		t.Fatalf("script could not post: %s", got)
	}
}

func TestTurnCardSetIsForScripts(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req attention.TurnCardRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
			r.URL.Path != attention.TurnCardPath || req.RunID != "real-run" || req.Folded == nil || *req.Folded || req.Score != nil {
			http.Error(w, "wrong script or card", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"updated":true}`)
	}))
	defer daemon.Close()
	call := func(script bool) string {
		t.Helper()
		var out strings.Builder
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"turn_card_set","arguments":{"runId":"forged","sessionId":"s","promptId":"p","folded":false}}}`
		if err := Run(context.Background(), strings.NewReader(in+"\n"), &out,
			Config{ControlURL: daemon.URL, Token: "token", SessionID: "real-run", ScriptRun: script}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := call(false); !strings.Contains(got, `"error"`) {
		t.Fatalf("an agent could set a turn card: %s", got)
	}
	if got := call(true); !strings.Contains(got, `"structuredContent":{"updated":true}`) {
		t.Fatalf("a script could not set a turn card: %s", got)
	}
}

func TestTurnMarkHandledTool(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req attention.HandleRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != attention.HandledPath || req.CallerID != "run-1" || req.CoveredBy == nil || req.CoveredBy.Dashboard != "ops" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"refused"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(attention.HandleResult{Handled: req.PromptID == "p", Why: "gone"})
	}))
	defer daemon.Close()
	call := func(args string) string {
		var out strings.Builder
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"turn_mark_handled","arguments":` + args + `}}` + "\n")
		if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok", SessionID: "run-1"}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	// A caller cannot pose as another run.
	if got := call(`{"callerId":"run-2","sessionId":"s","promptId":"p","reason":"r","coveredBy":{"dashboard":"ops"}}`); !strings.Contains(got, `"handled":true`) {
		t.Errorf("mark = %s", got)
	}
	if got := call(`{"sessionId":"s","promptId":"old","reason":"r","coveredBy":{"dashboard":"ops"}}`); !strings.Contains(got, `"handled":false`) || strings.Contains(got, `"error"`) {
		t.Errorf("nothing to mark = %s", got)
	}
	if got := call(`{"sessionId":"s","promptId":"p","reason":"r"}`); !strings.Contains(got, `"error"`) || !strings.Contains(got, "refused") {
		t.Errorf("refused mark = %s", got)
	}
	if got := call(`{"sessionId":1}`); !strings.Contains(got, "-32602") {
		t.Errorf("bad arguments = %s", got)
	}
}

func TestQuotaStatusTool(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != QuotaPath || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if r.URL.Query().Get("paddler") == "roadmap" && r.URL.Query().Get("refresh") == "true" {
			_, _ = io.WriteString(w, `{"agent":"omp","model":"openai-codex/gpt-6.2-sol","readAt":1,"pools":[]}`)
			return
		}
		if r.URL.Query().Get("agent") != "omp" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"agent does not report account quota"}`)
			return
		}
		_, _ = io.WriteString(w, `{"agent":"omp","readAt":1,"pools":[]}`)
	}))
	defer daemon.Close()
	call := func(arguments string) string {
		var out strings.Builder
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quota_status","arguments":` + arguments + `}}` + "\n")
		if err := Run(context.Background(), in, &out, Config{ControlURL: daemon.URL, Token: "tok"}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := call(`{"agent":"omp"}`); !strings.Contains(got, `\"pools\":[]`) {
		t.Errorf("omp quota = %s", got)
	}
	if got := call(`{"paddler":"roadmap","refresh":true}`); !strings.Contains(got, `\"model\":\"openai-codex/gpt-6.2-sol\"`) {
		t.Errorf("paddler quota = %s", got)
	}
	if got := call(`{"agent":"omp","refresh":true}`); !strings.Contains(got, "refresh requires a paddler") {
		t.Errorf("unscoped refresh = %s", got)
	}
	if got := call(`{"agent":"omp","paddler":"roadmap"}`); !strings.Contains(got, "mutually exclusive") {
		t.Errorf("ambiguous quota = %s", got)
	}
	if got := call(`{}`); !strings.Contains(got, "does not report account quota") || !strings.Contains(got, `"error"`) {
		t.Errorf("unsupported agent = %s", got)
	}
}

func TestRequestAttentionWithdraws(t *testing.T) {
	var got attention.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got.Key != "sso" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"no such open attention request"}`)
			return
		}
		_, _ = io.WriteString(w, `{"notificationId":"attention:api-58:sso"}`)
	}))
	defer server.Close()
	call := func(args string) string {
		t.Helper()
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_attention","arguments":` + args + `}}` + "\n")
		var out strings.Builder
		if err := Run(context.Background(), in, &out, Config{ControlURL: server.URL, Token: "secret", SessionID: "api-58"}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := call(`{"withdraw":true,"key":"sso"}`); !strings.Contains(out, "withdrawn") || !got.Withdraw || got.SessionID != "api-58" {
		t.Fatalf("daemon got %+v, tool returned %s", got, out)
	}
	if out := call(`{"withdraw":true,"key":"gone"}`); !strings.Contains(out, `"error"`) || !strings.Contains(out, "no such open attention request") {
		t.Fatalf("unknown key returned %s", out)
	}
}
