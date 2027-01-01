package wsserver

import (
	"context"
	"encoding/json"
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

var dashboardCommands = commands{
	"dashboard_read":  {run: (*connection).handleDashboardRead, parallelForward: true, logReceipt: true},
	"dashboard_write": {run: (*connection).handleDashboardWrite, logReceipt: true},
	// The owning host checks its own pin, so a remote dashboard's prompt goes
	// to its host.
	"dashboard_spawn":  {run: (*connection).handleDashboardSpawn, background: true, parallelForward: true, remoteTimeout: spawnTimeout, logReceipt: true},
	"dashboard_access": {run: (*connection).handleDashboardAccess, logReceipt: true},
}

type dashboardFields struct {
	// dashboard_read uses the collection query DSL.
	Op string `json:"op,omitempty"`
	// dashboard_access: a person's level, or whether a collection is allowed.
	DashboardLevel string          `json:"dashboardLevel,omitempty"`
	Allowed        bool            `json:"allowed,omitempty"`
	Where          json.RawMessage `json:"where,omitempty"`
	OrderBy        string          `json:"orderBy,omitempty"`
	// dashboard_write: the document (put) or fields to set (patch), and the
	// optional optimistic-concurrency revision.
	Data       json.RawMessage `json:"data,omitempty"`
	Merge      json.RawMessage `json:"merge,omitempty"`
	IfRevision *int64          `json:"ifRevision,omitempty"`
}

//wire:command dashboard_access
type dashboardAccessCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'status' | 'set_level' | 'set_collection'"`
	// Person and DashboardLevel are for set_level.
	Person         string `json:"person,omitempty"`
	DashboardLevel string `json:"dashboardLevel,omitempty" ts:"'none' | 'view' | 'edit'"`
	// Paddler, Collection and Allowed are for set_collection.
	Paddler    string `json:"paddler,omitempty"`
	Collection string `json:"collection,omitempty"`
	Allowed    bool   `json:"allowed,omitempty"`
	hostCommand
}

// Dashboards. hostId routes a request to the paddler's host, which checks the
// pin and applies its federation access policy.

// dashboardRevision names the pinned artifact a request comes from.
type dashboardRevision struct {
	ArtifactID string `json:"artifactId"`
	Revision   string `json:"revision"`
}

// A dashboard reads as its pinned paddler (slug). paddler selects a collection
// owner, and does not change the authenticated reader.
//
//wire:command dashboard_read
type dashboardReadCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	Op     string `json:"op" ts:"'view' | 'list' | 'get' | 'query'"`
	// Everything but view needs the revision that asks.
	ArtifactID string          `json:"artifactId,omitempty"`
	Revision   string          `json:"revision,omitempty"`
	Paddler    string          `json:"paddler,omitempty"`
	Collection string          `json:"collection,omitempty"`
	ID         string          `json:"id,omitempty"`
	Where      json.RawMessage `json:"where,omitempty" ts:"Record<string, unknown>"`
	OrderBy    string          `json:"orderBy,omitempty"`
	Limit      int             `json:"limit,omitempty"`
	Cursor     string          `json:"cursor,omitempty"`
}

// A pinned dashboard's change to one of its own paddler's collection
// documents, mirroring collection_put / collection_patch / collection_delete.
//
//wire:command dashboard_write
type dashboardWriteCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	dashboardRevision
	Op         string `json:"op" ts:"'put' | 'patch' | 'delete'"`
	Collection string `json:"collection"`
	// ID is optional for put only.
	ID string `json:"id,omitempty"`
	// Data is for put, Merge for patch.
	Data       json.RawMessage `json:"data,omitempty" ts:"Record<string, unknown>"`
	Merge      json.RawMessage `json:"merge,omitempty" ts:"Record<string, unknown>"`
	IfRevision *int64          `json:"ifRevision,omitempty"`
}

// A user-confirmed request from a pinned dashboard to start a session of its
// paddler. text is the prompt; name optionally names the session.
//
//wire:command dashboard_spawn
type dashboardSpawnCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	dashboardRevision
	Text string `json:"text"`
	Name string `json:"name,omitempty"`
}

// DashboardReader handles local dashboard metadata, collection queries and
// writes, and checks that a dashboard's request comes from the current pin.
type DashboardReader interface {
	ReadDashboard(context.Context, orchestration.DashboardRead) (any, error)
	WriteDashboard(context.Context, orchestration.DashboardWrite) (any, error)
	CheckDashboardPin(ctx context.Context, slug, artifactID, revision string) error
	DashboardAccess(orchestration.DashboardAccessRequest) (orchestration.DashboardAccess, error)
}

func (c *connection) handleDashboardRead(m clientMessage) {
	out := dashboardReadResultMessage{reply: replyTo(m)}
	var err error
	svc := c.server.opts.Dashboards
	switch {
	case svc == nil:
		err = errors.New("dashboards are unavailable")
	default:
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		defer cancel()
		out.Result = new(any)
		*out.Result, err = svc.ReadDashboard(ctx, orchestration.DashboardRead{
			Op: m.Op, Slug: m.Slug, ArtifactID: m.ArtifactID, Revision: m.Revision,
			Paddler: m.Paddler, Collection: m.Collection, ID: m.ID,
			OrderBy: m.OrderBy, Cursor: m.Cursor, Where: m.Where, Limit: m.Limit,
		})
	}
	if err != nil {
		slog.Debug("dashboard read refused", "connection_id", c.id, "paddler", m.Slug, "op", m.Op, "origin", m.FederationOrigin, "error", err)
		out.Error = err.Error()
	}
	c.send(out)
}

// handleDashboardWrite changes a document in the pinned dashboard paddler's
// own collections. The browser sends it without confirmation (checkbox-style
// UX), so the daemon re-checks the pin like a read; it is never replayed.
func (c *connection) handleDashboardWrite(m clientMessage) {
	out := dashboardWriteResultMessage{reply: replyTo(m)}
	var err error
	svc := c.server.opts.Dashboards
	switch {
	case svc == nil:
		err = errors.New("dashboards are unavailable")
	default:
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		defer cancel()
		out.Result = new(any)
		*out.Result, err = svc.WriteDashboard(ctx, orchestration.DashboardWrite{
			Op: m.Op, Slug: m.Slug, ArtifactID: m.ArtifactID, Revision: m.Revision,
			Collection: m.Collection, ID: m.ID, Data: m.Data, Merge: m.Merge, IfRevision: m.IfRevision,
		})
	}
	if err != nil {
		slog.Debug("dashboard write refused", "connection_id", c.id, "paddler", m.Slug, "op", m.Op, "origin", m.FederationOrigin, "error", err)
		out.Error = err.Error()
	}
	c.send(out)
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
	c.send(dashboardAccessMessage{reply: replyTo(m), Access: access})
}

// BroadcastDashboardChanged tells dashboard views to refresh. No collection
// names, document IDs or values are included in the invalidation.
func (h *Handler) BroadcastDashboardChanged() {
	h.broadcast(dashboardChangedMessage{}, nil)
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
		c.send(ackMessage{reply: replyTo(m), State: ptr("dashboard_spawn_uncertain"), Error: "Tandem could not clean up the session. Check the session list before starting another."})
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
		c.send(dashboardSpawnProgressMessage{reply: replyTo(m), Phase: phase, ElapsedMs: elapsed.Milliseconds(), Launch: temperature})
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
	c.send(ackMessage{reply: replyTo(m), SessionID: &sess.ID, Ref: ref})
}
