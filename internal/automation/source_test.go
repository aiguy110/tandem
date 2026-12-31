package automation

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

// pinnedScript prints word and its own path.
func pinnedScript(cron, word string) string {
	return "/**\n * @tandem\n * name: watcher\n * approval: source\n * schedule:\n *   cron: \"" + cron +
		"\"\n */\nconsole.log(\"" + word + "\", import.meta.path);\n"
}

func (f *approvalFixture) health(id string) JobHealth {
	f.t.Helper()
	job, err := f.base.Store.AutomationJob(id)
	if err != nil || job == nil {
		f.t.Fatalf("job=%+v err=%v", job, err)
	}
	return f.base.JobHealth(*job)
}

// approve proposes the file's version and allows it.
func (f *approvalFixture) approve(d *approvalDaemon) (raisedCard, InvocationResult) {
	f.t.Helper()
	caller := f.ask(f.t.Context(), d)
	card := receive(f.t, d.sess.cards, "card")
	card.answer <- "allow"
	got := receive(f.t, caller, "result")
	if got.err != nil || got.result.Status != "approved" {
		f.t.Fatalf("result = %+v", got)
	}
	return card, got.result
}

// runs starts the script as a trigger does and checks which version ran.
func (f *approvalFixture) runs(word string) {
	f.t.Helper()
	result, err := f.base.RunTriggered(f.t.Context(), f.repo.Root, ".tandem/scripts/watcher.ts", nil, nil)
	if err != nil || result.Stdout != word+" "+f.path+"\n" {
		f.t.Fatalf("result=%+v err=%v, want %s from %s", result, err, word, f.path)
	}
}

func TestApprovedSourceRunsUntilTheNextApproval(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	one := pinnedScript("every 15m", "one")
	f.write(one)
	if _, err := f.base.RunTriggered(t.Context(), f.repo.Root, ".tandem/scripts/watcher.ts", nil, nil); !errors.Is(err, errSourceUnapproved) {
		t.Fatalf("unapproved script: err=%v", err)
	}

	card, approved := f.approve(d)
	if card.source == nil || card.source.Old != "" || card.source.New != one || card.source.Path != ".tandem/scripts/watcher.ts" {
		t.Fatalf("card source = %+v", card.source)
	}
	f.runs("one")

	two := pinnedScript("every 30m", "two")
	f.write(two)
	f.runs("one")
	if health := f.health(approved.JobID); health.State != JobStateSourceChanged || health.Review == nil || health.Review.Old != one || health.Review.New != two {
		t.Fatalf("health = %+v", health)
	}

	// The scheduler runs the approved version too, on its registered schedule.
	job, err := f.base.Store.AutomationJob(approved.JobID)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := &Scheduler{Service: f.base}
	result, err := scheduler.runJob(t.Context(), *job, time.Now(), invocation{trigger: triggerScheduled})
	if err != nil || !strings.HasPrefix(result.Stdout, "one ") {
		t.Fatalf("scheduled result=%+v err=%v", result, err)
	}
	run, err := f.base.Store.AutomationRun(result.RunID)
	if err != nil || run.SourceHash != sourceHash([]byte(one)) {
		t.Fatalf("run=%+v err=%v", run, err)
	}

	// A denied change leaves everything as it was.
	caller := f.ask(t.Context(), d)
	card = receive(t, d.sess.cards, "card")
	if card.source.Old != one || card.source.New != two {
		t.Fatalf("card source = %+v", card.source)
	}
	card.answer <- "deny"
	if got := receive(t, caller, "result"); !errors.Is(got.err, errGrantDenied) {
		t.Fatalf("denied result = %+v", got)
	}
	f.runs("one")

	// A file that does not even parse does not stop it either.
	f.write("/**\n * @tandem\n * name: [\n */\n")
	f.runs("one")
	if health := f.health(approved.JobID); health.State != JobStateSourceChanged || health.Review != nil || !strings.Contains(health.Detail, "cannot be approved") {
		t.Fatalf("health = %+v", health)
	}

	f.write(two)
	f.approve(d)
	f.runs("two")
	if health := f.health(approved.JobID); health.State != JobStateOK || health.Review != nil {
		t.Fatalf("health = %+v", health)
	}
}

func TestDroppingSourceApprovalIsApprovedOnce(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	f.write(pinnedScript("every 15m", "one"))
	f.approve(d)
	free := func(word string) string {
		return strings.Replace(pinnedScript("every 15m", word), " * approval: source\n", "", 1)
	}
	f.write(free("two"))
	f.runs("one")
	if card, _ := f.approve(d); !strings.Contains(card.text, "later edits will run without asking you") {
		t.Fatalf("card = %q", card.text)
	}
	f.runs("two")
	f.write(free("three"))
	f.runs("three")
}

func TestSourceCardSurvivesRestart(t *testing.T) {
	f := newApprovalFixture(t)
	f.write(pinnedScript("every 15m", "one"))
	first := f.start(true, time.Minute)
	caller := f.ask(t.Context(), first)
	before := receive(t, first.sess.cards, "card")
	first.stop()
	receive(t, caller, "result")

	d := f.start(true, time.Minute)
	card := receive(t, d.sess.cards, "card after restart")
	if card.id != before.id || card.source == nil || *card.source != *before.source {
		t.Fatalf("card = %+v, was %+v", card, before)
	}
	card.answer <- "allow"
	receive(t, d.notices, "notice")
	f.runs("one")
}

