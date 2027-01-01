package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/session"
)

var paddlerCommands = commands{
	"list_paddlers":    {run: (*connection).handlePaddlers, background: true, parallelForward: true, logReceipt: true},
	"paddler_files":    {run: (*connection).handlePaddlers, background: true, parallelForward: true, logReceipt: true},
	"paddler_history":  {run: (*connection).handlePaddlers, background: true, parallelForward: true, logReceipt: true},
	"paddler_details":  {run: (*connection).handlePaddlers, background: true, parallelForward: true, logReceipt: true},
	"paddler_create":   {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_register": {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_action": {run: (*connection).handlePaddlers, lane: laneOwn, logReceipt: true, remoteTimeout: func(m clientMessage) time.Duration {
		if m.Action == "new_session" {
			return paddlerLaunchTimeout + time.Minute
		}
		return defaultRemoteTimeout
	}},
	"paddler_rename":            {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_reorder":           {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_update":            {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_settings":          {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_revert":            {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_promote":           {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_proposal_resolve":  {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_inbox_dismiss":     {run: (*connection).handlePaddlers, logReceipt: true},
	"paddler_file_grant_revoke": {run: (*connection).handlePaddlers, logReceipt: true},
}

type paddlerFields struct {
	// InboxKind is the kind of the inbox item paddler_inbox_dismiss names by id.
	InboxKind string `json:"inboxKind,omitempty"`
	NewSlug   string `json:"newSlug,omitempty"`
	// paddler_reorder: the paddler the moved one lands next to (After says
	// which side).
	TargetSlug string  `json:"targetSlug,omitempty"`
	PaddlerMd  *string `json:"paddlerMd,omitempty"`
	MemoryMd   *string `json:"memoryMd,omitempty"`
	SHA        string  `json:"sha,omitempty"`
}

//wire:command paddler_files paddler_history paddler_details
type paddlerCommand struct {
	Slug string `json:"slug"`
	hostCommand
}

//wire:command paddler_create
type paddlerCreateCommand struct {
	paddler.CreateRequest
	hostCommand
}

//wire:command paddler_register
type paddlerRegisterCommand struct {
	Home string `json:"home"`
	hostCommand
}

//wire:command paddler_action
type paddlerActionCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'pause' | 'resume' | 'reset_memory' | 'archive' | 'delete'"`
	hostCommand
}

//wire:command paddler_rename
type paddlerRenameCommand struct {
	Slug    string `json:"slug"`
	NewSlug string `json:"newSlug"`
	hostCommand
}

//wire:command paddler_reorder
type paddlerReorderCommand struct {
	Slug       string `json:"slug"`
	TargetSlug string `json:"targetSlug"`
	After      bool   `json:"after"`
	hostCommand
}

//wire:command paddler_update
type paddlerUpdateCommand struct {
	Slug      string  `json:"slug"`
	PaddlerMd *string `json:"paddlerMd,omitempty"`
	MemoryMd  *string `json:"memoryMd,omitempty"`
	hostCommand
}

//wire:command paddler_settings
type paddlerSettingsCommand struct {
	Slug     string           `json:"slug"`
	Settings paddler.Settings `json:"settings"`
	hostCommand
}

//wire:command paddler_revert
type paddlerRevertCommand struct {
	Slug string `json:"slug"`
	SHA  string `json:"sha"`
	hostCommand
}

//wire:command paddler_proposal_resolve
type paddlerProposalResolveCommand struct {
	ID        string  `json:"id"`
	Approve   bool    `json:"approve"`
	PaddlerMd *string `json:"paddlerMd,omitempty"`
	MemoryMd  *string `json:"memoryMd,omitempty"`
	hostCommand
}

// Without id, dismisses every failed inbox item of the paddler.
//
//wire:command paddler_inbox_dismiss
type paddlerInboxDismissCommand struct {
	Slug      string `json:"slug"`
	InboxKind string `json:"inboxKind,omitempty"`
	ID        string `json:"id,omitempty"`
	hostCommand
}

//wire:command paddler_file_grant_revoke
type paddlerFileGrantRevokeCommand struct {
	Slug string `json:"slug"`
	Path string `json:"path"`
	hostCommand
}

type Paddlers interface {
	List(context.Context) (paddler.Roster, error)
	Create(context.Context, paddler.CreateRequest) error
	Register(context.Context, string) error
	Action(context.Context, string, string) error
	Rename(context.Context, string, string) error
	Reorder(ctx context.Context, slug, target string, after bool) error
	Files(context.Context, string) (paddler.Files, error)
	Update(context.Context, string, *string, *string) error
	UpdateSettings(context.Context, string, paddler.Settings) error
	// SessionOverrides resolves settings for one session, not the paddler.
	SessionOverrides(paddler.Settings) (*orchestration.SessionOverrides, error)
	// Launch replaces the paddler's primary with a session the user configured.
	Launch(context.Context, string, agentadapter.Spec) (*session.Session, error)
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

// paddlerLaunchTimeout covers waiting out the turn and memory flush of the
// session a new primary replaces.
const paddlerLaunchTimeout = 10 * time.Minute

func (c *connection) handlePaddlers(m clientMessage) {
	svc := c.server.opts.Paddlers
	if svc == nil {
		c.sendPaddlerError(m, errors.New("paddlers are unavailable"))
		return
	}
	timeout := 30 * time.Second
	if m.T == "paddler_action" && m.Action == "new_session" {
		timeout = paddlerLaunchTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ctx = lineage.With(ctx, lineage.Source{Kind: lineage.User})
	var err error
	switch m.T {
	case "list_paddlers":
		var roster paddler.Roster
		roster, err = svc.List(ctx)
		if err == nil {
			out := newPaddlersMessage(roster)
			out.CorrID = m.CorrID
			c.send(out)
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
			c.send(paddlerFilesMessage{reply: replyTo(m), Files: files})
			return
		}
	case "paddler_update":
		err = svc.Update(ctx, m.Slug, m.PaddlerMd, m.MemoryMd)
	case "paddler_settings":
		if m.Settings == nil {
			err = errors.New("settings are required")
		} else if err = svc.UpdateSettings(ctx, m.Slug, *m.Settings); err == nil && m.Settings.Launch != nil {
			// The settings may have become a new launch profile.
			c.server.broadcastProfiles("paddler_settings")
		}
	case "paddler_history":
		var history []paddler.Commit
		history, err = svc.History(ctx, m.Slug)
		if err == nil {
			c.send(paddlerHistoryMessage{reply: replyTo(m), Slug: m.Slug, Commits: history})
			return
		}
	case "paddler_details":
		var details paddler.Details
		details, err = svc.Details(ctx, m.Slug)
		if err == nil {
			c.send(paddlerDetailsMessage{reply: replyTo(m), Details: details})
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
	c.send(ackMessage{reply: replyTo(m), OK: ptr(true)})
}

// launch starts the session a spawn_agent asks for: an ordinary one, or one of
// the paddler its spec names. Only the slug is taken from the client; the
// paddler service supplies the charter and memory.
func (h *Handler) launch(ctx context.Context, spec agentadapter.Spec) (*session.Session, error) {
	ctx = lineage.With(ctx, lineage.Source{Kind: lineage.User})
	if spec.Paddler == nil {
		return h.opts.Registry.Spawn(ctx, spec)
	}
	if h.opts.Paddlers == nil {
		return nil, errors.New("paddlers are unavailable")
	}
	slug := spec.Paddler.Slug
	spec.Paddler = nil
	ctx, cancel := context.WithTimeout(ctx, paddlerLaunchTimeout)
	defer cancel()
	return h.opts.Paddlers.Launch(ctx, slug, spec)
}

func (c *connection) sendPaddlerError(m clientMessage, err error) {
	slog.Warn("paddler browser command failed", "connection_id", c.id, "type", m.T, "paddler", m.Slug, "session_id", m.SessionID, "action", m.Action)
	c.send(ackMessage{reply: replyTo(m), OK: ptr(false), Error: err.Error()})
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
	h.broadcast(newPaddlersMessage(roster), nil)
}

// BroadcastPaddlerSessionClosed handles sessions closed outside a browser
// close command, when their paddler rotates or is archived.
func (h *Handler) BroadcastPaddlerSessionClosed(sessionID string) {
	h.broadcastClosed(sessionID)
	h.broadcastAgents()
}
