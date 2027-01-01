package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aiguy110/tandem/internal/progress"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

func (r *Registry) resolve(spec agentadapter.Spec) (agentadapter.Spec, error) {
	if spec.Adapter == "" {
		spec.Adapter = "acp"
	}
	if spec.Adapter != "acp" && spec.Adapter != "pty" {
		return spec, fmt.Errorf("unknown adapter: %s", spec.Adapter)
	}
	// A harness on the host would load the project settings a sandboxed agent
	// left there.
	if spec.Workspace.Kind == workspace.KindExisting && r.workspace.InSandbox(spec.Workspace.CWD) {
		return spec, fmt.Errorf("a sandbox's files cannot be used as a host workspace: %s", spec.Workspace.CWD)
	}
	if spec.ResolvedLaunch != nil {
		return spec, nil
	}
	harnessID := spec.Harness
	if harnessID == "" && spec.Agent == "" {
		harnessID = r.config.DefaultHarness
	}
	h, hasHarness := r.config.Harnesses[harnessID]
	if harnessID != "" && !hasHarness {
		return spec, fmt.Errorf("unknown harness: %s", harnessID)
	}
	agent := spec.Agent
	if agent == "" && hasHarness {
		agent = h.Agent
	}
	if agent == "" {
		agent = r.config.ACP.Default
	}
	def, ok := r.config.Agents[agent]
	if !ok {
		return spec, fmt.Errorf("unknown agent: %s", agent)
	}
	if hasHarness && h.Agent != agent {
		return spec, fmt.Errorf("harness %s belongs to agent %s", harnessID, h.Agent)
	}
	resolved := &agentadapter.ResolvedLaunch{Agent: agent}
	launch := def.ACP
	if r.config.ACP.Override != nil {
		launch = r.config.ACP.Override
	}
	if launch != nil {
		resolved.ACP = &agentadapter.Launch{Cmd: launch.Cmd, Args: append(append(append([]string{}, launch.Args...), h.ACPArgs...), spec.ACPArgs...), Env: launch.Env, FSReadDisabled: launch.FSReadDisabled, FSWriteDisabled: launch.FSWriteDisabled}
		if launch.Meta != nil {
			resolved.ACP.ParentToolCallIDPath = launch.Meta.ParentToolCallIDPath
		}
	}
	if def.Terminal != nil {
		resolved.Terminal = &agentadapter.TerminalLaunch{Cmd: def.Terminal.Cmd, StartArgs: append(append(append([]string{}, def.Terminal.StartArgs...), h.TerminalArgs...), spec.TerminalArgs...), ResumeArgs: append(append(append([]string{}, def.Terminal.Args...), h.TerminalArgs...), spec.TerminalArgs...), Env: def.Terminal.Env}
	}
	if spec.Adapter == "acp" && resolved.ACP == nil {
		return spec, fmt.Errorf("agent %s has no ACP launch configured", agent)
	}
	if spec.Adapter == "pty" && resolved.Terminal == nil {
		return spec, fmt.Errorf("agent %s has no terminal launch configured", agent)
	}
	spec.Agent, spec.Harness, spec.ResolvedLaunch = agent, harnessID, resolved
	return spec, nil
}

func expand(args []string, id, name, cwd, externalSessionID string) []string {
	out := append([]string{}, args...)
	for i := range out {
		out[i] = strings.NewReplacer("{cwd}", cwd, "{agentId}", id, "{agentName}", name, "{sessionId}", externalSessionID).Replace(out[i])
	}
	return out
}

func (r *Registry) Spawn(ctx context.Context, spec agentadapter.Spec) (*session.Session, error) {
	nameSource := store.NameGenerated
	if spec.Name != "" {
		nameSource = store.NameFixed
	}
	return r.spawn(ctx, spec, nameSource)
}

