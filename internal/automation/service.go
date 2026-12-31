package automation

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/cron"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

// ToolSession is a run-scoped view of MCP servers. Implementations expose only
// the tools requested by the script and approved for its repository.
type ToolSession interface {
	Invoke(context.Context, string, json.RawMessage) (any, error)
	Close() error
}

type ToolSessionFactory func(context.Context, string, string, []string, string) (ToolSession, error)

type Service struct {
	Store          *storepkg.Store
	Agents         *registry.Registry
	Runner         Runner
	Tools          ToolSessionFactory
	CaptureBrowser func(context.Context, string) (kind, ref string, cleanup func(), err error)
	Now            func() time.Time
	Token          string
	// RunEnv returns variables added to one run's script process.
	RunEnv func(runID string) []string
	// StateRoot holds one directory per saved script, given to its runs as
	// TANDEM_STATE_DIR. "" leaves that out.
	StateRoot string
	// Reported receives every finished run (orchestration's
	// script_reported). A wake profile written as paddler:<slug> is
	// delivered through it to that paddler's inbox instead of spawning a
	// profile session.
	Reported func(context.Context, ScriptReport) error
	// Alerted receives job alerts (JobAlert*); AlertsCleared says the given
	// alert kinds no longer apply to a job.
	Alerted       func(JobAlert)
	AlertsCleared func(jobID string, kinds []string)
	// SubscriptionsChanged is called after a job was registered, removed,
	// paused or resumed by the user.
	SubscriptionsChanged func()
	// WokeSession is told of a session a run with a causation chain started.
	WokeSession func(sessionID string, chain []string)

	// Notify hands a session the outcome of a preapproval no call waits for.
	Notify func(sessionID, text string) error
	// AnswerWait is how long Preapprove waits for the user before it returns
	// "pending"; nil means DefaultAnswerWait.
	AnswerWait func(sessionID string) time.Duration

	preapprovals preapprovals
	// session replaces Agents.Get in tests.
	session func(id string) permissionRequester
	// activeRuns maps a run ID to its activeRun.
	activeRuns sync.Map
	// failedWakes maps a job ID to the wake error last alerted; see noteWake.
	failedWakes sync.Map
	// shipped holds the shippedKey of every script that comes with Tandem.
	shipped sync.Map
	// scheduler is set by Scheduler.Start; RunJobNow goes through it.
	scheduler *Scheduler
}

type activeRun struct {
	name    string // its manifest's name
	paddler string // the local paddler its manifest wakes, if any
	chain   []string
}

// Triggers of a job's run.
const (
	triggerScheduled = "scheduled" // a cron tick
	triggerManual    = "manual"    // RunNow
	triggerEvent     = "event"     // events the script subscribes to
)

// invocation says how and why one script run starts.
type invocation struct {
	args        []string
	trigger     string
	jobID       *string
	scheduledAt *int64
	events      []orchestration.ScriptEvent
	// chain lists the triggers, intents and jobs that led to the run (the
	// causation guard), including the one that starts it.
	chain []string
	// retrying means a failure will be retried, so it wakes no one yet.
	retrying bool
	// timeout ends the script after this long; 0 is no limit.
	timeout time.Duration
	// pinned runs the given source instead of the script file's content.
	pinned bool
}

// RunChain returns a running script's causation chain.
func (s *Service) RunChain(runID string) []string {
	value, ok := s.activeRuns.Load(runID)
	if !ok {
		return nil
	}
	return value.(activeRun).chain
}

// RunPaddler returns the paddler a running script acts for: the slug of its
// manifest's wake.agentProfile paddler:<slug>, "" for none or a finished run.
func (s *Service) RunPaddler(runID string) string {
	slug, _ := s.ActiveRun(runID)
	return slug
}

// ActiveRun identifies a running script, including scripts with no paddler.
func (s *Service) ActiveRun(runID string) (paddler string, active bool) {
	value, ok := s.activeRuns.Load(runID)
	if !ok {
		return "", false
	}
	return value.(activeRun).paddler, true
}

// RunName returns a running script's name, "" for a finished run.
func (s *Service) RunName(runID string) string {
	value, ok := s.activeRuns.Load(runID)
	if !ok {
		return ""
	}
	return value.(activeRun).name
}

// ScriptReport describes a finished run for the orchestration bus.
type ScriptReport struct {
	RunID   string
	Repo    string
	Script  string
	Outcome string
	// Wake is the effective wake profile, "" when the run woke nothing.
	Wake string
	// Context is the report() context JSON.
	Context string
	// Handoff is the wake prompt plus run metadata, for a paddler wake.
	Handoff string
	// Thread is the named wake this is (Report.Wakes), "" for a plain one.
	Thread string
	// Chain is the run's causation chain.
	Chain []string
}

type RunRequest struct {
	SessionID    string   `json:"agentId"`
	WorkspaceCWD string   `json:"workspaceCwd"`
	Path         string   `json:"path"`
	Args         []string `json:"args,omitempty"`
}

