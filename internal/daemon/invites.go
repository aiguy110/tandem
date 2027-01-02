package daemon

import (
	"context"
	"fmt"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/rendezvous"
)

// openInvites sets up invites and the Iroh transport that only they start.
func (d *server) openInvites(ctx context.Context) error {
	irohKey, err := d.db.IrohSecretKey()
	if err != nil {
		return fmt.Errorf("load the Iroh identity: %w", err)
	}
	// Nothing calls OnAddress before invites exist: only they start the endpoint.
	d.invitesChanged = func() {
		if h := d.wsHandler.Load(); h != nil {
			h.BroadcastInvitesChanged()
		}
	}
	inference := d.openPeerInference()
	irohTransport := iroh.New(iroh.Config{
		SecretKey: irohKey, ALPNs: []string{invites.ALPN, invites.HostALPN, peerinference.ALPN}, PublicRelays: d.cfg.Relays.Public, Relays: d.cfg.Relays.Custom,
		OnAddress: func(a iroh.Address) { d.inviteService.AddressChanged(a) },
		OnPath:    func(peer string) { d.inviteService.PathChanged(peer) },
	})
	d.inviteService = invites.New(invites.Options{
		Store: d.db, Messaging: d.messagingService, Federation: d.federationService, Notifications: d.notificationCenter, HostName: d.federationName,
		Transport:     irohTransport,
		HostInference: inference.serveHome,
		OnHostChange:  inference.linksChanged,
		MinionOnly:    d.runOpts.minion,
		Rendezvous:    &rendezvous.Network{DHT: irohTransport, Relays: rendezvous.Relays},
		SaveRelays:    func(r config.RelayConfig) (config.RelayConfig, error) { return config.SaveRelays(d.cfg.Home, r) },
		OnChange: func() {
			d.invitesChanged()
			if s := d.heldRef.Load(); s != nil {
				s.Wake()
			}
		},
	})
	d.messagingService.SetPeers(d.inviteService)
	d.federationService.SetPeerTransport(d.inviteService)
	inviteAction := func(_ context.Context, id, action string) (string, error) {
		return "", d.inviteService.HandleAction(id, action)
	}
	d.onNotificationAction(idPrefix(invites.MovePrefix), inviteAction)
	d.onNotificationAction(idPrefix(invites.PairPrefix), inviteAction)
	if !d.runOpts.minion {
		d.onNotificationAction(idPrefix(invites.MinionPrefix), func(_ context.Context, id, action string) (string, error) {
			return "", d.inviteService.HandleMinionAction(id, action)
		})
		d.openMinionAdmin(inference)
	}
	d.clientOptions.Invites = d.inviteService
	return nil
}

// openHeldMessages sets up the messages that wait for a link to their recipient.
func (d *server) openHeldMessages(ctx context.Context) error {
	d.heldMessages = held.New(held.Options{
		Store: d.db, Invites: d.inviteService, QuickSend: d.orchService, OnChange: d.invitesChanged,
		Prompt: func(ctx context.Context, sessionID, requestID string, blocks []agentadapter.PromptBlock) error {
			// Messages go out once sessions are restored, after the handler is set.
			return d.wsHandler.Load().PromptOnce(ctx, sessionID, requestID, blocks)
		},
	})
	d.heldRef.Store(d.heldMessages)
	d.clientOptions.Held = d.heldMessages
	return nil
}

// startInvites starts invites and held messages once the sessions are restored.
func (d *server) startInvites(ctx context.Context) error {
	inviteCtx, stopInvites := context.WithCancel(ctx)
	var invitesReady context.Context
	invitesReady, d.invitesRestored = context.WithCancel(inviteCtx)
	invitesDone, heldDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(invitesDone)
		<-invitesReady.Done()
		d.inviteService.Run(inviteCtx)
	}()
	go func() {
		defer close(heldDone)
		<-invitesReady.Done()
		d.heldMessages.Run(inviteCtx)
	}()
	d.onStop(func() {
		stopInvites()
		d.invitesRestored()
		<-invitesDone
		<-heldDone
	})
	return nil
}
