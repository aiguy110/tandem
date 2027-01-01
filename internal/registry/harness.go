package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
)

func cloneSpec(spec agentadapter.Spec) agentadapter.Spec {
	b, _ := json.Marshal(spec)
	var out agentadapter.Spec
	_ = json.Unmarshal(b, &out)
	return out
}

// sessionSpec is s.Spec carrying the managed build the session currently runs.
// A repin moves only the session's recorded distribution (s.Spec is read
// without synchronization and stays as created), so anything that relaunches or
// re-persists the session from its in-memory spec must start here, or it would
// silently move the session back onto its original build.
func sessionSpec(s *session.Session) agentadapter.Spec {
	spec := cloneSpec(s.Spec)
	d := s.Distribution()
	if d == nil || !managedLaunch(spec) {
		return spec
	}
	if entry, ok := runtimeinstall.EntryPoint(spec.Agent, d); ok {
		pinned := *d
		spec.ResolvedLaunch.Distribution = &pinned
		spec.ResolvedLaunch.ACP.Args[0] = entry
	}
	return spec
}

// canHandoff reports whether an agent can swap to its resumable CLI. It mirrors
// the preconditions enforced in EnterTerminal so the UI only offers the switch
// when it will succeed.
func canHandoff(spec agentadapter.Spec) bool {
	return spec.Adapter == "acp" &&
		spec.ResolvedLaunch != nil &&
		spec.ResolvedLaunch.Terminal != nil &&
		len(spec.ResolvedLaunch.Terminal.ResumeArgs) > 0
}

func (r *Registry) EnterTerminal(ctx context.Context, id string, interrupt bool) error {
	defer r.handoffs.lock(id)()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.Adapter != "acp" || s.Spec.Subagent != nil {
		return errors.New("terminal handoff is only available for ACP agents")
	}
	if s.ControlMode() == session.ControlTerminal {
		return nil
	}
	if (s.Status() == session.Working || s.Status() == session.Blocked || s.ActiveTurn()) && !interrupt {
		return errors.New("agent_busy: switching to Terminal will interrupt the active Transcript turn")
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
		return errors.New("agent session has no resumable ACP session id")
	}
	terminal := s.Spec.ResolvedLaunch.Terminal
	if terminal == nil {
		return fmt.Errorf("no resume CLI configured for agent: %s", s.Spec.Agent)
	}
	if len(terminal.ResumeArgs) == 0 {
		return fmt.Errorf("agent has no resumable terminal command configured: %s", s.Spec.Agent)
	}
	if interrupt {
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		err = s.InterruptAndWait(wait)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	s.SetControlMode(session.ControlSwitching)
	ptySpec := cloneSpec(s.Spec)
	ptySpec.Adapter = "pty"
	ptySpec.ResolvedLaunch.Terminal.StartArgs = expand(terminal.ResumeArgs, id, s.DisplayName(), rec.CWD, *rec.ExternalSessionID)
	startPTY := func() (agentadapter.Adapter, error) {
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: id, CWD: rec.CWD, Spec: ptySpec, Log: s.Log})
	}
	err = s.SwapAdapter(ctx, startPTY, session.ControlTerminal, func() {
		if e := r.LeaveTerminal(context.Background(), id); e != nil {
			s.Record(agentadapter.ErrorEvent{Message: "failed to return to Transcript: " + e.Error()})
		}
	})
	if err == nil {
		return nil
	}
	// The ACP process was already stopped. Reload immediately so a broken CLI
	// does not strand the durable agent in switching mode.
	_ = r.reloadACP(ctx, s, rec.CWD, *rec.ExternalSessionID)
	return err
}

func (r *Registry) reloadACP(ctx context.Context, s *session.Session, cwd, externalSessionID string) error {
	startACP := func() (agentadapter.Adapter, error) {
		// session/load re-streams the conversation. Unlike a daemon restart,
		// this follows a live CLI handoff, so retaining that replay is how the
		// structured transcript catches up with messages written through the
		// resumable CLI while ACP was stopped.
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: s.ID, CWD: cwd, ResumeSessionID: externalSessionID, CaptureReplay: true, Spec: sessionSpec(s), Log: s.Log, Subagents: r.newSubagentRouter(s.ID)})
	}
	err := s.SwapAdapter(ctx, startACP, session.ControlTranscript, nil)
	if err != nil {
		// "switching" is a transient state, not a terminal error state. The CLI
		// has already been killed, so return the UI to the transcript and surface
		// the failed reload there instead of leaving the toggle spinning forever.
		s.SetControlMode(session.ControlTranscript)
		s.SetStatus(session.Error)
		s.Record(agentadapter.ErrorEvent{Message: "failed to reload ACP session: " + err.Error()})
	}
	return err
}

