package messaging

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// RefPrefix starts every canonical session reference.
const RefPrefix = "@session:"

// PaddlerRefPrefix starts every canonical paddler reference.
const PaddlerRefPrefix = "@paddler:"

// UserRefPrefix starts every canonical user reference.
const UserRefPrefix = "@user:"

// refToken is what a host display name or an agent display name must look like
// to be used verbatim in a reference; anything else falls back to the stable ID.
var refToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// hostNameTable maps a host's stable node ID to the display name THIS host
// shows for it (the browser host list's name, including operator renames).
// The local host maps to its own name. A host without a name maps to "".
type hostNameTable map[string]string

// hostNames builds the table for this host, every host in the federation
// view and the hosts linked by an invite. It reads the federation host list once, so callers formatting many
// references should build it once and use refFor.
func (s *Service) hostNames() hostNameTable {
	t := s.fleetHostNames()
	s.addPeerHostNames(t)
	return t
}

func (s *Service) fleetHostNames() hostNameTable {
	self := s.selfID()
	t := hostNameTable{}
	var names map[string]string
	if n, ok := s.opts.Federation.(federationHostNames); ok {
		names = n.HostNames()
	}
	if self != "" {
		// The browser lists the local host under the route ID "local", named
		// "This host" unless renamed; that default is not a ref token, so the
		// UI and this table both fall back to the node ID. LocalName stays a
		// resolvable alias (see resolveRef).
		t[self] = names["local"]
	}
	if s.opts.Federation == nil {
		return t
	}
	for _, h := range s.opts.Federation.Hosts() {
		if h.Local || h.NodeID == "" || h.NodeID == self {
			continue
		}
		name := firstNonEmpty(names[h.ID], h.Name)
		if _, seen := t[h.NodeID]; seen && h.Status != "connected" {
			continue
		}
		t[h.NodeID] = name
	}
	return t
}

// refFor formats the canonical reference using a prebuilt name table. An
// paddler endpoint is "@paddler:<host>/<slug>" (a slug is always a ref
// token); anything else is "@session:<host>/<agent>".
func refFor(t hostNameTable, a Address) string {
	host := a.Host
	if name := t[a.Host]; refToken.MatchString(name) {
		host = name
	}
	if slug, ok := paddlerSlug(a.Agent); ok {
		return PaddlerRefPrefix + cleanLabel(host) + "/" + cleanLabel(slug)
	}
	if handle, ok := userHandle(a.Agent); ok {
		return UserRefPrefix + cleanLabel(host) + "/" + cleanLabel(handle)
	}
	agent := a.Agent
	if refToken.MatchString(a.Name) {
		agent = a.Name
	}
	return RefPrefix + cleanLabel(host) + "/" + cleanLabel(agent)
}

// Ref is the canonical reference to an agent: "@session:<host>/<agent>", or
// "@paddler:<host>/<slug>" for a paddler endpoint.
//
// <host> is the display name this host uses for the agent's host (the name the
// browser host list shows, including operator renames; the local host's own
// name for itself) when it matches ^[A-Za-z0-9][A-Za-z0-9._-]*$, otherwise the
// host's stable node ID. <agent> is the agent's display name when it matches
// the same pattern, otherwise its session ID. Names are viewer-relative, so a
// reference is only meaningful to the host that formatted it; every agent-facing
// tool and prompt is rendered by the host the agent runs on.
func (s *Service) Ref(a Address) string { return refFor(s.hostNames(), a) }

// refKind is the kind of a canonical reference, named by its prefix.
type refKind int

const (
	refSession refKind = iota + 1 // "@session:<host>/<session>"
	refPaddler                    // "@paddler:<host>/<slug>"
	refUser                       // "@user:<host>/<handle>"
)

// refKinds maps each reference prefix (without "@") to its kind.
var refKinds = []struct {
	prefix string
	kind   refKind
}{
	{"session:", refSession},
	{"paddler:", refPaddler},
	{"user:", refUser},
}

// parseRef parses "@<kind>:<host>/<name>" (the leading "@" optional,
// case-insensitive prefix). ok is false when raw is not a known reference.
func parseRef(raw string) (kind refKind, host, name string, ok bool) {
	rest := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	for _, k := range refKinds {
		if len(rest) >= len(k.prefix) && strings.EqualFold(rest[:len(k.prefix)], k.prefix) {
			host, name, _ = strings.Cut(rest[len(k.prefix):], "/")
			return k.kind, strings.TrimSpace(host), strings.TrimSpace(name), true
		}
	}
	return 0, "", "", false
}

// matchHost finds the node ID a reference's <host> names: an exact (case-
// insensitive) node ID, else the single host whose display name matches.
func matchHost(t hostNameTable, sel string) (string, error) {
	for id := range t {
		if strings.EqualFold(id, sel) {
			return id, nil
		}
	}
	var ids []string
	for id, name := range t {
		if name != "" && strings.EqualFold(name, sel) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	switch len(ids) {
	case 0:
		return "", &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("no reachable host %q; use messages_directory to find agents", sel)}
	case 1:
		return ids[0], nil
	}
	return "", &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("host name %q is ambiguous; use @session:<host-id>/<agent> with one of these host IDs: %s", sel, strings.Join(ids, ", "))}
}

// peerSel is a recipient string matched against a peer a session's own
// records name (an open ask's asker, a link's sender) instead of against the
// federation view, so a peer on a host absent from that view (one-way
// federation) can still be named. kind is 0 for a raw "<host>~<agent>".
type peerSel struct {
	kind        refKind
	host, agent string
}

// parsePeerSel parses a canonical reference or a raw address.
func parsePeerSel(to string) (peerSel, bool) {
	kind, host, agent, ok := parseRef(to)
	if !ok {
		addr, ok := ParseAddress(to)
		if !ok {
			return peerSel{}, false
		}
		host, agent = addr.Host, addr.Agent
	}
	return peerSel{kind: kind, host: host, agent: agent}, host != "" && agent != ""
}

// onHost reports whether p's <host> names host: its node ID or the name this
// host shows for it.
func (p peerSel) onHost(t hostNameTable, host string) bool {
	return strings.EqualFold(host, p.host) || strings.EqualFold(t[host], p.host)
}

// names reports whether p names a: on its host, an agent ID or display name,
// or for an @paddler: reference the paddler's slug.
func (p peerSel) names(t hostNameTable, a Address) bool {
	if !p.onHost(t, a.Host) {
		return false
	}
	agent, name := a.Agent, a.Name
	if p.kind != 0 {
		slug, isPaddler := paddlerSlug(agent)
		if isPaddler != (p.kind == refPaddler) {
			return false
		}
		if isPaddler {
			agent, name = slug, ""
			if strings.EqualFold(slug, p.agent) {
				return true
			}
		}
	}
	return strings.EqualFold(agent, p.agent) || (name != "" && strings.EqualFold(name, p.agent))
}

// candidateRefs lists references for entries a caller must choose between.
// Where two share a name the session ID is used so every reference is unique.
func candidateRefs(t hostNameTable, entries []DirectoryEntry) string {
	count := map[string]int{}
	for _, e := range entries {
		count[strings.ToLower(refFor(t, e.Address))]++
	}
	refs := make([]string, len(entries))
	for i, e := range entries {
		a := e.Address
		if count[strings.ToLower(refFor(t, a))] > 1 {
			a.Name = ""
		}
		refs[i] = refFor(t, a)
	}
	return strings.Join(refs, ", ")
}
