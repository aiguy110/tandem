package wsserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
)

// DashboardReader handles local dashboard metadata, collection queries and
// writes, and checks that a dashboard's request comes from the current pin.
type DashboardReader interface {
	ReadDashboard(context.Context, orchestration.DashboardRead) (any, error)
	WriteDashboard(context.Context, orchestration.DashboardWrite) (any, error)
	CheckDashboardPin(ctx context.Context, slug, artifactID, revision string) error
	DashboardAccess(orchestration.DashboardAccessRequest) (orchestration.DashboardAccess, error)
}

func (c *connection) handleDashboardRead(m clientMessage) {
	out := map[string]any{"t": "dashboard_read_result"}
	var err error
	svc := c.server.opts.Dashboards
	switch {
	case svc == nil:
		err = errors.New("dashboards are unavailable")
	default:
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		defer cancel()
		out["result"], err = svc.ReadDashboard(ctx, orchestration.DashboardRead{
			Op: m.Op, Slug: m.Slug, ArtifactID: m.ArtifactID, Revision: m.Revision,
			Paddler: m.Paddler, Collection: m.Collection, ID: m.ID,
			OrderBy: m.OrderBy, Cursor: m.Cursor, Where: m.Where, Limit: m.Limit,
		})
	}
	if err != nil {
		slog.Debug("dashboard read refused", "connection_id", c.id, "paddler", m.Slug, "op", m.Op, "origin", m.FederationOrigin, "error", err)
		out["error"] = err.Error()
	}
	c.send(withCorr(out, m.CorrID))
}

// handleDashboardWrite changes a document in the pinned dashboard paddler's
// own collections. The browser sends it without confirmation (checkbox-style
// UX), so the daemon re-checks the pin like a read; it is never replayed.
func (c *connection) handleDashboardWrite(m clientMessage) {
	out := map[string]any{"t": "dashboard_write_result"}
	var err error
	svc := c.server.opts.Dashboards
	switch {
	case svc == nil:
		err = errors.New("dashboards are unavailable")
	default:
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		defer cancel()
		out["result"], err = svc.WriteDashboard(ctx, orchestration.DashboardWrite{
			Op: m.Op, Slug: m.Slug, ArtifactID: m.ArtifactID, Revision: m.Revision,
			Collection: m.Collection, ID: m.ID, Data: m.Data, Merge: m.Merge, IfRevision: m.IfRevision,
		})
	}
	if err != nil {
		slog.Debug("dashboard write refused", "connection_id", c.id, "paddler", m.Slug, "op", m.Op, "origin", m.FederationOrigin, "error", err)
		out["error"] = err.Error()
	}
	c.send(withCorr(out, m.CorrID))
}

