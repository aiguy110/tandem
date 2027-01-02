package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/workspace"
)

type dirCacheEntry struct {
	at      time.Time
	entries []DirectoryEntry
}

func (s *Service) invalidateDirectory() {
	s.dirMu.Lock()
	s.dirCache = map[string]dirCacheEntry{}
	s.dirMu.Unlock()
}

// dropDirectory forgets every cached directory fetched from hostID.
func (s *Service) dropDirectory(hostID string) {
	s.dirMu.Lock()
	for key := range s.dirCache {
		if strings.HasPrefix(key, hostID+"|") {
			delete(s.dirCache, key)
		}
	}
	s.dirMu.Unlock()
}

// LocalDirectory lists this host's open, listed agents and its active or
// paused paddlers. canMessage reports whether requester (when given) holds
// a non-paused link to each.
func (s *Service) LocalDirectory(requester *Address, query string) []DirectoryEntry {
	self := s.selfID()
	settings, err := s.st.AllAgentMsgSettings()
	if err != nil {
		slog.Warn("agent directory settings lookup failed", "error", err)
		settings = nil
	}
	var idents []PaddlerEndpoint
	if ids := s.paddlers(); ids != nil {
		idents = ids.ListPaddlers()
	}
	// Retain only the live sessions needed by paddler listings.
	var primaries map[string]*session.Session
	if len(idents) != 0 {
		primaries = make(map[string]*session.Session, len(idents))
		for _, e := range idents {
			if e.PrimarySession != "" {
				primaries[e.PrimarySession] = nil
			}
		}
	}
	isRequester := func(agent string) bool {
		return requester != nil && requester.Host == self && requester.Agent == agent
	}
	// A local paddler requester may message its own sessions (listed by
	// session ref; Directory drops the calling one) without a link.
	ownSlug := ""
	if requester != nil && requester.Host == self {
		ownSlug, _ = paddlerSlug(requester.Agent)
	}
	threads := s.threadsBySession(ownSlug)
	canMessage := func(to string) bool {
		if requester == nil {
			return false
		}
		if ownSlug != "" {
			if slug, ok := s.paddlerOfSession(to); ok && slug == ownSlug {
				return true
			}
		}
		link, err := s.grant(requester.Host, requester.Agent, to)
		return err == nil && link != nil && !link.Paused
	}
	formerNames, err := s.st.SessionFormerNames()
	if err != nil {
		slog.Warn("agent directory former names lookup failed", "error", err)
	}
	entries := []DirectoryEntry{}
	names := s.hostNames()
	for _, sess := range s.opts.Sessions.List() {
		if _, ok := primaries[sess.ID]; ok {
			primaries[sess.ID] = sess
		}
		cfg, hasCfg := settings[sess.ID]
		// Subagent sessions cannot be prompted yet, so they take no messages.
		if (hasCfg && !cfg.Listed) || sess.Spec.Subagent != nil {
			continue
		}
		if isRequester(sess.ID) {
			continue
		}
		name := sess.DisplayName()
		card := cfg.Card
		if card == "" {
			card = name
		}
		addr := Address{Host: self, Agent: sess.ID, Name: name}
		entry := DirectoryEntry{
			Ref: refFor(names, addr), Address: addr, HostName: s.opts.LocalName,
			Agent: sess.Spec.Agent, Repo: repoOf(sess), CWD: s.opts.Sessions.CWD(sess.ID), Card: card, Status: string(sess.Status()),
			FormerNames: formerNames[sess.ID], Threads: threads[sess.ID],
		}
		if matchesQuery(entry, query) {
			entry.CanMessage = canMessage(sess.ID)
			entries = append(entries, entry)
		}
	}
	for _, e := range idents {
		if e.Status != "active" && e.Status != "paused" {
			continue
		}
		ep := PaddlerEndpointID(e.Slug)
		if isRequester(ep) {
			continue
		}
		addr := Address{Host: self, Agent: ep, Name: firstNonEmpty(e.Name, e.Slug)}
		entry := DirectoryEntry{
			Ref: refFor(names, addr), Address: addr, HostName: s.opts.LocalName,
			Card: e.Card, Status: "idle", FormerNames: e.FormerSlugs,
		}
		if e.Status == "paused" {
			entry.Status = "paused"
		} else if p := primaries[e.PrimarySession]; p != nil {
			entry.Agent, entry.Repo, entry.CWD, entry.Status = p.Spec.Agent, repoOf(p), s.opts.Sessions.CWD(p.ID), string(p.Status())
		}
		if matchesQuery(entry, query) {
			entry.CanMessage = canMessage(ep)
			entries = append(entries, entry)
		}
	}
	sortEntries(entries)
	return entries
}

