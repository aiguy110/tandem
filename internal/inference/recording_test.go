package inference

import (
	"context"
	"net/http"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/store"
)

type savedCalls struct{ calls []store.InferenceCall }

func (s *savedCalls) SaveInferenceCalls(calls []store.InferenceCall) error {
	s.calls = append(s.calls, calls...)
	return nil
}
func (s *savedCalls) PruneInferenceCalls(int64, int64) (int64, int64, error) { return 0, 0, nil }

// recording makes r record its calls; the function returned stops it and
// returns them.
func recording(r *Router) func() []store.InferenceCall {
	saved := &savedCalls{}
	r.Calls = modelcall.NewRecorder(saved, nil)
	return func() []store.InferenceCall {
		r.Calls.Close()
		return saved.calls
	}
}

func TestFailoverIsRecordedAsAttemptsAtOneRequest(t *testing.T) {
	bad := provider("m", fakeChat(t, http.StatusBadGateway, &chatSeen{}).URL)
	good := provider("m", fakeChat(t, http.StatusOK, &chatSeen{}).URL)
	expensive, cheap := 1_000_000.0, 500_000.0
	bad.Billing, good.Billing = config.BillingPayPerUse, config.BillingPayPerUse
	bad.Price = &config.ModelPrice{Input: &expensive, Output: &expensive}
	good.Price = &config.ModelPrice{Input: &cheap, Output: &cheap}
	r := New(config.InferenceConfig{Chat: []config.ModelProvider{bad, good}}, nil)
	calls := recording(r)
	for range 2 { // the second request skips the endpoint that is down
		if _, err := r.Chat(context.Background(), chatBody("m", false)); err != nil {
			t.Fatal(err)
		}
	}
	got := calls()
	if len(got) != 3 {
		t.Fatalf("recorded %d calls, want 3", len(got))
	}
	first, second, next := got[0], got[1], got[2]
	if first.Outcome != "error" || first.HTTPStatus != http.StatusBadGateway || first.Attempt != 1 || first.InputTokens != nil {
		t.Errorf("failed attempt = %+v", first)
	}
	if second.Outcome != "ok" || second.Attempt != 2 || second.RequestID != first.RequestID || second.InputTokens == nil || *second.InputTokens != 3 {
		t.Errorf("second attempt = %+v", second)
	}
	if next.Attempt != 1 || next.RequestID == first.RequestID {
		t.Errorf("next request = %+v", next)
	}
	if first.CostUSD != nil || second.CostUSD == nil || *second.CostUSD != 2 || second.CostSource != "estimated" {
		t.Errorf("costs for failed and successful attempts: %+v, %+v", first, second)
	}
}

func TestACallServedByAnotherHostIsCountedThere(t *testing.T) {
	embeds := 0
	gpu := New(config.InferenceConfig{
		Chat:       []config.ModelProvider{provider("qwen", fakeChat(t, http.StatusOK, &chatSeen{}).URL, "*")},
		Embeddings: []config.ModelProvider{provider("gemma", fakeEndpoint(t, "gemma", &embeds).URL, "*")},
	}, nil)
	f := &fleet{self: "laptop", hosts: []federation.Host{{ID: "gpu", Name: "gpu", Depth: 1, Status: "connected"}}, routers: map[string]*Router{"gpu": gpu}}
	laptop := New(config.InferenceConfig{}, f)
	served, asked := recording(gpu), recording(laptop)

	ctx := modelcall.WithCaller(modelcall.WithFeature(context.Background(), modelcall.FeatureTurnTriage), modelcall.CallerSession, "s1")
	if _, err := laptop.Chat(ctx, chatBody("qwen", true)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := laptop.Embed(ctx, "gemma", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	there, here := served(), asked()
	if len(there) != 2 || len(here) != 2 {
		t.Fatalf("serving host recorded %d, requesting host %d; want 2 each", len(there), len(here))
	}
	for i, s := range there {
		link := here[i]
		if s.CallerHost != "laptop" || s.CallerKind != "host" || s.CallerID != "" || s.Feature != modelcall.FeatureTurnTriage || s.ServedOn != "" {
			t.Errorf("serving host's call = %+v", s)
		}
		if link.ServedOn != "gpu" || link.RequestID != s.RequestID || link.CallerID != "s1" || link.InputTokens != nil || link.Billing != "" || link.Outcome != "ok" {
			t.Errorf("requesting host's link = %+v", link)
		}
	}
	if there[0].InputTokens == nil || *there[0].InputTokens != 3 {
		t.Errorf("serving host's tokens = %v", there[0].InputTokens)
	}
}

func TestV1CallsAreRecordedForTheirCaller(t *testing.T) {
	r := New(config.InferenceConfig{Chat: []config.ModelProvider{provider("qwen", fakeChat(t, http.StatusOK, &chatSeen{}).URL)}}, nil)
	calls := recording(r)
	h := daemonHTTP(r)
	for _, stream := range []bool{true, false} {
		if rec := serveV1(t, h, http.MethodPost, "/v1/chat/completions", "tok", string(chatBody("qwen", stream))); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	got := calls()
	if len(got) != 2 {
		t.Fatalf("recorded %d calls, want 2", len(got))
	}
	for i, c := range got {
		if c.Feature != modelcall.FeatureAPI || c.CallerKind != "daemon" || c.Outcome != "ok" || c.Stream != (i == 0) {
			t.Errorf("call %d = %+v", i, c)
		}
	}
}