func TestSourceApprovalRefusesMovedBase(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	f.write(strings.Replace(approvalScript, " * schedule:", " * approval: source\n * schedule:", 1))
	caller := f.ask(t.Context(), d)
	card := receive(t, d.sess.cards, "card")
	other := pinnedScript("every 15m", "other")
	saved, err := f.base.Store.ApproveAutomationSource(storepkg.AutomationApprovedSource{RepositoryID: f.repo.ID,
		ScriptPath: ".tandem/scripts/watcher.ts", Source: []byte(other), SourceHash: sourceHash([]byte(other))}, "")
	if err != nil || !saved {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
	card.answer <- "allow"
	if got := receive(t, caller, "result"); !errors.Is(got.err, errSourceMoved) {
		t.Fatalf("result = %+v", got)
	}
	f.want(d, false, 0, 0)
	f.runs("other")
}

func TestSourceApprovalNeedsSelfContainedScript(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	f.write(pinnedScript("every 15m", "one") + "import { helper } from \"./helper\";\n")
	if got := receive(t, f.ask(t.Context(), d), "result"); got.err == nil || !strings.Contains(got.err.Error(), `imports "./helper"`) {
		t.Fatalf("result = %+v", got)
	}
	if len(d.sess.cards) != 0 {
		t.Fatal("a card was raised")
	}
	for source, want := range map[string]string{
		`import "../lib/x.ts"`:                    "../lib/x.ts",
		`const m = await import( './late.ts' )`:   "./late.ts",
		`require("/etc/x.js")`:                    "/etc/x.js",
		`export * from ".."`:                      "..",
		"import {\n  a,\n} from\n  './many'":      "./many",
		`import { report } from "tandem:runtime"`: "",
		`import fs from "node:fs"`:                "",
		`import YAML from "yaml"`:                 "",
		`Array.from("/a/b")`:                      "",
	} {
		if got := localImport([]byte(source)); got != want {
			t.Errorf("localImport(%q) = %q, want %q", source, got, want)
		}
	}
	if _, err := ParseManifest([]byte("/**\n * @tandem\n * name: x\n * approval: always\n */\n")); err == nil {
		t.Error("an unknown approval value was accepted")
	}
}

func TestUnapprovedSourceSkipsScheduledRun(t *testing.T) {
	f := newApprovalFixture(t)
	undeclared := strings.Replace(pinnedScript("every 15m", "one"), " * approval: source\n", "", 1)
	f.write(undeclared)
	script, err := LoadScript(f.repo.Root, ".tandem/scripts/watcher.ts")
	if err != nil {
		t.Fatal(err)
	}
	job, err := f.base.registerJob(f.repo, script)
	if err != nil {
		t.Fatal(err)
	}
	f.write(pinnedScript("every 15m", "one"))
	scheduler := &Scheduler{Service: f.base}
	for range brokenAfter + 1 {
		if _, err := scheduler.runJob(t.Context(), job, time.Now(), invocation{trigger: triggerScheduled}); !errors.Is(err, errSourceUnapproved) {
			t.Fatalf("err = %v", err)
		}
	}
	runs, err := f.base.Store.AutomationRuns(job.ID, 10)
	if err != nil || len(runs) == 0 || runs[0].Outcome != "awaiting_approval" {
		t.Fatalf("runs=%+v err=%v", runs, err)
	}
	if health := f.health(job.ID); health.State != JobStateAwaitingApproval || health.Review == nil {
		t.Fatalf("health = %+v", health)
	}
}

func TestSyncJobApprovesOnlyTheReviewedSource(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	f.write(pinnedScript("every 15m", "one"))
	_, approved := f.approve(d)
	id := approved.JobID
	f.write(pinnedScript("every 30m", "two"))
	reviewed := f.health(id).Review.Token
	if _, err := f.base.SyncJob(id, ""); err == nil || !strings.Contains(err.Error(), "review it first") {
		t.Fatalf("without a review: %v", err)
	}
	f.write(pinnedScript("every 30m", "three"))
	if _, err := f.base.SyncJob(id, reviewed); err == nil || !strings.Contains(err.Error(), "review the change again") {
		t.Fatalf("with a stale review: %v", err)
	}
	f.runs("one")
	job, err := f.base.SyncJob(id, f.health(id).Review.Token)
	if err != nil || job.ID != id || job.Cron != "every 30m" {
		t.Fatalf("job=%+v err=%v", job, err)
	}
	f.runs("three")
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if health := f.health(id); health.State != JobStateMissing {
		t.Fatalf("health without the file = %+v", health)
	}
}

func TestRunRefusesUnapprovedSource(t *testing.T) {
	f := newApprovalFixture(t)
	d := f.start(true, time.Minute)
	d.Runner = f.base.Runner
	run := func() (InvocationResult, error) {
		return d.Run(t.Context(), RunRequest{SessionID: "s1", WorkspaceCWD: f.repo.Root, Path: ".tandem/scripts/watcher.ts"})
	}
	f.write(pinnedScript("every 15m", "one"))
	if result, err := run(); err == nil || result.Status != "rejected" || !strings.Contains(err.Error(), "scripts_preapprove") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.approve(d)
	if result, err := run(); err != nil || !strings.HasPrefix(result.Stdout, "one ") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.write(pinnedScript("every 15m", "two"))
	if result, err := run(); err == nil || result.Status != "rejected" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
