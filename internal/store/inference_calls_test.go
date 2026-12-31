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

func TestAgentCallsCountOnceAndOutliveTheirRows(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.UnixMilli(400 * 24 * time.Hour.Milliseconds())
	s.now = func() time.Time { return now }
	n := func(v int64) *int64 { return &v }
	at := func(age time.Duration) int64 { return now.Add(-age).UnixMilli() }
	call := InferenceCall{StartedAt: at(time.Hour), RequestID: "k1", CallerKind: "claude", CallerID: "s1", Kind: "chat",
		RequestedModel: "m", Provider: "p", Billing: "subscription", Outcome: InferenceOK, InputTokens: n(5), OutputTokens: n(2)}
	copied := call
	copied.CallerID, copied.Billing = "fork", "payPerUse"
	old := call
	old.RequestID, old.StartedAt = "k2", at(InferenceCallRetention+24*time.Hour)
	ancient := call
	ancient.RequestID, ancient.StartedAt = "k3", at(InferenceHourRetention+24*time.Hour)
	counts, err := s.SaveAgentCalls([]InferenceCall{call, copied, old, ancient})
	if want := (AgentCallCounts{Recorded: 2, Known: 1, Expired: 1}); err != nil || counts != want {
		t.Fatalf("counts = %+v (%v), want %+v", counts, err, want)
	}
	var rows int
	var feature, callerID, billing string
	if err := s.db.QueryRow("SELECT COUNT(*), feature, callerId, billing FROM inference_calls").Scan(&rows, &feature, &callerID, &billing); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || feature != AgentFeature || callerID != "s1" || billing != "subscription" {
		t.Errorf("%d rows, feature %q, caller %q, billing %q", rows, feature, callerID, billing)
	}

	// The rows go first; a transcript imported again must still add nothing.
	if _, _, err := s.PruneInferenceCalls(now.UnixMilli(), at(InferenceHourRetention)); err != nil {
		t.Fatal(err)
	}
	if counts, err = s.SaveAgentCalls([]InferenceCall{call, old}); err != nil || counts != (AgentCallCounts{Known: 2}) {
		t.Fatalf("after pruning rows: %+v (%v)", counts, err)
	}
	var total int
	if err := s.db.QueryRow("SELECT SUM(calls) FROM inference_hours").Scan(&total); err != nil || total != 2 {
		t.Errorf("%d calls in totals, want 2 (%v)", total, err)
	}
	if _, _, err := s.PruneInferenceCalls(0, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM inference_agent_calls").Scan(&total); err != nil || total != 0 {
		t.Errorf("%d keys outlive the totals (%v)", total, err)
	}
}

func TestAgentCallsThroughV1AreCreditedToTheSession(t *testing.T) {
	s, _ := openTestStore(t)
	n := func(v int64) *int64 { return &v }
	cost := 0.25
	at := time.Now().UnixMilli()
	routed := func(caller, id, response string) InferenceCall {
		return InferenceCall{StartedAt: at, RequestID: response, Attempt: 1, Feature: "v1", CallerKind: caller, CallerID: id, Kind: "chat",
			RequestedModel: "m", Provider: "p", Outcome: InferenceOK, DurationMs: 10, ResponseID: response,
			InputTokens: n(100), OutputTokens: n(7), CostUSD: &cost, CostSource: "reported"}
	}
	if err := s.SaveInferenceCalls([]InferenceCall{routed("key", "laptop", "r1"), routed("key", "laptop", "r2"), routed("session", "a1", "r3")}); err != nil {
		t.Fatal(err)
	}
	agent := func(response string) InferenceCall {
		return InferenceCall{StartedAt: at, RequestID: "k-" + response, CallerKind: "omp", CallerID: "s1", Kind: "chat",
			RequestedModel: "m", Provider: "other", Outcome: InferenceOK, ResponseID: response, InputTokens: n(100), OutputTokens: n(7)}
	}
	counts, err := s.SaveAgentCalls([]InferenceCall{agent("r1"), agent("r3")})
	if err != nil || counts != (AgentCallCounts{Routed: 2}) {
		t.Fatalf("counts = %+v (%v)", counts, err)
	}
	for _, table := range []string{"SELECT callerKind || '/' || callerId, COUNT(*), SUM(inputTokens), SUM(costUsd) FROM inference_calls GROUP BY 1",
		"SELECT callerKind || '/' || callerId, SUM(calls), SUM(inputTokens), SUM(costUsd) FROM inference_hours GROUP BY 1"} {
		rows, err := s.db.Query(table)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for rows.Next() {
			var caller string
			var calls, input int
			var usd float64
			if err := rows.Scan(&caller, &calls, &input, &usd); err != nil {
				t.Fatal(err)
			}
			seen[caller] = true
			if calls != 1 || input != 100 || usd != 0.25 {
				t.Errorf("%s: %d calls, %d input tokens, $%v", caller, calls, input, usd)
			}
		}
		rows.Close()
		if len(seen) != 3 || !seen["omp/s1"] || !seen["key/laptop"] || !seen["session/a1"] {
			t.Errorf("callers = %v", seen)
		}
	}
}
