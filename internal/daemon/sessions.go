package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/autotitle"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/controlmcp"
	"github.com/aiguy110/tandem/internal/languagemodel"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/voice"
	"github.com/aiguy110/tandem/internal/wire"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// openSessions opens the session registry. Saved sessions return in restoreSessions.
func (d *server) openSessions(ctx context.Context) error {
	var err error
	factory := registry.DefaultFactory{Sandboxes: d.sandboxes, Assets: d.assetStore, Config: d.cfg, OutsideGrants: acpadapter.NewOutsideGrantRegistry(), PaddlerFileGrants: d.db, MCPServers: func(id, cwd string) ([]browser.MCPServer, error) {
		return configuredMCPServers(d.wiring, d.mcpAuth, d.cfg.Home, id, cwd)
	}, SessionEnv: func(id string) map[string]string {
		return map[string]string{"TANDEM_INFERENCE_URL": d.inferenceURL, "TANDEM_INFERENCE_KEY": d.inferenceKeys.SessionKey(id)}
	}}
	audioCache := newMessageAudioCache(ctx, d.db, d.voiceRenderer)
	d.agents, err = registry.New(registry.Options{Store: d.db, Config: d.cfg, Assets: d.assetStore, Factory: factory, Browser: d.broker, Sandboxes: d.sandboxes,
		OnSession: audioCache.watch,
		OnAudioPreference: func(s *session.Session, enabled bool) {
			if enabled {
				audioCache.prepare(s)
			}
		},
		OnAudioFocus: audioCache.setFocus,
		// Subagent sessions appear and change state without any browser
		// subscribed to them, so refresh every client's agent list.
		OnSubagentsChanged: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		},
	})
	if err != nil {
		return err
	}
	d.routes.exact(controlmcp.QuotaPath, d.agents.QuotaHandler(d.token, func(ctx context.Context, slug string, refresh bool) (registry.AgentQuota, error) {
		repo, profile, err := d.paddlerService.QuotaLaunch(ctx, slug)
		if err != nil {
			return registry.AgentQuota{}, err
		}
		return d.agents.PaddlerQuota(ctx, repo, profile, refresh)
	}).ServeHTTP)
	d.clientOptions.Registry = d.agents
	d.clientOptions.SaveUpload, d.clientOptions.HasUploadDirectory = d.agents.Save, d.agents.HasConfiguredDirectory
	d.clientOptions.AudioReadySeqs, d.clientOptions.AudioReady = audioCache.readySeqs, audioCache.readyClips
	d.clientOptions.RenderMessageAudio = audioCache.render
	d.httpOptions.MessageText = func(sessionID string, seq int64) (string, error) {
		return transcriptMessageText(d.db, sessionID, seq)
	}
	// A federated agent's transcript lives on the host that owns it, so
	// its clip is rendered there and carried back over the tunnel.
	d.httpOptions.RenderMessageAudio = func(renderCtx context.Context, sessionID string, seq int64) (voice.Audio, error) {
		if hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID); ok {
			return remoteMessageAudio(renderCtx, d.federationService, hostID, localID, seq)
		}
		return audioCache.render(renderCtx, sessionID, seq)
	}
	d.httpOptions.AgentExists = func(id string) bool {
		if hostID, _, ok := wsserver.SplitRemoteSessionID(id); ok {
			// Only the owning host can confirm the agent; accept any ID
			// naming a host we know and let the remote call 404 instead.
			for _, host := range d.federationService.Hosts() {
				if host.ID == hostID {
					return true
				}
			}
			return false
		}
		agent, lookupErr := d.db.Session(id)
		return lookupErr == nil && agent != nil
	}
	return nil
}

// startTitles turns on automatic session titles, if they are enabled.
func (d *server) startTitles(ctx context.Context) error {
	if titler := autoTitler(d.cfg, d.stdout, d.modelCalls); titler != nil {
		if closer, ok := titler.Backend.(interface{ Close() }); ok {
			d.onStop(func() { closer.Close() })
		}
		d.agents.SetTitler(titler, d.cfg.AutoTitle.RefreshAfterPrompts, func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		})
		slog.Info("auto title enabled", "backend", d.cfg.AutoTitle.Backend, "refresh_after_prompts", d.cfg.AutoTitle.RefreshAfterPrompts)
	}
	return nil
}