type EvaluateRequest struct {
	SessionID    string           `json:"agentId"`
	WorkspaceCWD string           `json:"workspaceCwd"`
	Source       string           `json:"source"`
	Args         []string         `json:"args,omitempty"`
	Tools        []ToolPermission `json:"requestedTools,omitempty"`
	Snapshot     string           `json:"browserSnapshot,omitempty"`
}

type PreapproveRequest struct {
	SessionID        string `json:"agentId"`
	WorkspaceCWD     string `json:"workspaceCwd"`
	Path             string `json:"path"`
	RegisterSchedule bool   `json:"registerSchedule,omitempty"`
}

type UnregisterRequest struct {
	SessionID    string `json:"agentId"`
	WorkspaceCWD string `json:"workspaceCwd"`
	Path         string `json:"path"`
}

type InvocationResult struct {
	RunID        string          `json:"runId,omitempty"`
	Status       string          `json:"status"`
	Stdout       string          `json:"stdout,omitempty"`
	Stderr       string          `json:"stderr,omitempty"`
	ExitCode     int             `json:"exitCode,omitempty"`
	DurationMS   int64           `json:"durationMs,omitempty"`
	Report       *Report         `json:"report,omitempty"`
	WokenAgentID string          `json:"wokenAgentId,omitempty"`
	AgentProfile string          `json:"agentProfile,omitempty"`
	Context      json.RawMessage `json:"context,omitempty"`
	JobID        string          `json:"jobId,omitempty"`
	ApprovalID   string          `json:"approvalId,omitempty"`
	Message      string          `json:"message,omitempty"`
}

// repository identifies a Git repository by its common directory (ID), shared
// by all of its worktrees; Root is the worktree a request resolved from.
type repository struct{ ID, Root string }

// Name is the repository's human name: the main checkout's directory, not the
// requesting worktree's (which is usually a generated session name).
func (r repository) Name() string {
	id := filepath.Clean(r.ID)
	if filepath.Base(id) == ".git" {
		return filepath.Base(filepath.Dir(id))
	}
	return strings.TrimSuffix(filepath.Base(id), ".git")
}

func (s *Service) Run(ctx context.Context, req RunRequest) (InvocationResult, error) {
	repo, sess, err := s.repositoryAndSession(ctx, req.SessionID, req.WorkspaceCWD)
	if err != nil {
		return InvocationResult{}, err
	}
	versions, err := s.scriptVersions(repo, req.Path)
	if err != nil {
		return InvocationResult{}, err
	}
	if versions.changed() {
		slog.Info("script run refused: its source is not approved", "session_id", req.SessionID, "script", versions.file.Path, "source_hash", sourceHash(versions.file.Source))
		return InvocationResult{Status: "rejected"}, fmt.Errorf("the user has not approved this version of %s; test it with scripts_evaluate, then propose it with scripts_preapprove", versions.file.Path)
	}
	script, err := versions.runnable()
	if err != nil {
		return InvocationResult{}, err
	}
	approvalID, err := s.ensureGrants(ctx, sess, repo, script)
	if err != nil {
		return InvocationResult{Status: "rejected", ApprovalID: approvalID}, err
	}
	return s.execute(ctx, repo, script.Path, script.Source, script.Manifest, invocation{args: req.Args, trigger: "direct", pinned: script.Approved})
}

// ServeHTTP implements the authenticated contract consumed by tandem's
// internal scripts MCP bridge.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	want, got := "Bearer "+s.Token, r.Header.Get("Authorization")
	if s.Token == "" || len(want) != len(got) || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		writeAutomationJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeAutomationJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	var result InvocationResult
	var err error
	switch strings.TrimPrefix(r.URL.Path, "/internal/automation/") {
	case "run":
		var req RunRequest
		if decodeErr := dec.Decode(&req); decodeErr != nil {
			err = fmt.Errorf("invalid run request: %w", decodeErr)
		} else {
			result, err = s.Run(r.Context(), req)
		}
	case "evaluate":
		var req EvaluateRequest
		if decodeErr := dec.Decode(&req); decodeErr != nil {
			err = fmt.Errorf("invalid evaluate request: %w", decodeErr)
		} else {
			result, err = s.Evaluate(r.Context(), req)
		}
	case "preapprove":
		var req PreapproveRequest
		if decodeErr := dec.Decode(&req); decodeErr != nil {
			err = fmt.Errorf("invalid preapprove request: %w", decodeErr)
		} else {
			result, err = s.Preapprove(r.Context(), req)
		}
	case "unregister":
		var req UnregisterRequest
		if decodeErr := dec.Decode(&req); decodeErr != nil {
			err = fmt.Errorf("invalid unregister request: %w", decodeErr)
		} else {
			result, err = s.Unregister(r.Context(), req)
		}
	default:
		writeAutomationJSON(w, http.StatusNotFound, map[string]string{"error": "unknown automation operation"})
		return
	}
	if err != nil {
		writeAutomationJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "result": result})
		return
	}
	writeAutomationJSON(w, http.StatusOK, result)
}

func writeAutomationJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Service) Evaluate(ctx context.Context, req EvaluateRequest) (InvocationResult, error) {
	repo, sess, err := s.repositoryAndSession(ctx, req.SessionID, req.WorkspaceCWD)
	if err != nil {
		return InvocationResult{}, err
	}
	manifest := Manifest{Name: "ephemeral evaluation", Tools: req.Tools}
	if req.Snapshot != "" {
		manifest.Browser = &BrowserSpec{Snapshot: req.Snapshot}
	}
	if err := manifest.Validate(); err != nil {
		return InvocationResult{}, err
	}
	if _, err := s.ensureGrants(ctx, sess, repo, Script{Path: "<evaluate>", Manifest: manifest}); err != nil {
		return InvocationResult{Status: "rejected"}, err
	}
	return s.execute(ctx, repo, "<evaluate>", []byte(req.Source), manifest, invocation{args: req.Args, trigger: "evaluate"})
}

// Unregister removes the schedule and event subscriptions registered for a
// script in the calling session's repository. The script file may already be
// gone.
func (s *Service) Unregister(ctx context.Context, req UnregisterRequest) (InvocationResult, error) {
	repo, _, err := s.repositoryAndSession(ctx, req.SessionID, req.WorkspaceCWD)
	if err != nil {
		return InvocationResult{}, err
	}
	_, relative, err := ResolveScriptPath(repo.Root, req.Path)
	if err != nil {
		return InvocationResult{}, err
	}
	relative = filepath.ToSlash(relative)
	job, err := s.jobForScript(repo.ID, relative)
	if err != nil {
		return InvocationResult{}, err
	}
	if job == nil {
		return InvocationResult{}, fmt.Errorf("%s has no registered schedule or event subscription in this repository", relative)
	}
	if err := s.UnregisterJob(job.ID); err != nil {
		return InvocationResult{}, err
	}
	return InvocationResult{Status: "unregistered", JobID: job.ID}, nil
}

func (s *Service) repositoryAndSession(ctx context.Context, sessionID, cwd string) (repository, permissionRequester, error) {
	if s.Store == nil || (s.Agents == nil && s.session == nil) {
		return repository{}, nil, errors.New("automation service is unavailable")
	}
	var sess permissionRequester
	if s.session != nil {
		sess = s.session(sessionID)
	} else if live := s.Agents.Get(sessionID); live != nil {
		sess = live
	}
	if sess == nil {
		return repository{}, nil, fmt.Errorf("no such agent: %s", sessionID)
	}
	if strings.TrimSpace(cwd) == "" {
		return repository{}, nil, errors.New("workspaceCwd is required")
	}
	repo, err := resolveRepository(ctx, cwd)
	return repo, sess, err
}

func resolveRepository(ctx context.Context, cwd string) (repository, error) {
	root, err := gitOutput(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return repository{}, fmt.Errorf("automation requires a Git repository: %w", err)
	}
	common, err := gitOutput(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return repository{}, fmt.Errorf("resolve repository identity: %w", err)
	}
	realCommon, err := filepath.EvalSymlinks(common)
	if err != nil {
		return repository{}, fmt.Errorf("resolve repository common directory: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return repository{}, fmt.Errorf("resolve repository root: %w", err)
	}
	return repository{ID: filepath.Clean(realCommon), Root: realRoot}, nil
}

// mainRoot is the repository's main checkout, or Root when it has none. Reports
// name it, so a script run from a worktree continues the same paddler threads
// as its scheduled runs.
func (r repository) mainRoot() string {
	if filepath.Base(r.ID) == ".git" {
		return filepath.Dir(r.ID)
	}
	return r.Root
}

func gitOutput(ctx context.Context, cwd string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// ensureGrants asks the user, in one approval, for the tools the script
// requests without a grant.
func (s *Service) ensureGrants(ctx context.Context, sess permissionRequester, repo repository, script Script) (string, error) {
	missing, err := s.missingGrants(repo, script)
	if err != nil || len(missing) == 0 {
		return "", err
	}
	approvalID := "automation-grant-" + randomID()
	return approvalID, s.askGrants(ctx, approvalID, preapproval{repo: repo, sess: sess, script: script, missing: missing})
}

// missingGrants returns the tools the script requests without a grant, by name.
// The approval of a script's source covers the tools that version asks for, for
// this script alone.
func (s *Service) missingGrants(repo repository, script Script) ([]ToolPermission, error) {
	missing := make([]ToolPermission, 0)
	for _, tool := range script.Manifest.Tools {
		granted, err := s.Store.RepositoryHasToolGrant(repo.ID, tool.Name)
		if err != nil {
			return nil, err
		}
		if !granted {
			missing = append(missing, tool)
		}
	}
	if len(missing) == 0 {
		return missing, nil
	}
	approved, err := s.Store.AutomationApprovedSource(repo.ID, script.Path)
	if err != nil {
		return nil, err
	}
	if approved != nil {
		manifest, err := ParseManifest(approved.Source)
		if err != nil {
			return nil, fmt.Errorf("approved version of %s: %w", script.Path, err)
		}
		missing = slices.DeleteFunc(missing, func(tool ToolPermission) bool {
			return slices.ContainsFunc(manifest.Tools, func(has ToolPermission) bool { return has.Name == tool.Name })
		})
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].Name < missing[j].Name })
	return missing, nil
}