// handleDashboardAccess reads or changes who besides the owner may use a
// paddler's dashboard, and with which collections. Only a browser (or a host
// with admin access) sends it; agents have no tool for it.
func (c *connection) handleDashboardAccess(m clientMessage) {
	svc := c.server.opts.Dashboards
	if svc == nil {
		c.commandError(m, errors.New("dashboards are unavailable"))
		return
	}
	access, err := svc.DashboardAccess(orchestration.DashboardAccessRequest{
		Action: m.Action, Slug: m.Slug, Person: m.Person, Level: m.DashboardLevel, Paddler: m.Paddler, Collection: m.Collection, Allowed: m.Allowed,
	})
	if err != nil {
		slog.Warn("dashboard access action failed", "action", m.Action, "paddler", m.Slug, "person", m.Person, "collection", m.Collection, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": "dashboard_access", "access": access}, m.CorrID))
}

// BroadcastDashboardChanged tells dashboard views to refresh. No collection
// names, document IDs or values are included in the invalidation.
func (h *Handler) BroadcastDashboardChanged() {
	h.broadcast(map[string]any{"t": "dashboard_changed"}, nil)
}

const (
	maxDashboardSpawnPrompt = 32 << 10
	maxDashboardSpawnName   = 80
)

// localSessionRefs names a session on this host by its `@session:` reference.
type localSessionRefs interface {
	LocalSessionRef(sessionID, name string) string
}

// handleDashboardSpawn starts a new session of the paddler whose pinned
// dashboard asked for it, prompted with text. The browser sends it only after
// the user confirmed the prompt in Tandem's own dialog; the daemon checks the
// request still comes from the current pin. A failed prompt closes the session.
func (c *connection) handleDashboardSpawn(m clientMessage) {
	fmtErrorType := func(err error) string { return fmt.Sprintf("%T", err) }
	log := slog.With("connection_id", c.id, "corr_id", rawCorr(m.CorrID), "paddler", m.Slug, "artifact_id", m.ArtifactID, "revision", m.Revision, "origin", m.FederationOrigin)
	fail := func(err error) {
		log.Warn("dashboard session launch refused", "error_type", fmtErrorType(err))
		c.commandError(m, err)
	}
	uncertain := func() {
		c.server.broadcastAgents()
		c.send(withCorr(map[string]any{"t": "ack", "state": "dashboard_spawn_uncertain", "error": "Tandem could not clean up the session. Check the session list before starting another."}, m.CorrID))
	}
	svc := c.server.opts.Dashboards
	spawner, canSpawn := c.server.opts.Paddlers.(newPaddlerSessionSpawner)
	refs, canRef := c.server.opts.Messaging.(localSessionRefs)
	name := strings.TrimSpace(m.Name)
	switch {
	case svc == nil || !canSpawn || !canRef:
		fail(errors.New("dashboard session starts are unavailable"))
		return
	case strings.TrimSpace(m.Text) == "":
		fail(errors.New("a dashboard session needs a prompt"))
		return
	case len(m.Text) > maxDashboardSpawnPrompt:
		fail(errors.New("dashboard session prompts are limited to 32 KiB"))
		return
	case utf8.RuneCountInString(name) > maxDashboardSpawnName:
		fail(errors.New("dashboard session names are limited to 80 characters"))
		return
	}
	// Once confirmed and received, finish the single attempt even if the
	// client disconnects. The client cannot know the outcome and must not replay.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), newRepoSessionSpawnTimeout)
	defer cancel()
	if err := svc.CheckDashboardPin(ctx, m.Slug, m.ArtifactID, m.Revision); err != nil {
		fail(err)
		return
	}
	temperature := "cold"
	if _, warm := c.server.dashboardSpawns.Load(m.Slug); warm {
		temperature = "warm"
	}
	log = log.With("launch", temperature)
	progress := func(phase string, elapsed time.Duration) {
		c.send(withCorr(map[string]any{"t": "dashboard_spawn_progress", "phase": phase, "elapsedMs": elapsed.Milliseconds(), "launch": temperature}, m.CorrID))
	}
	started := time.Now()
	log.Info("creating dashboard session")
	progress("creating_session", 0)
	sess, err := spawner.SpawnMentioned(lineage.With(ctx, lineage.Source{Kind: lineage.Dashboard, Agent: messaging.PaddlerEndpointID(m.Slug)}), m.Slug, "")
	if err != nil {
		log.Warn("dashboard session creation failed", "duration", time.Since(started), "error_type", fmtErrorType(err))
		if errors.Is(err, registry.ErrSpawnRollback) {
			uncertain()
		} else {
			c.commandError(m, err)
		}
		return
	}
	c.server.dashboardSpawns.Store(m.Slug, struct{}{})
	log = log.With("session_id", sess.ID)
	rollback := func(err error) {
		start := time.Now()
		closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Minute)
		defer cancelClose()
		closed, closeErr := c.server.opts.Registry.Close(closeCtx, sess.ID, true, true, false)
		if closeErr != nil || !closed {
			log.Warn("dashboard session rollback unconfirmed", "duration", time.Since(start), "closed", closed, "error_type", fmtErrorType(closeErr))
			uncertain()
			return
		}
		log.Info("dashboard session rolled back", "duration", time.Since(start))
		c.server.broadcastClosed(sess.ID)
		c.commandError(m, err)
	}
	if name != "" {
		if err := c.server.opts.Registry.Rename(sess.ID, name); err != nil {
			log.Warn("dashboard session name rejected", "duration", time.Since(started), "error_type", fmtErrorType(err))
			rollback(err)
			return
		}
	}
	submitting := time.Now()
	log.Info("submitting dashboard prompt", "create_duration", submitting.Sub(started))
	progress("submitting_prompt", submitting.Sub(started))
	if _, err := sess.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: m.Text}}); err != nil {
		log.Warn("dashboard prompt rejected", "duration", time.Since(submitting), "error_type", fmtErrorType(err))
		rollback(err)
		return
	}
	log.Info("dashboard prompt queued", "submit_duration", time.Since(submitting), "total_duration", time.Since(started))
	progress("prompt_queued", time.Since(submitting))
	if c.server.opts.OnUserPrompt != nil {
		c.server.opts.OnUserPrompt(sess.ID)
	}
	c.server.broadcastAgents()
	ref := refs.LocalSessionRef(sess.ID, sess.DisplayName())
	c.send(withCorr(map[string]any{"t": "ack", "sessionId": sess.ID, "ref": ref}, m.CorrID))
}
