package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/orchestration"
)

// DashboardReader handles local dashboard metadata and read-only collection queries.
type DashboardReader interface {
	ReadDashboard(context.Context, orchestration.DashboardRead) (any, error)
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
