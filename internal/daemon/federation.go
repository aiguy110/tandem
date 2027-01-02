package daemon

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
)

// openFederation sets up the links to other hosts. They connect in linkFederation.
func (d *server) openFederation(ctx context.Context) error {
	var err error
	scope := federation.ScopeTree
	if d.runOpts.minion {
		scope = federation.ScopeLocal
	}
	loopback, err := federation.NewLoopbackLocal(d.origin, d.token, scope)
	if err != nil {
		return fmt.Errorf("configure federation loopback: %w", err)
	}
	d.federationName, err = os.Hostname()
	if err != nil || strings.TrimSpace(d.federationName) == "" {
		d.federationName = d.displayHost
	}
	policy, err := federationPolicy(d.cfg.FederationAccess)
	if err != nil {
		return err
	}
	// --parent overrides settings.federation.parent.url.
	d.parentURL = strings.TrimSpace(d.runOpts.ParentURL)
	if d.parentURL == "" {
		d.parentURL = d.cfg.ParentURL
	}
	d.childLinks = make([]federation.ChildLink, 0, len(d.cfg.FederationChildren))
	for _, child := range d.cfg.FederationChildren {
		d.childLinks = append(d.childLinks, federation.ChildLink{URL: child.URL, Name: child.Name, JoinToken: child.JoinToken, ProxyURL: child.Proxy})
	}
	opts := federation.Options{
		Store: d.db, Notifications: d.notificationCenter, ParentURL: d.parentURL, ProxyURL: d.cfg.ParentProxy,
		Children: d.childLinks, JoinToken: d.cfg.FederationJoinToken,
		Name: d.federationName, Endpoint: d.origin, Local: loopback, BuildVersion: buildinfo.Version,
		Policy: policy,
		NewPeerLocal: func() (federation.Local, error) {
			return federation.NewLoopbackLocal(d.origin, d.token, federation.ScopeLocal)
		},
	}
	if !d.runOpts.minion {
		// Each child that controls this host upstream gets its own private
		// browser socket, so its subscriptions and events stay its own.
		opts.NewLocal = func() (federation.Local, error) {
			return federation.NewLoopbackLocal(d.origin, d.token, federation.ScopeTree)
		}
	}
	d.federationService, err = federation.New(opts)
	if err != nil || d.runOpts.minion {
		return err
	}
	d.routes.prefix("/internal/federation/", d.federationService.ServeHTTP)
	d.clientOptions.Federation = d.federationService
	// A federated agent's images and uploads live on the host that owns it;
	// the federated stores reach them over the tunnel.
	d.httpOptions.Assets = federatedAssetStore{local: d.assetStore, federation: d.federationService}
	d.httpOptions.Uploads = federatedUploadStore{local: d.agents, federation: d.federationService}
	return nil
}

// linkFederation connects to the parent, children and peers.
func (d *server) linkFederation(ctx context.Context) error {
	if d.parentURL != "" {
		go func() {
			if federationErr := d.federationService.RunParentLink(ctx); federationErr != nil && ctx.Err() == nil {
				fmt.Fprintf(d.stdout, "tandem: federation link to parent stopped: %v\n", federationErr)
			}
		}()
	}
	if len(d.childLinks) != 0 {
		go d.federationService.RunChildLinks(ctx)
	}
	go d.federationService.RunPeerLinks(ctx)
	return nil
}

// federationPolicy converts config.yml's settings.federation.access rules.
func federationPolicy(rules []config.FederationAccessRule) (federation.Policy, error) {
	policy := make(federation.Policy, 0, len(rules))
	for i, rule := range rules {
		level, err := federation.ParseLevel(rule.Level)
		if err != nil {
			return nil, fmt.Errorf("settings.federation.access rule %d: %w", i+1, err)
		}
		policy = append(policy, federation.AccessRule{From: strings.TrimSpace(rule.From), Level: level})
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("settings.federation.access: %w", err)
	}
	return policy, nil
}
