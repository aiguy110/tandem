package registry

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

// catalogIndex is a resume catalog keyed for looking up search hits.
type catalogIndex struct {
	at        time.Time
	byKey     map[string]ResumableSession // catalogKey(agent, external ID)
	byAgentID map[string]ResumableSession // Tandem session ID
}

// catalogRefreshAge is how old the catalog may get before a search has it
// rebuilt in the background.
const catalogRefreshAge = time.Minute

func catalogKey(agent, id string) string { return agent + "\x00" + id }

// catalogCache is the last built resume catalog.
type catalogCache struct {
	mu         sync.RWMutex
	index      *catalogIndex
	refreshing atomic.Bool
}

func (c *catalogCache) current() *catalogIndex {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.index
}

// put keeps index unless a newer one was built meanwhile.
func (c *catalogCache) put(index *catalogIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.index == nil || c.index.at.Before(index.at) {
		c.index = index
	}
}

// refresh runs rebuild in the background unless one is already running.
func (c *catalogCache) refresh(rebuild func() error) {
	if !c.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.refreshing.Store(false)
		if err := rebuild(); err != nil {
			slog.Warn("refresh resume catalog failed", "error", err)
		}
	}()
}

// externalFresh is how long an answer of the agents is reused before they are
// asked for their sessions again.
const externalFresh = 15 * time.Second

// externalCache is what the configured agents last answered when asked for
// their sessions.
type externalCache struct {
	// probing serializes asking them, so concurrent catalog requests share one
	// answer instead of each launching every agent.
	probing sync.Mutex
	mu      sync.RWMutex
	last    *externalListing
}

// current returns the last answer, nil before the first.
func (c *externalCache) current() *externalListing {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last
}

// fresh returns a recent answer, asking with probe when there is none.
func (c *externalCache) fresh(probe func() *externalListing) *externalListing {
	c.probing.Lock()
	defer c.probing.Unlock()
	if last := c.current(); last != nil && time.Since(last.at) < externalFresh {
		return last
	}
	next := probe()
	c.mu.Lock()
	c.last = next
	c.mu.Unlock()
	return next
}

type externalListing struct {
	at       time.Time
	sessions []ResumableSession
	adapters []ResumeAdapterInfo
}

// ResumableSession is a session the Resume palette can open: one Tandem
// started, one the ACP agent lists, or one imported from a transcript.
type ResumableSession struct {
	// ExternalSessionID is the upstream agent's own session id (Claude's /
	// Codex's UUID), not a Tandem session id.
	ExternalSessionID string `json:"sessionId"`
	Source            string `json:"source" ts:"'tandem' | 'acp' | 'history'"`
	Agent             string `json:"agent"`
	Adapter           string `json:"adapter,omitempty" ts:"'acp' | 'pty'"`
	CWD               string `json:"cwd"`
	// Repo/RepoPath attribute the session to a source repository so the Resume
	// palette can group by it. RepoPath is the grouping identity; Repo the label.
	Repo        string         `json:"repo,omitempty"`
	RepoPath    string         `json:"repoPath,omitempty"`
	Title       string         `json:"title,omitempty"`
	UpdatedAt   string         `json:"updatedAt,omitempty"`
	SessionID   string         `json:"agentId,omitempty"`
	SessionName string         `json:"sessionName,omitempty"`
	Branch      string         `json:"branch,omitempty"`
	Live        *bool          `json:"live,omitempty"`
	Closed      *bool          `json:"closed,omitempty"`
	Status      session.Status `json:"status,omitempty"`
	Resumable   bool           `json:"resumable"`
	HistoryOnly bool           `json:"historyOnly,omitempty"`
	// Tracked marks a session whose repository is one the user works in: under
	// a configured project root, or a repo some Tandem session has run in.
	// Resume ranks untracked sessions (scratch dirs, /tmp) lower, never hides them.
	Tracked     bool   `json:"tracked,omitempty"`
	ResumeError string `json:"resumeError,omitempty"`
}

type ResumeAdapterInfo struct {
	Agent        string `json:"agent"`
	SupportsList bool   `json:"supportsList"`
}

type ResumeCatalog struct {
	Sessions []ResumableSession  `json:"sessions" ts:"nonnull"`
	Adapters []ResumeAdapterInfo `json:"adapters" ts:"nonnull"`
}

// ResumeCatalog unions durable Tandem rows, ACP-discovered sessions, and
// importer-owned history. Paddler is (agent definition, opaque session ID).
// Live Tandem > closed Tandem > ACP > history.
func (r *Registry) ResumeCatalog(ctx context.Context) (ResumeCatalog, error) {
	return r.buildCatalog(ctx, true)
}

