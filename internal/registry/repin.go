package registry

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// repinPlans marks restored agents that were idle when the daemon last
// stopped; their first harness start moves them onto the current managed build
// (see planRestoreRepin).
type repinPlans struct {
	mu     sync.Mutex
	onWake map[string]bool
}

func (p *repinPlans) plan(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onWake == nil {
		p.onWake = map[string]bool{}
	}
	p.onWake[id] = true
}

// planned reports whether id's next harness start should move it onto the
// current managed build.
func (p *repinPlans) planned(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.onWake[id]
}

// take is planned, clearing the plan.
func (p *repinPlans) take(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	planned := p.onWake[id]
	delete(p.onWake, id)
	return planned
}

// planRestoreRepin decides whether a restored structured agent moves onto the
// current managed build when its harness next starts. Restore leaves the agent
// dormant, so that start is the first process the session has since the daemon
// restarted: nothing runs that a swap could pull code out from under. Only an
// agent that was idle when the daemon stopped moves; it sits at a turn
// boundary, exactly where an explicit harness restart would leave it. An agent
// stopped mid-turn (working, or blocked on an approval) keeps its pinned build
// so that turn's continuation runs on the code that started it; its summary
// flags it as outdated so the operator can restart it deliberately.
//
// Every idle agent is marked, not just ones outdated right now, so a fork
// re-pinned between restore and first use still applies. The repin itself (and
// any build or install it needs) waits for that first start rather than
// running during daemon startup.
func (r *Registry) planRestoreRepin(rec store.Session, spec agentadapter.Spec) {
	if !managedLaunch(spec) {
		return
	}
	status := session.Status(rec.Status)
	busy := status == session.Working || status == session.Blocked
	pinned := spec.ResolvedLaunch.Distribution
	current, known, err := runtimeinstall.CurrentDistribution(r.config, spec.Agent)
	if err != nil {
		slog.Warn("could not read the current managed ACP build for a restored agent", "session_id", rec.ID, "agent", spec.Agent, "error", err)
	}
	outdated := known && current.Outdated(pinned)
	if !busy {
		r.repins.plan(rec.ID)
	}
	if !outdated {
		return
	}
	attrs := []any{"session_id", rec.ID, "agent", spec.Agent, "status", rec.Status,
		"pinned_version", distributionVersion(pinned), "current_version", current.Version, "current_installed", current.Installed}
	if busy {
		slog.Info("restored busy agent keeps its outdated pinned ACP build", attrs...)
		return
	}
	slog.Info("restored idle agent moves to the current ACP build when its harness next starts", attrs...)
}

// recordRepin persists a session's moved distribution and reports it on the
// live session. A failed write is only logged: the harness already runs the new
// build, and the next restart or wake re-resolves it again.
func (r *Registry) recordRepin(id string, rec *store.Session, spec agentadapter.Spec, s *session.Session) {
	if s != nil {
		s.SetDistribution(spec.ResolvedLaunch.Distribution)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		slog.Error("could not record repinned ACP distribution", "session", id, "error", err)
		return
	}
	rec.Spec = raw
	if err := r.store.UpsertSession(*rec); err != nil {
		slog.Error("could not persist repinned ACP distribution", "session", id, "error", err)
	}
}

// refreshDistribution re-resolves a managed ACP distribution before a harness
// process starts, updating spec in place and returning the version it moved
// away from (empty when nothing changed). trigger names the occasion in logs.
// wait makes it wait for a current build that is not installed yet; without it
// the session moves to the newest installed build while the current one builds
// in the background. Only an explicit harness restart waits: the operator asked
// to move onto the current build, whereas a wake is a prompt nobody expects to
// sit behind a fork build.
//
// A session's distribution is pinned into its spec so the code running
// underneath it never changes behind its back. It moves only at a harness
// start, before any process for the session is running, and only when the
// session sits at a turn boundary: an explicit harness restart (which
// interrupts any turn first), or the first start of an agent that was idle when
// the daemon last stopped (see planRestoreRepin). An agent restored mid-turn
// keeps its pin until the operator restarts it; its summary flags the build as
// outdated.
//
// Provisioning failures are not fatal. Starting on the distribution the session
// already had is far better than refusing to start because npm or the network
// is unavailable.
func (r *Registry) refreshDistribution(ctx context.Context, id string, spec *agentadapter.Spec, trigger string, wait bool) string {
	if spec.ResolvedLaunch == nil || spec.ResolvedLaunch.ACP == nil || len(spec.ResolvedLaunch.ACP.Args) == 0 {
		return ""
	}
	// A session persisted with a non-managed launch (e.g. omp from PATH before
	// Tandem managed it) keeps that launch; repinning would rewrite its args.
	if !runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args) {
		return ""
	}
	current := spec.ResolvedLaunch.Distribution
	resolve := runtimeinstall.ResolveManaged
	if wait {
		resolve = runtimeinstall.EnsureManaged
	}
	next, err := resolve(ctx, r.config, spec.Agent, os.Stderr)
	if err != nil {
		slog.Warn("could not re-resolve ACP distribution; keeping the pinned one",
			"session", id, "agent", spec.Agent, "trigger", trigger, "pinned_version", distributionVersion(current), "error", err)
		return ""
	}
	// Unmanaged agents launch an arbitrary command Tandem does not provision.
	if next == nil {
		return ""
	}
	entry, ok := runtimeinstall.EntryPoint(spec.Agent, next)
	if !ok {
		return ""
	}
	if current != nil && current.Path == next.Path && current.Version == next.Version &&
		spec.ResolvedLaunch.ACP.Args[0] == entry {
		return ""
	}
	from := distributionVersion(current)
	slog.Info("repinning ACP distribution",
		"session", id, "agent", spec.Agent, "trigger", trigger, "from_version", from, "to_version", next.Version,
		"to_source", next.Source, "to_path", next.Path)
	spec.ResolvedLaunch.Distribution = next
	spec.ResolvedLaunch.ACP.Args[0] = entry
	return from
}

func distributionVersion(d *agentadapter.Distribution) string {
	if d == nil {
		return "unpinned"
	}
	return d.Version
}
