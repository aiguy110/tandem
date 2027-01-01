package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/telegram"
)

// openMessaging sets up messages between agents. It reads the registry and federation, and
// the registry reports back to it (summaries, session close).
func (d *server) openMessaging(ctx context.Context) error {
	var err error
	d.promptFiles = promptfiles.New(promptfiles.Options{PutAsset: d.assetStore.Put, SaveUpload: d.agents.Save, HasUploadDirectory: d.agents.HasConfiguredDirectory})
	d.messagingService, err = messaging.New(messaging.Options{
		FilesDir: filepath.Join(d.cfg.Home, "message-files"), Files: d.promptFiles,
		Store: d.db, Sessions: d.agents, Federation: d.federationService, LocalName: d.federationName, Token: d.token, Notifications: d.notificationCenter,
		ScriptRun: d.automationService.ActiveRun, AcceptPeople: d.cfg.FederationAcceptPeople,
		PushChannel: telegram.PushChannel(d.db),
		PushFile: func(ctx context.Context, p messaging.FilePush) (string, error) {
			m := d.telegramRef.Load()
			if m == nil {
				return "", &messaging.Rejection{Code: messaging.ErrRecipientUnavailable, Message: "Telegram is still starting; try again in a moment"}
			}
			return m.SendFile(ctx, p)
		},
		ScriptSending: func(runID, messageID string) func() {
			chain, orch := d.automationService.RunChain(runID), d.orchRef.Load()
			if len(chain) == 0 || orch == nil {
				return func() {}
			}
			return orch.ChainMessage(messageID, chain)
		},
		OnSummaryChange: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastAgents()
			}
		},
		OnLinksChanged: func(sessionID string) {
			if strings.HasPrefix(sessionID, "paddler:") {
				d.paddlersChanged.notify()
			}
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastAgentLinks(sessionID)
			}
		},
		OnStateChanged: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastMessagingState()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("configure agent messaging: %w", err)
	}
	d.routes.prefix(messaging.Path, d.messagingService.ServeHTTP)
	d.routes.prefix(messaging.ChannelPath, d.messagingService.ServeChannel)
	d.routes.exact(messaging.ChannelAdminPath, d.messagingService.ServeChannelAdmin)
	d.routes.exact(messaging.PeopleAdminPath, d.messagingService.ServePeopleAdmin)
	d.onNotificationAction(matchID(messaging.IsLinkRequestNotification), d.messagingService.HandleLinkCardAction)
	d.onNotificationAction(matchID(messaging.IsUserMessageNotification), d.messagingService.HandleUserCardAction)
	d.clientOptions.Messaging = d.messagingService
	return nil
}

// connectMessaging gives sessions and script wakes access to messaging, once it has its
// peers.
func (d *server) connectMessaging(ctx context.Context) error {
	d.agents.SetMessaging(d.messagingService)
	d.msgRef.Store(d.messagingService)
	return nil
}

// startMessaging starts delivery. Link approvals pending at the last shutdown are raised
// again against the restored sessions; timeouts and the outbox resume from the
// store.
func (d *server) startMessaging(ctx context.Context) error {
	d.messagingService.Start(ctx)
	d.onStop(func() { d.messagingService.Close() })
	return nil
}
