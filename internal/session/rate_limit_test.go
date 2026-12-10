package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

func TestHarnessRateLimitParsers(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 30, 9, 0, 0, 0, ny)
	tests := []struct {
		name, message string
		parse         limitParser
		want          time.Time
	}{
		{"claude", "You've hit your monthly spend limit; your session limit resets 10:20am (America/New_York)", parseClaudeLimit, time.Date(2026, time.September, 30, 10, 20, 0, 0, ny)},
		{"claude without minutes", "You've hit your monthly spend limit · your session limit resets 11pm (America/New_York)", parseClaudeLimit, time.Date(2026, time.September, 30, 23, 0, 0, 0, ny)},
		{"codex dated", "You've hit your usage limit. You can use Codex again at Sep 30, 2026 2:03 PM (America/New_York)", parseCodexLimit, time.Date(2026, time.September, 30, 14, 3, 0, 0, ny)},
		{"duration", "Quota limit reached; try again in 2 hours", parseDurationLimit, now.Add(2 * time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tt.parse(tt.message, now)
			if !ok || !got.Equal(tt.want) {
				t.Fatalf("got %v, %v; want %v", got, ok, tt.want)
			}
		})
	}
	if _, ok := parseClaudeLimit("ordinary failure at 10:20am (America/New_York)", now); ok {
		t.Fatal("non-limit message matched")
	}
}