// askGrants raises the approval of everything p still needs and, if the user
// allows it, approves the source and grants the tools.
func (s *Service) askGrants(ctx context.Context, approvalID string, p preapproval) error {
	var details strings.Builder
	repo, script, missing := p.repo, p.script, p.missing
	name := repo.Name()
	request := agentadapter.Approval{ReqID: approvalID, Options: []agentadapter.ApprovalOption{
		{OptionID: "allow", Name: "Allow all"}, {OptionID: "deny", Name: "Deny"},
	}}
	switch {
	case p.source != nil:
		request.Source = p.source.change()
		request.Options[0].Name = "Allow"
		fmt.Fprintf(&details, "Approve this version of %s in repository %s?\n%s", script.Path, name, p.source.describe())
		if len(p.subscribe) > 0 {
			details.WriteString("\nIt runs whenever one of these events happens, and is given the event:")
		}
	case len(p.subscribe) > 0:
		fmt.Fprintf(&details, "Run %s in repository %s whenever one of these events happens, and give it the event?", script.Path, name)
	default:
		fmt.Fprintf(&details, "Allow %s to use Tandem MCP tools for repository %s?", script.Path, name)
	}
	owner := orchestration.SubscriptionOwner(script.Manifest.wakeProfile())
	for _, match := range p.subscribe {
		fmt.Fprintf(&details, "\n• %s", match.Describe(owner))
	}
	if len(missing) > 0 && (p.source != nil || len(p.subscribe) > 0) {
		details.WriteString("\nIt also needs these Tandem MCP tools:")
	}
	for _, tool := range missing {
		fmt.Fprintf(&details, "\n• %s — %s", tool.Name, tool.Reason)
	}
	if len(missing) > 0 {
		// Grants are keyed by the Git common directory, so they cover every
		// worktree of the repository, not only the one the request came from.
		fmt.Fprintf(&details, "\nThe tool grant covers every script in %s, in all of its checkouts and worktrees, including scheduled runs.", name)
	}
	details.WriteString("\nScripts are trusted programs with the Tandem process's normal host access")
	if len(missing) > 0 {
		details.WriteString("; a tool grant controls only brokered MCP calls")
	}
	details.WriteString(".")
	request.Title = details.String()
	choice, err := p.sess.RequestPermission(ctx, request)
	if err != nil {
		return err
	}
	if choice != "allow" {
		return errGrantDenied
	}
	if p.source != nil {
		if err := s.approveSource(repo, p.source, approvalID); err != nil {
			return err
		}
	}
	return s.grantTools(repo, missing, approvalID)
}

func (s *Service) grantTools(repo repository, tools []ToolPermission, approvalID string) error {
	for _, tool := range tools {
		if err := s.Store.GrantRepositoryTool(storepkg.RepositoryToolGrant{RepositoryID: repo.ID, ToolName: tool.Name, ApprovalID: approvalID, GrantedBy: "user"}); err != nil {
			return err
		}
	}
	return nil
}

// stateDir creates and returns the directory where a saved script keeps files
// between runs.
func (s *Service) stateDir(repo repository, scriptPath string) (string, error) {
	dir := filepath.Join(s.StateRoot, sourceHash([]byte(repo.ID + "\x00" + scriptPath))[:16])
	return dir, os.MkdirAll(dir, 0o700)
}