// maxDirectoryThreads bounds the threads looked up for one listing.
const maxDirectoryThreads = 500

// threadsBySession maps each session of paddler slug to the threads it holds.
func (s *Service) threadsBySession(slug string) map[string][]string {
	if slug == "" {
		return nil
	}
	rows, err := s.st.PaddlerThreads(slug, maxDirectoryThreads)
	if err != nil {
		slog.Warn("agent directory threads lookup failed", "paddler", slug, "error", err)
		return nil
	}
	out := make(map[string][]string, len(rows))
	for _, t := range rows {
		out[t.Session] = append(out[t.Session], t.Thread)
	}
	return out
}

func repoOf(sess *session.Session) string {
	ws := sess.Spec.Workspace
	switch {
	case ws.Kind == workspace.KindExisting && ws.CWD != "":
		return filepath.Base(ws.CWD)
	case ws.Repo != "":
		return filepath.Base(ws.Repo)
	}
	return ""
}

func matchesQuery(e DirectoryEntry, query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	for _, field := range []string{e.Address.Name, e.Card, e.Repo, e.CWD, e.Agent, e.HostName, e.Address.Host, e.Address.Agent} {
		if strings.Contains(strings.ToLower(field), query) {
			return true
		}
	}
	return false
}

func sortEntries(entries []DirectoryEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Address.Host != entries[j].Address.Host {
			return entries[i].Address.Host < entries[j].Address.Host
		}
		return entries[i].Address.Name < entries[j].Address.Name
	})
}

// Directory is the agent-facing directory: this host's listed agents plus
// those of every reachable host that grants this host the message level,
// cached for 30 seconds.
func (s *Service) Directory(ctx context.Context, sessionID, query string) ([]DirectoryEntry, error) {
	if s.opts.Sessions.Get(sessionID) == nil {
		if slug, ok := s.scriptRun(sessionID); ok {
			return s.scriptDirectory(ctx, slug, query), nil
		}
	}
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return nil, err
	}
	requester := s.addressOf(sess)
	entries := s.LocalDirectory(&requester, "")
	entries = append(entries, s.remoteDirectories(ctx, requester)...)
	entries = append(entries, s.peerDirectory(requester.Agent)...)
	if requester.Agent != sess.ID {
		entries = append(entries, s.peerDirectory(sess.ID)...)
	}
	// References are viewer-relative: a remote host formatted its own, so
	// every entry is re-rendered with the names this host uses.
	names := s.hostNames()
	out := entries[:0]
	for _, e := range entries {
		// A paddler's thread session speaks as the paddler, so LocalDirectory
		// (which knows only the paddler's primary) still lists it; it is the
		// caller, and its session reference is not where replies reach it.
		if e.Address.Host == requester.Host && e.Address.Agent == sess.ID {
			continue
		}
		e.Ref = refFor(names, e.Address)
		if matchesQuery(e, query) {
			out = append(out, e)
		}
	}
	sortEntries(out)
	return out, nil
}

// remoteDirectories queries every federation host that grants message access.
func (s *Service) remoteDirectories(ctx context.Context, requester Address) []DirectoryEntry {
	if s.opts.Federation == nil {
		return nil
	}
	var names map[string]string
	if n, ok := s.opts.Federation.(federationHostNames); ok {
		names = n.HostNames()
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]bool{}
	var all []DirectoryEntry
	for _, h := range s.opts.Federation.Hosts() {
		if h.Local || h.NodeID == "" || h.NodeID == s.selfID() || seen[h.NodeID] {
			continue
		}
		level, err := federation.ParseLevel(h.Access)
		if err != nil || !level.CanMessage() || h.Status != "connected" {
			continue
		}
		seen[h.NodeID] = true
		hostName := h.Name
		if n := names[h.ID]; n != "" {
			hostName = n
		}
		wg.Add(1)
		go func(h federation.Host, hostName string) {
			defer wg.Done()
			entries := s.fetchDirectory(ctx, h.NodeID, hostName, requester)
			mu.Lock()
			all = append(all, entries...)
			mu.Unlock()
		}(h, hostName)
	}
	wg.Wait()
	return all
}

