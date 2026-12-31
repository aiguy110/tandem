package modelcall

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

func rate(n float64) *float64 { return &n }

func assertCost(t *testing.T, row store.InferenceCall, source string, usd float64) {
	t.Helper()
	if source == "" {
		if row.CostUSD != nil || row.CostSource != "" {
			t.Errorf("cost from %q, want unknown", row.CostSource)
		}
		return
	}
	if row.CostUSD == nil {
		t.Fatalf("cost unknown, want $%g from %q", usd, source)
	}
	if row.CostSource != source || math.Abs(*row.CostUSD-usd) > 1e-12 {
		t.Errorf("cost $%g from %q, want $%g from %q", *row.CostUSD, row.CostSource, usd, source)
	}
}

func TestConfiguredCallPricing(t *testing.T) {
	price := &config.ModelPrice{Input: rate(2), Output: rate(7), CacheRead: rate(.5), CacheWrite: rate(3)}
	const counts = `"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":60,"cache_write_tokens":20},"completion_tokens_details":{"reasoning_tokens":8}`
	const usage = `{"usage":{` + counts + `}}`
	const withCharge = `{"usage":{` + counts + `,"cost":0.25}}`
	const estimate = (20*2 + 60*.5 + 20*3 + 10*7) / 1e6
	for _, tc := range []struct {
		name, billing, reply, source string
		price                        *config.ModelPrice
		usd                          float64
	}{
		{"all token categories without double-counting reasoning", "payPerUse", usage, "estimated", price, estimate},
		{"reported charge wins", "payPerUse", withCharge, "reported", price, .25},
		{"reported zero wins", "payPerUse", `{"usage":{` + counts + `,"cost":0}}`, "reported", price, 0},
		{"charge survives malformed token usage", "payPerUse", `{"usage":{"prompt_tokens":"unknown","cost":0.25}}`, "reported", price, .25},
		{"subscription uses list price rather than response charge", "subscription", withCharge, "estimated", price, estimate},
		{"subscription preserves charge when estimate is unknown", "subscription", `{"usage":{"cost":0.25}}`, "reported", price, .25},
		{"missing usage", "payPerUse", `{}`, "", price, 0},
		{"missing output count", "payPerUse", `{"usage":{"prompt_tokens":12}}`, "", price, 0},
		{"impossible cache partition", "payPerUse", `{"usage":{"prompt_tokens":1,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}`, "", price, 0},
		{"missing cache write rate", "payPerUse", usage, "", &config.ModelPrice{Input: rate(2), Output: rate(7), CacheRead: rate(.5)}, 0},
		{"explicitly free rates", "payPerUse", `{"usage":{"prompt_tokens":12,"completion_tokens":3}}`, "estimated", &config.ModelPrice{Input: rate(0), Output: rate(0)}, 0},
		{"local has no estimate", "local", usage, "", price, 0},
		{"price doesn't classify billing", "", usage, "", price, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := one(t, func(r *Recorder) {
				r.Begin(context.Background(), Endpoint("chat", "m", "https://endpoint.example/v1", tc.billing, tc.price)).Done(ParseReply([]byte(tc.reply)), nil)
			})
			assertCost(t, row, tc.source, tc.usd)
		})
	}
}

func TestCallPricingUsesServedModelAndProvider(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, endpointModel, servedBy, servedModel, kind, reply, source string
		usd                                                                       float64
	}{
		{"direct endpoint model override", "https://api.openai.com:443/v1", "text-embedding-3-small", "", "", "embedding", `{"usage":{"prompt_tokens":900}}`, "estimated", 900 * .02 / 1e6},
		{"served model and catalog tier on uncached plus cached prompt", "http://proxy/v1", "", "openai", "daybreak-blue-latest-20270101", "chat",
			`{"usage":{"prompt_tokens":280000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":250000}}}`, "estimated", (30_000*10 + 250_000*1 + 100*45) / 1e6},
		{"unrecognized provider never borrows another tariff", "https://openrouter.ai/api/v1", "text-embedding-3-small", "", "", "embedding", `{"usage":{"prompt_tokens":900}}`, "", 0},
		{"served model overrides configured alias for lookup", "https://api.openai.com/v1", "text-embedding-3-small", "", "unlisted", "embedding", `{"usage":{"prompt_tokens":900}}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := one(t, func(r *Recorder) {
				target := Endpoint(tc.kind, "fleet-alias", tc.endpoint, "", nil)
				target.EndpointModel = tc.endpointModel
				call := r.Begin(context.Background(), target)
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
				resp.Header.Set(ServedByHeader, tc.servedBy)
				resp.Header.Set(ServedModelHeader, tc.servedModel)
				call.Response(resp)
				call.Done(ParseReply([]byte(tc.reply)), nil)
			})
			assertCost(t, row, tc.source, tc.usd)
		})
	}
}

func TestSpeechCostRequiresSuccessfulCallAndCharacterRate(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		price        *config.ModelPrice
		err          error
	}{
		{"successful character-priced speech", "estimated", &config.ModelPrice{Characters: rate(15)}, nil},
		{"speech was not delivered", "", &config.ModelPrice{Characters: rate(15)}, errors.New("request failed")},
		{"no character rate", "", &config.ModelPrice{Input: rate(15)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := one(t, func(r *Recorder) {
				call := r.Begin(context.Background(), Endpoint("speech", "voice", "https://speech.example/v1", "payPerUse", tc.price))
				call.Characters(42)
				call.Done(Reply{}, tc.err)
			})
			assertCost(t, row, tc.source, 42*15/1e6)
		})
	}
}
