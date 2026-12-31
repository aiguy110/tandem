package turntriage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/store"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(config.TurnTriageConfig{Endpoint: server.URL, APIKey: "key", Model: "m"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.retry = time.Millisecond
	return client
}

func TestJudgeRetriesAndParsesAVerdict(t *testing.T) {
	calls := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing credential")
		}
		var body struct{ State map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if reply := body.State["final_reply"]; !strings.HasSuffix(reply, "Shall I?") || len(reply) > replyHead.runes+replyTail.runes+20 {
			t.Errorf("a long reply must keep its end within the limit, got %d bytes", len(reply))
		}
		_, _ = io.WriteString(w, `{"model":"m-1","provider":"P","answers":{"bin":{"choice":"next_steps","probabilities":{"next_steps":0.7}},"needs":{"noul":0.5},"awaited":{"noul":1}}}`)
	})
	v, err := client.Judge(t.Context(), Turn{FinalReply: strings.Repeat("x", 50000) + "Shall I?"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Bin != BinNextSteps || v.Model != "m-1" || v.Backend != "P" || v.Score() != 0.65 {
		t.Fatalf("verdict %+v score %v", v, v.Score())
	}
}

func TestClipBoundsTokenDenseTextButLeavesProseAlone(t *testing.T) {
	prose := strings.Repeat("I changed the parser and the tests pass now. ", 260) // 11,700 runes
	if clip(prose, replyHead, replyTail) != prose {
		t.Error("prose within the rune limit was clipped")
	}
	// Every digit is a token, and each of these runes can be.
	for _, r := range []string{"7", "的"} {
		got := clip("start"+strings.Repeat(r, 11000)+"end", replyHead, replyTail)
		if n := strings.Count(got, r); n > replyHead.tokens+replyTail.tokens || n < replyTail.tokens-10 {
			t.Errorf("kept %d of %q", n, r)
		}
		if !strings.HasPrefix(got, "start") || !strings.HasSuffix(got, "end") || !strings.Contains(got, "[...]") {
			t.Errorf("%q: the start, the end or the cut mark is missing", r)
		}
	}
}

func TestJudgeRejectsUnusableAnswers(t *testing.T) {
	for name, response := range map[string]string{
		"missing score": `{"answers":{"bin":{"choice":"blocked"},"awaited":{"noul":1}}}`,
		"unknown bin":   `{"answers":{"bin":{"choice":"other"},"needs":{"noul":1},"awaited":{"noul":1}}}`,
		"not JSON":      `<html>`,
	} {
		client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, response) })
		if v, err := client.Judge(t.Context(), Turn{FinalReply: "x"}); err == nil {
			t.Errorf("%s: accepted %+v", name, v)
		}
	}
	calls := 0
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "private text")
	})
	if _, err := client.Judge(t.Context(), Turn{FinalReply: "x"}); err == nil || strings.Contains(err.Error(), "private") || calls != 1 {
		t.Fatalf("a rejected request must fail once without echoing its body: %v after %d calls", err, calls)
	}
}

const bareAnswers = `{"answers":{"bin":{"choice":"blocked"},"needs":{"noul":1},"awaited":{"noul":0}}}`

func TestVerdictNamesItsSourceWhenTheServerDoesNot(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, bareAnswers) })
	v, err := client.Judge(t.Context(), Turn{FinalReply: "x"})
	if err != nil || v.Model != "m" || v.Backend != strings.TrimPrefix(client.config.Endpoint, "http://") {
		t.Fatalf("verdict %+v, %v", v, err)
	}
}

func TestJudgeDoesNotRejoinAQueueItWaitedIn(t *testing.T) {
	for timeout, want := range map[time.Duration]int32{0: Attempts, 30 * time.Millisecond: 1} {
		var calls atomic.Int32
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			calls.Add(1)
			<-release
		}))
		client, err := New(config.TurnTriageConfig{Endpoint: server.URL, Model: "m", Timeout: timeout}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		client.retry = time.Millisecond
		client.client.Timeout = 30 * time.Millisecond
		_, err = client.Judge(t.Context(), Turn{FinalReply: "x"})
		close(release)
		server.Close()
		if err == nil || calls.Load() != want {
			t.Errorf("timeout %v: %d calls, want %d (err %v)", timeout, calls.Load(), want, err)
		}
	}
}

type routerFunc func(context.Context, []byte) (*inference.Reply, error)

func (f routerFunc) Decide(ctx context.Context, body []byte) (*inference.Reply, error) {
	return f(ctx, body)
}

func TestJudgeThroughTheInferenceRouter(t *testing.T) {
	cfg := config.TurnTriageConfig{Backend: config.TurnTriageInference, Model: "elephant", Timeout: 20 * time.Millisecond}
	judge := func(f routerFunc) (Verdict, error) {
		client, err := New(cfg, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		return client.Judge(t.Context(), Turn{FinalReply: "x"})
	}
	v, err := judge(func(context.Context, []byte) (*inference.Reply, error) {
		return &inference.Reply{Provider: "gpu/endpoint:x", Body: json.RawMessage(bareAnswers)}, nil
	})
	if err != nil || v.Model != "elephant" || v.Backend != "gpu/endpoint:x" || v.Bin != BinBlocked {
		t.Fatalf("verdict %+v, %v", v, err)
	}
	if _, err := judge(func(context.Context, []byte) (*inference.Reply, error) {
		return nil, &inference.EndpointError{Status: 400, Body: []byte(`{"error":{"message":"private text"}}`)}
	}); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("err = %v, want the status without the body", err)
	}
	calls := 0
	if _, err := judge(func(ctx context.Context, _ []byte) (*inference.Reply, error) {
		calls++
		<-ctx.Done()
		return nil, ctx.Err()
	}); err == nil || calls != 1 {
		t.Fatalf("a timed-out request: err %v after %d calls, want one", err, calls)
	}
}