// mayMessage reports whether to's host says from holds a usable link to it.
func (s *Service) mayMessage(ctx context.Context, from, to Address) bool {
	s.dropDirectory(to.Host)
	for _, e := range s.fetchDirectory(ctx, to.Host, s.hostNames()[to.Host], from) {
		if e.Address.Same(to) {
			return e.CanMessage
		}
	}
	return false
}

func (s *Service) fetchDirectory(ctx context.Context, hostID, hostName string, requester Address) []DirectoryEntry {
	key := hostID + "|" + requester.String()
	s.dirMu.Lock()
	cached, ok := s.dirCache[key]
	s.dirMu.Unlock()
	if ok && s.now().Sub(cached.at) < directoryCacheTTL {
		return cached.entries
	}
	raw, denied, err := s.callFederation(ctx, hostID, map[string]any{"t": "agent_directory", "requester": requester})
	if err == nil && denied != nil {
		err = fmt.Errorf("%s", denied.Message)
	}
	var resp struct {
		T       string           `json:"t"`
		Entries []DirectoryEntry `json:"entries"`
		Error   string           `json:"error"`
	}
	if err == nil {
		if jerr := json.Unmarshal(raw, &resp); jerr != nil {
			err = jerr
		} else if resp.T != "agent_directory" {
			err = fmt.Errorf("unexpected reply %q: %s", resp.T, resp.Error)
		}
	}
	if err != nil {
		slog.Warn("agent directory fetch failed", "host_id", hostID, "error", err, "stale_cache", ok)
		if ok {
			return cached.entries
		}
		return nil
	}
	for i := range resp.Entries {
		// The host is authoritative for its own address, but the display
		// name is the viewer's choice.
		if resp.Entries[i].HostName == "" || hostName != "" {
			resp.Entries[i].HostName = hostName
		}
	}
	s.dirMu.Lock()
	s.dirCache[key] = dirCacheEntry{at: s.now(), entries: resp.Entries}
	s.dirMu.Unlock()
	slog.Debug("agent directory fetched", "host_id", hostID, "entries", len(resp.Entries))
	return resp.Entries
}

// resolve turns an agent-supplied recipient string into an Address.
//
// The canonical forms are "@session:<host>/<agent>" and
// "@paddler:<host>/<slug>" (see Ref; the "@" is optional and matching is
// case-insensitive): <host> is a reachable host's display name or node ID,
// <agent> an agent's display name or session ID on that host, <slug> an
// paddler's slug. The older "<host>~<agent>", "@name",
// "name" and "name@<host-id-or-name>" forms are still accepted.
func (s *Service) resolve(ctx context.Context, sess *session.Session, to string) (Address, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return Address{}, &Rejection{Code: ErrInvalid, Message: "to is required"}
	}
	if kind, hostSel, agentSel, ok := parseRef(to); ok {
		return s.resolveRef(ctx, sess, kind, to, hostSel, agentSel)
	}
	if addr, ok := ParseAddress(to); ok {
		return addr, nil
	}
	name, hostSel, _ := strings.Cut(strings.TrimPrefix(to, "@"), "@")
	name, hostSel = strings.TrimSpace(name), strings.TrimSpace(hostSel)
	if name == "" {
		return Address{}, &Rejection{Code: ErrInvalid, Message: "to must be an agent reference like @session:<host>/<agent> (see messages_directory)"}
	}
	entries, err := s.Directory(ctx, sess.ID, "")
	if err != nil {
		return Address{}, err
	}
	var matches, former []DirectoryEntry
	for _, e := range entries {
		if hostSel != "" && e.Address.Host != hostSel && !strings.EqualFold(e.HostName, hostSel) {
			continue
		}
		if strings.EqualFold(e.Address.Name, name) {
			matches = append(matches, e)
		} else if hadName(e, name) {
			former = append(former, e)
		}
	}
	if len(matches) == 0 {
		matches = former
	}
	switch len(matches) {
	case 0:
		return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("no listed agent named %q; use messages_directory to find agents", to)}
	case 1:
		return matches[0].Address, nil
	}
	return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is ambiguous; use one of: %s", to, candidateRefs(s.hostNames(), matches))}
}