func (s *Service) execute(ctx context.Context, repo repository, scriptPath string, source []byte, manifest Manifest, inv invocation) (InvocationResult, error) {
	now := s.now()
	runID := "run-" + randomID()
	run := storepkg.AutomationRun{ID: runID, JobID: inv.jobID, RepositoryID: repo.ID, ScriptPath: scriptPath,
		Trigger: inv.trigger, SourceHash: sourceHash(source), ScheduledAt: inv.scheduledAt, StartedAt: now.UnixMilli(), Outcome: "running"}
	if manifest.Browser != nil {
		run.BrowserSnapshotID = manifest.Browser.Snapshot
		run.BrowserCloneID = runID
	}
	if err := s.Store.SaveAutomationRun(run); err != nil {
		return InvocationResult{}, err
	}
	// A script acts for a paddler on this host only: a remote paddler's
	// collections live on its own host.
	var paddler string
	if manifest.Wake != nil {
		if host, slug, ok := ParsePaddlerWake(manifest.Wake.AgentProfile); ok && host == "" {
			paddler = slug
		}
	}
	s.activeRuns.Store(runID, activeRun{name: cmp.Or(manifest.Name, filepath.Base(scriptPath)), paddler: paddler, chain: inv.chain})
	defer s.activeRuns.Delete(runID)

	names := make([]string, len(manifest.Tools))
	for i := range manifest.Tools {
		names[i] = manifest.Tools[i].Name
	}
	var tools ToolSession
	var err error
	if len(names) > 0 {
		if s.Tools == nil {
			err = errors.New("MCP tools are unavailable to automation")
		} else {
			tools, err = s.Tools(ctx, runID, repo.Root, names, run.BrowserSnapshotID)
		}
		if err != nil {
			return s.failRun(ctx, repo, run, "runner_failed", err)
		}
		defer tools.Close()
	}
	runner := s.Runner
	runner.ToolHandler = s.auditToolHandler(runID, names, tools)
	runner.Events = inv.events
	if s.RunEnv != nil {
		runner.RunEnv = s.RunEnv(runID)
	}
	if s.StateRoot != "" && scriptPath != "<evaluate>" {
		dir, err := s.stateDir(repo, scriptPath)
		if err != nil {
			return s.failRun(ctx, repo, run, "runner_failed", fmt.Errorf("create the script's state directory: %w", err))
		}
		runner.RunEnv = append(runner.RunEnv[:len(runner.RunEnv):len(runner.RunEnv)], "TANDEM_STATE_DIR="+dir)
	}
	if inv.pinned {
		runner.Source = source
		slog.Info("automation run uses the approved source", "run_id", runID, "script", scriptPath, "source_hash", run.SourceHash)
	}
	var process Result
	runCtx := ctx
	if inv.timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, inv.timeout)
		defer cancel()
	}
	if scriptPath == "<evaluate>" {
		process, err = runner.Evaluate(runCtx, repo.Root, source, inv.args)
	} else {
		process, err = runner.Run(runCtx, repo.Root, scriptPath, inv.args)
	}
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("the script was stopped after running for %s", inv.timeout)
		}
		return s.failRun(ctx, repo, run, "runner_failed", err)
	}
	completed := s.now().UnixMilli()
	exitCode := process.ExitCode
	run.CompletedAt, run.ExitCode = &completed, &exitCode
	run.Stdout, run.Stderr = process.Stdout, process.Stderr
	if process.Report != nil {
		run.Report, _ = json.Marshal(process.Report)
	}
	result := InvocationResult{RunID: runID, Stdout: process.Stdout, Stderr: process.Stderr, ExitCode: process.ExitCode,
		DurationMS: process.Duration.Milliseconds(), Report: process.Report}

	profile, reason := "", ""
	if process.ExitCode != 0 {
		run.Outcome = "failed"
		reason = reasonScriptFailed
		if inv.retrying {
			reason = reasonScriptFailedRetrying
		} else {
			profile = manifest.wakeProfile()
		}
		if profile != "" && s.repeatsWokenFailure(run) {
			slog.Info("automation run failed as before; not waking again", "run_id", run.ID, "script", run.ScriptPath,
				"profile", profile, "exit_code", process.ExitCode, "rewake_after", failureRewake.String())
			profile, reason = "", reasonScriptFailedRepeat
		}
	} else if process.Report != nil && process.Report.WakeAgent {
		profile = process.Report.EffectiveAgentProfile(manifest)
		if profile == "" {
			return s.failRun(ctx, repo, run, "runner_failed", errors.New("wakeAgent requested without an agent profile"))
		}
		if err := checkWakeProfile(profile); err != nil {
			return s.failRun(ctx, repo, run, "runner_failed", fmt.Errorf("report agentProfile: %w", err))
		}
		if err := process.Report.checkWakes(profile); err != nil {
			return s.failRun(ctx, repo, run, "runner_failed", fmt.Errorf("report wakes: %w", err))
		}
		run.Outcome, reason = "succeeded_wake_requested", "report"
	} else {
		run.Outcome = "succeeded_quiet"
	}
	run.Reason = reason
	if err := s.Store.SaveAutomationRun(run); err != nil {
		return InvocationResult{}, err
	}
	result.Status = run.Outcome
	if strings.HasPrefix(profile, paddlerWakePrefix) {
		// The paddler's primary takes the run from its inbox; a browser
		// clone is not handed over.
		if err := s.wakePaddler(ctx, repo, run, manifest, profile, reason, process.Report); err != nil {
			return result, &wakeFailure{err}
		}
		result.AgentProfile = profile
		return result, nil
	}
	defer s.report(ctx, repo, run, profile, process.Report, "")
	if profile != "" {
		var browserKind, browserRef string
		cleanup := func() {}
		if run.BrowserCloneID != "" && s.CaptureBrowser != nil {
			browserKind, browserRef, cleanup, err = s.CaptureBrowser(ctx, run.BrowserCloneID)
			if err != nil {
				return result, &wakeFailure{fmt.Errorf("capture browser clone for wake: %w", err)}
			}
		}
		defer cleanup()
		sessionID, wakeErr := s.wake(ctx, repo, run, manifest, profile, reason, process.Report, browserKind, browserRef)
		if wakeErr != nil {
			return result, &wakeFailure{fmt.Errorf("wake %s: %w", profile, wakeErr)}
		}
		result.WokenAgentID, result.AgentProfile = sessionID, profile
	}
	return result, nil
}