func TestReadTurnFindsTheFinalReplyAndItsMessage(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	add := func(kind, payload string) int64 {
		seq, err := db.AppendEvent("one", kind, payload, 1)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	check := func(seq int64, user, reply string) {
		t.Helper()
		turn, err := ReadTurn(db, "one", seq)
		if err != nil || turn.UserMessage != user || turn.FinalReply != reply {
			t.Fatalf("turn %+v err %v, want %q and %q", turn, err, user, reply)
		}
	}
	add("user_message", `{"blocks":[{"type":"quote","quote":"old","comment":"why?"},{"type":"text","text":"explain"},{"type":"image"}]}`)
	add("message_chunk", `{"text":"Looking."}`)
	add("tool_call", `{}`)
	add("message_chunk", `{"text":"It "}`)
	add("message_chunk", `{"text":"subagent talk","parentToolCallId":"t"}`)
	add("status", `{"status":"working"}`)
	add("message_chunk", `{"text":"works."}`)
	first := add("status", `{"status":"idle"}`)
	check(first, "> old\nwhy?\nexplain\n[image]", "It works.")

	// Another agent's message starts a turn without a user_message event.
	add("agent_message", `{"direction":"in","envelope":{"from":{"name":"peer"},"body":"status?"}}`)
	add("agent_message", `{"direction":"out","envelope":{"from":{"name":"me"},"body":"fine"}}`)
	add("message_chunk", `{"text":"Replied."}`)
	check(add("status", `{"status":"idle"}`), "[Message from another agent, peer] status?", "Replied.")
	check(first, "> old\nwhy?\nexplain\n[image]", "It works.")

	// A silent turn points at the one before it, unless the user started it.
	last := add("status", `{"status":"idle"}`)
	add("message_chunk", `{"text":"Saving memory."}`)
	add("tool_call", `{}`)
	add("message_chunk", `{"text":"NO_REPLY"}`)
	if turn, err := ReadTurn(db, "one", add("status", `{"status":"idle"}`)); err != nil || turn != (Turn{PreviousEnd: last}) {
		t.Fatalf("silent turn: %+v, %v", turn, err)
	}
	add("user_message", `{"text":"/compact"}`)
	if turn, err := ReadTurn(db, "one", add("status", `{"status":"idle"}`)); err != nil || turn != (Turn{}) {
		t.Fatalf("silent turn from the user: %+v, %v", turn, err)
	}
}

func TestEndedPromptLooksPastAnAgentStartingUp(t *testing.T) {
	const working, idle = `{"status":"working"}`, `{"status":"idle"}`
	prompt, reply := [2]string{"prompt_started", `{"promptId":"p"}`}, [2]string{"message_chunk", `{"text":"Done."}`}
	status := func(payload string) [2]string { return [2]string{"status", payload} }
	for name, tc := range map[string]struct {
		events [][2]string
		want   string
	}{
		"running agent":            {[][2]string{prompt, status(working), reply, status(idle)}, "p"},
		"relaunched, working":      {[][2]string{prompt, status(working), status(idle), status(working), reply, status(idle)}, "p"},
		"relaunched, idle":         {[][2]string{prompt, status(idle), status(idle), status(working), reply, status(idle)}, "p"},
		"no prompt":                {[][2]string{status(working), reply, status(idle)}, ""},
		"later turn of its own":    {[][2]string{prompt, status(working), reply, status(idle), status(working), reply, status(idle)}, ""},
		"after a prompt that died": {[][2]string{prompt, status(`{"status":"error"}`), status(working), reply, status(idle)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if err := db.UpsertSession(store.Session{ID: "one", Name: "api", Spec: json.RawMessage(`{}`), CWD: "/", Status: "idle"}); err != nil {
				t.Fatal(err)
			}
			var end int64
			for i, ev := range tc.events {
				if end, err = db.AppendEvent("one", ev[0], ev[1], int64(i)); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := EndedPrompt(db, "one", end); err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestJudgeAsksAboutARequestOnlyWhenThereIsOne(t *testing.T) {
	var asked struct {
		State     map[string]string
		Questions map[string]json.RawMessage
	}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		asked.State, asked.Questions = nil, nil
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = io.WriteString(w, `{"answers":{"bin":{"choice":"blocked"},"needs":{"noul":1},"awaited":{"noul":0},"redundant":{"noul":0.8}}}`)
	})
	v, err := client.Judge(t.Context(), Turn{FinalReply: "Log in, please.", Request: "SSO expired"})
	if err != nil || !v.RestatesRequest() || asked.State["attention_request"] != "SSO expired" || asked.Questions["redundant"] == nil {
		t.Fatalf("verdict %+v, %v; asked %+v", v, err, asked)
	}
	if _, err = client.Judge(t.Context(), Turn{FinalReply: "Log in, please."}); err != nil {
		t.Fatal(err)
	}
	if _, ok := asked.State["attention_request"]; ok || asked.Questions["redundant"] != nil || len(asked.Questions) != len(questions) {
		t.Fatalf("asked about a request there was not: %+v", asked)
	}

	// A server that leaves out the answer still gives a usable verdict.
	client = testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, bareAnswers) })
	if v, err = client.Judge(t.Context(), Turn{FinalReply: "x", Request: "y"}); err != nil || v.RestatesRequest() {
		t.Fatalf("verdict %+v, %v", v, err)
	}
}
