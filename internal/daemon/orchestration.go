package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/session"
)

// openOrchestration sets up triggers, timers and intents, and hands them the attention
// events raised so far.
func (d *server) openOrchestration(ctx context.Context) error {
	d.hosts = hostClient{d.messagingService}
	d.orchService = orchestration.New(orchestration.Options{
		EventLogged: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastEventsLogged()
			}
		},
		MatchHost:        d.hosts.MatchHost,
		RemoteHosts:      func() []orchestration.RemoteHost { return readableHosts(d.federationService) },
		ReadRemoteEvents: d.hosts.readEvents,
		Store:            d.db, Sessions: d.agents, Paddlers: d.paddlerService, Notifications: d.notificationCenter, Token: d.token,
		RunScript: func(runCtx context.Context, repo, script string, args, chain []string) error {
			_, runErr := d.automationService.RunTriggered(runCtx, repo, script, args, chain)
			return runErr
		},
		ScriptEventsQueued: d.automationScheduler.EventsQueued,
		OnTriggerProposed:  d.attentionSources.triggerProposal,
		OnProposalDecided:  d.attentionSources.proposalDecided,
		OnTriggerDeleted: func(id string) {
			d.attentionSources.resolve("trigger_proposal:"+id, "superseded")
		},
		RunPaddler:          d.automationService.RunPaddler,
		RunChain:            d.automationService.RunChain,
		Artifacts:           d.artifactService,
		DashboardChanged:    d.dashboardChanged.notify,
		DashboardPinChanged: d.paddlersChanged.notify,
		QuickSendDir:        filepath.Join(d.cfg.Home, "quick-send"),
		ResolvePromptSpawns: func(spawnCtx context.Context, sess *session.Session, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, func(), error) {
			h := d.wsHandler.Load()
			if h == nil {
				return nil, nil, errors.New("the daemon is still starting")
			}
			return h.ResolveQuickSendSpawns(spawnCtx, sess, blocks)
		},
		Files: d.promptFiles,
		InboxWake: func() {
			d.paddlersChanged.notify()
			d.paddlerInbox.Wake()
		},
		OnChange: d.orchestrationChanged.notify,
	})
	d.attentionEventMu.Lock()
	d.orchRef.Store(d.orchService)
	d.onStop(followHosts(d.federationService, &d.orchRef))
	for _, item := range d.bootAttentionEvents {
		d.orchService.PublishAttention(item)
	}
	d.bootAttentionEvents = nil
	d.attentionEventMu.Unlock()
	d.routes.match(orchestration.HandlesPath, d.orchService.ServeHTTP)
	d.onNotificationAction(matchID(orchestration.IsNotification), d.orchService.HandleNotificationAction)
	d.clientOptions.Orchestration, d.clientOptions.Dashboards = d.orchService, d.orchService
	d.clientOptions.QuickSend = quickSend{d.orchService, d.db}
	d.httpOptions.QuickSendUpload = func(reqCtx context.Context, hostID string, body io.Reader) (string, int64, error) {
		if hostID == "" {
			id := orchestration.NewQuickSendUploadID()
			size, err := d.orchService.WriteQuickSendUpload(id, 0, body)
			return id, size, err
		}
		return remoteQuickSendUpload(reqCtx, d.federationService, hostID, body)
	}
	return nil
}

// startOrchestration starts triggers, timers and intents.
func (d *server) startOrchestration(ctx context.Context) error {
	orchCtx, stopOrchestration := context.WithCancel(ctx)
	d.onStop(func() {
		stopOrchestration()
		d.orchService.Wait()
	})
	if err := d.orchService.Start(orchCtx); err != nil {
		return fmt.Errorf("start orchestration: %w", err)
	}
	return nil
}