func (s *Service) auditToolHandler(runID string, allowed []string, tools ToolSession) ToolHandler {
	if tools == nil {
		return nil
	}
	set := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		set[name] = true
	}
	return func(ctx context.Context, name string, arguments json.RawMessage) (any, error) {
		if !set[name] {
			return nil, fmt.Errorf("tool %q was not declared for this script", name)
		}
		started := s.now().UnixMilli()
		call := storepkg.AutomationToolCall{ID: "call-" + randomID(), RunID: runID, ToolName: name, Arguments: arguments, StartedAt: started}
		_ = s.Store.SaveAutomationToolCall(call)
		value, err := tools.Invoke(ctx, name, arguments)
		completed := s.now().UnixMilli()
		call.CompletedAt = &completed
		if err != nil {
			message := err.Error()
			call.Error = &message
		} else if name == "tandem-control.turn_read" {
			// The script gets the full response; the audit must not create
			// another persisted copy of the session transcript.
			call.Result = json.RawMessage(`{"redacted":"turn transcript"}`)
		} else {
			call.Result, _ = json.Marshal(value)
		}
		_ = s.Store.SaveAutomationToolCall(call)
		return value, err
	}
}

// Failure reasons of a run that exited non-zero.
const (
	reasonScriptFailed = "script_failed"
	// reasonScriptFailedRepeat: the run failed exactly as an earlier run
	// that already woke an agent, so it woke no one.
	reasonScriptFailedRepeat = "script_failed_repeat"
	// reasonScriptFailedRetrying: the run's events will be delivered again,
	// so it woke no one yet.
	reasonScriptFailedRetrying = "script_failed_retrying"
)

// failureRewake is how long an unchanged failure of a scheduled job stays
// quiet after it woke an agent. A job failing every few minutes would
// otherwise wake its agent (and, for a paddler, a session) every time.
const failureRewake = 6 * time.Hour

// repeatsWokenFailure reports whether run, a failed scheduled run, repeats a
// failure that woke an agent less than failureRewake ago: every run of its
// job since that wake failed with the same exit code and stderr (ignoring
// numbers and IDs, which differ run to run). A wake that reached no one does
// not count, so the next run tries again. Runs outside a job always wake.
func (s *Service) repeatsWokenFailure(run storepkg.AutomationRun) bool {
	if run.JobID == nil || run.ExitCode == nil {
		return false
	}
	runs, err := s.Store.AutomationRuns(*run.JobID, 200)
	if err != nil {
		slog.Warn("automation failure history lookup failed; waking", "run_id", run.ID, "job_id", *run.JobID, "error", err)
		return false
	}
	signature := failureSignature(run.Stderr)
	since := s.now().Add(-failureRewake).UnixMilli()
	for _, prev := range runs {
		if prev.ID == run.ID || prev.ExitCode == nil {
			// Occurrences the scheduler skipped never executed.
			continue
		}
		if prev.Outcome != "failed" || *prev.ExitCode != *run.ExitCode || failureSignature(prev.Stderr) != signature {
			return false
		}
		if prev.Reason == reasonScriptFailed {
			wakeup, err := s.Store.AutomationWakeup(prev.ID)
			if err != nil {
				slog.Warn("automation wakeup lookup failed; waking", "run_id", run.ID, "previous_run_id", prev.ID, "error", err)
				return false
			}
			return wakeup != nil && wakeup.Status != "failed" && prev.StartedAt >= since
		}
	}
	return false
}

// volatileToken matches the parts of an error that change between runs of
// the same failure: hex IDs and numbers.
var volatileToken = regexp.MustCompile(`[0-9a-fA-F]{8,}|[0-9]+`)

func failureSignature(stderr string) string {
	return volatileToken.ReplaceAllString(strings.TrimSpace(stderr), "#")
}

// handoff is the prompt a woken agent receives: the wake prompt plus the run's
// metadata.
func handoff(repo repository, run storepkg.AutomationRun, manifest Manifest, reason string, report *Report) (prompt string, contextValue json.RawMessage, task string) {
	contextValue = json.RawMessage(`{}`)
	if report != nil && len(report.Context) > 0 {
		contextValue = report.Context
	}
	if manifest.Wake != nil {
		prompt = manifest.Wake.Prompt
	}
	metadata, _ := json.MarshalIndent(map[string]any{"reason": reason, "runId": run.ID, "repository": repo.Root,
		"scriptPath": run.ScriptPath, "exitCode": run.ExitCode, "stdout": run.Stdout, "stderr": run.Stderr,
		"context": json.RawMessage(contextValue)}, "", "  ")
	task = strings.TrimSpace(prompt) + "\n\nAutomation handoff:\n```json\n" + string(metadata) + "\n```"
	return prompt, contextValue, task
}