// disposeSessionsOnStop ends the sessions when the daemon stops.
func (d *server) disposeSessionsOnStop(ctx context.Context) error {
	d.onStop(func() {
		disposeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.agents.DisposeAll(disposeCtx)
	})
	return nil
}

// openDeferredShutdown accepts requests to stop once no agent is mid-turn.
func (d *server) openDeferredShutdown(ctx context.Context) error {
	d.deferred = newDeferredShutdown(ctx, d.token, d.agents)
	d.routes.exact("/internal/shutdown-after-turns", d.deferred.ServeHTTP)
	return nil
}

// watchSessions feeds messages and session events to orchestration.
func (d *server) watchSessions(ctx context.Context) error {
	d.messagingService.SetMessageObserver(func(env messaging.Envelope, fromLocal bool) {
		fromSession := ""
		if fromLocal && !strings.HasPrefix(env.From.Agent, "paddler:") {
			fromSession = env.From.Agent
		}
		d.orchService.PublishMessage(orchestration.Message{ID: env.ID, To: d.messagingService.Ref(env.To), From: d.messagingService.Ref(env.From),
			ToAgent: env.To.Agent, FromSession: fromSession, Kind: env.Kind, ThreadID: env.ThreadID, Body: env.Body})
	})
	// Every session, restored ones included, feeds the bus.
	d.agents.OnSessionStarted(d.orchService.Watch)
	d.agents.OnSessionStarted(func(s *session.Session) { watchRequests(d.db, d.messagingService, s) })
	return nil
}

// restoreSessions restores the saved sessions in the background, so the UI is served
// immediately; a restoring agent is listed from its durable row and lookups
// wait for it.
func (d *server) restoreSessions(ctx context.Context) error {
	var err error
	d.restored, err = d.agents.StartRestore(ctx, func(string) { d.paddlersChanged.notify() })
	if err != nil {
		return fmt.Errorf("restore agents: %w", err)
	}
	return nil
}

// resumeRestored picks up, once the sessions are restored, what needs them.
func (d *server) resumeRestored(ctx context.Context) error {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-d.restored:
		}
		// Saved attention cards come back for the sessions that did.
		d.attentionService.Restore()
		d.telegramManager.AttentionChanged()
		// Peers' messages need the restored sessions.
		d.invitesRestored()
		d.messagingService.RestoreUserCards()
		if d.attentionSources.judge != nil {
			go newTriageBacklog(d.attentionSources, d.agents.ReadSeq).run(ctx)
		}
		for _, summary := range d.agents.List() {
			reconcileOrphanedSecrets(summary.ID, d.db.EventsOfKinds, func(sessionID, requestID string) {
				pushAgentEvent(d.agents, sessionID, secretResolvedEvent{RequestID: requestID})
			})
			reconcileOrphanedRequests(summary.ID, "browser_instance_request", "browser_instance_resolved", d.db.EventsOfKinds, func(sessionID, requestID string) {
				if d.browserInstances.Pending(requestID) {
					return
				}
				pushAgentEvent(d.agents, sessionID, browserInstanceResolvedEvent{RequestID: requestID})
			})
		}
	}()
	return nil
}

// startIdleReaper starts stopping the processes of idle agents.
func (d *server) startIdleReaper(ctx context.Context) error {
	d.agents.StartIdleReaper(ctx, d.cfg.AgentIdleTimeout)
	return nil
}

// autoTitler builds the configured session-title backend, or nil when auto
// titles are off or misconfigured (a bad backend must not stop the daemon).
func autoTitler(cfg config.Config, log io.Writer, calls *modelcall.Recorder) *autotitle.Service {
	if !cfg.AutoTitle.Enabled {
		return nil
	}
	switch cfg.AutoTitle.Backend {
	case config.AutoTitleLocal:
		local := autotitle.NewLocal(cfg, log)
		local.Calls = calls
		return &autotitle.Service{Backend: local}
	case config.AutoTitleLanguageModel:
		model, err := languagemodel.New(cfg.LanguageModel)
		if err != nil {
			slog.Warn("auto title disabled: language model unavailable", "error", err)
			return nil
		}
		model.Calls = calls
		return &autotitle.Service{Backend: model}
	default:
		slog.Warn("auto title disabled: unknown backend", "backend", cfg.AutoTitle.Backend)
		return nil
	}
}

func pushAgentEvent(agents *registry.Registry, id string, payload wire.Event) {
	if agents == nil {
		return
	}
	if s := agents.Get(id); s != nil {
		s.Record(payload)
	}
}
