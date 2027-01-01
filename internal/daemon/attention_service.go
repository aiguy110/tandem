package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/turnread"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// openAttentionFeed opens the feed of cards that ask for the user's attention, and what raises them.
func (d *server) openAttentionFeed(ctx context.Context) error {
	var err error
	d.attentionFeed, err = attention.NewFeed(d.db, func(item attention.Item) {
		d.attentionEventMu.Lock()
		defer d.attentionEventMu.Unlock()
		if orch := d.orchRef.Load(); orch != nil {
			orch.PublishAttention(item)
		} else {
			d.bootAttentionEvents = append(d.bootAttentionEvents, item)
		}
	})
	if err != nil {
		return fmt.Errorf("open attention feed: %w", err)
	}
	d.attentionSources = &attentionProducers{Feed: d.attentionFeed, db: d.db}
	d.attentionSources.turnJudged = func(sessionID, promptID string, needsUser bool) {
		if orch := d.orchRef.Load(); orch != nil {
			orch.TurnJudged(sessionID, promptID, needsUser)
		}
	}
	d.attentionSources.turnChanged = func(change attention.TurnChange) {
		if orch := d.orchRef.Load(); orch != nil {
			orch.PublishTurnChange(change)
		}
	}
	d.attentionSources.pushTurn = func(item attention.Item, reply string) {
		if m := d.telegramRef.Load(); m != nil {
			pushCtx, cancel := context.WithTimeout(ctx, turnPushTimeout)
			defer cancel()
			m.PushTurn(pushCtx, item, d.attentionSources.proposerName(item.Subject), reply)
		}
	}
	attentionCtx, stopAttention := context.WithCancel(ctx)
	attentionDone := make(chan struct{})
	go func() {
		defer close(attentionDone)
		d.attentionFeed.Run(attentionCtx)
	}()
	d.onStop(func() {
		stopAttention()
		<-attentionDone
	})
	d.clientOptions.Attention = d.attentionFeed
	d.clientOptions.OnSessionRead = d.attentionSources.readTurn
	d.clientOptions.UpdateAttention = func(ctx context.Context, u wsserver.AttentionUpdate) error {
		return d.attentionSources.updateCard(ctx, u, d.notificationAction)
	}
	return nil
}

// openNotifications opens the notification center.
func (d *server) openNotifications(ctx context.Context) error {
	d.notificationCenter = notifications.NewObserved(d.attentionSources.centerChanged)
	d.clientOptions.Notifications = d.notificationCenter
	return nil
}

// restoreAttention matches the saved attention cards to what is still open.
func (d *server) restoreAttention(ctx context.Context) error {
	if err := d.attentionSources.restore(d.notificationCenter); err != nil {
		return fmt.Errorf("reconcile restored attention items: %w", err)
	}
	return nil
}

// openAttention sets up agents' requests for the user's attention.
func (d *server) openAttention(ctx context.Context) error {
	var err error
	d.attentionService, err = attention.New(attention.Options{Token: d.token, Center: d.notificationCenter, Store: d.db, Feed: d.attentionFeed,
		OnCleared:     d.attentionSources.requestCleared,
		SessionExists: func(id string) bool { return d.agents.Get(id) != nil }})
	if err != nil {
		return err
	}
	d.attentionSources.requests = d.attentionService
	d.agents.OnSessionStarted(func(s *session.Session) {
		s.AddPromptNoteSource(func(s *session.Session) string { return d.attentionService.OpenNote(s.ID) })
		d.attentionSources.watchSession(s, d.agents.ReadSeq)
	})
	d.agents.OnSessionClosed(d.attentionSources.sessionClosed)
	d.agents.OnSessionClosed(d.attentionService.SessionClosed)
	d.routes.exact(attention.Path, d.attentionService.ServeHTTP)
	d.onNotificationAction(matchID(attention.IsNotification), d.attentionService.HandleAction)
	return nil
}

// openTurns sets up what scripts and paddlers read and change about cards and turns,
// on this host and on others.
func (d *server) openTurns(ctx context.Context) error {
	d.attentionFeed.EndedPrompt = func(sessionID string, seq int64) (string, error) {
		return turntriage.EndedPrompt(d.db, sessionID, seq)
	}
	attentionList := d.attentionFeed.ListHandler(d.token, func(ctx context.Context, host string, q attention.ListQuery) (json.RawMessage, bool, error) {
		return d.hosts.forward(ctx, host, hostReadAttention, q)
	})
	turnReader := turnread.Handler(d.token, d.db, func(runID string) bool {
		_, active := d.automationService.ActiveRun(runID)
		return active
	}, func(ctx context.Context, req turnread.Request) (json.RawMessage, bool, error) {
		host := req.Host
		req.Host, req.RunID = "", ""
		return d.hosts.forward(ctx, host, hostReadTurn, req)
	})
	paddlerName := func(slug string) string {
		for _, p := range d.paddlerService.ListPaddlers() {
			if p.Slug == slug {
				return cmp.Or(p.Name, slug)
			}
		}
		return slug
	}
	scriptNotifications := scriptNotificationHandler{feed: d.attentionFeed, db: d.db, token: d.token,
		runName: d.automationService.RunName, runChain: d.automationService.RunChain}
	handledTurns := turnHandler{attentionProducers: d.attentionSources, token: d.token, readSeq: d.agents.ReadSeq, paddlerName: paddlerName, hosts: d.hosts,
		caller: func(id string) (attention.HandledBy, bool) {
			if name := d.automationService.RunName(id); name != "" {
				return attention.HandledBy{Kind: "script", ID: id, Name: name}, true
			}
			slug, ok := d.paddlerService.PaddlerOfSession(id)
			return attention.HandledBy{Kind: "paddler", ID: slug, Name: paddlerName(slug)}, ok
		}}
	turnCards := turnCardHandler{attentionProducers: d.attentionSources, token: d.token, readSeq: d.agents.ReadSeq,
		runName: d.automationService.RunName, runChain: d.automationService.RunChain}
	d.routes.exact(attention.ListPath, attentionList.ServeHTTP)
	d.routes.exact(turnread.Path, turnReader.ServeHTTP)
	d.routes.exact(attention.ScriptNotificationPath, scriptNotifications.ServeHTTP)
	d.routes.exact(attention.HandledPath, handledTurns.ServeHTTP)
	d.routes.exact(attention.TurnCardPath, turnCards.ServeHTTP)
	hostRequests := hostServer{events: d.orchService.ReadEvents, turns: d.db, cards: d.attentionFeed, marks: handledTurns, selfID: d.messagingService.SelfID}
	d.clientOptions.HostRequest = hostRequests.serve
	return nil
}
