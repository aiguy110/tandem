package daemon

import (
	"context"

	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/httpserver"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// change reports that something changed; reports made before the last one was
// seen count as one.
type change chan struct{}

func newChange() change { return make(change, 1) }

func (c change) notify() {
	select {
	case c <- struct{}{}:
	default:
	}
}

// openClients sets up the browser protocol from what the features before it registered.
func (d *server) openClients(ctx context.Context) error {
	d.sandboxes.SetHandlers(&d.routes, d.inferenceHTTP)
	d.httpOptions.Token, d.httpOptions.Version = d.token, buildinfo.Version
	d.httpOptions.BootstrapURL, d.httpOptions.UIDir = d.bootstrapURL, d.cfg.UIDir
	d.routes.rest = httpserver.New(d.httpOptions)
	d.clientOptions.Token, d.clientOptions.PromptRequests = d.token, d.db
	d.clientOptions.Fallback = &d.routes
	d.clientOptions.NotificationAction = d.notificationAction
	d.clientOptions.OnUserPrompt = func(sessionID string) {
		d.attentionSources.userPrompted(sessionID)
		d.attentionService.UserPrompted(sessionID)
		d.messagingService.UserPrompted(sessionID)
	}
	d.handler = wsserver.New(d.clientOptions)
	d.wsHandler.Store(d.handler)
	d.onStop(d.handler.Close)
	return nil
}

// broadcastChanges tells the browsers, in one goroutine, about changes that arrive in
// bursts.
func (d *server) broadcastChanges(ctx context.Context) error {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-d.paddlersChanged:
				d.handler.BroadcastPaddlers()
				d.handler.BroadcastAgents()
			case <-d.orchestrationChanged:
				d.handler.BroadcastOrchestration()
			case <-d.dashboardChanged:
				d.handler.BroadcastDashboardChanged()
				d.dashboards.Changed()
				d.telegramManager.DashboardChanged()
			}
		}
	}()
	return nil
}

// warmDirs scans project roots now, not when the spawn palette first asks, so it opens
// populated; the result is pushed to browsers that are connected.
func (d *server) warmDirs(ctx context.Context) error {
	d.handler.WarmDirs()
	return nil
}