// report publishes a finished run; failures are logged, never returned.
func (s *Service) report(ctx context.Context, repo repository, run storepkg.AutomationRun, wake string, report *Report, task string) {
	if s.Reported == nil {
		return
	}
	r := ScriptReport{RunID: run.ID, Repo: repo.mainRoot(), Script: run.ScriptPath, Outcome: run.Outcome, Wake: wake, Handoff: task, Chain: s.RunChain(run.ID)}
	if report != nil {
		r.Context = string(report.Context)
	}
	if err := s.Reported(context.WithoutCancel(ctx), r); err != nil {
		slog.Warn("automation run report not published", "run_id", run.ID, "script", run.ScriptPath, "error", err)
	}
}

// paddlerReports are the bus reports of a run that wakes a paddler: one per
// named wake, or a single one carrying task when the report names none.
func paddlerReports(repo repository, run storepkg.AutomationRun, manifest Manifest, profile, reason string, report *Report, task string) []ScriptReport {
	base := ScriptReport{RunID: run.ID, Repo: repo.mainRoot(), Script: run.ScriptPath, Outcome: run.Outcome, Wake: profile, Handoff: task}
	if report != nil {
		base.Context = string(report.Context)
	}
	// A failed run is not a named wake, whatever it reported first.
	if report == nil || len(report.Wakes) == 0 || reason != "report" {
		return []ScriptReport{base}
	}
	out := make([]ScriptReport, 0, len(report.Wakes))
	for _, w := range report.Wakes {
		one := Report{Context: report.Context}
		if len(w.Context) > 0 {
			one.Context = w.Context
		}
		r := base
		r.Thread, r.Context = w.Thread, string(one.Context)
		_, _, r.Handoff = handoff(repo, run, manifest, reason, &one)
		out = append(out, r)
	}
	return out
}

// wakePaddler queues the run in a standing paddler's inbox instead of
// spawning a session, and records the wakeup as queued or failed.
func (s *Service) wakePaddler(ctx context.Context, repo repository, run storepkg.AutomationRun, manifest Manifest, profile, reason string, report *Report) error {
	prompt, contextValue, task := handoff(repo, run, manifest, reason, report)
	wakeup := storepkg.AutomationWakeup{RunID: run.ID, JobID: run.JobID, AgentProfile: profile, Prompt: prompt,
		Reason: reason, Context: contextValue, Status: "queuing", CreatedAt: s.now().UnixMilli()}
	if err := s.Store.SaveAutomationWakeup(wakeup); err != nil {
		return err
	}
	err := errors.New("paddler wake is unavailable")
	if s.Reported != nil {
		err = nil
		for _, r := range paddlerReports(repo, run, manifest, profile, reason, report, task) {
			r.Chain = s.RunChain(run.ID)
			// One wake that cannot be queued does not hold back the others.
			if wakeErr := s.Reported(ctx, r); wakeErr != nil {
				slog.Warn("automation paddler wake not queued", "run_id", run.ID, "script", run.ScriptPath, "profile", profile, "thread", r.Thread, "error", wakeErr)
				err = errors.Join(err, wakeErr)
			}
		}
	}
	wakeup.Status = "queued"
	if err != nil {
		wakeup.Status = "failed"
		err = fmt.Errorf("wake %s: %w", profile, err)
	}
	completed := s.now().UnixMilli()
	wakeup.CompletedAt = &completed
	slog.Info("automation run woke a paddler", "run_id", run.ID, "script", run.ScriptPath, "profile", profile, "status", wakeup.Status)
	if saveErr := s.Store.SaveAutomationWakeup(wakeup); saveErr != nil && err == nil {
		err = saveErr
	}
	return err
}

func (s *Service) wake(ctx context.Context, repo repository, run storepkg.AutomationRun, manifest Manifest, profile, reason string, report *Report, browserKind, browserRef string) (string, error) {
	prompt, contextValue, task := handoff(repo, run, manifest, reason, report)
	wakeup := storepkg.AutomationWakeup{RunID: run.ID, JobID: run.JobID, AgentProfile: profile, Prompt: prompt,
		Reason: reason, Context: contextValue, Status: "spawning", CreatedAt: s.now().UnixMilli()}
	if err := s.Store.SaveAutomationWakeup(wakeup); err != nil {
		return "", err
	}
	spawnCtx := lineage.With(ctx, lineage.Source{Kind: lineage.Script, Name: run.ScriptPath, MessageID: run.ID})
	agent, err := s.Agents.SpawnProfileSeeded(spawnCtx, profile, repo.Root, task, browserKind, browserRef)
	if err != nil {
		wakeup.Status = "failed"
		_ = s.Store.SaveAutomationWakeup(wakeup)
		return "", err
	}
	if chain := s.RunChain(run.ID); len(chain) > 0 && s.WokeSession != nil {
		s.WokeSession(agent.ID, chain)
	}
	wakeup.SessionID, wakeup.Status = &agent.ID, "working"
	if err := s.Store.SaveAutomationWakeup(wakeup); err != nil {
		return agent.ID, err
	}
	return agent.ID, nil
}