// spawn starts spec; nameSource is how a non-empty spec.Name was chosen
// (store.NameGenerated marks it a placeholder the auto-titler may replace).
func (r *Registry) spawn(ctx context.Context, spec agentadapter.Spec, nameSource string) (*session.Session, error) {
	var err error
	spec, err = r.resolve(spec)
	if err != nil {
		return nil, err
	}
	if spec.Adapter == "acp" && spec.ResolvedLaunch.Distribution == nil {
		progress.Report(ctx, "Checking "+spec.Agent+" agent runtime install…")
		if err := r.resolveManagedDistribution(ctx, &spec); err != nil {
			return nil, fmt.Errorf("provision agent %s: %w", spec.Agent, err)
		}
	}
	// Rendered before anything is provisioned so a bad source id fails the
	// spawn outright rather than leaving a worktree behind. It is deliberately
	// not folded into spec.Task: the transcript can be large, and the spec is
	// re-marshalled into the agent row on every restore.
	var handoff handoffSnapshot
	if spec.HandoffFrom != "" {
		progress.Report(ctx, "Preparing hand-off transcript…")
		if handoff, err = r.prepareHandoff(ctx, spec.HandoffFrom, spec.HandoffMode); err != nil {
			return nil, err
		}
	}
	if spec.Name == "" && handoff.SourceSessionID != "" {
		spec.Name, nameSource = handoffName(handoff, spec.Agent)
	}
	name := r.roster.claimName(spec.Name)
	id := name
	progress.Report(ctx, "Preparing workspace…")
	provisioned, err := r.provisionOrJoin(ctx, spec.Workspace, name)
	if err != nil {
		r.roster.releaseName(id)
		return nil, err
	}
	spec.Name = name
	spec.Workspace = provisioned.Workspace
	if t := spec.ResolvedLaunch.Terminal; t != nil {
		t.StartArgs = expand(t.StartArgs, id, name, provisioned.CWD, "")
	}
	project := spec.Workspace.Repo
	if project == "" {
		project = provisioned.CWD
	}
	r.applyProfile(id, project, &spec)
	r.applyPaddlerBrowser(id, &spec)
	raw, err := json.Marshal(spec)
	if err != nil {
		r.rollback(ctx, spec.Workspace, provisioned)
		r.roster.releaseName(id)
		return nil, err
	}
	rec := store.Session{ID: id, Name: name, NameSource: nameSource, Spec: raw, CWD: provisioned.CWD, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err = r.store.UpsertSession(rec); err != nil {
		r.rollback(ctx, spec.Workspace, provisioned)
		r.roster.releaseName(id)
		return nil, err
	}
	if spec.HandoffFrom != "" {
		r.recordOrigin(id, lineage.Source{Kind: lineage.Handoff, Session: spec.HandoffFrom})
	} else {
		r.recordOrigin(id, lineage.From(ctx))
	}
	if handoff.SourceSessionID != "" {
		received, encodeErr := eventlog.Encode(handoffReceivedEvent{
			SourceSessionID: handoff.SourceSessionID, CutoffSeq: handoff.CutoffSeq, Mode: handoff.Mode,
			RendererVersion: 2, SourceWasActive: handoff.SourceWasActive, Delegations: handoff.Delegations,
		})
		if encodeErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.roster.releaseName(id)
			return nil, encodeErr
		}
		destinationLog, logErr := eventlog.New(id, r.store, r.ring)
		if logErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.roster.releaseName(id)
			return nil, logErr
		}
		if _, appendErr := destinationLog.Append(received); appendErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.roster.releaseName(id)
			slog.Error("persist destination handoff provenance", "destination_session_id", id, "source_session_id", handoff.SourceSessionID, "error", appendErr)
			return nil, fmt.Errorf("persist hand-off provenance: %w", appendErr)
		}
	}
	s, err := r.start(ctx, rec, spec, "")
	if err != nil {
		if deleteErr := r.store.DeleteSession(id); deleteErr != nil {
			err = errors.Join(err, ErrSpawnRollback, deleteErr)
		}
		r.rollback(ctx, spec.Workspace, provisioned)
		r.roster.releaseName(id)
		return nil, err
	}
	if handoff.SourceSessionID != "" {
		slog.Info("handoff destination started", "destination_session_id", s.ID, "source_session_id", handoff.SourceSessionID, "cutoff_seq", handoff.CutoffSeq, "mode", handoff.Mode, "delegations_total", handoff.Delegations.Total(), "delegations_running", handoff.Delegations.Running, "delegations_unresolved", handoff.Delegations.Unresolved)
	}
	if prompt := firstPrompt(sessionPreamble(spec), handoff.Text, spec.Task); prompt != "" {
		go s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: prompt}})
	}
	return s, nil
}

