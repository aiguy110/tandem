package federation

import (
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/store"
)

// A link of the tree can be moved to Iroh: a host link takes its place, and
// neither host uses the old link again (docs/federation.md, "Moving a link to
// Iroh"). internal/invites runs the move and the store switches the links in
// one transaction. This file has what the tree contributes.

// TreeLink is this host's link with its parent or a direct child. Unlike a
// host link it can have the level "directory": reach agents, see nothing.
//
//ts:name TreeLinkInfo
type TreeLink struct {
	HostID string `json:"peerHost"`
	Name   string `json:"peerName"`
	// Side is what the other host is to this one: store.TreeParent or TreeChild.
	Side string `json:"side" ts:"'parent' | 'child'"`
	// Address is where Call finds the host, "" while it cannot be called.
	Address   string `json:"-"`
	Connected bool   `json:"connected"`
	// Access is what this host may do there, Grants what the other may do here.
	Access Level `json:"access" ts:"HostLinkLevel | 'directory'"`
	Grants Level `json:"grants" ts:"HostLinkLevel | 'directory'"`
	// Behind names the hosts this one reaches through the link.
	Behind []string `json:"behind,omitempty"`
	// LastSeen is when a child was last connected, in unix ms.
	LastSeen int64 `json:"lastSeen,omitempty"`
	// Dialed: this daemon's configuration names the child, so it cannot be
	// removed.
	Dialed bool `json:"dialed,omitempty"`
}

// TreeLinks lists the links this host has in the tree. A parent that has not
// said who it is since this daemon started is left out.
func (s *Service) TreeLinks() []TreeLink {
	hosts, names := s.Hosts(), s.HostNames()
	dialed, err := s.dialedChildren()
	if err != nil {
		slog.Error("adopted federation children could not be read", "error", err)
	}
	label := func(h Host) string {
		for _, name := range []string{names[h.ID], h.Name} {
			if name != "" {
				return name
			}
		}
		return h.NodeID
	}
	out := []TreeLink{}
	children := map[string]int{} // index in out
	parent := -1
	for _, h := range hosts {
		access, _ := ParseLevel(h.Access)
		l := TreeLink{HostID: h.NodeID, Name: label(h), Access: access, Connected: h.Status == "connected"}
		switch {
		case h.Link != "" || h.NodeID == "":
			continue
		case h.Upstream && h.nextID == "":
			l.Side, l.Grants, parent = store.TreeParent, s.policy.LevelFor(h.NodeID, true), len(out)
		case !h.Upstream && len(h.Route) == 1 && (l.Connected || h.Status == "accepted" || h.Status == "offline"):
			l.Side, l.Grants = store.TreeChild, s.policy.LevelForChild(h.NodeID)
			l.LastSeen, l.Dialed = h.LastSeen, dialed[h.NodeID]
			children[h.ID] = len(out)
		default:
			continue
		}
		if l.Connected {
			l.Address = h.ID
		}
		out = append(out, l)
	}
	if parent < 0 {
		s.mu.Lock()
		if len(s.ancestors) != 0 {
			id := s.ancestors[0]
			parent = len(out)
			out = append(out, TreeLink{HostID: id, Name: id, Side: store.TreeParent, Grants: s.policy.LevelFor(id, true), Connected: s.upstream != nil})
		}
		s.mu.Unlock()
	}
	for _, h := range hosts {
		switch {
		case h.Link != "":
		case h.Upstream:
			if h.nextID != "" && parent >= 0 {
				out[parent].Behind = append(out[parent].Behind, label(h))
			}
		case len(h.Route) > 1:
			if i, ok := children[h.Route[0]]; ok {
				out[i].Behind = append(out[i].Behind, label(h))
			}
		}
	}
	return out
}

// LinkMoved drops the live side of a tree link that the store just replaced
// with a host link, and applies the host links. When it returns, neither host
// reaches the other over the old link.
func (s *Service) LinkMoved(hostID, side string) {
	slog.Info("federation link moved to Iroh", "host_id", hostID, "side", side)
	if side == store.TreeParent {
		s.leaveParent(hostID)
	} else {
		s.leaveChild(hostID)
	}
	// Only now, so that the host list shows the host once throughout.
	s.PeersChanged()
	if side == store.TreeParent {
		s.publishLocal("", json.RawMessage(peerHostsChanged))
		s.refreshChildViews()
	} else {
		s.publish(hostID, json.RawMessage(peerHostsChanged))
	}
}

func (s *Service) leaveChild(hostID string) {
	moved, err := s.store.MovedTreeLinks()
	if err != nil {
		slog.Error("moved federation links could not be read", "host_id", hostID, "error", err)
	}
	s.mu.Lock()
	for u := range moved[store.TreeChild] {
		if stop := s.stopChild[u]; stop != nil {
			stop()
		}
	}
	s.mu.Unlock()
	if err := s.deleteChild(hostID); err != nil {
		slog.Error("moved federation child not deleted", "host_id", hostID, "error", err)
	}
}

