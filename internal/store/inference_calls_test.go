package store

import (
	"testing"
	"time"
)

func TestInferenceCallsTotalPerHourAndPrune(t *testing.T) {
	s, _ := openTestStore(t)
	n := func(v int64) *int64 { return &v }
	cost := 0.25
	hour := time.Hour.Milliseconds()
	base := InferenceCall{StartedAt: 10*hour + 5, RequestID: "r", Attempt: 1, Feature: "titles", Kind: "chat", RequestedModel: "m",
		Provider: "p", Outcome: InferenceOK, DurationMs: 10, InputTokens: n(100), OutputTokens: n(7), CostUSD: &cost, CostSource: "reported"}
	again := base
	again.StartedAt += 1000
	unknown := base
	unknown.InputTokens, unknown.OutputTokens, unknown.CostUSD, unknown.CostSource, unknown.Outcome = nil, nil, nil, "", "error"
	elsewhere := base
	elsewhere.ServedOn = "gpu"
	later := base
	later.StartedAt += hour
	if err := s.SaveInferenceCalls([]InferenceCall{base, again, unknown, elsewhere, later}); err != nil {
		t.Fatal(err)
	}

	var calls, input, output int64
	var usd float64
	if err := s.db.QueryRow("SELECT calls, inputTokens, outputTokens, costUsd FROM inference_hours WHERE hour = ? AND costSource = 'reported'", 10*hour).Scan(&calls, &input, &output, &usd); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || input != 200 || output != 14 || usd != 0.5 {
		t.Errorf("reported total = %d calls, %d in, %d out, $%v", calls, input, output, usd)
	}
	var failures, withoutUsage int64
	if err := s.db.QueryRow("SELECT calls, failures, withoutUsage FROM inference_hours WHERE costSource = ''").Scan(&calls, &failures, &withoutUsage); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || failures != 1 || withoutUsage != 1 {
		t.Errorf("unknown total = %d calls, %d failures, %d without usage", calls, failures, withoutUsage)
	}
	var unreported int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM inference_calls WHERE inputTokens IS NULL AND costUsd IS NULL").Scan(&unreported); err != nil || unreported != 1 {
		t.Errorf("%d calls keep their usage unknown, want 1 (%v)", unreported, err)
	}

	pruned, hours, err := s.PruneInferenceCalls(11*hour, 10*hour)
	if err != nil || pruned != 4 || hours != 0 {
		t.Fatalf("pruned %d calls and %d hours: %v", pruned, hours, err)
	}
	if _, hours, err = s.PruneInferenceCalls(0, 11*hour); err != nil || hours != 2 {
		t.Fatalf("pruned %d hours: %v", hours, err)
	}
}
