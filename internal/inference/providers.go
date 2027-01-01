package inference

import (
	"cmp"
	"context"
	"net/url"
)

// The kinds of Provider.
const (
	ProviderEndpoint = "endpoint" // an endpoint configured on this host
	ProviderHost     = "host"     // a federated host that shares the model
	ProviderBuiltin  = "builtin"  // this host's builtin model
)

// Provider is one place that can serve a model, described without secrets.
//
//ts:name InferenceProvider
type Provider struct {
	Kind string `json:"kind" ts:"'endpoint' | 'host' | 'builtin'"`
	// Name is an endpoint's origin, a host's name, or the builtin provider.
	Name   string `json:"name"`
	HostID string `json:"hostId,omitempty"`
	// Model is the name the provider itself is asked for.
	Model string `json:"model"`
	// Down marks an endpoint that failed recently and is skipped for now.
	Down bool `json:"down,omitempty"`
}

// Providers lists where a request for a model goes, in the order tried.
func (r *Router) Providers(ctx context.Context, kind, model string) []Provider {
	out := []Provider{}
	for _, e := range r.configured(kind, model) {
		out = append(out, Provider{Kind: ProviderEndpoint, Name: Origin(e.endpoint), Model: cmp.Or(e.endpointModel, model), Down: !e.up()})
	}
	for _, h := range r.hostsServing(ctx, kind, model) {
		out = append(out, Provider{Kind: ProviderHost, Name: cmp.Or(h.Name, h.ID), HostID: h.ID, Model: model})
	}
	if e := r.builtin[model]; e != nil && kind == KindEmbedding {
		out = append(out, Provider{Kind: ProviderBuiltin, Name: e.tag, Model: model})
	}
	return out
}

// Origin returns an endpoint's scheme and host, leaving out the user info,
// path and query, which may hold credentials.
func Origin(endpoint string) string {
	if endpoint == "" {
		return ""
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "(invalid URL)"
	}
	return u.Scheme + "://" + u.Host
}
