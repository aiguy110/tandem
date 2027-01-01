package wsserver

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

var hostCommands = commands{
	"list_hosts": {run: (*connection).listHosts, local: true},
	// A display name belongs to this daemon's view, so it is never relayed
	// to the named host even though the message carries its hostId.
	"rename_host":                 {run: (*connection).renameHost, local: true},
	"list_host_metrics":           {run: (*connection).listHostMetrics, parallelForward: true},
	"list_agent_distributions":    {run: (*connection).listAgentDistributions},
	"install_agent_distribution":  {run: (*connection).installAgentDistribution},
	"set_acp_fork_rebase_profile": {run: (*connection).setACPForkRebaseProfile},
}

type hostFields struct {
	MaxPoints int    `json:"maxPoints,omitempty"`
	Version   string `json:"version"`
}

//wire:command install_agent_distribution
type installAgentDistributionCommand struct {
	Agent   string `json:"agent"`
	Version string `json:"version"`
	hostCommand
}

// Agent profile (ID or name; "" clears it) spawned to rebase a tracked ACP fork.
//
//wire:command set_acp_fork_rebase_profile
type setACPForkRebaseProfileCommand struct {
	Profile string `json:"profile"`
	hostCommand
}

// Sets this daemon's display name for a host; "" restores the reported name.
//
//wire:command rename_host
type renameHostCommand struct {
	HostID string `json:"hostId"`
	Name   string `json:"name"`
	anyCommand
}

//wire:command list_host_metrics
type listHostMetricsCommand struct {
	SinceSeq  int64 `json:"sinceSeq,omitempty"`
	Limit     int   `json:"limit,omitempty"`
	MaxPoints int   `json:"maxPoints,omitempty"`
	hostCommand
}

type federationLocalHost interface {
	LocalHost() federation.Host
}

type federationHostNames interface {
	HostNames() map[string]string
	SetHostName(hostID, name string) error
}

type HostMetrics interface {
	History(int64, int) ([]store.HostMetric, error)
}

func (h *Handler) federationHosts() []federation.Host {
	if h.opts.Federation == nil {
		return []federation.Host{}
	}
	hosts := h.opts.Federation.Hosts()
	if local, ok := h.opts.Federation.(federationLocalHost); ok {
		hosts = append([]federation.Host{local.LocalHost()}, hosts...)
	}
	if named, ok := h.opts.Federation.(federationHostNames); ok {
		names := named.HostNames()
		for i := range hosts {
			if name := names[hosts[i].ID]; name != "" {
				hosts[i].Name = name
			}
		}
	}
	return withoutDirectoryOnlyHosts(hosts)
}

// withoutDirectoryOnlyHosts drops hosts that only share their agent directory
// with this one, and paired hosts that give this one no access: agents here can
// message agents there, but a browser can show nothing of them. One that other
// listed hosts hang below is kept.
func withoutDirectoryOnlyHosts(hosts []federation.Host) []federation.Host {
	parents := map[string]bool{}
	for _, host := range hosts {
		if !host.Local {
			parents[host.ParentID] = true
		}
	}
	dropped := map[string]bool{}
	hosts = slices.DeleteFunc(hosts, func(host federation.Host) bool {
		drop := (host.Access == federation.LevelDirectory.String() || host.Link != "" && host.Access == federation.LevelNone.String()) && !parents[host.ID]
		dropped[host.ID] = drop
		return drop
	})
	for i := range hosts {
		if dropped[hosts[i].ParentID] {
			hosts[i].ParentID = ""
		}
	}
	return hosts
}

// broadcastHosts sends every browser this daemon's current host list.
func (h *Handler) broadcastHosts() {
	h.broadcastVisible(func(see func(string) bool) wire.Message {
		return hostsMessage{Hosts: h.visibleHosts(see)}
	})
}

// downsampleHostMetrics keeps at most maxPoints evenly strided samples,
// always including the newest. maxPoints <= 0 returns metrics unchanged.
func downsampleHostMetrics(metrics []store.HostMetric, maxPoints int) []store.HostMetric {
	if maxPoints <= 0 || len(metrics) <= maxPoints {
		return metrics
	}
	last := len(metrics) - 1
	if maxPoints == 1 {
		return metrics[last:]
	}
	out := make([]store.HostMetric, 0, maxPoints)
	for i := 0; i < maxPoints; i++ {
		out = append(out, metrics[i*last/(maxPoints-1)])
	}
	return out
}

func (c *connection) listHostMetrics(m clientMessage) {
	if c.server.opts.HostMetrics == nil {
		c.commandError(m, errors.New("host metrics are unavailable"))
		return
	}
	metrics, err := c.server.opts.HostMetrics.History(m.SinceSeq, m.Limit)
	if err != nil {
		c.commandError(m, err)
		return
	}
	total := len(metrics)
	metrics = downsampleHostMetrics(metrics, m.MaxPoints)
	slog.Debug("served local host metrics history", "samples", len(metrics), "stored_samples", total, "max_points", m.MaxPoints, "since", m.SinceSeq)
	c.send(hostMetricsMessage{reply: replyTo(m), Metrics: metrics})
}

func (c *connection) listAgentDistributions(m clientMessage) {
	if c.server.opts.AgentDistributions == nil {
		c.send(agentDistributionsMessage{reply: replyTo(m), Error: "managed ACP adapters are unavailable"})
		return
	}
	items, err := c.server.opts.AgentDistributions(context.Background())
	if err != nil {
		c.send(agentDistributionsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	out := agentDistributionsMessage{reply: replyTo(m), Adapters: items}
	if c.server.opts.ACPForkRebaseProfile != nil {
		out.RebaseProfile = ptr(c.server.opts.ACPForkRebaseProfile())
	}
	c.send(out)
}

func (c *connection) installAgentDistribution(m clientMessage) {
	if c.server.opts.InstallAgentDistribution == nil {
		c.commandError(m, errors.New("managed ACP adapters are unavailable"))
		return
	}
	if m.Agent == "" || m.Version == "" {
		c.commandError(m, errors.New("agent and version are required"))
		return
	}
	if err := c.server.opts.InstallAgentDistribution(context.Background(), m.Agent, m.Version); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, "")
}

func (c *connection) setACPForkRebaseProfile(m clientMessage) {
	if c.server.opts.SetACPForkRebaseProfile == nil {
		c.commandError(m, errors.New("the ACP fork rebase profile cannot be changed on this host"))
		return
	}
	if _, err := c.server.opts.SetACPForkRebaseProfile(m.Profile); err != nil {
		slog.Warn("set ACP fork rebase profile failed", "profile", m.Profile, "error", err)
		c.commandError(m, err)
		return
	}
	c.commandAck(m, "")
}

func (c *connection) listHosts(m clientMessage) {
	if c.server.opts.Federation == nil {
		c.send(hostsMessage{reply: replyTo(m), Hosts: []federation.Host{}})
		return
	}
	c.send(hostsMessage{reply: replyTo(m), Hosts: c.server.hostsFor(c.scope)})
}

func (c *connection) renameHost(m clientMessage) {
	named, ok := c.server.opts.Federation.(federationHostNames)
	if !ok {
		c.commandError(m, errors.New("host renaming is unavailable"))
		return
	}
	if err := named.SetHostName(m.HostID, m.Name); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.syncRemoteAttention("")
	c.server.broadcastHosts()
	c.commandAck(m, m.HostID)
}