// recordOrigin records who started a session. A session is worth more than
// its lineage, so a failure is only logged.
func (r *Registry) recordOrigin(sessionID string, src lineage.Source) {
	log := slog.With("session_id", sessionID, "kind", src.Kind, "host", src.Host, "from", src.Agent, "from_session", src.Session, "thread_id", src.ThreadID, "message_id", src.MessageID)
	if err := r.store.SetSessionOrigin(sessionID, src); err != nil {
		log.Error("session origin not recorded", "error", err)
		return
	}
	log.Info("session origin recorded")
}

// resolveManagedDistribution makes every new ACP process use the distribution
// currently selected in the managed-adapter lockfile. This includes ephemeral
// spawn-option probes: querying a legacy shared node_modules tree can otherwise
// show a stale model/mode list even though the subsequent session launches on
// the adapter installed by the updater. A re-pinned fork that is not built yet
// does not hold the spawn: it starts on the installed build while the new one
// builds in the background (runtimeinstall.ResolveManaged).
func (r *Registry) resolveManagedDistribution(ctx context.Context, spec *agentadapter.Spec) error {
	if spec.Adapter != "acp" || spec.ResolvedLaunch == nil || spec.ResolvedLaunch.Distribution != nil {
		return nil
	}
	if spec.ResolvedLaunch.ACP == nil || !runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args) {
		return nil
	}
	distribution, err := runtimeinstall.ResolveManaged(ctx, r.config, spec.Agent, os.Stderr)
	if err != nil {
		return err
	}
	if distribution == nil {
		return nil
	}
	entry, ok := runtimeinstall.EntryPoint(spec.Agent, distribution)
	if !ok || spec.ResolvedLaunch.ACP == nil || len(spec.ResolvedLaunch.ACP.Args) == 0 {
		return fmt.Errorf("managed agent %s has no replaceable ACP entry point", spec.Agent)
	}
	slog.Info("resolved managed ACP distribution", "agent", spec.Agent,
		"version", distribution.Version, "source", distribution.Source, "path", distribution.Path)
	spec.ResolvedLaunch.Distribution = distribution
	spec.ResolvedLaunch.ACP.Args[0] = entry
	return nil
}

const tandemSessionPreamble = "## Tandem session\n\n" +
	"You are in a Tandem-managed session. Repository automations are TypeScript in `.tandem/scripts/`, " +
	"run through the `tandem-scripts` MCP; a human must approve new grants and schedules. For a user-requested " +
	"repo-local skill, keep one canonical `skills/<name>/` directory with shared agent bridges. Start with " +
	"`agent-docs/README.md` for concise guidance and links to deeper documentation. The `tandem-messages` MCP " +
	"lets you message other agents over human-granted links: `messages_directory` discovers them (refer to an " +
	"agent as `@session:host/name`, e.g. `@session:bifrost/api-worker`) and `messages_request_link` asks a human for access. " +
	"The `tandem-artifacts` MCP publishes rendered HTML artifacts the user can preview, open, and download, and " +
	"revises existing ones (`artifact_list`, `artifact_read`, then `artifact_publish` with `artifactId`): " +
	"call `artifact_docs` before your first `artifact_publish`. " +
	"If this is a standing paddler session, use `tandem-paddlers` memory tools (`memory_add`, `memory_patch`, `memory_remove`) to record durable learning."