// buildCatalog assembles the resume catalog and keeps it for later searches.
// Without probe, sessions only an ACP agent can list come from its last probe.
func (r *Registry) buildCatalog(ctx context.Context, probe bool) (ResumeCatalog, error) {
	builtAt := time.Now()
	rows, err := r.store.AllSessions()
	if err != nil {
		return ResumeCatalog{}, err
	}
	history, err := r.store.HistorySessions("history")
	if err != nil {
		return ResumeCatalog{}, err
	}
	type ranked struct {
		session ResumableSession
		rank    int
	}
	byKey := map[string]ranked{}
	// Repo attribution stats the filesystem, and a catalog routinely holds many
	// sessions per repository, so resolve each directory at most once.
	resolved := map[string]workspace.RepoOrigin{}
	repoOf := func(cwd string) workspace.RepoOrigin {
		origin, seen := resolved[cwd]
		if !seen {
			origin = workspace.RepoForDir(cwd)
			resolved[cwd] = origin
		}
		return origin
	}
	merge := func(entry ResumableSession, rank int) {
		k := catalogKey(entry.Agent, entry.ExternalSessionID)
		if prior, ok := byKey[k]; ok {
			if rank <= prior.rank {
				enrichResumable(&prior.session, entry)
				byKey[k] = prior
				return
			}
			enrichResumable(&entry, prior.session)
		}
		byKey[k] = ranked{session: entry, rank: rank}
	}
	// Every Tandem row's repo counts as tracked, including rows that never
	// recorded an external session and so are not resumable themselves.
	tandemRepos := map[string]bool{}
	for _, rec := range rows {
		var spec agentadapter.Spec
		if json.Unmarshal(rec.Spec, &spec) != nil {
			continue
		}
		if repo := tandemRepoPath(spec, rec.CWD); repo != "" {
			tandemRepos[repo] = true
		}
		// A subagent session is part of its root session's entry, never
		// its own resumable one.
		if spec.Subagent != nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
			continue
		}
		agent := spec.Agent
		if agent == "" {
			agent = r.config.ACP.Default
		}
		live := r.roster.get(rec.ID)
		updated := rec.CreatedAt
		if rec.ClosedAt != nil {
			updated = *rec.ClosedAt
		}
		isLive, isClosed := live != nil, rec.ClosedAt != nil
		entry := ResumableSession{ExternalSessionID: *rec.ExternalSessionID, Source: "tandem", Agent: agent, Adapter: spec.Adapter, CWD: rec.CWD, Title: rec.Name, UpdatedAt: time.UnixMilli(updated).UTC().Format(time.RFC3339Nano), SessionID: rec.ID, SessionName: rec.Name, Live: &isLive, Closed: &isClosed, Resumable: true}
		if spec.Workspace.Kind == workspace.KindWorktree {
			entry.RepoPath, entry.Repo = spec.Workspace.Repo, filepath.Base(spec.Workspace.Repo)
			entry.Branch = spec.Workspace.Branch
			if entry.Branch == "" {
				entry.Branch = "tandem/" + rec.ID
			}
		} else {
			entry.RepoPath, entry.Repo = spec.Workspace.CWD, filepath.Base(spec.Workspace.CWD)
		}
		// A record written before the workspace carried a repo, or an existing-dir
		// spec with no CWD, still needs a grouping key.
		attributeRepo(&entry, repoOf)
		if live != nil {
			entry.Status = live.Status()
		}
		rank := 4
		if isLive {
			rank = 5
		}
		merge(entry, rank)
	}
	external, adapters := r.externalSessions(ctx, probe)
	for _, entry := range external {
		attributeRepo(&entry, repoOf)
		merge(entry, 3)
	}
	for _, item := range history {
		// A subagent transcript is part of its root session's entry.
		if item.ParentExternalID != "" {
			continue
		}
		entry := r.historyCatalogSession(item)
		attributeRepo(&entry, repoOf)
		merge(entry, 2)
	}
	sessions := make([]ResumableSession, 0, len(byKey))
	roots := r.trackedProjectRoots()
	for _, item := range byKey {
		item.session.Tracked = isTrackedPath(item.session, roots, tandemRepos)
		sessions = append(sessions, item.session)
	}
	sort.SliceStable(sessions, func(i, j int) bool { return sessions[i].UpdatedAt > sessions[j].UpdatedAt })
	index := &catalogIndex{at: builtAt, byKey: make(map[string]ResumableSession, len(sessions)), byAgentID: make(map[string]ResumableSession, len(sessions))}
	for _, item := range sessions {
		index.byKey[catalogKey(item.Agent, item.ExternalSessionID)] = item
		if item.SessionID != "" {
			index.byAgentID[item.SessionID] = item
		}
	}
	r.catalog.put(index)
	return ResumeCatalog{Sessions: sessions, Adapters: adapters}, nil
}

