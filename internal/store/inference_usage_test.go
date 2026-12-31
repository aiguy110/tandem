package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestInferenceUsageUTCCalendarWindow(t *testing.T) {
	// It is already January 1 in the store clock's location, but still
	// December 31 UTC.
	now := time.Date(2027, 1, 1, 6, 59, 0, 0, time.FixedZone("UTC+7", 7*3600))
	today := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	save := func(at time.Time) InferenceCall {
		return InferenceCall{StartedAt: at.UnixMilli(), Feature: "search", Kind: "embed", RequestedModel: "embed", Provider: "cpu", Billing: "local", Outcome: InferenceOK}
	}
	for _, days := range []int{7, 30, 90, 365} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			s, _ := openTestStore(t)
			s.now = func() time.Time { return now }
			first := today.AddDate(0, 0, 1-days)
			if err := s.SaveInferenceCalls([]InferenceCall{save(first.Add(-time.Millisecond)), save(first), save(now), save(today.AddDate(0, 0, 1))}); err != nil {
				t.Fatal(err)
			}
			// The oldest observations are still available when their raw calls have expired.
			if _, _, err := s.PruneInferenceCalls(today.AddDate(0, 0, -30).UnixMilli(), 0); err != nil {
				t.Fatal(err)
			}
			usage, err := s.InferenceUsage(context.Background(), days, "feature")
			one := InferenceUsageTotals{Billing: "local", Calls: 1, WithoutUsage: 1}
			want := []InferenceUsagePoint{{Day: first.Format(time.DateOnly), InferenceUsageTotals: one}, {Day: "2026-12-31", InferenceUsageTotals: one}}
			if err != nil || !reflect.DeepEqual(usage.Series, want) || len(usage.Rows) != 1 || usage.Rows[0].Calls != 2 {
				t.Fatalf("usage = %+v (%v), want trend %+v and 2 calls", usage, err, want)
			}
		})
	}
}

func TestInferenceUsageCostEvidenceAndLinkExclusion(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	n := func(v int64) *int64 { return &v }
	price := func(v float64) *float64 { return &v }
	call := InferenceCall{StartedAt: now.UnixMilli(), Feature: "speech", Kind: "tts", RequestedModel: "alias", ServedModel: "actual",
		Provider: "p", Billing: "payPerUse", Outcome: InferenceOK, DurationMs: 12, InputTokens: n(4), CacheReadTokens: n(3),
		CacheWriteTokens: n(2), OutputTokens: n(6), ReasoningTokens: n(5), Characters: n(35), CostUSD: price(0.25), CostSource: "reported"}
	unknown := call
	unknown.Outcome, unknown.DurationMs = "error", 4
	unknown.InputTokens, unknown.CacheReadTokens, unknown.CacheWriteTokens, unknown.OutputTokens, unknown.ReasoningTokens, unknown.Characters = nil, nil, nil, nil, nil, nil
	unknown.CostUSD, unknown.CostSource = nil, ""
	estimated := call
	estimated.CostUSD, estimated.CostSource = price(0.125), "estimated"
	free := call
	free.CostUSD = price(0)
	link := call
	link.ServedOn = "remote"
	subReported, subEstimated := call, estimated
	subReported.Billing, subEstimated.Billing = "subscription", "subscription"
	extra, unclassified, local := call, estimated, call
	extra.Billing, unclassified.Billing, local.Billing = "extraUsage", "", "local"
	if err := s.SaveInferenceCalls([]InferenceCall{call, unknown, unknown, estimated, free, link, subReported, subEstimated, extra, unclassified, local}); err != nil {
		t.Fatal(err)
	}

	usage, err := s.InferenceUsage(context.Background(), 7, "feature")
	if err != nil || len(usage.Series) != 5 || len(usage.Rows) != 5 || usage.Truncated {
		t.Fatalf("usage = %+v (%v)", usage, err)
	}
	want := map[string]InferenceUsageTotals{
		"payPerUse":    {Billing: "payPerUse", Calls: 5, Failures: 2, WithoutUsage: 2, DurationMs: 44, Tokens: 45, Characters: 105, ReportedUSD: 0.25, EstimatedUSD: 0.125, UnknownCost: 2},
		"subscription": {Billing: "subscription", Calls: 2, DurationMs: 24, Tokens: 30, Characters: 70, EstimatedUSD: 0.125, UnknownCost: 1},
		"extraUsage":   {Billing: "extraUsage", Calls: 1, DurationMs: 12, Tokens: 15, Characters: 35, ReportedUSD: 0.25},
		"local":        {Billing: "local", Calls: 1, DurationMs: 12, Tokens: 15, Characters: 35},
		"":             {Calls: 1, DurationMs: 12, Tokens: 15, Characters: 35},
	}
	for _, point := range usage.Series {
		if point.Day != "2026-12-31" || point.InferenceUsageTotals != want[point.Billing] {
			t.Errorf("trend = %+v, want %+v", point, want[point.Billing])
		}
	}
	for _, row := range usage.Rows {
		if row.Model != "actual" || row.Provider != "p" || row.Feature != "speech" || row.InferenceUsageTotals != want[row.Billing] {
			t.Errorf("breakdown = %+v, want speech/actual/p with %+v", row, want[row.Billing])
		}
	}
}

