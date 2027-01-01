package daemon

import (
	"context"
	"fmt"
	"os"

	"github.com/aiguy110/tandem/internal/inbox"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

// openInbox sets up the queue of work for paddlers.
func (d *server) openInbox(ctx context.Context) error {
	d.paddlerInbox = inbox.New(inbox.Options{
		Store: d.db,
		Consume: func(ctx context.Context, item store.PaddlerInboxItem) (bool, error) {
			select {
			case <-ctx.Done():
				return true, ctx.Err()
			case <-d.restored:
			}
			switch {
			case item.Kind == "message_received":
				return d.messagingService.ConsumePaddlerMessage(ctx, item)
			case orchestration.HandlesInboxKind(item.Kind):
				return d.orchService.ConsumeInboxItem(ctx, item)
			}
			return false, fmt.Errorf("unknown paddler inbox item kind %q", item.Kind)
		},
		OnChange: d.paddlersChanged.notify,
		OnClaimed: func(item store.PaddlerInboxItem) {
			if item.Kind != store.QuickSendKind {
				return
			}
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastQuickSendStatus(item.ID, item.Slug, "claimed")
			}
		},
		OnSettled: func(item store.PaddlerInboxItem, outcome string) {
			if item.Kind != store.QuickSendKind {
				return
			}
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastQuickSendStatus(item.ID, item.Slug, outcome)
			}
		},
	})
	d.messagingService.SetInboxWake(func() {
		d.paddlersChanged.notify()
		d.paddlerInbox.Wake()
	})
	return nil
}

// openPaddlers sets up the paddlers.
func (d *server) openPaddlers(ctx context.Context) error {
	userHome, _ := os.UserHomeDir()
	d.paddlerService = paddler.New(paddler.Options{
		Store: d.db, Sessions: d.agents, HomeBaseDir: d.cfg.HomeBaseDir, UserHome: userHome,
		ProjectRoots: d.cfg.ProjectRoots, DirScanDepth: d.cfg.DirScanDepth, Token: d.token,
		HostID: d.messagingService.SelfID, Ref: d.messagingService.Ref, LinkRevoker: d.messagingService.RevokePaddlerLinks,
		EndpointRenamed: d.messagingService.PaddlerRenamed,
		OnChange: func() {
			d.paddlersChanged.notify()
			d.paddlerInbox.Wake()
		},
		OnSessionClosed: func(sessionID string) {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastPaddlerSessionClosed(sessionID)
			}
		},
		ApplyWake:       func(slug string, w orchestration.Wake) error { return d.orchService.ApplyWake(slug, w) },
		ProposalDecided: func(p orchestration.ProposalDecision) { d.orchService.PublishProposalDecision(p) },
		ProposalRaised:  d.attentionSources.paddlerProposal,
	})
	d.messagingService.SetPaddlers(d.paddlerService)
	d.paddlerService.MigrateLegacyHomes(ctx)
	// Inbox lanes follow each paddler.md's session policy; record them
	// before the inbox dispatches anything.
	d.paddlerService.SyncLanes(ctx)
	go d.paddlerService.Run(ctx)
	d.routes.prefix(paddlermcp.Path, d.paddlerService.ServeHTTP)
	d.clientOptions.Paddlers = d.paddlerService
	return nil
}

// startInbox starts handing paddlers their queued work.
func (d *server) startInbox(ctx context.Context) error {
	inboxCtx, stopInbox := context.WithCancel(ctx)
	d.onStop(func() {
		stopInbox()
		d.paddlerInbox.Wait()
	})
	if err := d.paddlerInbox.Start(inboxCtx); err != nil {
		return fmt.Errorf("start paddler inbox: %w", err)
	}
	return nil
}
