package automation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

func testAutomationService(t *testing.T) (*Service, repository) {
	t.Helper()
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	db, err := storepkg.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is required for automation service tests")
	}
	paddler, err := resolveRepository(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Store: db, Runner: Runner{BunCommand: bun}, Token: "secret"}, paddler
}

func TestServiceExecutePersistsQuietAndFailedOutcomes(t *testing.T) {
	service, repo := testAutomationService(t)
	quiet, err := service.execute(context.Background(), repo, "<evaluate>", []byte(`
import { report } from "tandem:runtime";
console.log("checked");
report({wakeAgent: false, context: {count: 0}});
	`), Manifest{Name: "quiet"}, invocation{trigger: "evaluate"})
	if err != nil {
		t.Fatal(err)
	}
	if quiet.Status != "succeeded_quiet" || quiet.Stdout != "checked\n" || quiet.Report == nil || quiet.Report.WakeAgent {
		t.Fatalf("quiet=%+v", quiet)
	}
	storedQuiet, err := service.Store.AutomationRun(quiet.RunID)
	if err != nil || storedQuiet == nil || storedQuiet.Outcome != "succeeded_quiet" {
		t.Fatalf("stored quiet=%+v err=%v", storedQuiet, err)
	}

	failed, err := service.execute(context.Background(), repo, "<evaluate>", []byte(`
console.error("boom");
process.exit(7);
	`), Manifest{Name: "failed"}, invocation{trigger: "evaluate"})
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != "failed" || failed.ExitCode != 7 || failed.Stderr != "boom\n" {
		t.Fatalf("failed=%+v", failed)
	}
	storedFailed, err := service.Store.AutomationRun(failed.RunID)
	if err != nil || storedFailed == nil || storedFailed.Reason != "script_failed" {
		t.Fatalf("stored failed=%+v err=%v", storedFailed, err)
	}
}

type transcriptTool struct{}

func (transcriptTool) Invoke(context.Context, string, json.RawMessage) (any, error) {
	return json.RawMessage(`{"structuredContent":{"finalReply":"Private final reply","entries":[{"text":"Private prompt"}]}}`), nil
}

func (transcriptTool) Close() error { return nil }

func TestTurnReadLeavesTranscriptOutOfAutomationAudit(t *testing.T) {
	s, repo := testAutomationService(t)
	const tool = "tandem-control.turn_read"
	s.Tools = func(context.Context, string, string, []string, string) (ToolSession, error) {
		return transcriptTool{}, nil
	}
	result, err := s.execute(context.Background(), repo, "<evaluate>", []byte(`
import { tools } from "tandem:runtime";
const turn = await tools.call("tandem-control.turn_read", {sessionId:"example", promptId:"first"});
if (turn.structuredContent.finalReply !== "Private final reply") throw new Error("Script did not get the transcript");
`), Manifest{Name: "audit", Tools: []ToolPermission{{Name: tool, Reason: "Read a turn"}}}, invocation{trigger: "evaluate"})
	if err != nil || result.Status != "succeeded_quiet" {
		t.Fatalf("run=%+v err=%v", result, err)
	}
	calls, err := s.Store.AutomationToolCalls(result.RunID)
	if err != nil || len(calls) != 1 {
		t.Fatalf("calls=%+v err=%v", calls, err)
	}
	got := calls[0]
	if got.ToolName != tool || got.CompletedAt == nil ||
		!strings.Contains(string(got.Arguments), `"promptId":"first"`) ||
		string(got.Result) != `{"redacted":"turn transcript"}` {
		t.Fatalf("unexpected audit record: %+v", got)
	}
}