// deleteChild drops a child's record and every piece of live state keyed to
// it. Whatever updates the record of a connected child reads and writes it
// under s.mu, so none of them can bring it back.
func (s *Service) deleteChild(hostID string) error {
	s.removeNotification(hostID)
	s.removeProtocolNotification(hostID)
	s.mu.Lock()
	err := s.store.DeleteFederationChild(hostID)
	t, link := s.tunnels[hostID], s.children[hostID]
	delete(s.tunnels, hostID)
	delete(s.children, hostID)
	delete(s.queues, hostID)
	delete(s.snapshots, hostID)
	delete(s.topologies, hostID)
	delete(s.rules, hostID)
	s.mu.Unlock()
	if t != nil {
		_ = t.conn.Close()
	}
	if link != nil {
		link.close()
	}
	return err
}

// dialedChildren lists the children that this daemon's configuration names.
func (s *Service) dialedChildren() (map[string]bool, error) {
	ids := map[string]bool{}
	for _, child := range s.childLinks {
		adoption, err := s.store.FederationAdoption(child.URL)
		if err != nil {
			return nil, err
		}
		if adoption != nil && adoption.HostID != "" {
			ids[adoption.HostID] = true
		}
	}
	return ids, nil
}

// RemoveChild makes this host forget a direct child: its record, its
// credential and the name it was given here. If the child still dials in, it
// is refused and registers again, which asks for approval. It returns the IDs
// of the hosts that left the fleet, which are the child and those known behind
// it that cannot be reached another way.
func (s *Service) RemoveChild(hostID string) ([]string, error) {
	if !s.isDirectChild(hostID) {
		return nil, errors.New("only a host connected directly below this one can be removed")
	}
	dialed, err := s.dialedChildren()
	if err != nil {
		return nil, err
	}
	if dialed[hostID] {
		return nil, errors.New("this host connects to that one because of settings.federation.children; delete its entry there first")
	}
	before := s.Hosts()
	if err := s.deleteChild(hostID); err != nil {
		return nil, err
	}
	if err := s.store.DeleteFederationAdoptionOf(hostID); err != nil {
		slog.Warn("old adoption of a removed host not deleted", "host_id", hostID, "error", err)
	}
	still := map[string]bool{"": true, s.selfID(): true}
	for _, h := range s.Hosts() {
		still[h.NodeID] = true
	}
	gone := []string{}
	for _, h := range before {
		if len(h.Route) == 0 || h.Route[0] != hostID || h.Link != "" || h.Upstream {
			continue
		}
		if err := s.store.SetFederationHostName(h.ID, ""); err != nil {
			slog.Warn("display name of a removed host not deleted", "host_id", h.ID, "error", err)
		}
		if !still[h.NodeID] {
			still[h.NodeID] = true
			gone = append(gone, h.NodeID)
		}
	}
	slog.Info("federation host removed", "host_id", hostID, "hosts_gone", gone)
	s.publish(hostID, json.RawMessage(`{"t":"federation_hosts_changed"}`))
	return gone, nil
}

func (s *Service) leaveParent(hostID string) {
	id, err := s.store.FederationIdentity()
	if err != nil {
		slog.Error("federation identity lookup failed", "error", err)
	}
	if name := s.HostNames()[routedHostID([]string{upHop})]; name != "" {
		if err := s.SetHostName(hostID, name); err != nil {
			slog.Warn("display name of the former parent could not be kept", "host_id", hostID, "error", err)
		}
	}
	s.mu.Lock()
	s.parentMoved = true
	if id != "" {
		s.identity = id
	}
	t, stop := s.upstream, s.stopParent
	s.upstream, s.upstreamView = nil, nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	if t != nil {
		_ = t.conn.Close()
	}
	if s.notifications != nil {
		s.notifications.Remove(parentProtocolNotificationID)
	}
	s.setAncestors(nil)
}

// dialledParent is the parent URL this daemon dials, "" without one.
func (s *Service) dialledParent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.parentMoved {
		return ""
	}
	return s.parentURL
}

func (s *Service) isDirectChild(hostID string) bool {
	if hostID == "" {
		return false
	}
	child, err := s.store.FederationChild(hostID)
	return err == nil && trusted(child)
}

// linkedDirectly reports whether this daemon has its own link with hostID, or
// is that host.
func (s *Service) linkedDirectly(hostID string) bool {
	return s.isDirectChild(hostID) || s.IsAncestor(hostID) || s.Paired(hostID) || hostID == s.selfID()
}