// catalogForHits returns the last built catalog, refreshing an old one in the
// background: a search must not wait for agents to be launched and probed. It
// is rebuilt first, without probing, only when a hit's session is missing
// from it and was indexed since.
func (r *Registry) catalogForHits(ctx context.Context, hits []store.HistorySearchHit) (*catalogIndex, error) {
	index := r.catalog.current()
	stale := index == nil
	for i := 0; !stale && i < len(hits); i++ {
		session := hits[i].Session
		if session.IndexedAt < index.at.UnixMilli() {
			continue
		}
		found := true
		if session.SessionID != "" {
			_, found = index.byAgentID[r.subagents.root(session.SessionID)]
		} else if session.ParentExternalID == "" {
			_, found = index.byKey[catalogKey(session.Agent, session.ExternalID)]
		}
		stale = !found
	}
	if stale {
		if _, err := r.buildCatalog(ctx, false); err != nil {
			return nil, err
		}
		return r.catalog.current(), nil
	}
	if time.Since(index.at) > catalogRefreshAge {
		r.catalog.refresh(func() error {
			_, err := r.ResumeCatalog(context.Background())
			return err
		})
	}
	return index, nil
}

// tandemRepoPath is the repository a Tandem session row worked in, as
// ResumeCatalog attributes it: the source repo of a worktree, else its cwd.
func tandemRepoPath(spec agentadapter.Spec, cwd string) string {
	path := spec.Workspace.CWD
	if spec.Workspace.Kind == workspace.KindWorktree && spec.Workspace.Repo != "" {
		path = spec.Workspace.Repo
	}
	if path == "" {
		path = cwd
	}
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func (r *Registry) trackedProjectRoots() []string {
	roots := make([]string, 0, len(r.config.ProjectRoots))
	for _, root := range r.config.ProjectRoots {
		if abs, err := filepath.Abs(root); err == nil {
			roots = append(roots, abs)
		}
	}
	return roots
}

// isTrackedPath reports whether a session's repo (or cwd, when no repo is
// known) lies under a project root or is a repo Tandem sessions have used.
func isTrackedPath(session ResumableSession, roots []string, tandemRepos map[string]bool) bool {
	path := session.RepoPath
	if path == "" {
		path = session.CWD
	}
	if path == "" {
		return false
	}
	path = filepath.Clean(path)
	if tandemRepos[path] {
		return true
	}
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// attributeRepo fills in a session's source repository from its working
// directory, leaving an attribution the caller already knows to be authoritative
// (a Tandem workspace spec) untouched.
func attributeRepo(entry *ResumableSession, repoOf func(string) workspace.RepoOrigin) {
	if entry.RepoPath != "" || entry.CWD == "" {
		if entry.RepoPath != "" && entry.Repo == "" {
			entry.Repo = filepath.Base(entry.RepoPath)
		}
		return
	}
	origin := repoOf(entry.CWD)
	entry.RepoPath, entry.Repo = origin.Path, origin.Name
}

func enrichResumable(dst *ResumableSession, src ResumableSession) {
	if dst.CWD == "" {
		dst.CWD = src.CWD
	}
	if dst.RepoPath == "" {
		dst.RepoPath, dst.Repo = src.RepoPath, src.Repo
	}
	if src.Source == "history" && src.Title != "" && (dst.Source != "tandem" || dst.Title == "") {
		// Preserve Tandem's display name separately in SessionName while using
		// the vendor transcript's usually more descriptive conversation title,
		// unless the session has an explicit Tandem name from the Agents rail.
		dst.Title = src.Title
	} else if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.UpdatedAt == "" || (src.Source == "history" && src.UpdatedAt > dst.UpdatedAt) {
		dst.UpdatedAt = src.UpdatedAt
	}
}

func historyTimeString(value *int64) string {
	if value == nil {
		return ""
	}
	return time.UnixMilli(*value).UTC().Format(time.RFC3339Nano)
}

func (r *Registry) historyCatalogSession(item store.HistorySession) ResumableSession {
	updatedAt := item.UpdatedAt
	if updatedAt == nil {
		updatedAt = item.CreatedAt
	}
	if updatedAt == nil {
		updatedAt = &item.IndexedAt
	}
	entry := ResumableSession{ExternalSessionID: item.ExternalID, Source: "history", Agent: item.Agent,
		CWD: item.CWD, Title: item.Title, UpdatedAt: historyTimeString(updatedAt)}
	def, exists := r.config.Agents[item.Agent]
	if !exists || def.History == nil || !def.History.Enabled {
		entry.HistoryOnly, entry.ResumeError = true, "history is searchable but its agent history configuration is unavailable"
		return entry
	}
	if !item.Resumable {
		entry.HistoryOnly, entry.ResumeError = true, "the history importer marked this session as not resumable"
		return entry
	}
	if item.CWD == "" {
		entry.HistoryOnly, entry.ResumeError = true, "history is searchable but has no working directory for a safe resume"
		return entry
	}
	mode := def.History.Resume
	hasACP := def.ACP != nil || r.config.ACP.Override != nil
	hasTerminal := def.Terminal != nil && len(def.Terminal.Args) > 0
	switch mode {
	case "acp":
		entry.Adapter, entry.Resumable = "acp", hasACP
		if !hasACP {
			entry.ResumeError = "agent has no ACP launch configured"
		}
	case "terminal":
		entry.Adapter, entry.Resumable = "pty", hasTerminal
		if !hasTerminal {
			entry.ResumeError = "agent has no terminal resumeArgs configured"
		}
	default:
		entry.Resumable = hasACP || hasTerminal
		if hasACP {
			entry.Adapter = "acp"
		} else if hasTerminal {
			entry.Adapter = "pty"
		}
		if !entry.Resumable {
			entry.ResumeError = "agent has neither ACP load nor terminal resumeArgs configured"
		}
	}
	entry.HistoryOnly = !entry.Resumable
	return entry
}

func (r *Registry) externalSessions(ctx context.Context, probeAgents bool) ([]ResumableSession, []ResumeAdapterInfo) {
	listing := r.external.current()
	if probeAgents {
		listing = r.external.fresh(func() *externalListing { return r.probeExternalSessions(ctx) })
	}
	if listing == nil {
		return nil, nil
	}
	return append([]ResumableSession{}, listing.sessions...), append([]ResumeAdapterInfo{}, listing.adapters...)
}

// probeExternalSessions launches every configured agent to list its sessions.
func (r *Registry) probeExternalSessions(ctx context.Context) *externalListing {
	type probe struct {
		agent  string
		launch config.Launch
	}
	probes := []probe{}
	if r.config.ACP.Override != nil {
		probes = append(probes, probe{r.config.ACP.Default, *r.config.ACP.Override})
	} else {
		keys := make([]string, 0, len(r.config.ACP.Agents))
		for agent := range r.config.ACP.Agents {
			keys = append(keys, agent)
		}
		sort.Strings(keys)
		for _, agent := range keys {
			probes = append(probes, probe{agent, r.config.ACP.Agents[agent]})
		}
	}
	type result struct {
		agent     string
		supported bool
		sessions  []acpadapter.ProbedSession
	}
	results := make(chan result, len(probes))
	for _, p := range probes {
		go func(p probe) {
			args := r.managedLaunchArgs(p.agent, p.launch.Args)
			supported, sessions := acpadapter.ProbeSessions(ctx, acp.Config{Command: p.launch.Cmd, Args: args, Env: envList(p.launch.Env)})
			if !supported {
				slog.Info("ACP agent does not list sessions", "agent", p.agent, "command", p.launch.Cmd, "args", args)
			}
			results <- result{p.agent, supported, sessions}
		}(p)
	}
	discovered := []ResumableSession{}
	adapters := []ResumeAdapterInfo{}
	dedupe := map[string]bool{}
	for range probes {
		res := <-results
		adapters = append(adapters, ResumeAdapterInfo{Agent: res.agent, SupportsList: res.supported})
		for _, s := range res.sessions {
			paddler := res.agent + "\x00" + s.SessionID
			if dedupe[paddler] {
				continue
			}
			dedupe[paddler] = true
			entry := ResumableSession{ExternalSessionID: s.SessionID, Source: "acp", Agent: res.agent, Adapter: "acp", CWD: s.CWD, Title: s.Title, UpdatedAt: s.UpdatedAt, Resumable: s.CWD != ""}
			if s.CWD == "" {
				entry.ResumeError = "ACP discovery returned no working directory for a safe resume"
			}
			discovered = append(discovered, entry)
		}
	}
	sort.Slice(adapters, func(i, j int) bool { return adapters[i].Agent < adapters[j].Agent })
	return &externalListing{at: time.Now(), sessions: discovered, adapters: adapters}
}