func (s *Service) failRun(ctx context.Context, repo repository, run storepkg.AutomationRun, outcome string, cause error) (InvocationResult, error) {
	completed := s.now().UnixMilli()
	message := cause.Error()
	run.CompletedAt, run.Outcome, run.Error = &completed, outcome, &message
	_ = s.Store.SaveAutomationRun(run)
	s.report(ctx, repo, run, "", nil, "")
	return InvocationResult{RunID: run.ID, Status: outcome}, cause
}

// RunTriggered runs a repository script for an orchestration trigger, whose
// causation chain is chain. No session is present to approve missing
// repository tool grants, so a script that needs one is refused until it has
// been approved from a session.
func (s *Service) RunTriggered(ctx context.Context, repoPath, scriptPath string, args, chain []string) (InvocationResult, error) {
	if s.Store == nil {
		return InvocationResult{}, errors.New("automation service is unavailable")
	}
	repo, err := resolveRepository(ctx, repoPath)
	if err != nil {
		return InvocationResult{}, err
	}
	script, err := s.runnableScript(repo, scriptPath)
	if err != nil {
		return InvocationResult{}, err
	}
	if missing, err := s.missingGrants(repo, script); err != nil {
		return InvocationResult{}, err
	} else if len(missing) > 0 {
		return InvocationResult{Status: "rejected"}, fmt.Errorf("%s needs the repository MCP grant for %s; run it once from a session to approve it", script.Path, missing[0].Name)
	}
	slog.Info("automation run started by trigger", "repo", repo.Root, "script", script.Path)
	return s.execute(ctx, repo, script.Path, script.Source, script.Manifest, invocation{args: args, trigger: "trigger", chain: chain, pinned: script.Approved})
}

func (s *Service) registerJob(repo repository, script Script) (storepkg.AutomationJob, error) {
	return s.saveJob(repo, script, "")
}

// saveJob registers a script. A pausedBy says who keeps it from running; ""
// enables it.
func (s *Service) saveJob(repo repository, script Script, pausedBy string) (storepkg.AutomationJob, error) {
	events, _, err := registeredEvents(script.Manifest)
	if err != nil {
		return storepkg.AutomationJob{}, err
	}
	if script.Manifest.Schedule == nil && events == nil {
		return storepkg.AutomationJob{}, errors.New("script has no schedule or events to register")
	}
	job := storepkg.AutomationJob{ID: "job-" + randomID(), RepositoryID: repo.ID, ScriptPath: script.Path,
		Name: script.Manifest.Name, Events: events, ManifestHash: registeredSpecHash(script.Manifest), Enabled: pausedBy == "", PausedBy: pausedBy}
	if schedule := script.Manifest.Schedule; schedule != nil {
		if _, err := cron.Next(schedule.Cron, schedule.Timezone, s.now()); err != nil {
			return storepkg.AutomationJob{}, err
		}
		job.Cron, job.Timezone, job.Concurrency = schedule.Cron, schedule.Timezone, schedule.Concurrency
	}
	if existing, err := s.jobForScript(repo.ID, script.Path); err != nil {
		return storepkg.AutomationJob{}, err
	} else if existing != nil {
		job.ID, job.CreatedAt = existing.ID, existing.CreatedAt
	}
	if job.Concurrency == "" {
		job.Concurrency = "skip"
	}
	if script.Manifest.Browser != nil {
		job.BrowserSnapshotID = script.Manifest.Browser.Snapshot
	}
	if script.Manifest.Wake != nil {
		job.DefaultAgentProfile, job.WakePrompt = script.Manifest.Wake.AgentProfile, script.Manifest.Wake.Prompt
		job.WakeSuppression = script.Manifest.Wake.Suppression
	}
	if job.WakeSuppression == "" {
		job.WakeSuppression = WakeSuppressionUntilClosed
	}
	if err := s.Store.UpsertAutomationJob(job); err != nil {
		return storepkg.AutomationJob{}, err
	}
	if events == nil {
		if err := s.Store.ClearAutomationEvents(job.ID); err != nil {
			return storepkg.AutomationJob{}, err
		}
	} else if _, err := s.requeueEvents(job); err != nil {
		return storepkg.AutomationJob{}, err
	}
	s.subscriptionsChanged()
	slog.Info("automation job registered", "job_id", job.ID, "script", job.ScriptPath, "repository", job.RepositoryID, "cron", job.Cron, "subscriptions", len(script.Manifest.Events), "enabled", job.Enabled)
	s.clearAlerts(job.ID, JobAlertBroken, JobAlertDrifted, JobAlertWakeFailed, JobAlertEventsFailed)
	return job, nil
}

// requeueEvents makes the events a job's script was given up on due again and
// reports whether there were any.
func (s *Service) requeueEvents(job storepkg.AutomationJob) (bool, error) {
	n, err := s.Store.RequeueAutomationEvents(job.ID)
	if err != nil || n == 0 {
		return false, err
	}
	slog.Info("given-up automation events queued again", "job_id", job.ID, "script", job.ScriptPath, "events", n)
	s.clearAlerts(job.ID, JobAlertEventsFailed)
	if s.scheduler != nil {
		s.scheduler.EventsQueued()
	}
	return true, nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func randomID() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