const sandboxSessionPreamble = "## Tandem session\n\n" +
	"You are in a sandboxed Tandem session: a container without a network of its own. HTTPS reaches only hosts the operator allowed, " +
	"through the configured proxy. If the `tandem-sandbox` MCP is present, `access_list` and `access_request` get you access to SSH targets. " +
	"If the `tandem-artifacts` MCP is present, it publishes static HTML documents for the user: call `artifact_docs` first. " +
	"Files outside your home and working directory are read-only or discarded."

func sessionPreamble(spec agentadapter.Spec) string {
	if spec.Workspace.Kind == workspace.KindSandbox {
		return sandboxSessionPreamble
	}
	return tandemSessionPreamble
}

// firstPrompt prefixes the first real user turn with Tandem-specific guidance,
// then combines a hand-off transcript with the task the user typed at spawn.
// The user's own instruction remains last so it reads as the live ask rather
// than as part of the handed-off history.
func firstPrompt(preamble, handoffText, task string) string {
	var prompt string
	if handoffText == "" {
		if task != "" {
			prompt = "## User task\n\n" + task
		}
	} else if task == "" {
		prompt = handoffText
	} else {
		prompt = handoffText + "\n\n## New instruction from the user\n\n" + task
	}
	if prompt == "" {
		return ""
	}
	return preamble + "\n\n" + prompt
}

func (r *Registry) start(ctx context.Context, rec store.Session, spec agentadapter.Spec, resume string, captureReplay ...bool) (*session.Session, error) {
	capture := len(captureReplay) > 0 && captureReplay[0]
	return r.startWith(ctx, rec, spec, agentadapter.StartRequest{ResumeSessionID: resume, CaptureReplay: capture})
}

// startWith launches rec's adapter. req supplies only the launch mode
// (resume, replay capture, fork); paddler, workspace, spec, and log are
// filled in from rec and spec.
func (r *Registry) startWith(ctx context.Context, rec store.Session, spec agentadapter.Spec, req agentadapter.StartRequest) (*session.Session, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	a, err := r.launch(ctx, &rec, &spec, log, req)
	if err != nil {
		return nil, err
	}
	s, err := session.NewWithStatus(rec.ID, rec.Name, spec, a, log, session.Status(rec.Status))
	if err != nil {
		a.Close(ctx)
		return nil, err
	}
	if err := r.register(ctx, rec, s); err != nil {
		return nil, err
	}
	if sid := s.ExternalSessionID(); sid != "" {
		_ = r.store.SetExternalSessionID(rec.ID, sid)
	}
	return s, nil
}

// launch starts rec's adapter on log and applies its persisted session
// config, recovering that config from the log (and recording it on rec and
// spec) when the spec predates persisting it.
func (r *Registry) launch(ctx context.Context, rec *store.Session, spec *agentadapter.Spec, log *eventlog.Log, req agentadapter.StartRequest) (agentadapter.Adapter, error) {
	var err error
	if len(spec.SessionConfig) == 0 {
		if recovered := recoverSessionConfig(log); len(recovered) > 0 {
			spec.SessionConfig = recovered
			rec.Spec, err = json.Marshal(spec)
			if err != nil {
				return nil, err
			}
			if err = r.store.UpsertSession(*rec); err != nil {
				return nil, err
			}
		}
	}
	req.SessionID, req.CWD, req.Spec, req.Log = rec.ID, rec.CWD, *spec, log
	if spec.Adapter == "acp" {
		req.Subagents = r.newSubagentRouter(rec.ID)
	}
	a, err := r.factory.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	progress.Report(ctx, "Applying session settings…")
	if err = applySessionConfig(ctx, a, spec.SessionConfig); err != nil {
		a.Close(ctx)
		return nil, fmt.Errorf("restore session config: %w", err)
	}
	return a, nil
}

