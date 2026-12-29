package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/orchestration"
)

// Orchestration serves the triggers, timers and intents browser commands
// (docs/ws-protocol.md, "Orchestration").
type Orchestration interface {
	Snapshot(context.Context) (orchestration.Snapshot, error)
	ResolveTrigger(ctx context.Context, id string, approve bool, spec *orchestration.TriggerSpec) error
	TriggerAction(ctx context.Context, id, action string) error
	CancelTimer(ctx context.Context, id string) error
	CancelIntent(ctx context.Context, id string) error
	CollectionsOf(slug, collection, cursor string) (map[string]any, error)
	PublishScriptReport(context.Context, orchestration.ScriptReport) error
}

// handleRemoteScriptReport queues a script run from another host in one of
// this host's paddlers' inboxes: the run's wake target was
// paddler:<this host>/<slug>. The repository is labelled with the origin
// host, since its path means nothing here.
func (c *connection) handleRemoteScriptReport(m clientMessage) {
	svc := c.server.opts.Orchestration
	r := m.ScriptReport
	switch {
	case svc == nil:
		c.commandError(m, errors.New("orchestration is unavailable"))
		return
	case r == nil || m.Slug == "":
		c.commandError(m, errors.New("scriptReport and slug are required"))
		return
	}
	report := *r
	report.Wake = "paddler:" + m.Slug
	origin := m.FederationOrigin
	report.Host = origin
	if origin == "" {
		origin = "local"
	}
	report.Repo = origin + ":" + report.Repo
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	log := slog.With("connection_id", c.id, "origin", origin, "paddler", m.Slug, "run_id", report.RunID, "script", report.Script, "thread", report.Thread)
	if err := svc.PublishScriptReport(ctx, report); err != nil {
		log.Warn("remote script report not queued", "error", err)
		c.commandError(m, err)
		return
	}
	log.Info("remote script report queued for paddler")
	c.commandAck(m, "")
}

func (c *connection) handleOrchestration(m clientMessage) {
	svc := c.server.opts.Orchestration
	if svc == nil {
		c.commandError(m, errors.New("orchestration is unavailable"))
		return
	}
	if m.T == "list_collections" && m.FederationOrigin != "" {
		c.commandError(m, errors.New("collections are only available on their own host"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	switch m.T {
	case "list_orchestration":
		var snapshot orchestration.Snapshot
		if snapshot, err = svc.Snapshot(ctx); err == nil {
			c.send(withCorr(orchestrationEnvelope(snapshot), m.CorrID))
			return
		}
	case "trigger_resolve":
		if m.Approve == nil {
			err = errors.New("approve is required")
			break
		}
		var spec *orchestration.TriggerSpec
		if len(m.TriggerSpec) > 0 && string(m.TriggerSpec) != "null" {
			spec = &orchestration.TriggerSpec{}
			if json.Unmarshal(m.TriggerSpec, spec) != nil {
				err = errors.New("spec must be a trigger spec {name, match, action, debounceSec?, maxPerHour?}")
				break
			}
		}
		err = svc.ResolveTrigger(ctx, m.ID, *m.Approve, spec)
	case "trigger_action":
		err = svc.TriggerAction(ctx, m.ID, m.Action)
	case "timer_cancel":
		err = svc.CancelTimer(ctx, m.ID)
	case "intent_cancel":
		err = svc.CancelIntent(ctx, m.ID)
	case "list_collections":
		var out map[string]any
		if out, err = svc.CollectionsOf(m.Slug, m.Collection, m.Cursor); err == nil {
			out["t"] = "collections"
			c.send(withCorr(out, m.CorrID))
			return
		}
	}
	if err != nil {
		slog.Warn("orchestration browser command failed", "connection_id", c.id, "type", m.T, "id", m.ID, "action", m.Action, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	slog.Info("orchestration browser command applied", "connection_id", c.id, "type", m.T, "id", m.ID, "action", m.Action, "origin", m.FederationOrigin)
	c.commandAck(m, "")
}

func orchestrationEnvelope(s orchestration.Snapshot) map[string]any {
	return map[string]any{"t": "orchestration", "triggers": s.Triggers, "timers": s.Timers, "intents": s.Intents, "schedules": s.Schedules}
}

// BroadcastOrchestration sends the current triggers, timers and intents to
// every browser after a change.
func (h *Handler) BroadcastOrchestration() {
	if h.opts.Orchestration == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	snapshot, err := h.opts.Orchestration.Snapshot(ctx)
	if err != nil {
		slog.Warn("orchestration broadcast failed", "error", err)
		return
	}
	h.broadcast(orchestrationEnvelope(snapshot), nil)
}