func TestInferenceUsageGroupsBySessionWithoutExposingOtherCallers(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	if _, err := s.db.Exec(`INSERT INTO sessions (id, name, spec, status, createdAt) VALUES ('direct', 'My direct session', '{}', 'idle', 1);
		INSERT INTO history_sessions (source, agent, externalId, title, indexedAt, sourceKey) VALUES
			('history', 'omp', 'external', 'My imported session', 1, 'k'), ('history', 'codex', 'external', 'Other harness', 1, 'k')`); err != nil {
		t.Fatal(err)
	}
	base := InferenceCall{StartedAt: now.UnixMilli(), Feature: "api", Kind: "chat", RequestedModel: "fallback", Provider: "p", Billing: "local", Outcome: InferenceOK}
	direct, other, key, run, agent, otherAgent, credited := base, base, base, base, base, base, base
	direct.CallerKind, direct.CallerID = "session", "direct"
	other.CallerKind, other.CallerID = "session", "other"
	key.CallerKind, key.CallerID = "key", "do-not-show-key"
	run.CallerKind, run.CallerID = "run", "do-not-show-run"
	agent.Feature, agent.CallerKind, agent.CallerID = AgentFeature, "omp", "external"
	otherAgent.Feature, otherAgent.CallerKind, otherAgent.CallerID = AgentFeature, "codex", "external"
	credited.CallerKind, credited.CallerID = "omp", "external"
	if err := s.SaveInferenceCalls([]InferenceCall{direct, direct, other, key, run, agent, otherAgent, credited}); err != nil {
		t.Fatal(err)
	}
	feature, err := s.InferenceUsage(context.Background(), 7, "feature")
	if err != nil || len(feature.Rows) != 2 || feature.Rows[0].Feature != "api" || feature.Rows[0].Calls != 6 || feature.Rows[1].Calls != 2 {
		t.Fatalf("by feature = %+v (%v)", feature, err)
	}
	for _, row := range feature.Rows {
		if row.CallerKind != "" || row.CallerID != "" || row.SessionLabel != "" || row.Model != "fallback" {
			t.Errorf("feature exposed caller or lost fallback model: %+v", row)
		}
	}
	session, err := s.InferenceUsage(context.Background(), 7, "session")
	if err != nil || len(session.Rows) != 6 || !reflect.DeepEqual(session.Series, feature.Series) {
		t.Fatalf("by session = %+v (%v)", session, err)
	}
	type caller struct{ feature, kind, id string }
	type result struct {
		calls int64
		label string
	}
	got := make(map[caller]result)
	for _, row := range session.Rows {
		got[caller{row.Feature, row.CallerKind, row.CallerID}] = result{row.Calls, row.SessionLabel}
	}
	want := map[caller]result{
		{"api", "", ""}: {2, ""}, {"api", "session", "direct"}: {2, "My direct session"}, {"api", "session", "other"}: {1, ""},
		{AgentFeature, "omp", "external"}: {1, "My imported session"}, {AgentFeature, "codex", "external"}: {1, "Other harness"},
		{"api", "omp", "external"}: {1, "My imported session"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("session breakdown = %+v, want %+v", got, want)
	}
}

func TestInferenceUsageTruncatesBreakdownButNotTrend(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	const limit = 500
	calls := make([]InferenceCall, 0, limit+2)
	for i := 0; i <= limit; i++ {
		calls = append(calls, InferenceCall{StartedAt: now.UnixMilli(), Feature: "api", Kind: "chat", RequestedModel: fmt.Sprintf("m%03d", i), Provider: "p", Billing: "local", Outcome: InferenceOK})
	}
	// The model that would lose an alphabetical tie actually has most calls.
	calls = append(calls, calls[limit])
	if err := s.SaveInferenceCalls(calls); err != nil {
		t.Fatal(err)
	}
	usage, err := s.InferenceUsage(context.Background(), 365, "feature")
	if err != nil || !usage.Truncated || len(usage.Rows) != limit || len(usage.Series) != 1 || usage.Series[0].Calls != limit+2 {
		t.Fatalf("inconsistent capped usage: %d rows, truncated %t, trend %+v (%v)", len(usage.Rows), usage.Truncated, usage.Series, err)
	}
	if usage.Rows[0].Model != "m500" || usage.Rows[0].Calls != 2 || usage.Rows[limit-1].Model != "m498" {
		t.Errorf("top and last rows = %+v, %+v", usage.Rows[0], usage.Rows[limit-1])
	}
}
