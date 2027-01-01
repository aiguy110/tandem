package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/bunruntime"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// warmBun fetches the managed runtime in the background so the first spawn does not
// wait on the download. Spawns still ensure it themselves.
func (d *server) warmBun(ctx context.Context) error {
	if d.cfg.Bun.Managed {
		go func() {
			if err := bunruntime.Ensure(ctx, d.cfg.Bun.Root, d.cfg.Bun.Version, d.stdout); err != nil {
				slog.Warn("managed bun runtime warm-up failed; spawns will retry", "version", d.cfg.Bun.Version, "error", err)
			}
		}()
	}
	return nil
}

// openAutomation sets up automation scripts and starts their schedules.
func (d *server) openAutomation(ctx context.Context) error {
	// promptSession queues a daemon-written prompt; it outlives the request
	// that caused it.
	promptSession := func(sessionID, text string) error {
		s := d.agents.Get(sessionID)
		if s == nil {
			return errors.New("no such session")
		}
		_, err := s.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}})
		return err
	}
	d.automationService = &automation.Service{
		Store: d.db, Agents: d.agents, Token: d.token,
		Runner: automation.Runner{BunCommand: d.cfg.Bun.Command, Prepare: func(prepCtx context.Context) error {
			return runtimeinstall.EnsureRuntime(prepCtx, d.cfg, d.stdout)
		}},
		RunEnv: func(runID string) []string {
			return []string{"TANDEM_INFERENCE_URL=" + d.inferenceURL, "TANDEM_INFERENCE_KEY=" + d.inferenceKeys.RunKey(runID)}
		},
		StateRoot:  filepath.Join(d.cfg.Home, "script-state"),
		AnswerWait: scriptApprovalWait(d.agents.Get),
		Notify:     promptSession,
	}
	d.inferenceKeys.RunActive = func(runID string) bool {
		_, active := d.automationService.ActiveRun(runID)
		return active
	}
	d.automationService.CaptureBrowser = func(captureCtx context.Context, runID string) (string, string, func(), error) {
		if !d.broker.IsProvisioned(runID) {
			return "", "", func() {}, nil
		}
		dest := filepath.Join(d.cfg.Browser.SnapshotRoot, "automation-transfer", runID)
		_ = os.RemoveAll(dest)
		kind, ref, captureErr := d.broker.CaptureSnapshot(captureCtx, runID, dest)
		if captureErr != nil {
			return "", "", func() {}, captureErr
		}
		cleanup := func() {}
		if kind == "local" {
			cleanup = func() { _ = os.RemoveAll(dest) }
		}
		return kind, ref, cleanup, nil
	}
	d.automationService.Tools = func(runCtx context.Context, runID, repoRoot string, requested []string, snapshotRef string) (automation.ToolSession, error) {
		if snapshotRef != "" {
			snapshots, listErr := d.db.ListBrowserSnapshots()
			if listErr != nil {
				return nil, listErr
			}
			var selected *store.BrowserSnapshot
			for i := range snapshots {
				if snapshots[i].ID == snapshotRef || snapshots[i].Name == snapshotRef {
					selected = &snapshots[i]
					break
				}
			}
			if selected == nil {
				return nil, fmt.Errorf("no such browser snapshot: %s", snapshotRef)
			}
			if selected.Kind != "" && selected.Kind != d.broker.DriverKind() {
				return nil, fmt.Errorf("browser snapshot %q is for the %s driver, not %s", selected.Name, selected.Kind, d.broker.DriverKind())
			}
			d.broker.SeedSnapshot(runID, selected.Kind, selected.Ref)
		}
		// Automation scripts drive exactly one browser through the plain
		// tandem-playwright tools.
		automationWiring := d.wiring
		automationWiring.ScriptRun = true
		servers, serversErr := configuredMCPServers(automationWiring, d.mcpAuth, d.cfg.Home, runID, repoRoot)
		if serversErr != nil {
			return nil, serversErr
		}
		return automation.StartMCPToolSession(runCtx, servers, repoRoot, requested, os.Stderr, func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = d.broker.Teardown(cleanupCtx, runID)
		})
	}
	// Orchestration is built after messaging and paddlers; runs that finish
	// before then are reported once it exists.
	d.automationService.Reported = func(reportCtx context.Context, r automation.ScriptReport) error {
		report := orchestration.ScriptReport{RunID: r.RunID, Repo: r.Repo, Script: r.Script, Outcome: r.Outcome, Wake: r.Wake, Context: r.Context, Handoff: r.Handoff, Thread: r.Thread, Chain: r.Chain}
		if host, slug, ok := automation.ParsePaddlerWake(r.Wake); ok && host != "" {
			msgr := d.msgRef.Load()
			if msgr == nil {
				return errors.New("agent messaging is not running yet")
			}
			nodeID, local, err := msgr.MatchHost(host)
			if err != nil {
				return fmt.Errorf("wake target host %q: %w", host, err)
			}
			if !local {
				return deliverRemoteScriptReport(reportCtx, msgr, nodeID, slug, report)
			}
			report.Wake = "paddler:" + slug
		}
		orch := d.orchRef.Load()
		if orch == nil {
			return errors.New("orchestration is not running yet")
		}
		return orch.PublishScriptReport(reportCtx, report)
	}
	d.automationService.Alerted = func(a automation.JobAlert) {
		repo := filepath.Dir(a.Job.RepositoryID)
		if orch := d.orchRef.Load(); orch != nil {
			orch.PublishAutomationAlert(orchestration.AutomationAlert{Kind: "automation_job_" + a.Kind, Key: a.Key,
				JobID: a.Job.ID, Repo: repo, Script: a.Job.ScriptPath, Detail: a.Detail})
		}
		d.attentionSources.automationAlert(a, repo)
	}
	d.automationService.AlertsCleared = d.attentionSources.automationAlertsCleared
	d.automationService.WokeSession = func(sessionID string, chain []string) {
		if orch := d.orchRef.Load(); orch != nil {
			orch.ChainSession(sessionID, chain)
		}
	}
	d.automationService.SubscriptionsChanged = func() {
		if orch := d.orchRef.Load(); orch != nil {
			orch.SubscriptionsChanged()
		}
	}
	d.automationScheduler = &automation.Scheduler{Service: d.automationService}
	d.automationScheduler.Start(ctx)
	// The service authenticates and rejects unknown operations itself.
	d.routes.prefix("/internal/automation/", d.automationService.ServeHTTP)
	d.clientOptions.Automation = d.automationService
	return nil
}