func TestRegisterJobPersistsWakeSuppression(t *testing.T) {
	service, repo := testAutomationService(t)
	job, err := service.registerJob(repo, Script{Path: ".tandem/scripts/check.ts", Manifest: Manifest{
		Name:     "check",
		Schedule: &ScheduleSpec{Cron: "every 5m"},
		Wake:     &WakeSpec{AgentProfile: "triage", Suppression: WakeSuppressionWhileActive},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if job.WakeSuppression != WakeSuppressionWhileActive {
		t.Fatalf("job=%+v", job)
	}
	stored, err := service.Store.AutomationJob(job.ID)
	if err != nil || stored == nil || stored.WakeSuppression != WakeSuppressionWhileActive {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
}

func TestServiceHTTPRequiresBearerToken(t *testing.T) {
	service := &Service{Token: "secret"}
	request := httptest.NewRequest(http.MethodPost, "/internal/automation/run", nil)
	response := httptest.NewRecorder()
	service.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestResolveRepositorySharesPaddlerAcrossWorktree(t *testing.T) {
	repo := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Tandem", "GIT_AUTHOR_EMAIL=tandem@example.test", "GIT_COMMITTER_NAME=Tandem", "GIT_COMMITTER_EMAIL=tandem@example.test")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit(repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "README.md")
	runGit(repo, "commit", "-qm", "initial")
	worktree := filepath.Join(t.TempDir(), "worktree")
	runGit(repo, "worktree", "add", "-qb", "automation-test", worktree)
	mainID, err := resolveRepository(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	worktreeID, err := resolveRepository(context.Background(), worktree)
	if err != nil {
		t.Fatal(err)
	}
	if mainID.ID != worktreeID.ID {
		t.Fatalf("main=%q worktree=%q", mainID.ID, worktreeID.ID)
	}
}

func TestPaddlerWakeQueuesReportInsteadOfSpawning(t *testing.T) {
	service, repo := testAutomationService(t)
	var reports []ScriptReport
	service.Reported = func(_ context.Context, r ScriptReport) error {
		reports = append(reports, r)
		if r.Wake == "paddler:gone" {
			return errors.New("paddler is missing or archived")
		}
		return nil
	}
	wake := func(profile string) (InvocationResult, error) {
		return service.execute(context.Background(), repo, "<evaluate>", []byte(`
import { report } from "tandem:runtime";
report({wakeAgent: true, agentProfile: "`+profile+`", context: {slots: 2}});
	`), Manifest{Name: "wake", Wake: &WakeSpec{AgentProfile: "triage", Prompt: "Book a slot."}}, invocation{trigger: "evaluate"})
	}
	result, err := wake("paddler:visa")
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentProfile != "paddler:visa" || result.WokenAgentID != "" || result.Status != "succeeded_wake_requested" {
		t.Fatalf("result = %+v", result)
	}
	if len(reports) != 1 || reports[0].Wake != "paddler:visa" || reports[0].RunID != result.RunID || reports[0].Repo != repo.Root ||
		!strings.Contains(reports[0].Handoff, "Book a slot.") || !strings.Contains(reports[0].Handoff, `"slots": 2`) || !strings.Contains(reports[0].Context, `"slots":2`) {
		t.Fatalf("reports = %+v", reports)
	}
	if wakeup, err := service.Store.AutomationWakeup(result.RunID); err != nil || wakeup == nil || wakeup.Status != "queued" || wakeup.SessionID != nil {
		t.Fatalf("wakeup = %+v err=%v", wakeup, err)
	}

	failed, err := wake("paddler:gone")
	if err == nil {
		t.Fatal("a wake to a missing paddler succeeded")
	}
	if wakeup, _ := service.Store.AutomationWakeup(failed.RunID); wakeup == nil || wakeup.Status != "failed" {
		t.Fatalf("failed wakeup = %+v", wakeup)
	}

	reports = nil
	quiet, err := service.execute(context.Background(), repo, "<evaluate>", []byte(`console.log("nothing");`), Manifest{Name: "quiet"}, invocation{trigger: "evaluate"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Wake != "" || reports[0].Outcome != "succeeded_quiet" || reports[0].RunID != quiet.RunID {
		t.Fatalf("quiet run reports = %+v", reports)
	}
}

// A report with named wakes reaches the paddler once per thread, each with its
// own context; one that cannot be queued does not stop the rest.
func TestReportNamedWakes(t *testing.T) {
	service, repo := testAutomationService(t)
	var reports []ScriptReport
	service.Reported = func(_ context.Context, r ScriptReport) error {
		reports = append(reports, r)
		if r.Thread == "bad" {
			return errors.New("inbox full")
		}
		return nil
	}
	run := func(profile, wakes, after string) (InvocationResult, error) {
		reports = nil
		return service.execute(context.Background(), repo, "<evaluate>", []byte(`
import { report } from "tandem:runtime";
report({wakeAgent: true, context: {shared: true}, wakes: `+wakes+`});
`+after), Manifest{Name: "wake", Wake: &WakeSpec{AgentProfile: profile, Prompt: "Work."}}, invocation{trigger: "evaluate"})
	}
	result, err := run("paddler:visa", `[{thread: "bad"}, {thread: "2.3", context: {item: "button"}}]`, "")
	if err == nil || !strings.Contains(err.Error(), "inbox full") {
		t.Fatalf("err = %v, want the failed wake", err)
	}
	if len(reports) != 2 || reports[0].Thread != "bad" || reports[1].Thread != "2.3" || !strings.Contains(reports[0].Context, "shared") || reports[1].Context != `{"item":"button"}` ||
		!strings.Contains(reports[1].Handoff, `"item": "button"`) || strings.Contains(reports[1].Handoff, "shared") {
		t.Fatalf("reports = %+v", reports)
	}
	if wakeup, _ := service.Store.AutomationWakeup(result.RunID); wakeup == nil || wakeup.Status != "failed" {
		t.Fatalf("wakeup = %+v, want failed", wakeup)
	}

	// A run in another worktree reports as the main checkout, so its wakes
	// continue the same threads.
	main := repo.Root
	repo.Root = filepath.Join(t.TempDir(), "worktree")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "--orphan", repo.Root).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v: %s", err, out)
	}
	if _, err := run("paddler:visa", `[{thread: "2.3"}]`, ""); err != nil || len(reports) != 1 || reports[0].Repo != main {
		t.Fatalf("worktree run reports = %+v err=%v, want repo %s", reports, err, main)
	}
	repo.Root = main

	// A run that fails after reporting wakes the script's own thread once.
	if _, err := run("paddler:visa", `[{thread: "a"}, {thread: "b"}]`, "process.exit(1);"); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Thread != "" || reports[0].Outcome != "failed" {
		t.Fatalf("failed run reports = %+v", reports)
	}

	for name, c := range map[string]struct{ profile, wakes string }{
		"duplicate thread": {"paddler:visa", `[{thread: "a"}, {thread: "a"}]`},
		"bad thread name":  {"paddler:visa", `[{thread: "a b"}]`},
		"too many":         {"paddler:visa", `Array.from({length: 9}, (_, i) => ({thread: "t" + i}))`},
		"not a paddler":    {"triage", `[{thread: "a"}]`},
	} {
		if result, _ := run(c.profile, c.wakes, ""); result.Status != "runner_failed" || len(reports) != 1 || reports[0].Wake != "" {
			t.Errorf("%s: status = %q reports = %+v, want runner_failed waking no one", name, result.Status, reports)
		}
	}
}

// A scheduled job failing the same way every run wakes its agent once, again
// when the error changes, and again once failureRewake has passed.
func TestRepeatedScheduledFailureWakesOnce(t *testing.T) {
	service, repo := testAutomationService(t)
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	service.Now = func() time.Time { return now }
	var woke []string
	service.Reported = func(_ context.Context, r ScriptReport) error {
		if r.Wake != "" {
			woke = append(woke, r.RunID)
		}
		return nil
	}
	manifest := Manifest{Name: "roster", Schedule: &ScheduleSpec{Cron: "every 30m"}, Wake: &WakeSpec{AgentProfile: "paddler:generalist"}}
	job, err := service.registerJob(repo, Script{Path: ".tandem/scripts/roster.ts", Manifest: manifest})
	if err != nil {
		t.Fatal(err)
	}
	fail := func(message string) storepkg.AutomationRun {
		t.Helper()
		// The run ID in the error differs every run, as a real caller ID does.
		result, err := service.execute(context.Background(), repo, "<evaluate>", []byte(`
console.error("`+message+` run-" + crypto.randomUUID().replaceAll("-", "").slice(0, 20));
process.exit(1);
	`), manifest, invocation{trigger: "scheduled", jobID: &job.ID})
		if err != nil {
			t.Fatal(err)
		}
		run, err := service.Store.AutomationRun(result.RunID)
		if err != nil || run == nil {
			t.Fatalf("run = %+v err=%v", run, err)
		}
		now = now.Add(30 * time.Minute)
		return *run
	}
	first := fail("unknown calling agent")
	second := fail("unknown calling agent")
	changed := fail("permission denied")
	if first.Reason != reasonScriptFailed || second.Reason != reasonScriptFailedRepeat || changed.Reason != reasonScriptFailed {
		t.Fatalf("reasons = %q, %q, %q", first.Reason, second.Reason, changed.Reason)
	}
	repeat := fail("permission denied")
	now = now.Add(failureRewake)
	later := fail("permission denied")
	if repeat.Reason != reasonScriptFailedRepeat || later.Reason != reasonScriptFailed {
		t.Fatalf("repeat reason = %q, after rewake = %q", repeat.Reason, later.Reason)
	}
	if want := []string{first.ID, changed.ID, later.ID}; !slices.Equal(woke, want) {
		t.Fatalf("woke = %v, want %v", woke, want)
	}
}

func TestSyncJobReregistersAndKeepsUserPause(t *testing.T) {
	service, repo := testAutomationService(t)
	var cleared []string
	service.AlertsCleared = func(_ string, kinds []string) { cleared = append(cleared, kinds...) }
	dir := filepath.Join(repo.Root, ".tandem", "scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "poll.ts"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("/**\n * @tandem\n * name: poll\n * schedule:\n *   cron: \"every 5m\"\n */\nconsole.log('hi');\n")
	script, err := LoadScript(repo.Root, ".tandem/scripts/poll.ts")
	if err != nil {
		t.Fatal(err)
	}
	job, err := service.registerJob(repo, script)
	if err != nil {
		t.Fatal(err)
	}
	write("/**\n * @tandem\n * name: poll\n * schedule:\n *   cron: \"every 10m\"\n */\nconsole.log('hi');\n")
	if got := service.JobHealth(job).State; got != JobStateDrifted {
		t.Fatalf("health=%q, want drifted", got)
	}
	if err := service.SetAutomationJobEnabled(job.ID, false); err != nil {
		t.Fatal(err)
	}
	cleared = nil
	synced, err := service.SyncJob(job.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := service.Store.AutomationJob(job.ID)
	if err != nil || stored == nil {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
	if synced.ID != job.ID || stored.Cron != "every 10m" || stored.Enabled || stored.PausedBy != PausedByUser {
		t.Fatalf("stored=%+v, want the new cron and the user's pause kept", stored)
	}
	if got := service.JobHealth(*stored).State; got != JobStatePaused {
		t.Fatalf("health=%q, want paused", got)
	}
	if strings.Join(cleared, ",") != JobAlertBroken+","+JobAlertDrifted+","+JobAlertWakeFailed+","+JobAlertEventsFailed {
		t.Fatalf("cleared=%v", cleared)
	}

	write("/**\n * @tandem\n * name: poll\n * schedule:\n *   cron: \"every 10m\"\n * tools:\n *   - name: tandem-playwright.browser_navigate\n *     reason: look\n */\nconsole.log('hi');\n")
	if _, err := service.SyncJob(job.ID, ""); err == nil || !strings.Contains(err.Error(), "scripts_preapprove") {
		t.Fatalf("sync with an ungranted tool: err=%v", err)
	}

	cleared = nil
	if err := service.UnregisterJob(job.ID); err != nil {
		t.Fatal(err)
	}
	if stored, err := service.Store.AutomationJob(job.ID); err != nil || stored != nil {
		t.Fatalf("after unregister job=%+v err=%v", stored, err)
	}
	if len(cleared) != 6 {
		t.Fatalf("cleared=%v, want every alert kind", cleared)
	}
	if err := service.UnregisterJob(job.ID); err == nil {
		t.Fatal("unregistering a missing job succeeded")
	}
}

func TestRunTriggeredRefusesUngrantedTools(t *testing.T) {
	service, repo := testAutomationService(t)
	dir := filepath.Join(repo.Root, ".tandem", "scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "/**\n * @tandem\n * name: needs-tools\n * tools:\n *   - name: tandem-playwright.browser_navigate\n *     reason: look\n */\nconsole.log('hi');\n"
	if err := os.WriteFile(filepath.Join(dir, "check.ts"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RunTriggered(context.Background(), repo.Root, ".tandem/scripts/check.ts", nil, nil); err == nil || !strings.Contains(err.Error(), "run it once from a session") {
		t.Fatalf("err = %v", err)
	}
}

func TestRepositoryNameIsMainCheckoutNotWorktree(t *testing.T) {
	for _, tc := range []struct{ id, root, want string }{
		{"/home/u/Projects/home-base/.git", "/home/u/.tandem/worktrees/home-base/rutherford-654", "home-base"},
		{"/srv/git/tools.git", "/home/u/.tandem/worktrees/tools/x-1", "tools"},
	} {
		if got := (repository{ID: tc.id, Root: tc.root}).Name(); got != tc.want {
			t.Errorf("Name(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
