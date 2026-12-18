package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
)

// DashboardReader handles local dashboard metadata, read-only collection
// queries, and checks that a dashboard's request comes from the current pin.
type DashboardReader interface {
	ReadDashboard(context.Context, orchestration.DashboardRead) (any, error)
	CheckDashboardPin(ctx context.Context, slug, artifactID, revision string) error
}

func (c *connection) handleDashboardRead(m clientMessage) {
	out := map[string]any{"t": "dashboard_read_result"}
	var err error
	svc := c.server.opts.Dashboards
	switch {
	case m.FederationOrigin != "" || m.HostID != "":
		err = errors.New("dashboards are only available on their own host")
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
		slog.Debug("dashboard read refused", "connection_id", c.id, "paddler", m.Slug, "op", m.Op, "error", err)
		out["error"] = err.Error()
	}
	c.send(withCorr(out, m.CorrID))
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
	log := slog.With("connection_id", c.id, "paddler", m.Slug, "artifact_id", m.ArtifactID, "revision", m.Revision)
	fail := func(err error) {
		log.Warn("dashboard session start refused", "error", err)
		c.commandError(m, err)
	}
	svc := c.server.opts.Dashboards
	spawner, canSpawn := c.server.opts.Paddlers.(newPaddlerSessionSpawner)
	refs, canRef := c.server.opts.Messaging.(localSessionRefs)
	name := strings.TrimSpace(m.Name)
	switch {
	case m.FederationOrigin != "" || m.HostID != "":
		fail(errors.New("dashboards are only available on their own host"))
		return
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
	ctx, cancel := context.WithTimeout(c.ctx, newRepoSessionSpawnTimeout)
	defer cancel()
	if err := svc.CheckDashboardPin(ctx, m.Slug, m.ArtifactID, m.Revision); err != nil {
		fail(err)
		return
	}
	started := time.Now()
	log.Info("starting paddler session from dashboard", "prompt_bytes", len(m.Text), "named", name != "")
	sess, err := spawner.SpawnMentioned(ctx, m.Slug, "")
	if err != nil {
		fail(err)
		return
	}
	log = log.With("session_id", sess.ID)
	if name != "" {
		if err := c.server.opts.Registry.Rename(sess.ID, name); err != nil {
			log.Warn("dashboard session name not applied", "error", err)
		}
	}
	if _, err := sess.EnqueuePrompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: m.Text}}); err != nil {
		log.Warn("dashboard session prompt failed; closing the session", "error", err)
		closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Minute)
		if closed, closeErr := c.server.opts.Registry.Close(closeCtx, sess.ID, true, true, false); closeErr != nil || !closed {
			log.Warn("closing dashboard session after failed prompt failed", "closed", closed, "error", closeErr)
		} else {
			c.server.broadcastClosed(sess.ID)
		}
		cancelClose()
		c.commandError(m, err)
		return
	}
	if c.server.opts.OnUserPrompt != nil {
		c.server.opts.OnUserPrompt(sess.ID)
	}
	c.server.broadcastAgents()
	ref := refs.LocalSessionRef(sess.ID, sess.DisplayName())
	log.Info("paddler session started from dashboard", "ref", ref, "elapsed_ms", time.Since(started).Milliseconds())
	c.send(withCorr(map[string]any{"t": "ack", "sessionId": sess.ID, "ref": ref}, m.CorrID))
}