// register makes s the live session for rec, disposing s if another session
// already holds that ID.
func (r *Registry) register(ctx context.Context, rec store.Session, s *session.Session) error {
	s.OnEvent(func(le eventlog.LoggedEvent) {
		if le.Event.Kind == "status" {
			_ = r.store.SetStatus(rec.ID, string(s.Status()))
		}
	})
	if !r.roster.add(rec.ID, s, rec.CWD) {
		s.Dispose(ctx)
		return fmt.Errorf("agent already live: %s", rec.ID)
	}
	// A subagent session has no process to wake and no rail position of its
	// own: it is hosted by its parent and nested under it.
	if s.Spec.Subagent == nil {
		r.rail.placeAtTop(rec.ID)
		if s.Spec.Adapter == "acp" {
			s.SetWaker(r.waker(rec.ID))
		}
	}
	if s.Spec.Subagent == nil {
		r.trackTitle(rec, s)
	}
	if r.onSession != nil {
		r.onSession(s)
	}
	r.hooks.started(s)
	return nil
}

// startDormant registers rec as a session whose agent process is launched
// only when it is first needed (see session.NewDormant). Restoring a fleet
// of agents eagerly after a daemon restart is what let one restart re-spawn
// every harness at once and exhaust the host's memory.
func (r *Registry) startDormant(ctx context.Context, rec store.Session, spec agentadapter.Spec) (*session.Session, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	external := ""
	if rec.ExternalSessionID != nil {
		external = *rec.ExternalSessionID
	}
	status := session.Status(rec.Status)
	// Working, blocked, and error all describe a process that died with the
	// previous daemon. An eager restore cleared them when the relaunched
	// adapter reported idle; a dormant agent has no process yet, so clear them
	// here. A harness that still cannot start reports its error on wake.
	staleTurn := status == session.Working || status == session.Blocked || status == session.Error
	if staleTurn {
		status = session.Idle
	}
	s, err := session.NewDormant(rec.ID, rec.Name, spec, log, status, external, r.waker(rec.ID))
	if err != nil {
		return nil, err
	}
	if err := r.register(ctx, rec, s); err != nil {
		return nil, err
	}
	if staleTurn {
		s.Record(agentadapter.StatusEvent{Status: session.Idle})
	}
	return s, nil
}

// waker relaunches a dormant agent from its durable row, resuming its
// upstream session the same way an eager restore would.
func (r *Registry) waker(id string) session.Waker {
	return func(ctx context.Context, log *eventlog.Log) (agentadapter.Adapter, error) {
		rec, err := r.store.Session(id)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return nil, fmt.Errorf("no such agent: %s", id)
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, err
		}
		resume := ""
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		// See restoreOne: an unprompted ACP session may never have been
		// persisted by the harness, so start a fresh one instead.
		if resume != "" {
			prompted, err := hasUserMessage(r.store, id)
			if err != nil {
				return nil, err
			}
			if !prompted {
				resume = ""
			}
		}
		pinned, repinnedFrom := spec, ""
		if r.repins.take(id) {
			next := cloneSpec(spec)
			if repinnedFrom = r.refreshDistribution(ctx, id, &next, "wake_after_restore", false); repinnedFrom != "" {
				spec = next
			}
		}
		a, err := r.launch(ctx, rec, &spec, log, agentadapter.StartRequest{ResumeSessionID: resume})
		if err != nil && repinnedFrom != "" {
			// Nobody asked for this move, so a current build that cannot
			// start the session (or load a conversation an older build
			// wrote) must not fail the prompt that woke it.
			slog.Warn("current ACP build failed to start a restored agent; falling back to its pinned build",
				"session_id", id, "agent", spec.Agent, "pinned_version", repinnedFrom,
				"current_version", distributionVersion(spec.ResolvedLaunch.Distribution), "error", err)
			spec, repinnedFrom = pinned, ""
			a, err = r.launch(ctx, rec, &spec, log, agentadapter.StartRequest{ResumeSessionID: resume})
		}
		if err != nil {
			return nil, err
		}
		if sid := a.ExternalSessionID(); sid != "" {
			_ = r.store.SetExternalSessionID(id, sid)
		}
		if repinnedFrom != "" {
			r.recordRepin(id, rec, spec, r.roster.get(id))
		}
		return a, nil
	}
}
