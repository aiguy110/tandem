package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/paddler"
)

type Paddlers interface {
	List(context.Context) (paddler.Roster, error)
	Create(context.Context, paddler.CreateRequest) error
	Register(context.Context, string) error
	Action(context.Context, string, string) error
	Rename(context.Context, string, string) error
	Reorder(ctx context.Context, slug, target string, after bool) error
	Files(context.Context, string) (paddler.Files, error)
	Update(context.Context, string, *string, *string) error
	History(context.Context, string) ([]paddler.Commit, error)
	Details(context.Context, string) (paddler.Details, error)
	DismissInbox(ctx context.Context, slug, kind, id string) error
	RevokeFileGrant(ctx context.Context, slug, dir string) error
	Revert(context.Context, string, string) error
	Promote(context.Context, string) error
	Resolve(context.Context, string, bool, *string, *string) error
	// Workspace is the repository a new session of the paddler starts in.
	Workspace(context.Context, string) (string, error)
}

func (c *connection) handlePaddlers(m clientMessage) {
	svc := c.server.opts.Paddlers
	if svc == nil {
		c.sendPaddlerError(m, errors.New("paddlers are unavailable"))
		return
	}
	timeout := 30 * time.Second
	if m.T == "paddler_action" && m.Action == "new_session" {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var err error
	switch m.T {
	case "list_paddlers":
		var roster paddler.Roster
		roster, err = svc.List(ctx)
		if err == nil {
			c.send(withCorr(paddlerEnvelope(roster), m.CorrID))
			return
		}
	case "paddler_create":
		req := m.CreateRequest
		req.Name, req.Profile = m.Name, m.Profile
		err = svc.Create(ctx, req)
	case "paddler_register":
		err = svc.Register(ctx, m.Home)
	case "paddler_action":
		err = svc.Action(ctx, m.Slug, m.Action)
	case "paddler_rename":
		err = svc.Rename(ctx, m.Slug, m.NewSlug)
	case "paddler_reorder":
		err = svc.Reorder(ctx, m.Slug, m.TargetSlug, m.After)
	case "paddler_files":
		var files paddler.Files
		files, err = svc.Files(ctx, m.Slug)
		if err == nil {
			c.send(withCorr(map[string]any{"t": "paddler_files", "slug": files.Slug, "paddlerMd": files.PaddlerMd, "memoryMd": files.MemoryMd}, m.CorrID))
			return
		}
	case "paddler_update":
		err = svc.Update(ctx, m.Slug, m.PaddlerMd, m.MemoryMd)
	case "paddler_history":
		var history []paddler.Commit
		history, err = svc.History(ctx, m.Slug)
		if err == nil {
			c.send(withCorr(map[string]any{"t": "paddler_history", "slug": m.Slug, "commits": history}, m.CorrID))
			return
		}
	case "paddler_details":
		var details paddler.Details
		details, err = svc.Details(ctx, m.Slug)
		if err == nil {
			c.send(withCorr(map[string]any{"t": "paddler_details", "slug": details.Slug, "inbox": details.Inbox, "threads": details.Threads, "fileGrants": details.FileGrants}, m.CorrID))
			return
		}
	case "paddler_inbox_dismiss":
		err = svc.DismissInbox(ctx, m.Slug, m.InboxKind, m.ID)
	case "paddler_file_grant_revoke":
		err = svc.RevokeFileGrant(ctx, m.Slug, m.Path)
	case "paddler_revert":
		err = svc.Revert(ctx, m.Slug, m.SHA)
	case "paddler_promote":
		err = svc.Promote(ctx, m.SessionID)
	case "paddler_proposal_resolve":
		if m.Approve == nil {
			err = errors.New("approve is required")
		} else {
			err = svc.Resolve(ctx, m.ID, *m.Approve, m.PaddlerMd, m.MemoryMd)
		}
	}
	if err != nil {
		c.sendPaddlerError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": "ack", "ok": true}, m.CorrID))
}

func (c *connection) sendPaddlerError(m clientMessage, err error) {
	slog.Warn("paddler browser command failed", "connection_id", c.id, "type", m.T, "paddler", m.Slug, "session_id", m.SessionID, "action", m.Action)
	c.send(withCorr(map[string]any{"t": "ack", "ok": false, "error": err.Error()}, m.CorrID))
}

func paddlerEnvelope(roster paddler.Roster) map[string]any {
	return map[string]any{"t": "paddlers", "paddlers": roster.Paddlers, "available": roster.Available, "proposals": roster.Proposals}
}

// BroadcastPaddlers sends the current paddler and proposal roster as an
// ordinary host-wide event. The federation bridge stamps the sender's hostId.
func (h *Handler) BroadcastPaddlers() {
	if h.opts.Paddlers == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	roster, err := h.opts.Paddlers.List(ctx)
	if err != nil {
		slog.Warn("paddler roster broadcast failed", "error", err)
		return
	}
	h.broadcast(paddlerEnvelope(roster), nil)
}

// BroadcastPaddlerSessionClosed handles sessions closed outside a browser
// close command, when their paddler rotates or is archived.
func (h *Handler) BroadcastPaddlerSessionClosed(sessionID string) {
	h.broadcastClosed(sessionID)
	h.broadcastAgents()
}