// startPreapprovals raises script approvals open at the last shutdown again. They end before
// the sessions close, so a stop is not taken for a closed session.
func (d *server) startPreapprovals(ctx context.Context) error {
	preapproveCtx, cancelPreapprovals := context.WithCancel(ctx)
	d.stopPreapprovals = func() {
		cancelPreapprovals()
		d.automationService.WaitPreapprovals()
	}
	d.onStop(func() { d.stopPreapprovals() })
	if err := d.automationService.StartPreapprovals(preapproveCtx); err != nil {
		return fmt.Errorf("resume script approvals: %w", err)
	}
	return nil
}

// startScriptEvents starts delivering events to subscribed scripts.
func (d *server) startScriptEvents(ctx context.Context) error {
	d.automationScheduler.StartEvents(ctx)
	return nil
}

// codexApprovalWait stays under Codex's default 60s MCP tool timeout
// (tool_timeout_sec), past which Codex abandons the call itself.
const codexApprovalWait = 50 * time.Second

// scriptApprovalWait picks how long a scripts_preapprove call blocks: below the
// harness's own MCP tool-call timeout, so the agent reads "pending" rather
// than a timeout error.
func scriptApprovalWait(get func(string) *session.Session) func(string) time.Duration {
	return func(sessionID string) time.Duration {
		if s := get(sessionID); s != nil && strings.EqualFold(strings.TrimSpace(s.Spec.Agent), "codex") {
			return codexApprovalWait
		}
		return automation.DefaultAnswerWait
	}
}