// RestartHarness replaces a session's agent process while retaining its durable
// Tandem row and, when available, its upstream session. Starting a new adapter
// intentionally re-evaluates Tandem's MCP server callback and runs the normal
// harness provisioning path, so newly configured servers and installed harness
// updates are picked up without restarting Tandem itself.
func (r *Registry) RestartHarness(ctx context.Context, id string) error {
	defer r.handoffs.lock(id)()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.Subagent != nil {
		return errors.New("a subagent session has no harness of its own to restart")
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ClosedAt != nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	// An explicit restart re-resolves the build itself, superseding any repin
	// planned for a restored agent's first start.
	r.repins.take(id)
	// A replacement cannot safely continue an in-flight request. Match the
	// explicit ACP/CLI handoff behavior: cancel it and clear queued prompts
	// before the old process exits.
	if s.ActiveTurn() {
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		err = s.InterruptAndWait(wait)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}

	spec := sessionSpec(s)
	resume := ""
	repinnedFrom := ""
	if spec.Adapter == "acp" {
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		if resume == "" {
			resume = s.ExternalSessionID()
		}
		repinnedFrom = r.refreshDistribution(ctx, id, &spec, "harness_restart", true)
	} else if spec.ResolvedLaunch != nil && spec.ResolvedLaunch.Terminal != nil {
		// StartArgs may contain an old expansion. Rebuild them for this process;
		// prefer the resume command when the agent exposes one.
		args := spec.ResolvedLaunch.Terminal.StartArgs
		if len(spec.ResolvedLaunch.Terminal.ResumeArgs) > 0 && rec.ExternalSessionID != nil {
			args = spec.ResolvedLaunch.Terminal.ResumeArgs
			resume = *rec.ExternalSessionID
		}
		spec.ResolvedLaunch.Terminal.StartArgs = expand(args, id, s.DisplayName(), rec.CWD, resume)
	}
	start := func() (agentadapter.Adapter, error) {
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: id, CWD: rec.CWD, ResumeSessionID: resume, Spec: spec, Log: s.Log, Subagents: r.newSubagentRouter(id)})
	}
	if err := s.SwapAdapter(ctx, start, session.ControlTranscript, nil); err != nil {
		// The old process is already gone. Make that visible durably rather
		// than leaving the session looking idle with no live harness behind it.
		s.SetControlMode(session.ControlTranscript)
		s.SetStatus(session.Error)
		s.Record(agentadapter.ErrorEvent{Message: "failed to restart harness: " + err.Error()})
		return fmt.Errorf("restart harness: %w", err)
	}
	if sid := s.ExternalSessionID(); sid != "" {
		_ = r.store.SetExternalSessionID(id, sid)
	}
	// Record the new pin only once the replacement has actually started, so a
	// distribution that fails to launch is not recorded as this session's.
	if repinnedFrom != "" {
		r.recordRepin(id, rec, spec, s)
	}
	return nil
}

func (r *Registry) LeaveTerminal(ctx context.Context, id string) error {
	defer r.handoffs.lock(id)()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.ControlMode() == session.ControlTranscript {
		return nil
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
		return errors.New("agent session has no resumable ACP session id")
	}
	s.SetControlMode(session.ControlSwitching)
	return r.reloadACP(ctx, s, rec.CWD, *rec.ExternalSessionID)
}

func (r *Registry) ResumeCLICommand(id string) (string, error) {
	s := r.Get(id)
	if s == nil {
		return "", fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.ResolvedLaunch != nil && s.Spec.ResolvedLaunch.Terminal != nil {
		return s.Spec.ResolvedLaunch.Terminal.Cmd, nil
	}
	return "", nil
}