// resolveRef resolves "@session:<host>/<agent>" or "@paddler:<host>/<slug>"
// against the directory: a session reference names only sessions, an
// paddler reference only paddlers.
func (s *Service) resolveRef(ctx context.Context, sess *session.Session, kind refKind, raw, hostSel, agentSel string) (Address, error) {
	if hostSel == "" || agentSel == "" {
		return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is not an agent reference; use @session:<host>/<agent> or @paddler:<host>/<slug> from messages_directory", raw)}
	}
	names := s.hostNames()
	hostID, err := matchHost(names, hostSel)
	if err != nil && s.opts.LocalName != "" && strings.EqualFold(hostSel, s.opts.LocalName) {
		hostID, err = s.selfID(), nil
	}
	if err != nil {
		return s.resolveLinkPeer(sess, raw, err)
	}
	if kind == refUser {
		// Users are not listed; the recipient's host checks the handle
		// and the link.
		return Address{Host: hostID, Agent: UserEndpointID(agentSel), Name: agentSel}, nil
	}
	if addr, ok := s.resolvePeer(sess.ID, hostID, raw, names); ok {
		return addr, nil
	}
	if endpoint := s.addressOf(sess).Agent; endpoint != sess.ID {
		if addr, ok := s.resolvePeer(endpoint, hostID, raw, names); ok {
			return addr, nil
		}
	}
	wantID := agentSel
	if kind == refPaddler {
		wantID = paddlerAgentPrefix + agentSel
	}
	entries, err := s.Directory(ctx, sess.ID, "")
	if err != nil {
		return Address{}, err
	}
	if own, ok := s.paddlerOfSession(sess.ID); ok && kind == refPaddler && hostID == s.selfID() {
		current, err := s.st.CurrentPaddlerSlug(strings.ToLower(agentSel))
		if err != nil {
			return Address{}, err
		}
		if strings.EqualFold(agentSel, own) || current == own {
			return Address{}, &Rejection{Code: ErrInvalid, Message: ownPaddlerMessage(names, own, sess.ID, entries, s.paddlerOfSession)}
		}
	}
	matches := matchRef(entries, kind, hostID, wantID, agentSel)
	if len(matches) == 0 && hostID != s.selfID() {
		// A remote directory is cached; the agent may have been renamed
		// or started since it was fetched.
		slog.Info("agent reference missed cached remote directory; refetching", "host_id", hostID, "ref", raw)
		s.dropDirectory(hostID)
		if entries, err = s.Directory(ctx, sess.ID, ""); err != nil {
			return Address{}, err
		}
		matches = matchRef(entries, kind, hostID, wantID, agentSel)
	}
	switch len(matches) {
	case 0:
		if kind == refPaddler {
			return s.resolveLinkPeer(sess, raw, &Rejection{Code: ErrRecipientGone, Message: fmt.Sprintf("no listed paddler %q on host %q; use messages_directory to find paddlers", agentSel, hostSel)})
		}
		return s.resolveLinkPeer(sess, raw, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("no listed agent %q on host %q; use messages_directory to find agents", agentSel, hostSel)})
	case 1:
		return matches[0].Address, nil
	}
	return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is ambiguous; use one of: %s", raw, candidateRefs(names, matches))}
}

// ownPaddlerMessage explains why a session cannot message the paddler it
// speaks for, and lists the refs of the paddler's other sessions.
func ownPaddlerMessage(names hostNameTable, slug, caller string, entries []DirectoryEntry, paddlerOf func(string) (string, bool)) string {
	var siblings []DirectoryEntry
	for _, e := range entries {
		if e.Address.Agent == caller {
			continue
		}
		if other, ok := paddlerOf(e.Address.Agent); ok && other == slug {
			siblings = append(siblings, e)
		}
	}
	msg := fmt.Sprintf("you speak for paddler %q, so messaging it would message yourself", slug)
	if len(siblings) == 0 {
		return msg + "; it has no other open sessions"
	}
	return msg + "; to reach its other sessions use: " + candidateRefs(names, siblings)
}

