package modelcall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

type memory struct {
	mu    sync.Mutex
	calls []store.InferenceCall
	block chan struct{} // when set, saves wait for it to close
}

func (m *memory) SaveInferenceCalls(calls []store.InferenceCall) error {
	if m.block != nil {
		<-m.block
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, calls...)
	return nil
}

func (m *memory) PruneInferenceCalls(int64, int64) (int64, int64, error) { return 0, 0, nil }

// one runs do against a recorder and returns the only call it recorded.
func one(t *testing.T, do func(*Recorder)) store.InferenceCall {
	t.Helper()
	m := &memory{}
	r := NewRecorder(m, nil)
	do(r)
	r.Close()
	if len(m.calls) != 1 {
		t.Fatalf("recorded %d calls, want 1", len(m.calls))
	}
	return m.calls[0]
}

func number(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return fmt.Sprint(*n)
}

// tokens lists input, cache read, cache write, output and reasoning.
func tokens(c store.InferenceCall) string {
	return strings.Join([]string{number(c.InputTokens), number(c.CacheReadTokens), number(c.CacheWriteTokens), number(c.OutputTokens), number(c.ReasoningTokens)}, " ")
}

func TestUsageOfACompleteReply(t *testing.T) {
	const none = "unknown unknown unknown unknown unknown"
	for name, c := range map[string]struct{ body, outcome, tokens string }{
		"cached tokens are apart from input": {`{"usage":{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":70,"cache_write_tokens":20},"completion_tokens_details":{"reasoning_tokens":4}}}`, "ok", "10 70 20 9 4"},
		"newer token names":                  {`{"usage":{"input_tokens":5,"output_tokens":2}}`, "ok", "5 unknown unknown 2 unknown"},
		"embeddings have no output":          {`{"usage":{"prompt_tokens":8,"total_tokens":8}}`, "ok", "8 unknown unknown unknown unknown"},
		"no usage":                           {`{"id":"x"}`, "ok", none},
		"all zero is not a count":            {`{"usage":{"prompt_tokens":0,"completion_tokens":0}}`, "ok", none},
		"odd types":                          {`{"id":7,"model":{},"usage":"lots"}`, "ok", none},
		"error in a 200":                     {`{"error":{"message":"overloaded"}}`, "error", none},
		"null error":                         {`{"error":null,"usage":{"prompt_tokens":1}}`, "ok", "1 unknown unknown unknown unknown"},
	} {
		got := one(t, func(r *Recorder) {
			r.Begin(context.Background(), Target{}).Done(ParseReply([]byte(c.body)), nil)
		})
		if got.Outcome != c.outcome || tokens(got) != c.tokens {
			t.Errorf("%s: %s, tokens %s; want %s, %s", name, got.Outcome, tokens(got), c.outcome, c.tokens)
		}
	}
}

func TestStreamIsUnchangedAndItsUsageRecorded(t *testing.T) {
	const start = "data: {\"id\":\"r1\",\"model\":\"m-2\",\"usage\":null,\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\n" +
		": keep-alive\n\n" +
		// Text that imitates an event, and one line past the reader's limit.
		"data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"usage\\\":{\\\"prompt_tokens\\\":999}}\"}}]}\n\n"
	long := "data: {\"pad\":\"" + strings.Repeat("x", maxEventBytes) + "\"}\n\n"
	const usage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"cost\":0.25}}\n\n"
	for name, c := range map[string]struct{ stream, outcome, tokens string }{
		"complete":              {start + long + usage + "data: [DONE]\n\n", "ok", "12 unknown unknown 3 unknown"},
		"no usage":              {start + "data: [DONE]\n\n", "ok", "unknown unknown unknown unknown unknown"},
		"no newline at end":     {start + strings.TrimSpace(usage), "ok", "12 unknown unknown 3 unknown"},
		"error event":           {start + "data: {\"error\":{\"message\":\"boom\"}}\n\n", "error", "unknown unknown unknown unknown unknown"},
		"usage before an error": {start + usage + "data: {\"error\":{\"message\":\"boom\"}}\n\n", "error", "12 unknown unknown 3 unknown"},
	} {
		for split, wrap := range map[string]func(io.Reader) io.Reader{"whole": func(r io.Reader) io.Reader { return r }, "bytes": iotest.OneByteReader, "data with EOF": iotest.DataErrReader} {
			got := one(t, func(r *Recorder) {
				s := r.Begin(context.Background(), Target{Stream: true}).Stream(io.NopCloser(wrap(strings.NewReader(c.stream))))
				out, err := io.ReadAll(s)
				if err != nil || string(out) != c.stream {
					t.Errorf("%s (%s): the stream was changed: %v", name, split, err)
				}
				_ = s.Close()
			})
			if got.Outcome != c.outcome || tokens(got) != c.tokens || got.ResponseID != "r1" || got.ServedModel != "m-2" {
				t.Errorf("%s (%s): %+v, tokens %s", name, split, got, tokens(got))
			}
		}
	}
}