func TestRestoreRecoversRecentRateLimitWithoutStructuredEvent(t *testing.T) {
	_, _, db := testSession(t)
	log, err := eventlog.New("recovered", db, 16)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{
		"kind": "message_chunk",
		"text": "You've hit your monthly spend limit · your session limit resets 11pm (America/New_York)",
	})
	if _, err := log.Append(eventlog.Event{Kind: "message_chunk", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	s, err := New("recovered", "recovered", agentadapter.Spec{Harness: "claude"}, newFake(), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Dispose(context.Background()) })
	latest, ok, err := log.LatestOfKind("rate_limit")
	if err != nil || !ok {
		t.Fatalf("recovered rate limit: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(latest.Event.Payload), `"state":"pending"`) {
		t.Fatalf("payload=%s", latest.Event.Payload)
	}
}

func TestRestoreDoesNotRecoverLimitSupersededByManualPrompt(t *testing.T) {
	_, _, db := testSession(t)
	log, err := eventlog.New("recovered-after-manual", db, 16)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []eventlog.Event{
		{Kind: "message_chunk", Payload: json.RawMessage(`{"kind":"message_chunk","text":"You've hit your monthly spend limit; your session limit resets 11pm (America/New_York)"}`)},
		{Kind: "user_message", Payload: json.RawMessage(`{"kind":"user_message","text":"continue"}`)},
		{Kind: "message_chunk", Payload: json.RawMessage(`{"kind":"message_chunk","text":"Work resumed."}`)},
	} {
		if _, err := log.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New("recovered-after-manual", "recovered-after-manual", agentadapter.Spec{Harness: "claude"}, newFake(), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Dispose(context.Background()) })
	if _, ok, err := log.LatestOfKind("rate_limit"); err != nil || ok {
		t.Fatalf("stale rate limit recovered: ok=%v err=%v", ok, err)
	}
}

func TestRateLimitOptInSchedulesContinueAndPersistsState(t *testing.T) {
	s, adapter, _ := testSession(t)
	s.Spec.Harness = "claude"
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().In(ny).Add(time.Hour).Format("3:04pm")
	s.detectRateLimit("You've hit your monthly spend limit; your session limit resets " + reset + " (America/New_York)")

	s.rateLimitMu.Lock()
	s.rateLimit.ResetAt = time.Now().Add(20 * time.Millisecond).UnixMilli()
	s.rateLimitMu.Unlock()
	if err := s.SetRateLimitAutoContinue(true, ""); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		adapter.mu.Lock()
		joined := strings.Join(adapter.prompts, ",")
		adapter.mu.Unlock()
		if strings.Contains(joined, "paused because this session hit its usage limit") {
			adapter.gate <- struct{}{}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	adapter.mu.Lock()
	got := append([]string(nil), adapter.prompts...)
	adapter.mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "paused because this session hit its usage limit") {
		t.Fatalf("prompts=%v", got)
	}

	// The "sent" state is recorded after the prompt is handed off, so poll.
	var payload string
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		latest, ok, err := s.Log.LatestOfKind("rate_limit")
		if err != nil || !ok {
			t.Fatalf("latest rate limit: ok=%v err=%v", ok, err)
		}
		if payload = string(latest.Event.Payload); strings.Contains(payload, `"state":"sent"`) {
			break
		}
	}
	if !strings.Contains(payload, `"state":"sent"`) {
		t.Fatalf("payload=%s", payload)
	}
	if err := s.Dispose(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRateLimitWakeSendsQueuedMessage(t *testing.T) {
	s, adapter, _ := testSession(t)
	s.Spec.Harness = "claude"
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().In(ny).Add(time.Hour).Format("3:04pm")
	s.detectRateLimit("You've hit your monthly spend limit; your session limit resets " + reset + " (America/New_York)")

	s.rateLimitMu.Lock()
	s.rateLimit.ResetAt = time.Now().Add(20 * time.Millisecond).UnixMilli()
	s.rateLimitMu.Unlock()
	if err := s.SetRateLimitAutoContinue(true, "Pick up with the failing federation test."); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		adapter.mu.Lock()
		got := append([]string(nil), adapter.prompts...)
		adapter.mu.Unlock()
		if len(got) > 0 {
			if !strings.Contains(got[0], "paused because this session hit its usage limit") || !strings.Contains(got[0], "Pick up with the failing federation test.") {
				t.Fatalf("wake prompt=%q", got[0])
			}
			adapter.gate <- struct{}{}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("queued wake message was not sent")
}

func TestManualPromptSupersedesPendingRateLimit(t *testing.T) {
	s, adapter, _ := testSession(t)
	s.Spec.Harness = "claude"
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().In(ny).Add(time.Hour).Format("3:04pm")
	s.detectRateLimit("You've hit your monthly spend limit; your session limit resets " + reset + " (America/New_York)")
	if err := s.SetRateLimitAutoContinue(true, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	payload, _ := json.Marshal(map[string]any{"kind": "user_message", "text": "continue manually"})
	if _, err := s.append(eventlog.Event{Kind: "user_message", Payload: payload}); err != nil {
		t.Fatal(err)
	}

	s.rateLimitMu.Lock()
	state := s.rateLimit
	s.rateLimitMu.Unlock()
	if state.State != "superseded" || state.Enabled {
		t.Fatalf("state=%+v", state)
	}
	adapter.mu.Lock()
	prompts := append([]string(nil), adapter.prompts...)
	adapter.mu.Unlock()
	if len(prompts) != 0 {
		t.Fatalf("auto-continue prompts=%v", prompts)
	}
}

func TestRateLimitAutoContinueRemindsParentAboutSubagents(t *testing.T) {
	s, adapter, _ := testSession(t)
	s.Spec.Harness = "claude"
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	childPayload, _ := json.Marshal(map[string]any{
		"kind": "tool_call", "id": "child-work", "parentId": "spawn-child",
	})
	if _, err := s.append(eventlog.Event{Kind: "tool_call", Payload: childPayload}); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().In(ny).Add(time.Hour).Format("3:04pm")
	s.detectRateLimit("You've hit your monthly spend limit; your session limit resets " + reset + " (America/New_York)")

	s.rateLimitMu.Lock()
	s.rateLimit.ResetAt = time.Now().Add(20 * time.Millisecond).UnixMilli()
	s.rateLimitMu.Unlock()
	if err := s.SetRateLimitAutoContinue(true, ""); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	var got string
	for time.Now().Before(deadline) {
		adapter.mu.Lock()
		if len(adapter.prompts) > 0 {
			got = adapter.prompts[0]
		}
		adapter.mu.Unlock()
		if got != "" {
			adapter.gate <- struct{}{}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(got, "paused because this session hit its usage limit") || !strings.Contains(got, "sub-agents") || !strings.Contains(got, "resume them") {
		t.Fatalf("auto-continue prompt = %q", got)
	}
	if err := s.Dispose(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRateLimitParserIsHarnessSpecific(t *testing.T) {
	s, _, _ := testSession(t)
	s.Spec = agentadapter.Spec{Harness: "gemini"}
	s.detectRateLimit("You've hit your monthly spend limit; your session limit resets 10:20am (America/New_York)")
	if _, ok, err := s.Log.LatestOfKind("rate_limit"); err != nil || ok {
		t.Fatalf("unexpected rate limit: ok=%v err=%v", ok, err)
	}
}

func TestCodexRateLimitDetectedFromAssistantChunks(t *testing.T) {
	s, _, _ := testSession(t)
	s.Spec.Agent = "codex"
	for _, text := range []string{
		"You've hit your usage limit. Upgrade to Pro, visit settings ",
		"to purchase more credits or try again at 10:22 PM.",
	} {
		payload, _ := json.Marshal(map[string]any{"kind": "message_chunk", "text": text})
		if _, err := s.append(eventlog.Event{Kind: "message_chunk", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	latest, ok, err := s.Log.LatestOfKind("rate_limit")
	if err != nil || !ok {
		t.Fatalf("assistant limit not detected: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(latest.Event.Payload), `"harness":"codex"`) {
		t.Fatalf("payload=%s", latest.Event.Payload)
	}
}

// detectRateLimit checks text as a failed turn's error message.
func (s *Session) detectRateLimit(message string) {
	s.detectRateLimitAt(message, time.Now(), true)
}

func appendEvent(t *testing.T, s *Session, kind string, fields map[string]any) {
	t.Helper()
	fields["kind"] = kind
	payload, _ := json.Marshal(fields)
	if _, err := s.append(eventlog.Event{Kind: kind, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestDurationLimitInAssistantProseIsIgnored(t *testing.T) {
	s, _, _ := testSession(t)
	s.Spec.Agent = "omp"
	// An agent explaining the detector streams its trigger phrase in pieces;
	// a turn that ends normally must never produce a limit widget.
	for _, text := range []string{
		`The parser requires "limit"/"quota" plus a duration like "res`,
		`ets in 5 minutes" before it fires.`,
		` Quota limit reached; try again in 2 hours.`,
	} {
		appendEvent(t, s, "message_chunk", map[string]any{"text": text})
	}
	if _, ok, err := s.Log.LatestOfKind("rate_limit"); err != nil || ok {
		t.Fatalf("assistant prose detected as rate limit: ok=%v err=%v", ok, err)
	}
}

func TestDurationLimitDetectedOnceWhenTurnFails(t *testing.T) {
	s, _, _ := testSession(t)
	s.Spec.Agent = "omp"
	for _, text := range []string{"Quota limit reached; ", "try again in 2 hours."} {
		appendEvent(t, s, "message_chunk", map[string]any{"text": text})
	}
	appendEvent(t, s, "error", map[string]any{"message": "Internal error"})
	replay, err := s.Log.ReplaySince(0)
	if err != nil {
		t.Fatal(err)
	}
	limits := 0
	for _, logged := range replay.Events {
		if logged.Event.Kind == "rate_limit" {
			limits++
		}
	}
	if limits != 1 {
		t.Fatalf("rate_limit events=%d, want 1", limits)
	}
}