// resolveLinkPeer resolves a reference the directory could not, from the
// links granting remote agents access to the calling session (or the paddler
// it speaks for). A link records its sender's address, so that agent stays
// addressable when its host is absent from this host's federation view: a
// parent grants its children no access by default and so is hidden from
// them. A message to it is held for pull (see linkedBack), and the sender's
// host polls this one because of its own link the other way. miss is the
// directory's rejection, returned when no link matches; it then lists the
// linked agents on the named host, if any.
func (s *Service) resolveLinkPeer(sess *session.Session, raw string, miss error) (Address, error) {
	sel, ok := parsePeerSel(raw)
	if !ok {
		return Address{}, miss
	}
	log := slog.With("session_id", sess.ID, "ref", raw)
	self := s.selfID()
	names := s.hostNames()
	seen := map[string]bool{}
	var found, onHost []Address
	for _, ep := range s.endpointIDs(sess.ID) {
		links, err := s.st.AgentMsgLinks(ep)
		if err != nil {
			log.Warn("agent link lookup for a reference failed", "endpoint", ep, "error", err)
			continue
		}
		for _, l := range links {
			peer := Address{Host: l.FromHost, Agent: l.FromAgent, Name: l.FromName}
			if peer.Host == self || seen[peer.String()] || !sel.onHost(names, peer.Host) {
				continue
			}
			seen[peer.String()] = true
			if sel.names(names, peer) {
				found = append(found, peer)
			} else {
				onHost = append(onHost, peer)
			}
		}
	}
	switch len(found) {
	case 1:
		_, inView := names[found[0].Host]
		log.Info("agent reference resolved from a link: the agent is not listed in this host's directory", "peer", found[0].String(), "host_in_federation_view", inView, "directory_miss", miss.Error())
		return found[0], nil
	case 0:
	default:
		refs := make([]string, len(found))
		for i, a := range found {
			refs[i] = a.String()
		}
		log.Warn("agent reference matches several linked agents", "peers", refs)
		return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is ambiguous; use one of: %s", raw, strings.Join(refs, ", "))}
	}
	log.Info("agent reference not resolved", "error", miss.Error(), "linked_on_host", len(onHost))
	var rej *Rejection
	if len(onHost) == 0 || !errors.As(miss, &rej) {
		return Address{}, miss
	}
	refs := make([]string, len(onHost))
	for i, a := range onHost {
		refs[i] = refFor(names, a)
	}
	return Address{}, &Rejection{Code: rej.Code, Message: rej.Message + "; agents there that may message you: " + strings.Join(refs, ", ")}
}

// matchRef finds the directory entries a reference names on hostID. A
// session is matched by ID, else by its current name, else by a name it held
// before a rename (auto-titling renames sessions after references to them
// were already handed out). A paddler is matched by endpoint ID, then by former slug.
func matchRef(entries []DirectoryEntry, kind refKind, hostID, wantID, agentSel string) []DirectoryEntry {
	var byID, byName, byFormer []DirectoryEntry
	for _, e := range entries {
		if _, isPaddler := paddlerSlug(e.Address.Agent); e.Address.Host != hostID || isPaddler != (kind == refPaddler) {
			continue
		}
		switch {
		case strings.EqualFold(e.Address.Agent, wantID):
			byID = append(byID, e)
		case kind == refSession && strings.EqualFold(e.Address.Name, agentSel):
			byName = append(byName, e)
		case hadName(e, agentSel):
			byFormer = append(byFormer, e)
		}
	}
	switch {
	case len(byID) != 0:
		return byID
	case len(byName) != 0:
		return byName
	}
	return byFormer
}

// hadName reports whether e's agent was once named name.
func hadName(e DirectoryEntry, name string) bool {
	for _, n := range e.FormerNames {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// SetCard sets the one-line purpose shown for an agent in the directory.
func (s *Service) SetCard(sessionID, card string) error {
	if _, err := s.liveSession(sessionID); err != nil {
		return err
	}
	card = strings.TrimSpace(card)
	if len(card) > maxCardLen {
		card = truncate(card, maxCardLen)
	}
	if err := s.st.SetAgentMsgCard(sessionID, card); err != nil {
		return err
	}
	s.invalidateDirectory()
	s.linksChanged(sessionID)
	return nil
}