func TestStreamGivenUpOn(t *testing.T) {
	const stream = "data: {\"id\":\"r1\",\"usage\":{\"prompt_tokens\":12}}\n\ndata: [DONE]\n\n"
	read := func(n int64) store.InferenceCall {
		return one(t, func(r *Recorder) {
			s := r.Begin(context.Background(), Target{}).Stream(io.NopCloser(strings.NewReader(stream)))
			_, _ = io.CopyN(io.Discard, s, n)
			_ = s.Close()
		})
	}
	if got := read(int64(strings.Index(stream, "\n") + 1)); got.Outcome != "canceled" || number(got.InputTokens) != "12" {
		t.Errorf("closed early: %+v", got)
	}
	// Clients stop at [DONE] without waiting for the connection to end.
	if got := read(int64(len(stream))); got.Outcome != "ok" {
		t.Errorf("closed after [DONE]: %s", got.Outcome)
	}
	broken := one(t, func(r *Recorder) {
		s := r.Begin(context.Background(), Target{}).Stream(io.NopCloser(io.MultiReader(strings.NewReader(stream[:10]), iotest.ErrReader(errors.New("reset")))))
		_, _ = io.ReadAll(s)
		_ = s.Close()
	})
	if broken.Outcome != "error" {
		t.Errorf("broken connection: %s", broken.Outcome)
	}
}

func TestBilling(t *testing.T) {
	const paid = `{"usage":{"prompt_tokens":1,"cost":0.5}}`
	for name, c := range map[string]struct{ endpoint, billing, servedBy, body, want string }{
		"unknown endpoint":          {"http://127.0.0.1:8000/v1", "", "", "{}", ""},
		"configured":                {"http://127.0.0.1:8000/v1", "local", "", "{}", "local"},
		"hosted API":                {"https://openrouter.ai/api/v1", "", "", "{}", "payPerUse"},
		"configured hosted API":     {"https://api.openai.com/v1", "subscription", "", "{}", "subscription"},
		"proxy's own GPUs":          {"http://gpu/v1", "", "cluster", "{}", "local"},
		"proxy overflow":            {"http://gpu/v1", "local", "openrouter", paid, "payPerUse"},
		"reported cost":             {"http://gpu/v1", "", "", paid, "payPerUse"},
		"free call says nothing":    {"http://gpu/v1", "", "", `{"usage":{"prompt_tokens":1,"cost":0}}`, ""},
		"lookalike of a hosted API": {"https://openrouter.ai.example.com/v1", "", "", "{}", ""},
	} {
		got := one(t, func(r *Recorder) {
			call := r.Begin(context.Background(), Endpoint("chat", "m", c.endpoint, c.billing, nil))
			resp := &http.Response{StatusCode: 200, Header: http.Header{}}
			if c.servedBy != "" {
				resp.Header.Set(ServedByHeader, c.servedBy)
			}
			call.Response(resp)
			call.Done(ParseReply([]byte(c.body)), nil)
		})
		if got.Billing != c.want {
			t.Errorf("%s: billing %q, want %q", name, got.Billing, c.want)
		}
		if reported := strings.Contains(c.body, "cost"); reported != (got.CostUSD != nil) || reported != (got.CostSource == "reported") {
			t.Errorf("%s: cost %v from %q", name, got.CostUSD, got.CostSource)
		}
	}
}

func TestOutcomeOfAFailure(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel := context.WithTimeout(context.Background(), -1)
	defer cancel()
	for want, c := range map[string]struct {
		ctx context.Context
		err error
	}{
		"error":    {context.Background(), errors.New("refused")},
		"canceled": {canceled, errors.New("read failed")},
		"timeout":  {expired, errors.New("read failed")},
	} {
		if got := one(t, func(r *Recorder) { r.Begin(c.ctx, Target{}).Done(Reply{}, c.err) }); got.Outcome != want {
			t.Errorf("outcome %s, want %s", got.Outcome, want)
		}
	}
}

func TestASlowStoreNeverHoldsUpACall(t *testing.T) {
	m := &memory{block: make(chan struct{})}
	r := NewRecorder(m, nil)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range 2 * queued {
			r.Begin(context.Background(), Target{}).Done(Reply{}, nil)
		}
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("calls waited for the store")
	}
	close(m.block)
	r.Close()
	if n := len(m.calls); n < queued || n >= 2*queued {
		t.Fatalf("saved %d calls; the queued ones should be kept and the rest dropped", n)
	}
}

func TestOnlyThisHostsAnswersAreReported(t *testing.T) {
	var answered []string
	r := NewRecorder(&memory{}, func(c store.InferenceCall) { answered = append(answered, c.Feature) })
	r.Begin(WithFeature(context.Background(), FeatureTitles), Target{}).Done(Reply{}, nil)
	r.Begin(WithFeature(context.Background(), FeatureSpeech), Target{}).Done(Reply{}, errors.New("down"))
	r.Begin(ForHost(context.Background(), "laptop", FeatureSearch, ""), Target{}).Done(Reply{}, nil)
	r.Close()
	if strings.Join(answered, ",") != FeatureTitles {
		t.Fatalf("answered = %v", answered)
	}
}

func TestForHostIgnoresMalformedAttribution(t *testing.T) {
	feature, id := Forwarded(ForHost(context.Background(), "laptop", "search\n<b>", "'; --"))
	if feature != "" || !validRequest.MatchString(id) {
		t.Fatalf("feature %q, request %q", feature, id)
	}
	if feature, id = Forwarded(ForHost(context.Background(), "laptop", FeatureSearch, "0123456789abcdef")); feature != FeatureSearch || id != "0123456789abcdef" {
		t.Fatalf("feature %q, request %q", feature, id)
	}
}
