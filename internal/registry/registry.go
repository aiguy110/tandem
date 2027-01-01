// Package registry is the authoritative in-memory owner of live agents.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aiguy110/tandem/internal/progress"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/uploads"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

var nameWords = []string{
	"einstein",
	"curie",
	"newton",
	"feynman",
	"maxwell",
	"faraday",
	"bohr",
	"planck",
	"dirac",
	"noether",
	"hawking",
	"galileo",
	"tesla",
	"rutherford",
	"wu",
	"meitner",
	"pauli",
	"chandrasekhar",
	"bell",
	"hubble",
}

// Save stores a browser-selected file in the live agent's workspace.
func (r *Registry) Save(id, name string, data []byte) (string, error) {
	r.awaitRestore(id)
	r.mu.RLock()
	_, found := r.sessions[id]
	cwd := r.cwds[id]
	r.mu.RUnlock()
	if !found || cwd == "" {
		return "", errors.New("no such live agent")
	}
	return uploads.Save(cwd, uploads.SessionDir(r.config.UploadsDir, id), name, data)
}

// removeUploads deletes a closed session's upload scratch directory.
func (r *Registry) removeUploads(id string) {
	dir := uploads.SessionDir(r.config.UploadsDir, id)
	if dir == "" {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove closed session's uploads failed", "session", id, "dir", dir, "error", err)
	}
}

// HasConfiguredDirectory reports whether an agent's workspace opted into
// retaining uploads in a repository-relative directory.
func (r *Registry) HasConfiguredDirectory(id string) (bool, error) {
	r.awaitRestore(id)
	r.mu.RLock()
	_, found := r.sessions[id]
	cwd := r.cwds[id]
	r.mu.RUnlock()
	if !found || cwd == "" {
		return false, errors.New("no such live agent")
	}
	return uploads.HasConfiguredDirectory(cwd)
}

type Registry struct {
	mu        sync.RWMutex
	store     *store.Store
	config    config.Config
	workspace *workspace.Manager
	factory   agentadapter.Factory
	browser   *browser.Broker
	sandboxes *sandbox.Manager
	ring      int
	sessions  map[string]*session.Session
	cwds      map[string]string
	known     map[string]bool
	counter   int
	handoffs  map[string]*sync.Mutex
	read      readMarkers
	// cleanupDisk caches worktree disk-usage measurements for the cleanup list.
	cleanupDisk diskUsageCache
	// ranks is the daemon-owned sessions-rail order of live sessions (lower
	// first). Every browser, and every federation parent viewing this host,
	// renders Summaries in this order.
	ranks    map[string]int64
	external *externalCache
	// externalProbe serializes agent probing, so concurrent catalog requests
	// share one probe's result instead of each launching every agent.
	externalProbe sync.Mutex
	// quotaMu serializes quota reads and guards the last answer per launch target.
	quotaMu sync.Mutex
	quota   map[quotaTarget]AgentQuota
	// catalog is the last built resume catalog, indexed for SearchSessions.
	catalog           *catalogIndex
	catalogRefreshing atomic.Bool
	onSession         func(*session.Session)
	onAudioPreference func(*session.Session, bool)
	onAudioFocus      func(*session.Session, string, bool)
	// messaging supplies agent-messaging summary fields and lifecycle hooks;
	// see SetMessaging.
	messagingMu sync.RWMutex
	messaging   MessagingHooks
	// semantic adds meaning-based hits to SearchSessions; see SetSemantic.
	// Guarded by messagingMu.
	semantic SemanticSearcher
	// closeHooks run after a session is closed by a user; see OnSessionClosed.
	// Guarded by messagingMu.
	closeHooks []func(sessionID string)
	// startHooks run for every session as it starts or is restored; see
	// OnSessionStarted. Guarded by messagingMu.
	startHooks []func(*session.Session)
	// restoring holds agents whose startup restore is still in flight, keyed
	// by session ID. restored is closed once the whole restore pass ends.
	restoring map[string]restoringAgent
	restored  chan struct{}
	// repinOnWake marks restored agents that were idle when the daemon last
	// stopped; their first harness start moves them onto the current managed
	// build (see planRestoreRepin). Guarded by mu.
	repinOnWake map[string]bool
	// instMu guards the per-session additional browser instances (loaded
	// lazily from the event log) and restarted default-browser sources.
	instMu           sync.Mutex
	browserInstances map[string]*browserInstanceList
	defaultSources   map[string]*browser.Instance
	// browserGrants holds each session's standing browser-instance
	// approvals (loaded lazily from the event log); guarded by instMu.
	browserGrants map[string][]browser.InstanceGrant
	// gitCache holds each session's last computed rail git state.
	gitCache gitStateCache
	// Subagent sessions (subagents.go). subMu guards subagents (runtime state
	// of live children, by Tandem id) and subIndex (every subagent row);
	// subCreateMu serializes hosting a child so one ACP id never gets two
	// sessions. Lock order: subCreateMu, then mu or subMu (never both).
	subMu              sync.RWMutex
	subCreateMu        sync.Mutex
	subagents          map[string]*subagentChild
	subIndex           subagentIndex
	onSubagentsChanged func()
	// titles is the auto-title state (titles.go).
	titles titles
	// spawnOptions caches spawn-options probes (spawn_options.go).
	spawnOptions spawnOptionsCache
}

type restoringAgent struct {
	rec  store.Session
	spec agentadapter.Spec
	done chan struct{}
}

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

type externalCache struct {
	at       time.Time
	sessions []ResumableSession
	adapters []ResumeAdapterInfo
}

type SummaryWorkspace struct {
	Kind        workspace.Kind    `json:"kind"`
	Repo        string            `json:"repo"`
	RepoPath    string            `json:"repoPath"`
	Branch      string            `json:"branch"`
	CWD         string            `json:"cwd"`
	GitState    string            `json:"gitState,omitempty" ts:"'dirty' | 'ahead' | 'behind' | 'diverged' | 'merged' | 'synced' | 'target_missing' | 'unknown'"`
	Ahead       int               `json:"ahead" ts:"optional"`
	Behind      int               `json:"behind" ts:"optional"`
	TargetRef   string            `json:"targetRef,omitempty"`
	TargetKind  workspace.RefKind `json:"targetKind,omitempty"`
	StartCommit string            `json:"startCommit,omitempty"`
}

// SummaryProfile is the launch profile resolved for an agent. It is included
// in agent summaries so views outside the spawn flow can identify the exact
// settings the running session was created with.
type SummaryProfile struct {
	ID         string `json:"id,omitempty"`
	Model      string `json:"model,omitempty"`
	Effort     string `json:"effort,omitempty"`
	Permission string `json:"permission,omitempty"`
	Snapshot   string `json:"snapshot,omitempty"`
}

// Summary is a session as the session list shows it.
//
//ts:name SessionSummary
//ts:export
type Summary struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Agent            string           `json:"agent,omitempty"`
	Workspace        SummaryWorkspace `json:"workspace"`
	Status           session.Status   `json:"status"`
	PendingApprovals int              `json:"pendingApprovals"`
	ControlMode      string           `json:"controlMode" ts:"ControlMode"`
	// Adapter is the agent's stable adapter kind ("acp" or "pty"); it does not
	// change across an ACP↔CLI handoff. CanHandoff is true when the agent
	// supports swapping to its resumable CLI (the Chat tab's ACP/CLI switch).
	Adapter    string          `json:"adapter" ts:"'acp' | 'pty'"`
	CanHandoff bool            `json:"canHandoff"`
	Profile    *SummaryProfile `json:"profile,omitempty"`
	// WaitingOn lists this agent's open outbound asks (agent messaging);
	// OpenAsks counts inbound asks it has not answered yet.
	WaitingOn []messaging.WaitingOn `json:"waitingOn,omitempty"`
	OpenAsks  int                   `json:"openAsks,omitempty"`
	// Unlisted is true only when the agent is hidden from the messaging
	// directory (set_agent_listed), so UIs offer only listed agents as
	// message targets.
	Unlisted bool `json:"unlisted,omitempty"`
	// LinkedFrom lists the agents linked to message this one (its inbound
	// links, stored on this host); browsers draw link groups from them.
	LinkedFrom []messaging.LinkPeer `json:"linkedFrom,omitempty"`
	// ReadSeq is the highest transcript seq a user has acknowledged in any
	// Tandem UI (mark_session_read); browsers clear completed-turn
	// notifications at or below it.
	ReadSeq int64 `json:"readSeq,omitempty"`
	// ParentID and Subagent are set only on a subagent session: the Tandem id
	// of its immediate parent and its child-session state (docs/subagents.md).
	ParentID string           `json:"parentId,omitempty"`
	Subagent *SubagentSummary `json:"subagent,omitempty"`
	// Build compares the managed ACP build this session is pinned to with the
	// one a new session would get; nil for launches Tandem does not manage.
	Build *SummaryBuild `json:"build,omitempty"`
	// NameSource is how the name was chosen (store.Name*); NameSuggestion is a
	// fresh auto title offered in place of a drifted model-chosen name.
	NameSource     string `json:"nameSource,omitempty"`
	NameSuggestion string `json:"nameSuggestion,omitempty"`
	// HostID and HostName are set on sessions relayed from another host, by
	// the host relaying them.
	HostID   string `json:"hostId,omitempty"`
	HostName string `json:"hostName,omitempty"`
}

// SummaryBuild is a session's managed ACP build against the current one.
//
//ts:name SessionBuild
type SummaryBuild struct {
	// Pinned is the version the session's harness runs ("unpinned" for a
	// managed launch that predates pinning).
	Pinned string `json:"pinned"`
	// Current is the version a new session would get; empty when it cannot be
	// known without consulting the package registry.
	Current string `json:"current,omitempty"`
	// CurrentInstalled is false when moving onto Current first has to build or
	// install it.
	CurrentInstalled bool `json:"currentInstalled,omitempty"`
	Outdated         bool `json:"outdated,omitempty"`
	// UpdatesOnWake is set on an outdated session that will move onto Current
	// by itself when its harness next starts; any other outdated session moves
	// only through an explicit harness restart.
	UpdatesOnWake bool `json:"updatesOnWake,omitempty"`
}

// MessagingHooks is what the registry needs from agent messaging
// (internal/messaging). It is installed after construction because the
// messaging service itself reads the registry.
type MessagingHooks interface {
	// SummaryState returns a session's open outbound asks and its count of
	// unanswered inbound asks.
	SummaryState(sessionID string) ([]messaging.WaitingOn, int)
	// Unlisted reports whether the agent is hidden from the messaging
	// directory.
	Unlisted(sessionID string) bool
	// LinkedFrom returns the senders linked to the session.
	LinkedFrom(sessionID string) []messaging.LinkPeer
	// Watch is called for every session as it starts (including restores).
	Watch(*session.Session)
	// SessionClosed is called after a session is closed by a user, not when
	// the daemon merely shuts down.
	SessionClosed(sessionID string)
}

// SemanticSearcher finds history entries similar in meaning to a query, best
// first.
type SemanticSearcher interface {
	Search(ctx context.Context, query string, limit int) ([]store.HistorySearchHit, error)
}

// SetSemantic installs the semantic history search fused into SearchSessions.
func (r *Registry) SetSemantic(s SemanticSearcher) {
	r.messagingMu.Lock()
	r.semantic = s
	r.messagingMu.Unlock()
}

// SetMessaging installs the agent-messaging hooks. Call it before restoring
// agents so every session is watched.
func (r *Registry) SetMessaging(m MessagingHooks) {
	r.messagingMu.Lock()
	r.messaging = m
	r.messagingMu.Unlock()
}

func (r *Registry) messagingHooks() MessagingHooks {
	r.messagingMu.RLock()
	defer r.messagingMu.RUnlock()
	return r.messaging
}

// CWD returns a live agent's working directory, or "".
func (r *Registry) CWD(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cwds[id]
}

// WorkspaceEntry is one immediate file-system completion candidate. Paths are
// relative to an agent workspace, or begin with ../ when browsing its parent.
// Directory paths are distinguished so the UI can continue into them without
// having to infer their type from a trailing slash.
type WorkspaceEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

//ts:name AgentCatalogEntry
type CatalogAgent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	HasACP      bool   `json:"hasAcp"`
	HasTerminal bool   `json:"hasTerminal"`
	CanResume   bool   `json:"canResume"`
}

//ts:name AgentHarnessEntry
type CatalogHarness struct {
	ID           string   `json:"id"`
	Agent        string   `json:"agent"`
	Name         string   `json:"name"`
	ACPArgs      []string `json:"acpArgs" ts:"nonnull"`
	TerminalArgs []string `json:"terminalArgs" ts:"nonnull"`
}

//ts:name AgentCatalog
type Catalog struct {
	DefaultAgent   string           `json:"defaultAgent"`
	DefaultHarness string           `json:"defaultHarness,omitempty"`
	Agents         []CatalogAgent   `json:"agents" ts:"nonnull"`
	Harnesses      []CatalogHarness `json:"harnesses" ts:"nonnull"`
}
type SpawnOptions struct {
	Modes         json.RawMessage   `json:"modes" ts:"SessionModeState | null"`
	ConfigOptions []json.RawMessage `json:"configOptions" ts:"SessionConfigOption[]"`
}

type persistedSessionConfig struct {
	ModeID        string         `json:"modeId,omitempty"`
	ConfigOptions map[string]any `json:"configOptions,omitempty"`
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

type SessionSearchHit struct {
	EntryID   string                `json:"entryId"`
	Role      string                `json:"role,omitempty"`
	Kind      string                `json:"kind,omitempty"`
	Timestamp string                `json:"timestamp,omitempty"`
	Match     store.HistoryExcerpt  `json:"match"`
	Before    *store.HistoryExcerpt `json:"before,omitempty"`
	After     *store.HistoryExcerpt `json:"after,omitempty"`
	// Subagent titles the subagent whose transcript matched when the hit
	// is in a child of the listed session rather than in the session itself.
	Subagent string `json:"subagent,omitempty"`
	// Semantic marks a hit found by meaning; its excerpt has no highlights.
	Semantic bool `json:"semantic,omitempty"`
	// Phrase is "exact" when the entry contains the whole query verbatim and
	// "passage" when it contains a run of its words.
	Phrase store.PhraseMatch `json:"phrase,omitempty"`
}

// SessionSearchQuery is one search_sessions request.
type SessionSearchQuery struct {
	Query             string
	Limit             int
	MaxHitsPerSession int
	// TextOnly skips the semantic search, which waits on an embedder.
	TextOnly bool
}

type SessionSearchResponse struct {
	Results []SessionSearchResult
	// SemanticPending reports that a TextOnly search left out a semantic one;
	// repeating it without TextOnly may find more.
	SemanticPending bool
}

type SessionSearchResult struct {
	Session ResumableSession   `json:"session"`
	Score   float64            `json:"score"`
	Hits    []SessionSearchHit `json:"hits" ts:"nonnull"`
}
type Options struct {
	Store             *store.Store
	Config            config.Config
	Workspace         *workspace.Manager
	Factory           agentadapter.Factory
	Assets            *assets.Store
	Browser           *browser.Broker
	RingCapacity      int
	OnSession         func(*session.Session)
	OnAudioPreference func(*session.Session, bool)
	OnAudioFocus      func(*session.Session, string, bool)
	// OnSubagentsChanged runs (asynchronously) when a subagent session is
	// created, reopened, or changes title or state, so agent lists refresh.
	OnSubagentsChanged func()
	// Sandboxes runs terminals of sandboxed sessions; the Factory holds the
	// same manager for their agents.
	Sandboxes *sandbox.Manager
}

func New(o Options) (*Registry, error) {
	if o.Store == nil {
		return nil, errors.New("registry: store is required")
	}
	if o.Workspace == nil {
		o.Workspace = workspace.New(workspace.Config{WorktreesDir: o.Config.WorktreesDir, SandboxesDir: filepath.Join(o.Config.Home, "sandboxes")})
	}
	if o.Factory == nil {
		assetStore := o.Assets
		if assetStore == nil {
			var err error
			assetStore, err = assets.Open(o.Config.AssetsDir, o.Store)
			if err != nil {
				return nil, err
			}
		}
		o.Factory = DefaultFactory{Assets: assetStore, Config: o.Config, OutsideGrants: acpadapter.NewOutsideGrantRegistry()}
	}
	max, err := o.Store.MaxSessionSuffix()
	if err != nil {
		return nil, err
	}
	all, err := o.Store.AllSessions()
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, a := range all {
		known[a.ID] = true
	}
	ranks, err := initialRailRanks(o.Store)
	if err != nil {
		return nil, err
	}
	cap := o.RingCapacity
	if cap == 0 {
		cap = 1000
	}
	return &Registry{store: o.Store, config: o.Config, workspace: o.Workspace, factory: o.Factory, browser: o.Browser, sandboxes: o.Sandboxes, ring: cap, sessions: map[string]*session.Session{}, cwds: map[string]string{}, known: known, counter: max, handoffs: map[string]*sync.Mutex{}, restoring: map[string]restoringAgent{}, repinOnWake: map[string]bool{}, ranks: ranks, browserInstances: map[string]*browserInstanceList{}, defaultSources: map[string]*browser.Instance{}, browserGrants: map[string][]browser.InstanceGrant{}, onSession: o.OnSession, onAudioPreference: o.OnAudioPreference, onAudioFocus: o.OnAudioFocus, subagents: map[string]*subagentChild{}, subIndex: newSubagentIndex(all), onSubagentsChanged: o.OnSubagentsChanged}, nil
}

// initialRailRanks loads persisted rail positions and places live sessions
// that predate them above the ranked ones, newest first, matching where a
// freshly spawned session lands. Subagent sessions nest under their parent
// and never hold a rail position; ranks earlier versions gave them are dropped
// so the daemon's order never lists a child ahead of its parent.
func initialRailRanks(st *store.Store) (map[string]int64, error) {
	ranks, err := st.SessionRailRanks()
	if err != nil {
		return nil, err
	}
	live, err := st.LiveSessions()
	if err != nil {
		return nil, err
	}
	assigned := map[string]int64{}
	for _, rec := range live { // oldest first
		var spec struct {
			Subagent *agentadapter.SubagentSpec `json:"subagent"`
		}
		if json.Unmarshal(rec.Spec, &spec) == nil && spec.Subagent != nil {
			delete(ranks, rec.ID)
			continue
		}
		if _, ok := ranks[rec.ID]; ok {
			continue
		}
		ranks[rec.ID] = topRank(ranks)
		assigned[rec.ID] = ranks[rec.ID]
	}
	if len(assigned) > 0 {
		slog.Info("assigned sessions rail ranks to unranked live sessions", "count", len(assigned))
		if err := st.SetSessionRailRanks(assigned); err != nil {
			return nil, err
		}
	}
	return ranks, nil
}

// topRank is a rank that sorts above every rank in ranks.
func topRank(ranks map[string]int64) int64 {
	top := int64(0)
	first := true
	for _, rank := range ranks {
		if first || rank < top {
			top, first = rank, false
		}
	}
	if first {
		return 0
	}
	return top - 1
}

// placeAtTop gives a session that has no rail position one above every
// other session. Restored sessions keep their persisted position.
func (r *Registry) placeAtTop(id string) {
	r.mu.Lock()
	if _, ok := r.ranks[id]; ok {
		r.mu.Unlock()
		return
	}
	rank := topRank(r.ranks)
	r.ranks[id] = rank
	r.mu.Unlock()
	if err := r.store.SetSessionRailRanks(map[string]int64{id: rank}); err != nil {
		slog.Warn("persist new session rail rank failed", "session_id", id, "rank", rank, "err", err)
	}
}

// railOrderLocked lists live top-level sessions in rail order; subagent
// sessions have no rail position of their own. r.mu must be held.
func (r *Registry) railOrderLocked() []string {
	ids := make([]string, 0, len(r.sessions)+len(r.restoring))
	for id, s := range r.sessions {
		if s.Spec.Subagent == nil {
			ids = append(ids, id)
		}
	}
	// Agents still restoring keep their place so a reorder during startup
	// does not collide with their persisted ranks.
	for id, pending := range r.restoring {
		if pending.spec.Subagent == nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return railLess(r.ranks, ids[i], ids[j]) })
	return ids
}

func railLess(ranks map[string]int64, a, b string) bool {
	ra, aok := ranks[a]
	rb, bok := ranks[b]
	if aok != bok {
		return aok // unranked sessions are transient; keep them below ranked ones
	}
	if ra != rb {
		return ra < rb
	}
	return a < b
}

// Reorder moves a live session to just before (or after) another in the
// shared sessions rail and persists the whole resulting order.
func (r *Registry) Reorder(id, targetID string, after bool) error {
	if id == targetID {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s == nil {
		return errors.New("no such live agent")
	} else if s.Spec.Subagent != nil {
		return errors.New("subagent sessions follow their parent")
	}
	if s := r.sessions[targetID]; s == nil {
		return errors.New("no such live reorder target")
	} else if s.Spec.Subagent != nil {
		return errors.New("subagent sessions follow their parent")
	}
	order := r.railOrderLocked()
	out := make([]string, 0, len(order))
	for _, other := range order {
		if other == id {
			continue
		}
		if other == targetID && !after {
			out = append(out, id)
		}
		out = append(out, other)
		if other == targetID && after {
			out = append(out, id)
		}
	}
	ranks := make(map[string]int64, len(out))
	for i, other := range out {
		ranks[other] = int64(i)
	}
	if err := r.store.SetSessionRailRanks(ranks); err != nil {
		return err
	}
	for other, rank := range ranks {
		r.ranks[other] = rank
	}
	slog.Info("reordered sessions rail", "session_id", id, "target_id", targetID, "after", after, "position", ranks[id], "count", len(out))
	return nil
}

func (r *Registry) SetAudioEnabled(id string, enabled bool) error {
	s := r.Get(id)
	if s == nil {
		return errors.New("no such live agent")
	}
	if err := r.store.SetSessionAudioEnabled(id, enabled, s.Log.Head()); err != nil {
		return err
	}
	s.Record(audioPreferenceEvent{Enabled: enabled})
	if enabled && r.onAudioPreference != nil {
		r.onAudioPreference(s, true)
	}
	return nil
}

// SetAudioFocus marks whether one connected browser is actively viewing an
// agent's chat. Focus is intentionally connection-scoped and never persisted.
func (r *Registry) SetAudioFocus(id, clientID string, focused bool) error {
	s := r.Get(id)
	if s == nil {
		return errors.New("no such live agent")
	}
	if r.onAudioFocus != nil {
		r.onAudioFocus(s, clientID, focused)
	}
	return nil
}

// Get returns the live agent, waiting first if its startup restore is still
// in flight so callers never mistake a restoring agent for a missing one.
func (r *Registry) Get(id string) *session.Session {
	r.awaitRestore(id)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessions[id]
}
func (r *Registry) List() []*session.Session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*session.Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s)
	}
	return out
}

func (r *Registry) Summaries(ctx context.Context) []Summary {
	r.mu.RLock()
	type item struct {
		s   *session.Session
		cwd string
	}
	items := make([]item, 0, len(r.sessions))
	for id, s := range r.sessions {
		items = append(items, item{s, r.cwds[id]})
	}
	// An agent still being restored is listed from its durable row so the
	// client's list is complete while the daemon finishes relaunching it.
	restoring := make([]restoringAgent, 0, len(r.restoring))
	for id, pending := range r.restoring {
		// restoreOne publishes the live session before its worker removes the
		// restoring entry. Prefer the live summary during that overlap.
		if r.sessions[id] != nil {
			slog.Debug("session summary using live session during restore overlap", "session_id", id)
			continue
		}
		restoring = append(restoring, pending)
	}
	r.mu.RUnlock()
	reqs := make([]gitStateRequest, 0, len(items)+len(restoring))
	for _, item := range items {
		reqs = append(reqs, gitStateRequest{id: item.s.ID, cwd: item.cwd, ws: item.s.Spec.Workspace})
	}
	for _, pending := range restoring {
		reqs = append(reqs, gitStateRequest{id: pending.rec.ID, cwd: pending.rec.CWD, ws: pending.spec.Workspace})
	}
	states := r.gitStates(ctx, reqs)
	out := make([]Summary, 0, len(items)+len(restoring))
	currents := map[string]*runtimeinstall.CurrentBuild{}
	for _, item := range items {
		s := item.s
		summary := r.summary(s.ID, s.DisplayName(), s.Spec, item.cwd, states[s.ID], s.Status(), len(s.PendingApprovals()), s.ControlMode())
		summary.NameSource, summary.NameSuggestion = r.nameInfo(s.ID)
		summary.Build = r.buildSummary(s.ID, s.Spec, s.Distribution(), currents)
		out = append(out, summary)
	}
	for _, pending := range restoring {
		summary := r.summary(pending.rec.ID, pending.rec.Name, pending.spec, pending.rec.CWD, states[pending.rec.ID], session.Status(pending.rec.Status), 0, session.ControlTranscript)
		summary.NameSource = pending.rec.NameSource
		var pinned *agentadapter.Distribution
		if pending.spec.ResolvedLaunch != nil {
			pinned = pending.spec.ResolvedLaunch.Distribution
		}
		summary.Build = r.buildSummary(pending.rec.ID, pending.spec, pinned, currents)
		out = append(out, summary)
	}
	r.mu.RLock()
	sort.Slice(out, func(i, j int) bool { return railLess(r.ranks, out[i].ID, out[j].ID) })
	r.mu.RUnlock()
	return out
}

// buildSummary compares a session's pinned managed ACP build with the current
// one. currents memoizes the current build per agent for one Summaries pass, so
// a rail of many sessions reads config.yml and the lockfile once per agent.
func (r *Registry) buildSummary(id string, spec agentadapter.Spec, pinned *agentadapter.Distribution, currents map[string]*runtimeinstall.CurrentBuild) *SummaryBuild {
	if spec.Adapter != "acp" || spec.Subagent != nil || !managedLaunch(spec) {
		return nil
	}
	current, seen := currents[spec.Agent]
	if !seen {
		build, ok, err := runtimeinstall.CurrentDistribution(r.config, spec.Agent)
		if err != nil {
			// Summaries are recomputed on every rail refresh; one broken
			// config.yml would otherwise flood the log.
			slog.Debug("could not read the current managed ACP build", "agent", spec.Agent, "error", err)
		}
		if ok {
			current = &build
		}
		currents[spec.Agent] = current
	}
	out := &SummaryBuild{Pinned: distributionVersion(pinned)}
	if current == nil {
		return out
	}
	out.Current, out.CurrentInstalled, out.Outdated = current.Version, current.Installed, current.Outdated(pinned)
	if out.Outdated {
		r.mu.RLock()
		out.UpdatesOnWake = r.repinOnWake[id]
		r.mu.RUnlock()
	}
	return out
}

// managedLaunch reports whether spec launches its agent's Tandem-managed ACP
// package, the only kind of launch a distribution can be repinned under.
func managedLaunch(spec agentadapter.Spec) bool {
	return spec.ResolvedLaunch != nil && spec.ResolvedLaunch.ACP != nil &&
		runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args)
}

func (r *Registry) summary(id, name string, spec agentadapter.Spec, cwd string, state workspace.GitState, status session.Status, pendingApprovals int, controlMode string) Summary {
	ws := spec.Workspace
	repoPath, repo, branch := ws.Repo, filepath.Base(ws.Repo), ws.Branch
	if ws.Kind == workspace.KindExisting {
		repoPath, repo, branch = ws.CWD, filepath.Base(ws.CWD), ""
	}
	if ws.Kind == workspace.KindSandbox {
		repoPath, repo, branch = "", "sandbox "+ws.Sandbox, ""
	}
	agent := spec.Agent
	if agent == "" {
		agent = r.config.ACP.Default
	}
	summary := Summary{ID: id, Name: name, Agent: agent, Status: status, PendingApprovals: pendingApprovals, ControlMode: controlMode, Adapter: spec.Adapter, CanHandoff: canHandoff(spec), ReadSeq: r.read.get(id)}
	if m := r.messagingHooks(); m != nil {
		summary.WaitingOn, summary.OpenAsks = m.SummaryState(id)
		summary.Unlisted = m.Unlisted(id)
		summary.LinkedFrom = m.LinkedFrom(id)
	}
	if p := spec.Profile; p != nil {
		summary.Profile = &SummaryProfile{ID: p.ID, Model: p.Model, Effort: p.Effort, Permission: p.Permission, Snapshot: p.Snapshot}
	}
	if link := spec.Subagent; link != nil {
		summary.ParentID = link.ParentID
		summary.Subagent = r.subagentSummary(id, link)
	}
	summary.Workspace = SummaryWorkspace{Kind: ws.Kind, Repo: repo, RepoPath: repoPath, Branch: branch, CWD: cwd, GitState: state.Status, Ahead: state.Ahead, Behind: state.Behind, TargetRef: state.TargetRef}
	if ws.Integration != nil {
		summary.Workspace.TargetKind = ws.Integration.Kind
		if summary.Workspace.TargetRef == "" {
			summary.Workspace.TargetRef = ws.Integration.Ref
		}
	}
	if ws.Source != nil {
		summary.Workspace.StartCommit = ws.Source.Commit
	}
	return summary
}

func (r *Registry) ListDirs(ctx context.Context) ([]workspace.RepoInfo, error) {
	r.mu.RLock()
	repos := make(map[string]bool, len(r.sessions))
	for _, s := range r.sessions {
		if s.Spec.Workspace.Kind == workspace.KindSandbox {
			continue
		}
		p := s.Spec.Workspace.Repo
		if s.Spec.Workspace.Kind == workspace.KindExisting {
			p = s.Spec.Workspace.CWD
		}
		if abs, err := filepath.Abs(p); err == nil {
			repos[abs] = true
		}
	}
	r.mu.RUnlock()
	return workspace.ListRepos(ctx, r.config.ProjectRoots, r.config.DirScanDepth, func(p string) bool { abs, _ := filepath.Abs(p); return repos[abs] })
}

// ListWorkspaceEntries returns the direct children of dir in a live agent's
// workspace, its immediate parent, or the daemon user's home directory. The
// workspacefs boundary protects each root from path and symlink escapes even
// though this is a browser-facing convenience API.
func (r *Registry) ListWorkspaceEntries(ctx context.Context, id, dir string) ([]WorkspaceEntry, error) {
	r.awaitRestore(id)
	r.mu.RLock()
	_, found := r.sessions[id]
	cwd := r.cwds[id]
	r.mu.RUnlock()
	if !found || cwd == "" {
		return nil, errors.New("no such live agent")
	}
	return ListDirEntries(ctx, cwd, dir)
}

// ListDirEntries returns the direct children of dir resolved against cwd,
// its immediate parent, or the daemon user's home directory, under the same
// rules as ListWorkspaceEntries. Quick send uses it with a paddler's
// workspace, which has no live session to name.
func ListDirEntries(ctx context.Context, cwd, dir string) ([]WorkspaceEntry, error) {
	// This browser protocol is deliberately relative even though workspacefs can
	// safely accept an absolute path within the root. Keeping the public result
	// relative makes it directly insertable as an @ mention and prevents a
	// malformed client request from changing that contract. A single leading
	// "../" opts into the workspace's immediate parent, and "~/" opts into the
	// daemon user's home directory; neither can escape its selected root.
	if filepath.IsAbs(dir) {
		return nil, errors.New("workspace path must be relative")
	}
	root, fsDir := cwd, ""
	if dir == "~" || strings.HasPrefix(dir, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("find user home directory: %w", err)
		}
		root = home
		fsDir = strings.TrimPrefix(dir, "~")
		fsDir = strings.TrimPrefix(fsDir, string(filepath.Separator))
		fsDir = filepath.Clean(fsDir)
		if fsDir == "." {
			fsDir = ""
		}
		if fsDir == ".." || strings.HasPrefix(fsDir, ".."+string(filepath.Separator)) {
			return nil, errors.New("home path escapes its root")
		}
		dir = "~"
		if fsDir != "" {
			dir = filepath.Join(dir, fsDir)
		}
	} else {
		dir = filepath.Clean(dir)
		if dir == "." {
			dir = ""
		}
		fsDir = dir
	}
	if dir == ".." {
		root, fsDir = filepath.Dir(cwd), ""
	} else if strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
		root, fsDir = filepath.Dir(cwd), strings.TrimPrefix(dir, ".."+string(filepath.Separator))
		if fsDir == ".." || strings.HasPrefix(fsDir, ".."+string(filepath.Separator)) {
			return nil, errors.New("workspace path escapes its parent")
		}
	}
	fsys, err := workspacefs.Open(root)
	if err != nil {
		return nil, err
	}
	defer fsys.Close()
	entries, err := fsys.ReadDir(fsDir)
	if err != nil {
		return nil, err
	}
	result := make([]WorkspaceEntry, 0, len(entries))
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		// Git internals are not useful prompt references and can be enormous.
		if entry.Name() == ".git" {
			continue
		}
		result = append(result, WorkspaceEntry{
			Path:  filepath.ToSlash(filepath.Join(dir, entry.Name())),
			IsDir: entry.IsDir(),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return strings.ToLower(result[i].Path) < strings.ToLower(result[j].Path)
	})
	return result, nil
}

func (r *Registry) ListGitRefs(ctx context.Context, repo string) ([]workspace.GitRefInfo, error) {
	refs, err := workspace.ListGitRefs(ctx, repo)
	if err != nil {
		return nil, err
	}
	repoRoot, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	rows, err := r.store.AllSessions()
	if err != nil {
		return nil, err
	}
	byBranch := make(map[string]workspace.GitRefTandem)
	for _, row := range rows {
		var spec agentadapter.Spec
		if json.Unmarshal(row.Spec, &spec) != nil || spec.Workspace.Kind != workspace.KindWorktree || spec.Workspace.Branch == "" {
			continue
		}
		storedRoot, absErr := filepath.Abs(spec.Workspace.Repo)
		if absErr != nil || storedRoot != repoRoot {
			continue
		}
		ref := "refs/heads/" + spec.Workspace.Branch
		if _, exists := byBranch[ref]; exists {
			continue
		}
		meta := workspace.GitRefTandem{SessionID: row.ID, SessionName: row.Name, Live: r.Get(row.ID) != nil, Closed: row.ClosedAt != nil}
		if integration := spec.Workspace.Integration; integration != nil {
			meta.IntegrationRef, meta.IntegrationKind = integration.Ref, integration.Kind
		}
		byBranch[ref] = meta
	}
	for i := range refs {
		if meta, ok := byBranch[refs[i].Ref]; ok {
			copy := meta
			refs[i].Tandem = &copy
		}
	}
	return refs, nil
}

// OpenUserShell lazily spawns the user's escape-hatch shell (Terminal tab) in
// the agent's worktree. It runs independently of the agent adapter, so it is
// unaffected by ACP↔CLI handoffs.
func (r *Registry) OpenUserShell(id string, cols, rows uint16) error {
	r.awaitRestore(id)
	r.mu.RLock()
	s, cwd := r.sessions[id], r.cwds[id]
	r.mu.RUnlock()
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if ws := s.Spec.Workspace; ws.Kind == workspace.KindSandbox {
		return s.OpenUserShellCommand(func() ([]string, []string, error) {
			cmd, err := sandboxCommand(r.sandboxes, ws, id, cwd, []string{"/bin/sh", "-c", "command -v bash >/dev/null && exec bash; exec sh"}, nil, true)
			return cmd.Argv(), cmd.Env, err
		}, cols, rows)
	}
	return s.OpenUserShell(cwd, cols, rows)
}

// OpenAuthTerminal runs the agent's terminal sign-in method in the session's
// Terminal tab (ACP auth methods; see session.OpenAuthTerminal).
func (r *Registry) OpenAuthTerminal(ctx context.Context, id, methodID string, cols, rows uint16) error {
	r.awaitRestore(id)
	r.mu.RLock()
	s, cwd := r.sessions[id], r.cwds[id]
	r.mu.RUnlock()
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	return s.OpenAuthTerminal(ctx, cwd, methodID, cols, rows)
}

// ClosePreview reports what closing an agent would discard. It returns nil
// when no open session (live or durable) remains under id: closing it is a
// no-op.
func (r *Registry) ClosePreview(ctx context.Context, id string) (*workspace.ClosePreview, error) {
	r.awaitRestore(id)
	r.mu.RLock()
	s, cwd := r.sessions[id], r.cwds[id]
	r.mu.RUnlock()
	var ws workspace.Workspace
	if s != nil {
		ws = s.Spec.Workspace
	} else {
		// A durable row whose ACP child could not be restored is still
		// closable (see Close), and its worktree still deserves a preview.
		rec, err := r.store.Session(id)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return nil, nil
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, fmt.Errorf("decode orphaned agent workspace: %w", err)
		}
		ws, cwd = spec.Workspace, rec.CWD
		if _, err := os.Stat(cwd); errors.Is(err, os.ErrNotExist) {
			slog.Info("close preview for orphaned session with missing workspace", "session_id", id, "cwd", cwd)
			return &workspace.ClosePreview{Kind: ws.Kind}, nil
		}
	}
	preview, err := r.workspace.ClosePreview(ctx, cwd, ws)
	if err != nil {
		return nil, err
	}
	preview.Cohabitants = r.Cohabitants(cwd, id)
	return &preview, nil
}

func (r *Registry) Diff(ctx context.Context, id string) (*workspace.Diff, error) {
	s := r.Get(id)
	if s == nil {
		return nil, fmt.Errorf("no such agent: %s", id)
	}
	r.mu.RLock()
	cwd := r.cwds[id]
	r.mu.RUnlock()
	diff, err := r.workspace.Diff(ctx, cwd, s.Spec.Workspace)
	return &diff, err
}

func (r *Registry) AgentCatalog() Catalog {
	c := Catalog{DefaultAgent: r.config.ACP.Default, DefaultHarness: r.config.DefaultHarness, Agents: make([]CatalogAgent, 0, len(r.config.Agents)), Harnesses: make([]CatalogHarness, 0, len(r.config.Harnesses))}
	for id, a := range r.config.Agents {
		c.Agents = append(c.Agents, CatalogAgent{ID: id, Name: a.Name, HasACP: a.ACP != nil, HasTerminal: a.Terminal != nil, CanResume: a.Terminal != nil && len(a.Terminal.Args) > 0})
	}
	for id, h := range r.config.Harnesses {
		c.Harnesses = append(c.Harnesses, CatalogHarness{ID: id, Agent: h.Agent, Name: h.Name, ACPArgs: append([]string{}, h.ACPArgs...), TerminalArgs: append([]string{}, h.TerminalArgs...)})
	}
	sort.Slice(c.Agents, func(i, j int) bool { return c.Agents[i].ID < c.Agents[j].ID })
	sort.Slice(c.Harnesses, func(i, j int) bool { return c.Harnesses[i].ID < c.Harnesses[j].ID })
	return c
}

// probeSpawnOptions starts an ACP session without registering an agent or
// provisioning a workspace, reads its modes and config options, and always
// tears the probe process down. SpawnOptions caches its results.
func (r *Registry) probeSpawnOptions(ctx context.Context, spec agentadapter.Spec) (SpawnOptions, error) {
	a, err := r.factory.Start(ctx, agentadapter.StartRequest{SessionID: "spawn-options-" + spec.Agent, CWD: spec.Workspace.CWD, Spec: spec})
	if err != nil {
		return SpawnOptions{}, err
	}
	defer a.Close(context.Background())
	provider, ok := a.(interface {
		SessionState() acpadapter.SessionState
	})
	if !ok {
		return SpawnOptions{}, errors.New("adapter does not expose spawn options")
	}
	state := provider.SessionState()
	modes := state.Modes
	if len(modes) == 0 {
		modes = json.RawMessage("null")
	}
	options := state.ConfigOptions
	if options == nil {
		options = []json.RawMessage{}
	}
	return SpawnOptions{Modes: modes, ConfigOptions: options}, nil
}
func (r *Registry) ActiveTurnCount() int {
	n := 0
	for _, s := range r.List() {
		if s.ActiveTurn() {
			n++
		}
	}
	return n
}
func (r *Registry) nextName(desired string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if desired == "" {
		r.counter++
		desired = fmt.Sprintf("%s-%d", nameWords[(r.counter-1)%len(nameWords)], r.counter)
	}
	candidate := desired
	for i := 2; r.known[candidate]; i++ {
		candidate = fmt.Sprintf("%s-%d", desired, i)
	}
	r.known[candidate] = true
	return candidate
}
func (r *Registry) releaseKnown(id string) { r.mu.Lock(); delete(r.known, id); r.mu.Unlock() }

func (r *Registry) Rename(sessionID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	if len([]rune(name)) > 80 {
		return errors.New("agent name cannot exceed 80 characters")
	}
	s := r.Get(sessionID)
	if s == nil {
		return errors.New("no such agent")
	}
	// Under titles.mu so an in-flight auto title cannot land after this.
	r.titles.mu.Lock()
	defer r.titles.mu.Unlock()
	if err := r.store.SetSessionName(sessionID, name, store.NameUser); err != nil {
		return err
	}
	s.SetDisplayName(name)
	if st := r.titles.sessions[sessionID]; st != nil {
		st.source, st.suggestion = store.NameUser, ""
	}
	slog.Info("agent renamed", "session_id", sessionID)
	return nil
}

func (r *Registry) resolve(spec agentadapter.Spec) (agentadapter.Spec, error) {
	if spec.Adapter == "" {
		spec.Adapter = "acp"
	}
	if spec.Adapter != "acp" && spec.Adapter != "pty" {
		return spec, fmt.Errorf("unknown adapter: %s", spec.Adapter)
	}
	// A harness on the host would load the project settings a sandboxed agent
	// left there.
	if spec.Workspace.Kind == workspace.KindExisting && r.workspace.InSandbox(spec.Workspace.CWD) {
		return spec, fmt.Errorf("a sandbox's files cannot be used as a host workspace: %s", spec.Workspace.CWD)
	}
	if spec.ResolvedLaunch != nil {
		return spec, nil
	}
	harnessID := spec.Harness
	if harnessID == "" && spec.Agent == "" {
		harnessID = r.config.DefaultHarness
	}
	h, hasHarness := r.config.Harnesses[harnessID]
	if harnessID != "" && !hasHarness {
		return spec, fmt.Errorf("unknown harness: %s", harnessID)
	}
	agent := spec.Agent
	if agent == "" && hasHarness {
		agent = h.Agent
	}
	if agent == "" {
		agent = r.config.ACP.Default
	}
	def, ok := r.config.Agents[agent]
	if !ok {
		return spec, fmt.Errorf("unknown agent: %s", agent)
	}
	if hasHarness && h.Agent != agent {
		return spec, fmt.Errorf("harness %s belongs to agent %s", harnessID, h.Agent)
	}
	resolved := &agentadapter.ResolvedLaunch{Agent: agent}
	launch := def.ACP
	if r.config.ACP.Override != nil {
		launch = r.config.ACP.Override
	}
	if launch != nil {
		resolved.ACP = &agentadapter.Launch{Cmd: launch.Cmd, Args: append(append(append([]string{}, launch.Args...), h.ACPArgs...), spec.ACPArgs...), Env: launch.Env, FSReadDisabled: launch.FSReadDisabled, FSWriteDisabled: launch.FSWriteDisabled}
		if launch.Meta != nil {
			resolved.ACP.ParentToolCallIDPath = launch.Meta.ParentToolCallIDPath
		}
	}
	if def.Terminal != nil {
		resolved.Terminal = &agentadapter.TerminalLaunch{Cmd: def.Terminal.Cmd, StartArgs: append(append(append([]string{}, def.Terminal.StartArgs...), h.TerminalArgs...), spec.TerminalArgs...), ResumeArgs: append(append(append([]string{}, def.Terminal.Args...), h.TerminalArgs...), spec.TerminalArgs...), Env: def.Terminal.Env}
	}
	if spec.Adapter == "acp" && resolved.ACP == nil {
		return spec, fmt.Errorf("agent %s has no ACP launch configured", agent)
	}
	if spec.Adapter == "pty" && resolved.Terminal == nil {
		return spec, fmt.Errorf("agent %s has no terminal launch configured", agent)
	}
	spec.Agent, spec.Harness, spec.ResolvedLaunch = agent, harnessID, resolved
	return spec, nil
}

func expand(args []string, id, name, cwd, externalSessionID string) []string {
	out := append([]string{}, args...)
	for i := range out {
		out[i] = strings.NewReplacer("{cwd}", cwd, "{agentId}", id, "{agentName}", name, "{sessionId}", externalSessionID).Replace(out[i])
	}
	return out
}

func (r *Registry) Spawn(ctx context.Context, spec agentadapter.Spec) (*session.Session, error) {
	nameSource := store.NameGenerated
	if spec.Name != "" {
		nameSource = store.NameFixed
	}
	return r.spawn(ctx, spec, nameSource)
}

// spawn starts spec; nameSource is how a non-empty spec.Name was chosen
// (store.NameGenerated marks it a placeholder the auto-titler may replace).
func (r *Registry) spawn(ctx context.Context, spec agentadapter.Spec, nameSource string) (*session.Session, error) {
	var err error
	spec, err = r.resolve(spec)
	if err != nil {
		return nil, err
	}
	if spec.Adapter == "acp" && spec.ResolvedLaunch.Distribution == nil {
		progress.Report(ctx, "Checking "+spec.Agent+" agent runtime install…")
		if err := r.resolveManagedDistribution(ctx, &spec); err != nil {
			return nil, fmt.Errorf("provision agent %s: %w", spec.Agent, err)
		}
	}
	// Rendered before anything is provisioned so a bad source id fails the
	// spawn outright rather than leaving a worktree behind. It is deliberately
	// not folded into spec.Task: the transcript can be large, and the spec is
	// re-marshalled into the agent row on every restore.
	var handoff handoffSnapshot
	if spec.HandoffFrom != "" {
		progress.Report(ctx, "Preparing hand-off transcript…")
		if handoff, err = r.prepareHandoff(ctx, spec.HandoffFrom, spec.HandoffMode); err != nil {
			return nil, err
		}
	}
	if spec.Name == "" && handoff.SourceSessionID != "" {
		spec.Name, nameSource = handoffName(handoff, spec.Agent)
	}
	name := r.nextName(spec.Name)
	id := name
	progress.Report(ctx, "Preparing workspace…")
	provisioned, err := r.provisionOrJoin(ctx, spec.Workspace, name)
	if err != nil {
		r.releaseKnown(id)
		return nil, err
	}
	spec.Name = name
	spec.Workspace = provisioned.Workspace
	if t := spec.ResolvedLaunch.Terminal; t != nil {
		t.StartArgs = expand(t.StartArgs, id, name, provisioned.CWD, "")
	}
	project := spec.Workspace.Repo
	if project == "" {
		project = provisioned.CWD
	}
	r.applyProfile(id, project, &spec)
	r.applyPaddlerBrowser(id, &spec)
	raw, err := json.Marshal(spec)
	if err != nil {
		r.rollback(ctx, spec.Workspace, provisioned)
		r.releaseKnown(id)
		return nil, err
	}
	rec := store.Session{ID: id, Name: name, NameSource: nameSource, Spec: raw, CWD: provisioned.CWD, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err = r.store.UpsertSession(rec); err != nil {
		r.rollback(ctx, spec.Workspace, provisioned)
		r.releaseKnown(id)
		return nil, err
	}
	if spec.HandoffFrom != "" {
		r.recordOrigin(id, lineage.Source{Kind: lineage.Handoff, Session: spec.HandoffFrom})
	} else {
		r.recordOrigin(id, lineage.From(ctx))
	}
	if handoff.SourceSessionID != "" {
		received, encodeErr := eventlog.Encode(handoffReceivedEvent{
			SourceSessionID: handoff.SourceSessionID, CutoffSeq: handoff.CutoffSeq, Mode: handoff.Mode,
			RendererVersion: 2, SourceWasActive: handoff.SourceWasActive, Delegations: handoff.Delegations,
		})
		if encodeErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.releaseKnown(id)
			return nil, encodeErr
		}
		destinationLog, logErr := eventlog.New(id, r.store, r.ring)
		if logErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.releaseKnown(id)
			return nil, logErr
		}
		if _, appendErr := destinationLog.Append(received); appendErr != nil {
			_ = r.store.DeleteSession(id)
			r.rollback(ctx, spec.Workspace, provisioned)
			r.releaseKnown(id)
			slog.Error("persist destination handoff provenance", "destination_session_id", id, "source_session_id", handoff.SourceSessionID, "error", appendErr)
			return nil, fmt.Errorf("persist hand-off provenance: %w", appendErr)
		}
	}
	s, err := r.start(ctx, rec, spec, "")
	if err != nil {
		if deleteErr := r.store.DeleteSession(id); deleteErr != nil {
			err = errors.Join(err, ErrSpawnRollback, deleteErr)
		}
		r.rollback(ctx, spec.Workspace, provisioned)
		r.releaseKnown(id)
		return nil, err
	}
	if handoff.SourceSessionID != "" {
		slog.Info("handoff destination started", "destination_session_id", s.ID, "source_session_id", handoff.SourceSessionID, "cutoff_seq", handoff.CutoffSeq, "mode", handoff.Mode, "delegations_total", handoff.Delegations.Total(), "delegations_running", handoff.Delegations.Running, "delegations_unresolved", handoff.Delegations.Unresolved)
	}
	if prompt := firstPrompt(sessionPreamble(spec), handoff.Text, spec.Task); prompt != "" {
		go s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: prompt}})
	}
	return s, nil
}

// recordOrigin records who started a session. A session is worth more than
// its lineage, so a failure is only logged.
func (r *Registry) recordOrigin(sessionID string, src lineage.Source) {
	log := slog.With("session_id", sessionID, "kind", src.Kind, "host", src.Host, "from", src.Agent, "from_session", src.Session, "thread_id", src.ThreadID, "message_id", src.MessageID)
	if err := r.store.SetSessionOrigin(sessionID, src); err != nil {
		log.Error("session origin not recorded", "error", err)
		return
	}
	log.Info("session origin recorded")
}

// resolveManagedDistribution makes every new ACP process use the distribution
// currently selected in the managed-adapter lockfile. This includes ephemeral
// spawn-option probes: querying a legacy shared node_modules tree can otherwise
// show a stale model/mode list even though the subsequent session launches on
// the adapter installed by the updater. A re-pinned fork that is not built yet
// does not hold the spawn: it starts on the installed build while the new one
// builds in the background (runtimeinstall.ResolveManaged).
func (r *Registry) resolveManagedDistribution(ctx context.Context, spec *agentadapter.Spec) error {
	if spec.Adapter != "acp" || spec.ResolvedLaunch == nil || spec.ResolvedLaunch.Distribution != nil {
		return nil
	}
	if spec.ResolvedLaunch.ACP == nil || !runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args) {
		return nil
	}
	distribution, err := runtimeinstall.ResolveManaged(ctx, r.config, spec.Agent, os.Stderr)
	if err != nil {
		return err
	}
	if distribution == nil {
		return nil
	}
	entry, ok := runtimeinstall.EntryPoint(spec.Agent, distribution)
	if !ok || spec.ResolvedLaunch.ACP == nil || len(spec.ResolvedLaunch.ACP.Args) == 0 {
		return fmt.Errorf("managed agent %s has no replaceable ACP entry point", spec.Agent)
	}
	slog.Info("resolved managed ACP distribution", "agent", spec.Agent,
		"version", distribution.Version, "source", distribution.Source, "path", distribution.Path)
	spec.ResolvedLaunch.Distribution = distribution
	spec.ResolvedLaunch.ACP.Args[0] = entry
	return nil
}

const tandemSessionPreamble = "## Tandem session\n\n" +
	"You are in a Tandem-managed session. Repository automations are TypeScript in `.tandem/scripts/`, " +
	"run through the `tandem-scripts` MCP; a human must approve new grants and schedules. For a user-requested " +
	"repo-local skill, keep one canonical `skills/<name>/` directory with shared agent bridges. Start with " +
	"`agent-docs/README.md` for concise guidance and links to deeper documentation. The `tandem-messages` MCP " +
	"lets you message other agents over human-granted links: `messages_directory` discovers them (refer to an " +
	"agent as `@session:host/name`, e.g. `@session:bifrost/api-worker`) and `messages_request_link` asks a human for access. " +
	"The `tandem-artifacts` MCP publishes rendered HTML artifacts the user can preview, open, and download, and " +
	"revises existing ones (`artifact_list`, `artifact_read`, then `artifact_publish` with `artifactId`): " +
	"call `artifact_docs` before your first `artifact_publish`. " +
	"If this is a standing paddler session, use `tandem-paddlers` memory tools (`memory_add`, `memory_patch`, `memory_remove`) to record durable learning."

const sandboxSessionPreamble = "## Tandem session\n\n" +
	"You are in a sandboxed Tandem session: a container without a network of its own. HTTPS reaches only hosts the operator allowed, " +
	"through the configured proxy. If the `tandem-sandbox` MCP is present, `access_list` and `access_request` get you access to SSH targets. " +
	"If the `tandem-artifacts` MCP is present, it publishes static HTML documents for the user: call `artifact_docs` first. " +
	"Files outside your home and working directory are read-only or discarded."

func sessionPreamble(spec agentadapter.Spec) string {
	if spec.Workspace.Kind == workspace.KindSandbox {
		return sandboxSessionPreamble
	}
	return tandemSessionPreamble
}

// firstPrompt prefixes the first real user turn with Tandem-specific guidance,
// then combines a hand-off transcript with the task the user typed at spawn.
// The user's own instruction remains last so it reads as the live ask rather
// than as part of the handed-off history.
func firstPrompt(preamble, handoffText, task string) string {
	var prompt string
	if handoffText == "" {
		if task != "" {
			prompt = "## User task\n\n" + task
		}
	} else if task == "" {
		prompt = handoffText
	} else {
		prompt = handoffText + "\n\n## New instruction from the user\n\n" + task
	}
	if prompt == "" {
		return ""
	}
	return preamble + "\n\n" + prompt
}

func (r *Registry) start(ctx context.Context, rec store.Session, spec agentadapter.Spec, resume string, captureReplay ...bool) (*session.Session, error) {
	capture := len(captureReplay) > 0 && captureReplay[0]
	return r.startWith(ctx, rec, spec, agentadapter.StartRequest{ResumeSessionID: resume, CaptureReplay: capture})
}

// startWith launches rec's adapter. req supplies only the launch mode
// (resume, replay capture, fork); paddler, workspace, spec, and log are
// filled in from rec and spec.
func (r *Registry) startWith(ctx context.Context, rec store.Session, spec agentadapter.Spec, req agentadapter.StartRequest) (*session.Session, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	a, err := r.launch(ctx, &rec, &spec, log, req)
	if err != nil {
		return nil, err
	}
	s, err := session.NewWithStatus(rec.ID, rec.Name, spec, a, log, session.Status(rec.Status))
	if err != nil {
		a.Close(ctx)
		return nil, err
	}
	if err := r.register(ctx, rec, s); err != nil {
		return nil, err
	}
	if sid := s.ExternalSessionID(); sid != "" {
		_ = r.store.SetExternalSessionID(rec.ID, sid)
	}
	return s, nil
}

// launch starts rec's adapter on log and applies its persisted session
// config, recovering that config from the log (and recording it on rec and
// spec) when the spec predates persisting it.
func (r *Registry) launch(ctx context.Context, rec *store.Session, spec *agentadapter.Spec, log *eventlog.Log, req agentadapter.StartRequest) (agentadapter.Adapter, error) {
	var err error
	if len(spec.SessionConfig) == 0 {
		if recovered := recoverSessionConfig(log); len(recovered) > 0 {
			spec.SessionConfig = recovered
			rec.Spec, err = json.Marshal(spec)
			if err != nil {
				return nil, err
			}
			if err = r.store.UpsertSession(*rec); err != nil {
				return nil, err
			}
		}
	}
	req.SessionID, req.CWD, req.Spec, req.Log = rec.ID, rec.CWD, *spec, log
	if spec.Adapter == "acp" {
		req.Subagents = r.newSubagentRouter(rec.ID)
	}
	a, err := r.factory.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	progress.Report(ctx, "Applying session settings…")
	if err = applySessionConfig(ctx, a, spec.SessionConfig); err != nil {
		a.Close(ctx)
		return nil, fmt.Errorf("restore session config: %w", err)
	}
	return a, nil
}

// register makes s the live session for rec, disposing s if another session
// already holds that ID.
func (r *Registry) register(ctx context.Context, rec store.Session, s *session.Session) error {
	s.OnEvent(func(le eventlog.LoggedEvent) {
		if le.Event.Kind == "status" {
			_ = r.store.SetStatus(rec.ID, string(s.Status()))
		}
	})
	r.mu.Lock()
	if _, exists := r.sessions[rec.ID]; exists {
		r.mu.Unlock()
		s.Dispose(ctx)
		return fmt.Errorf("agent already live: %s", rec.ID)
	}
	r.sessions[rec.ID] = s
	r.cwds[rec.ID] = rec.CWD
	r.known[rec.ID] = true
	r.mu.Unlock()
	// A subagent session has no process to wake and no rail position of its
	// own: it is hosted by its parent and nested under it.
	if s.Spec.Subagent == nil {
		r.placeAtTop(rec.ID)
		if s.Spec.Adapter == "acp" {
			s.SetWaker(r.waker(rec.ID))
		}
	}
	if s.Spec.Subagent == nil {
		r.trackTitle(rec, s)
	}
	if r.onSession != nil {
		r.onSession(s)
	}
	if m := r.messagingHooks(); m != nil {
		m.Watch(s)
	}
	r.runStartHooks(s)
	return nil
}

// startDormant registers rec as a session whose agent process is launched
// only when it is first needed (see session.NewDormant). Restoring a fleet
// of agents eagerly after a daemon restart is what let one restart re-spawn
// every harness at once and exhaust the host's memory.
func (r *Registry) startDormant(ctx context.Context, rec store.Session, spec agentadapter.Spec) (*session.Session, error) {
	log, err := eventlog.New(rec.ID, r.store, r.ring)
	if err != nil {
		return nil, err
	}
	external := ""
	if rec.ExternalSessionID != nil {
		external = *rec.ExternalSessionID
	}
	status := session.Status(rec.Status)
	// Working, blocked, and error all describe a process that died with the
	// previous daemon. An eager restore cleared them when the relaunched
	// adapter reported idle; a dormant agent has no process yet, so clear them
	// here. A harness that still cannot start reports its error on wake.
	staleTurn := status == session.Working || status == session.Blocked || status == session.Error
	if staleTurn {
		status = session.Idle
	}
	s, err := session.NewDormant(rec.ID, rec.Name, spec, log, status, external, r.waker(rec.ID))
	if err != nil {
		return nil, err
	}
	if err := r.register(ctx, rec, s); err != nil {
		return nil, err
	}
	if staleTurn {
		s.Record(agentadapter.StatusEvent{Status: session.Idle})
	}
	return s, nil
}

// waker relaunches a dormant agent from its durable row, resuming its
// upstream session the same way an eager restore would.
func (r *Registry) waker(id string) session.Waker {
	return func(ctx context.Context, log *eventlog.Log) (agentadapter.Adapter, error) {
		rec, err := r.store.Session(id)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return nil, fmt.Errorf("no such agent: %s", id)
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, err
		}
		resume := ""
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		// See restoreOne: an unprompted ACP session may never have been
		// persisted by the harness, so start a fresh one instead.
		if resume != "" {
			prompted, err := hasUserMessage(r.store, id)
			if err != nil {
				return nil, err
			}
			if !prompted {
				resume = ""
			}
		}
		pinned, repinnedFrom := spec, ""
		if r.takeRepinOnWake(id) {
			next := cloneSpec(spec)
			if repinnedFrom = r.refreshDistribution(ctx, id, &next, "wake_after_restore", false); repinnedFrom != "" {
				spec = next
			}
		}
		a, err := r.launch(ctx, rec, &spec, log, agentadapter.StartRequest{ResumeSessionID: resume})
		if err != nil && repinnedFrom != "" {
			// Nobody asked for this move, so a current build that cannot
			// start the session (or load a conversation an older build
			// wrote) must not fail the prompt that woke it.
			slog.Warn("current ACP build failed to start a restored agent; falling back to its pinned build",
				"session_id", id, "agent", spec.Agent, "pinned_version", repinnedFrom,
				"current_version", distributionVersion(spec.ResolvedLaunch.Distribution), "error", err)
			spec, repinnedFrom = pinned, ""
			a, err = r.launch(ctx, rec, &spec, log, agentadapter.StartRequest{ResumeSessionID: resume})
		}
		if err != nil {
			return nil, err
		}
		if sid := a.ExternalSessionID(); sid != "" {
			_ = r.store.SetExternalSessionID(id, sid)
		}
		if repinnedFrom != "" {
			r.mu.RLock()
			s := r.sessions[id]
			r.mu.RUnlock()
			r.recordRepin(id, rec, spec, s)
		}
		return a, nil
	}
}

// takeRepinOnWake reports and clears whether id's next harness start should
// move it onto the current managed build.
func (r *Registry) takeRepinOnWake(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	repin := r.repinOnWake[id]
	delete(r.repinOnWake, id)
	return repin
}

// planRestoreRepin decides whether a restored structured agent moves onto the
// current managed build when its harness next starts. Restore leaves the agent
// dormant, so that start is the first process the session has since the daemon
// restarted: nothing runs that a swap could pull code out from under. Only an
// agent that was idle when the daemon stopped moves; it sits at a turn
// boundary, exactly where an explicit harness restart would leave it. An agent
// stopped mid-turn (working, or blocked on an approval) keeps its pinned build
// so that turn's continuation runs on the code that started it; its summary
// flags it as outdated so the operator can restart it deliberately.
//
// Every idle agent is marked, not just ones outdated right now, so a fork
// re-pinned between restore and first use still applies. The repin itself (and
// any build or install it needs) waits for that first start rather than
// running during daemon startup.
func (r *Registry) planRestoreRepin(rec store.Session, spec agentadapter.Spec) {
	if !managedLaunch(spec) {
		return
	}
	status := session.Status(rec.Status)
	busy := status == session.Working || status == session.Blocked
	pinned := spec.ResolvedLaunch.Distribution
	current, known, err := runtimeinstall.CurrentDistribution(r.config, spec.Agent)
	if err != nil {
		slog.Warn("could not read the current managed ACP build for a restored agent", "session_id", rec.ID, "agent", spec.Agent, "error", err)
	}
	outdated := known && current.Outdated(pinned)
	if !busy {
		r.mu.Lock()
		r.repinOnWake[rec.ID] = true
		r.mu.Unlock()
	}
	if !outdated {
		return
	}
	attrs := []any{"session_id", rec.ID, "agent", spec.Agent, "status", rec.Status,
		"pinned_version", distributionVersion(pinned), "current_version", current.Version, "current_installed", current.Installed}
	if busy {
		slog.Info("restored busy agent keeps its outdated pinned ACP build", attrs...)
		return
	}
	slog.Info("restored idle agent moves to the current ACP build when its harness next starts", attrs...)
}

func recoverSessionConfig(log *eventlog.Log) json.RawMessage {
	history, err := log.FullHistory()
	if err != nil {
		return nil
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Event.Kind != "session_config" {
			continue
		}
		var wire struct {
			Modes *struct {
				CurrentModeID string `json:"currentModeId"`
			} `json:"modes"`
			ConfigOptions []struct {
				ID           string `json:"id"`
				Category     string `json:"category"`
				CurrentValue any    `json:"currentValue"`
			} `json:"configOptions"`
		}
		if json.Unmarshal(history[i].Event.Payload, &wire) != nil {
			continue
		}
		saved := persistedSessionConfig{ConfigOptions: make(map[string]any)}
		hasModeOption := false
		for _, option := range wire.ConfigOptions {
			if option.ID == "" || option.CurrentValue == nil {
				continue
			}
			saved.ConfigOptions[option.ID] = option.CurrentValue
			if option.Category == "mode" {
				hasModeOption = true
			}
		}
		if len(saved.ConfigOptions) == 0 {
			saved.ConfigOptions = nil
		}
		if !hasModeOption && wire.Modes != nil {
			saved.ModeID = wire.Modes.CurrentModeID
		}
		if saved.ModeID == "" && len(saved.ConfigOptions) == 0 {
			continue
		}
		raw, _ := json.Marshal(saved)
		return raw
	}
	return nil
}

func applySessionConfig(ctx context.Context, adapter agentadapter.Adapter, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var saved persistedSessionConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		return fmt.Errorf("invalid persisted session config: %w", err)
	}
	if saved.ModeID != "" {
		configurable, ok := adapter.(interface {
			SetMode(context.Context, string) error
		})
		if !ok {
			return errors.New("agent does not support persisted session modes")
		}
		if err := configurable.SetMode(ctx, saved.ModeID); err != nil {
			return err
		}
	}
	if len(saved.ConfigOptions) > 0 {
		configurable, ok := adapter.(interface {
			SetConfigOption(context.Context, string, any) error
		})
		if !ok {
			return errors.New("agent does not support persisted session config options")
		}
		for id, value := range saved.ConfigOptions {
			if err := configurable.SetConfigOption(ctx, id, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Registry) SetMode(ctx context.Context, id, modeID string) error {
	lock := r.handoffLock(id)
	lock.Lock()
	defer lock.Unlock()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if err := s.SetMode(ctx, modeID); err != nil {
		return err
	}
	return r.persistSessionConfig(s, func(saved *persistedSessionConfig) { saved.ModeID = modeID })
}

func (r *Registry) SetConfigOption(ctx context.Context, id, configID string, value any) error {
	lock := r.handoffLock(id)
	lock.Lock()
	defer lock.Unlock()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if err := s.SetConfigOption(ctx, configID, value); err != nil {
		return err
	}
	return r.persistSessionConfig(s, func(saved *persistedSessionConfig) {
		if saved.ConfigOptions == nil {
			saved.ConfigOptions = make(map[string]any)
		}
		saved.ConfigOptions[configID] = value
	})
}

func (r *Registry) persistSessionConfig(s *session.Session, update func(*persistedSessionConfig)) error {
	var saved persistedSessionConfig
	if len(s.Spec.SessionConfig) > 0 {
		if err := json.Unmarshal(s.Spec.SessionConfig, &saved); err != nil {
			return err
		}
	}
	update(&saved)
	rawConfig, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	rec, err := r.store.Session(s.ID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("no persisted agent: %s", s.ID)
	}
	spec := sessionSpec(s)
	spec.SessionConfig = rawConfig
	rec.Spec, err = json.Marshal(spec)
	if err != nil {
		return err
	}
	if err = r.store.UpsertSession(*rec); err != nil {
		return err
	}
	s.SetPersistedSessionConfig(rawConfig)
	return nil
}

// restoreConcurrency bounds how many agents a restore relaunches at once. Each
// restore starts an ACP bridge process and replays its session; a restore is
// mostly waiting on that child, but an unbounded fan-out on a large fleet
// would still thrash the host.
const restoreConcurrency = 8

// restoreWaitLimit bounds how long a lookup waits on one agent's restore, so a
// wedged ACP child cannot stall a client connection indefinitely.
const restoreWaitLimit = 2 * time.Minute

// RestoreAll relaunches every live agent and waits for all of them.
func (r *Registry) RestoreAll(ctx context.Context) error {
	done, err := r.StartRestore(ctx, nil)
	if err != nil {
		return err
	}
	<-done
	return nil
}

// StartRestore relaunches every live agent in the background, several at a
// time, and returns a channel closed once every restore has finished. Agents
// are registered as restoring before it returns: until each one finishes,
// Summaries lists it from its durable row and lookups by its ID wait for it,
// so the daemon can serve clients while agents come back. onRestored, if set,
// runs after each agent's restore attempt.
func (r *Registry) StartRestore(ctx context.Context, onRestored func(id string)) (<-chan struct{}, error) {
	rows, err := r.store.LiveSessions()
	if err != nil {
		return nil, err
	}
	all := make(chan struct{})
	pending := make([]restoringAgent, 0, len(rows))
	r.mu.Lock()
	for _, rec := range rows {
		var spec agentadapter.Spec
		// A malformed spec fails in restoreOne; the placeholder just lists
		// the row with an empty spec until then.
		_ = json.Unmarshal(rec.Spec, &spec)
		entry := restoringAgent{rec: rec, spec: spec, done: make(chan struct{})}
		r.restoring[rec.ID] = entry
		pending = append(pending, entry)
	}
	r.restored = all
	r.mu.Unlock()
	slog.Info("restoring live agents", "count", len(rows), "concurrency", restoreConcurrency)
	go func() {
		defer close(all)
		started := time.Now()
		var (
			wg          sync.WaitGroup
			failed      atomic.Int32
			workspaceMu sync.Mutex
		)
		slots := make(chan struct{}, restoreConcurrency)
		for _, entry := range pending {
			wg.Add(1)
			slots <- struct{}{}
			go func(entry restoringAgent) {
				defer wg.Done()
				defer func() { <-slots }()
				if err := r.restoreOne(ctx, entry.rec, &workspaceMu); err != nil {
					failed.Add(1)
				}
				r.mu.Lock()
				delete(r.restoring, entry.rec.ID)
				r.mu.Unlock()
				close(entry.done)
				if onRestored != nil {
					onRestored(entry.rec.ID)
				}
			}(entry)
		}
		wg.Wait()
		slog.Info("restored live agents", "count", len(rows), "failed", failed.Load(), "duration_ms", time.Since(started).Milliseconds())
	}()
	return all, nil
}

// restoreOne relaunches one live agent, marking its row errored on failure.
// workspaceMu serializes worktree reattachment: recreating a missing worktree
// runs git against the shared repository, which does not tolerate concurrent
// worktree operations.
func (r *Registry) restoreOne(ctx context.Context, rec store.Session, workspaceMu *sync.Mutex) error {
	started := time.Now()
	var spec agentadapter.Spec
	err := json.Unmarshal(rec.Spec, &spec)
	if err == nil && spec.Subagent != nil {
		// A subagent has no harness or workspace of its own: it comes back
		// idle, attached to its parent, with its transcript in the store.
		if err = r.restoreSubagent(rec, spec); err != nil {
			slog.Warn("restore subagent session failed", "session_id", rec.ID, "parent_session_id", spec.Subagent.ParentID, "error", err)
		}
		return err
	}
	var rebuilt *workspace.RebuiltBranch
	if err == nil {
		workspaceMu.Lock()
		var back workspace.Reattached
		back, err = r.workspace.Reattach(ctx, spec.Workspace, rec.CWD)
		workspaceMu.Unlock()
		rec.CWD, rebuilt = back.CWD, back.Rebuilt
	}
	if err == nil {
		resume := ""
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		// Some ACP agents do not persist a session/new result until the
		// first prompt. Loading that ID after a daemon restart fails and
		// leaves the durable Tandem agent visible but not live. An
		// unprompted agent has no conversation to recover, so start a new
		// ACP session in the same durable agent/workspace instead.
		if resume != "" {
			var prompted bool
			prompted, err = hasUserMessage(r.store, rec.ID)
			if err == nil && !prompted {
				resume = ""
			}
		}
		if err == nil {
			if spec.Adapter == "acp" {
				// Structured agents come back dormant and launch on first
				// use; their transcript replays from the event log. Plan the
				// repin before the session is registered, so whatever wakes
				// it first already sees the plan.
				r.planRestoreRepin(rec, spec)
				var s *session.Session
				if s, err = r.startDormant(ctx, rec, spec); err != nil {
					r.takeRepinOnWake(rec.ID)
				} else {
					noteRebuiltBranch(s, rebuilt)
				}
			} else {
				var s *session.Session
				if s, err = r.start(ctx, rec, spec, resume); err == nil {
					noteRebuiltBranch(s, rebuilt)
				}
			}
		}
	}
	if err != nil {
		_ = r.store.SetStatus(rec.ID, "error")
	}
	slog.Info("restored agent", "session_id", rec.ID, "agent", spec.Agent, "dormant", spec.Adapter == "acp", "resume", rec.ExternalSessionID != nil, "duration_ms", time.Since(started).Milliseconds(), "error", err)
	return err
}

// noteRebuiltBranch tells the transcript that the session's worktree branch
// had been deleted and was recreated, and from what, since unmerged work may
// be missing from the checkout.
func noteRebuiltBranch(s *session.Session, rebuilt *workspace.RebuiltBranch) {
	if rebuilt == nil {
		return
	}
	s.Record(workspaceRebuiltEvent{*rebuilt})
}

// idleReapInterval is how often StartIdleReaper looks for idle agents.
const idleReapInterval = time.Minute

// StartIdleReaper hibernates structured agents that have been idle for at
// least after, checking periodically until ctx ends. A hibernated agent keeps
// its session and transcript; its harness process relaunches on next use.
// after <= 0 disables hibernation.
func (r *Registry) StartIdleReaper(ctx context.Context, after time.Duration) {
	if after <= 0 {
		slog.Info("agent idle hibernation disabled")
		return
	}
	slog.Info("agent idle hibernation enabled", "idle_after", after.String(), "interval", idleReapInterval.String())
	go func() {
		tick := time.NewTicker(idleReapInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				r.reapIdle(ctx, after)
			}
		}
	}()
}

// reapIdle hibernates every live structured agent idle for at least after.
func (r *Registry) reapIdle(ctx context.Context, after time.Duration) {
	live, dormant, hibernated := 0, 0, 0
	for _, s := range r.List() {
		if s.Spec.Adapter != "acp" || s.Spec.Subagent != nil {
			continue
		}
		if s.Dormant() {
			dormant++
			continue
		}
		live++
		// The process hosts any running subagents; stopping it kills them.
		if s.IdleFor() < after || r.hasRunningSubagents(s.ID) {
			continue
		}
		ok, err := s.Hibernate(ctx)
		if err != nil {
			slog.Warn("idle agent hibernation failed", "session_id", s.ID, "error", err)
		}
		if ok {
			hibernated++
		}
	}
	if hibernated > 0 {
		slog.Info("hibernated idle agents", "hibernated", hibernated, "still_live", live-hibernated, "dormant", dormant+hibernated)
	}
}

// awaitRestore blocks while the agent's startup restore is in flight.
func (r *Registry) awaitRestore(id string) {
	r.mu.RLock()
	entry, restoring := r.restoring[id]
	r.mu.RUnlock()
	if !restoring {
		return
	}
	timer := time.NewTimer(restoreWaitLimit)
	defer timer.Stop()
	select {
	case <-entry.done:
	case <-timer.C:
		slog.Warn("gave up waiting for agent restore", "session_id", id, "waited_ms", restoreWaitLimit.Milliseconds())
	}
}

func hasUserMessage(db *store.Store, sessionID string) (bool, error) {
	log, err := eventlog.New(sessionID, db, 1)
	if err != nil {
		return false, err
	}
	history, err := log.FullHistory()
	if err != nil {
		return false, err
	}
	for _, event := range history {
		if event.Event.Kind == "user_message" || event.Event.Kind == "agent_message" {
			return true, nil
		}
	}
	return false, nil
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
		r.mu.RLock()
		live := r.sessions[rec.ID]
		r.mu.RUnlock()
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
	r.mu.Lock()
	if r.catalog == nil || r.catalog.at.Before(builtAt) {
		r.catalog = index
	}
	r.mu.Unlock()
	return ResumeCatalog{Sessions: sessions, Adapters: adapters}, nil
}

// catalogForHits returns the last built catalog, refreshing an old one in the
// background: a search must not wait for agents to be launched and probed. It
// is rebuilt first, without probing, only when a hit's session is missing
// from it and was indexed since.
func (r *Registry) catalogForHits(ctx context.Context, hits []store.HistorySearchHit) (*catalogIndex, error) {
	current := func() *catalogIndex {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.catalog
	}
	index := current()
	stale := index == nil
	for i := 0; !stale && i < len(hits); i++ {
		session := hits[i].Session
		if session.IndexedAt < index.at.UnixMilli() {
			continue
		}
		found := true
		if session.SessionID != "" {
			_, found = index.byAgentID[r.subagentRoot(session.SessionID)]
		} else if session.ParentExternalID == "" {
			_, found = index.byKey[catalogKey(session.Agent, session.ExternalID)]
		}
		stale = !found
	}
	if stale {
		if _, err := r.buildCatalog(ctx, false); err != nil {
			return nil, err
		}
		return current(), nil
	}
	if time.Since(index.at) > catalogRefreshAge && r.catalogRefreshing.CompareAndSwap(false, true) {
		go func() {
			defer r.catalogRefreshing.Store(false)
			if _, err := r.ResumeCatalog(context.Background()); err != nil {
				slog.Warn("refresh resume catalog failed", "error", err)
			}
		}()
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

// SearchSessions groups normalized FTS entry hits by their preferred resumable
// catalog session. SearchHistory sanitizes ordinary user input into literal
// MATCH terms; callers never supply SQLite FTS syntax. Canceling ctx abandons
// the search.
func (r *Registry) SearchSessions(ctx context.Context, q SessionSearchQuery) (response SessionSearchResponse, err error) {
	start := time.Now()
	var textDone, semanticDone time.Time
	defer func() {
		// Stage timings only: the query itself is user content.
		args := []any{"query_bytes", len(q.Query), "text_only", q.TextOnly, "results", len(response.Results), "elapsed_ms", time.Since(start).Milliseconds()}
		if !semanticDone.IsZero() {
			args = append(args, "text_ms", textDone.Sub(start).Milliseconds(), "semantic_ms", semanticDone.Sub(textDone).Milliseconds(), "catalog_ms", time.Since(semanticDone).Milliseconds())
		}
		if err != nil {
			args = append(args, "error", err)
		}
		slog.Info("session search finished", args...)
	}()
	limit, maxHitsPerSession := q.Limit, q.MaxHitsPerSession
	if limit <= 0 {
		limit = 30
	} else if limit > 50 {
		limit = 50
	}
	if maxHitsPerSession <= 0 {
		maxHitsPerSession = 3
	} else if maxHitsPerSession > 5 {
		maxHitsPerSession = 5
	}
	rawLimit := min(limit*maxHitsPerSession*2, 100)
	raw, err := r.store.SearchHistory(ctx, q.Query, rawLimit)
	if err != nil {
		return response, err
	}
	textDone = time.Now()
	r.messagingMu.RLock()
	semantic := r.semantic
	r.messagingMu.RUnlock()
	if _, quoted := store.QuotedQuery(q.Query); semantic != nil && !quoted {
		if q.TextOnly {
			response.SemanticPending = true
		} else if similar, err := semantic.Search(ctx, q.Query, rawLimit); ctx.Err() != nil {
			return response, ctx.Err()
		} else if err != nil {
			// Full-text results stand alone when the embedder is slow or down.
			slog.Warn("semantic history search failed", "error", err)
		} else {
			raw = fuseHits(raw, similar)
		}
	}
	semanticDone = time.Now()
	response.Results = []SessionSearchResult{}
	if len(raw) == 0 {
		return response, nil
	}
	catalog, err := r.catalogForHits(ctx, raw)
	if err != nil {
		return response, err
	}
	byKey, byAgentID := catalog.byKey, catalog.byAgentID

	grouped := make(map[string]*SessionSearchResult)
	seenHits := make(map[string]map[string]struct{})
	order := make([]string, 0, min(limit, len(raw)))
	var indexed []store.HistorySession // loaded on the first hit in a subagent transcript
	for _, hit := range raw {
		item, ok := byKey[catalogKey(hit.Session.Agent, hit.Session.ExternalID)]
		subagent := ""
		if sessionID := hit.Session.SessionID; sessionID != "" {
			// A subagent's transcript is found through its root session,
			// which is what the catalog lists and what resumes.
			root := r.subagentRoot(sessionID)
			if preferred, found := byAgentID[root]; found {
				item, ok = preferred, true
			} else if root != sessionID {
				continue
			}
			if root != sessionID {
				subagent = hit.Session.Title
			}
		} else if hit.Session.ParentExternalID != "" {
			// Likewise for an imported subagent transcript.
			if indexed == nil {
				if indexed, err = r.store.HistorySessions(hit.Session.Source); err != nil {
					return response, err
				}
			}
			root, found := historyRoot(hit.Session, indexed)
			if !found {
				continue
			}
			if item, ok = byKey[catalogKey(root.Agent, root.ExternalID)]; !ok {
				continue
			}
			subagent = hit.Session.Title
		}
		if !ok {
			item = r.historyCatalogSession(hit.Session)
		}
		groupKey := catalogKey(item.Agent, item.ExternalSessionID)
		group := grouped[groupKey]
		if group == nil {
			if len(order) >= limit {
				continue
			}
			group = &SessionSearchResult{Session: item, Score: hit.Score, Hits: []SessionSearchHit{}}
			grouped[groupKey] = group
			seenHits[groupKey] = make(map[string]struct{})
			order = append(order, groupKey)
		}
		// Importers can expose the same logical assistant message through more
		// than one vendor event. Keep one normalized excerpt per role/kind so
		// duplicates do not consume the session's small visible hit allowance.
		hitKey := hit.Role + "\x00" + hit.Kind + "\x00" + strings.Join(strings.Fields(hit.Match.Text), " ")
		if _, duplicate := seenHits[groupKey][hitKey]; duplicate {
			continue
		}
		seenHits[groupKey][hitKey] = struct{}{}
		if len(group.Hits) >= maxHitsPerSession {
			continue
		}
		timestamp := ""
		if hit.Timestamp != nil {
			timestamp = time.UnixMilli(*hit.Timestamp).UTC().Format(time.RFC3339Nano)
		}
		group.Hits = append(group.Hits, SessionSearchHit{
			EntryID: hit.ExternalID, Role: hit.Role, Kind: hit.Kind, Timestamp: timestamp,
			Match: hit.Match, Before: hit.Before, After: hit.After, Subagent: subagent,
			Semantic: hit.Semantic, Phrase: hit.Phrase,
		})
		if hit.Score < group.Score {
			group.Score = hit.Score
		}
	}
	for _, groupKey := range order {
		response.Results = append(response.Results, *grouped[groupKey])
	}
	return response, nil
}

// hitTier orders kinds of match: the query verbatim, a passage of it, all of
// its words, then a similar meaning.
func hitTier(hit store.HistorySearchHit) int {
	switch {
	case hit.Phrase == store.PhraseExact:
		return 3
	case hit.Phrase == store.PhrasePassage:
		return 2
	case !hit.Semantic:
		return 1
	}
	return 0
}

// rrfK is the reciprocal-rank-fusion constant; 60 is the customary value.
const rrfK = 60

// fuseHits merges full-text and semantic hit lists, ordered by hitTier and
// within a tier by reciprocal rank fusion. An entry found by both keeps its
// highlighted full-text hit. Score becomes the negated fused score so lower
// stays better.
func fuseHits(text, similar []store.HistorySearchHit) []store.HistorySearchHit {
	if len(similar) == 0 {
		return text
	}
	scores := make(map[int64]float64, len(text)+len(similar))
	hits := make(map[int64]store.HistorySearchHit, len(text)+len(similar))
	for rank, hit := range text {
		scores[hit.EntryID] += 1 / float64(rrfK+rank+1)
		hits[hit.EntryID] = hit
	}
	for rank, hit := range similar {
		scores[hit.EntryID] += 1 / float64(rrfK+rank+1)
		if _, found := hits[hit.EntryID]; !found {
			hits[hit.EntryID] = hit
		}
	}
	fused := make([]store.HistorySearchHit, 0, len(hits))
	for id, hit := range hits {
		hit.Score = -scores[id]
		fused = append(fused, hit)
	}
	sort.SliceStable(fused, func(i, j int) bool {
		if a, b := hitTier(fused[i]), hitTier(fused[j]); a != b {
			return a > b
		}
		if fused[i].Score != fused[j].Score {
			return fused[i].Score < fused[j].Score
		}
		return fused[i].EntryID > fused[j].EntryID
	})
	return fused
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
	if probeAgents {
		r.externalProbe.Lock()
		defer r.externalProbe.Unlock()
	}
	r.mu.RLock()
	cache := r.external
	r.mu.RUnlock()
	if cache != nil && (!probeAgents || time.Since(cache.at) < 15*time.Second) {
		return append([]ResumableSession{}, cache.sessions...), append([]ResumeAdapterInfo{}, cache.adapters...)
	}
	if !probeAgents {
		return nil, nil
	}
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
	cache = &externalCache{at: time.Now(), sessions: discovered, adapters: adapters}
	r.mu.Lock()
	r.external = cache
	r.mu.Unlock()
	return append([]ResumableSession{}, discovered...), append([]ResumeAdapterInfo{}, adapters...)
}

// Resume focuses an existing live session, restores a closed Tandem row, or
// imports an ACP/history session using only the selected agent's configured
// resume policy. Source disambiguates history policy from ACP discovery.
func (r *Registry) Resume(ctx context.Context, externalSessionID, agent, cwd, source string) (*session.Session, error) {
	// Tandem catalog rows send their durable session ID.  It is deliberately
	// distinct from the agent's opaque external ID, and lets us recover the
	// persisted worktree even when that external ID has changed or is missing
	// from a history-search result.
	if source == "tandem" {
		rec, err := r.store.Session(externalSessionID)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			slog.Info("resuming Tandem session by durable ID", "session_id", rec.ID, "workspace_cwd", rec.CWD)
			return r.resumeTandemRecord(ctx, rec)
		}
	}
	for _, s := range r.List() {
		if s.Spec.Subagent != nil {
			continue
		}
		sessionAgent := s.Spec.Agent
		if sessionAgent == "" {
			sessionAgent = r.config.ACP.Default
		}
		if s.ExternalSessionID() == externalSessionID && (agent == "" || sessionAgent == agent) {
			return s, nil
		}
	}
	rec, err := r.tandemSession(agent, externalSessionID)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		return r.resumeTandemRecord(ctx, rec)
	}
	if agent == "" || cwd == "" {
		return nil, errors.New("resume: unknown session — agent and cwd are required to resume an external session")
	}
	if source == "history" {
		return r.resumeHistory(ctx, agent, externalSessionID)
	}
	return r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
}

func (r *Registry) resumeTandemRecord(ctx context.Context, rec *store.Session) (*session.Session, error) {
	// A subagent resumes as part of its root session's tree.
	if root := r.subagentRoot(rec.ID); root != rec.ID {
		parent, err := r.store.Session(root)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			return nil, fmt.Errorf("subagent session %s has no root session %s", rec.ID, root)
		}
		slog.Info("resuming subagent session through its root session", "session_id", rec.ID, "root_session_id", root)
		rec = parent
	}
	if live := r.Get(rec.ID); live != nil {
		return live, nil
	}
	var spec agentadapter.Spec
	if err := json.Unmarshal(rec.Spec, &spec); err != nil {
		return nil, err
	}
	originalCWD := rec.CWD
	_, statErr := os.Stat(originalCWD)
	missingWorktree := spec.Workspace.Kind == workspace.KindWorktree && os.IsNotExist(statErr)
	back, err := r.workspace.Reattach(ctx, spec.Workspace, rec.CWD)
	rec.CWD = back.CWD
	if err != nil {
		slog.Warn("failed to reattach Tandem session workspace", "session_id", rec.ID, "workspace_kind", spec.Workspace.Kind, "workspace_cwd", originalCWD, "branch", spec.Workspace.Branch, "error", err)
		return nil, err
	}
	if missingWorktree {
		slog.Info("reattached missing Tandem worktree", "session_id", rec.ID, "workspace_cwd", rec.CWD, "branch", spec.Workspace.Branch)
	}
	if err := r.store.ReopenSession(rec.ID); err != nil {
		return nil, err
	}
	rec.ClosedAt, rec.Status = nil, "idle"
	resume := ""
	if rec.ExternalSessionID != nil {
		resume = *rec.ExternalSessionID
	}
	// Same rationale as RestoreAll: an ACP session that never saw a prompt may
	// never have been persisted by the agent harness, so loading it after the
	// live connection is gone fails. Start a fresh ACP session in its durable
	// workspace instead.
	if prompted, err := hasUserMessage(r.store, rec.ID); err == nil && !prompted {
		resume = ""
	}
	s, err := r.start(ctx, *rec, spec, resume)
	if err != nil {
		return nil, err
	}
	noteRebuiltBranch(s, back.Rebuilt)
	// Its close cascaded to its subagents; bring their transcripts back too.
	r.reopenSubagents(rec.ID)
	return s, nil
}

func (r *Registry) tandemSession(agent, externalSessionID string) (*store.Session, error) {
	rows, err := r.store.AllSessions()
	if err != nil {
		return nil, err
	}
	var match *store.Session
	matchAgent := ""
	for i := range rows {
		rec := rows[i]
		if rec.ExternalSessionID == nil || *rec.ExternalSessionID != externalSessionID {
			continue
		}
		var spec agentadapter.Spec
		if json.Unmarshal(rec.Spec, &spec) != nil || spec.Subagent != nil {
			continue
		}
		specAgent := spec.Agent
		if specAgent == "" {
			specAgent = r.config.ACP.Default
		}
		if agent != "" && specAgent != agent {
			continue
		}
		copy := rec
		if agent != "" {
			// AllSessions is newest-first, matching catalog precedence among
			// multiple durable rows for one vendor identity.
			return &copy, nil
		}
		if match != nil && matchAgent != specAgent {
			return nil, errors.New("resume: session ID is ambiguous — agent is required")
		}
		if match == nil {
			match, matchAgent = &copy, specAgent
		}
	}
	return match, nil
}

func (r *Registry) resumeHistory(ctx context.Context, agent, externalSessionID string) (*session.Session, error) {
	var imported *store.HistorySession
	history, err := r.store.HistorySessions("history")
	if err != nil {
		return nil, err
	}
	for i := range history {
		if history[i].Agent == agent && history[i].ExternalID == externalSessionID {
			imported = &history[i]
			break
		}
	}
	if imported == nil {
		return nil, errors.New("resume: selected history session is no longer indexed")
	}
	// A subagent transcript resumes as part of its root session's tree.
	if imported.ParentExternalID != "" {
		root, ok := historyRoot(*imported, history)
		if !ok {
			return nil, errors.New("resume: the subagent transcript's root session is not indexed")
		}
		slog.Info("resuming history subagent through its root session", "agent", agent, "external_id", externalSessionID, "root_external_id", root.ExternalID)
		return r.Resume(ctx, root.ExternalID, agent, root.CWD, "history")
	}
	entry := r.historyCatalogSession(*imported)
	if !entry.Resumable {
		return nil, fmt.Errorf("resume: %s", entry.ResumeError)
	}
	// The indexed source, not mutable client input, owns the workspace used to
	// resume imported history.
	s, err := r.spawnHistory(ctx, agent, imported.CWD, externalSessionID)
	if err != nil {
		return nil, err
	}
	r.materializeHistorySubagents(s.ID, *imported, history)
	return s, nil
}

// spawnHistory starts an imported history session with its agent's
// configured resume policy.
func (r *Registry) spawnHistory(ctx context.Context, agent, cwd, externalSessionID string) (*session.Session, error) {
	def := r.config.Agents[agent]
	switch def.History.Resume {
	case "acp":
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
	case "terminal":
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
	default:
		if def.ACP != nil || r.config.ACP.Override != nil {
			s, acpErr := r.spawnResumed(ctx, agent, cwd, externalSessionID, "acp")
			if acpErr == nil {
				return s, nil
			}
			if def.Terminal != nil && len(def.Terminal.Args) > 0 {
				s, terminalErr := r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
				if terminalErr == nil {
					return s, nil
				}
				return nil, fmt.Errorf("resume: ACP load failed (%v); terminal fallback failed (%v)", acpErr, terminalErr)
			}
			return nil, fmt.Errorf("resume: ACP load failed: %w", acpErr)
		}
		return r.spawnResumed(ctx, agent, cwd, externalSessionID, "pty")
	}
}

func (r *Registry) spawnResumed(ctx context.Context, agent, cwd, externalSessionID, adapter string) (*session.Session, error) {
	spec, err := r.resolve(agentadapter.Spec{Adapter: adapter, Agent: agent, Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
	if err != nil {
		return nil, err
	}
	name := r.nextName("")
	p, err := r.provisionOrJoin(ctx, spec.Workspace, name)
	if err != nil {
		r.releaseKnown(name)
		return nil, err
	}
	spec.Name, spec.Workspace = name, p.Workspace
	if adapter == "pty" {
		terminal := spec.ResolvedLaunch.Terminal
		if terminal == nil || len(terminal.ResumeArgs) == 0 {
			r.rollback(ctx, spec.Workspace, p)
			r.releaseKnown(name)
			return nil, fmt.Errorf("agent has no resumable terminal command configured: %s", agent)
		}
		terminal.StartArgs = expand(terminal.ResumeArgs, name, name, p.CWD, externalSessionID)
	}
	raw, _ := json.Marshal(spec)
	rec := store.Session{ID: name, Name: name, Spec: raw, CWD: p.CWD, ExternalSessionID: &externalSessionID, Status: "idle", CreatedAt: time.Now().UnixMilli()}
	if err = r.store.UpsertSession(rec); err == nil {
		r.recordOrigin(name, lineage.From(ctx))
		var s *session.Session
		if adapter == "acp" {
			s, err = r.start(ctx, rec, spec, externalSessionID, true)
		} else {
			s, err = r.start(ctx, rec, spec, "")
		}
		if err == nil {
			return s, nil
		}
	}
	_ = r.store.DeleteSession(name)
	r.rollback(ctx, spec.Workspace, p)
	r.releaseKnown(name)
	return nil, err
}

func (r *Registry) handoffLock(id string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handoffs[id] == nil {
		r.handoffs[id] = &sync.Mutex{}
	}
	return r.handoffs[id]
}

func cloneSpec(spec agentadapter.Spec) agentadapter.Spec {
	b, _ := json.Marshal(spec)
	var out agentadapter.Spec
	_ = json.Unmarshal(b, &out)
	return out
}

// sessionSpec is s.Spec carrying the managed build the session currently runs.
// A repin moves only the session's recorded distribution (s.Spec is read
// without synchronization and stays as created), so anything that relaunches or
// re-persists the session from its in-memory spec must start here, or it would
// silently move the session back onto its original build.
func sessionSpec(s *session.Session) agentadapter.Spec {
	spec := cloneSpec(s.Spec)
	d := s.Distribution()
	if d == nil || !managedLaunch(spec) {
		return spec
	}
	if entry, ok := runtimeinstall.EntryPoint(spec.Agent, d); ok {
		pinned := *d
		spec.ResolvedLaunch.Distribution = &pinned
		spec.ResolvedLaunch.ACP.Args[0] = entry
	}
	return spec
}

// canHandoff reports whether an agent can swap to its resumable CLI. It mirrors
// the preconditions enforced in EnterTerminal so the UI only offers the switch
// when it will succeed.
func canHandoff(spec agentadapter.Spec) bool {
	return spec.Adapter == "acp" &&
		spec.ResolvedLaunch != nil &&
		spec.ResolvedLaunch.Terminal != nil &&
		len(spec.ResolvedLaunch.Terminal.ResumeArgs) > 0
}

func (r *Registry) EnterTerminal(ctx context.Context, id string, interrupt bool) error {
	lock := r.handoffLock(id)
	lock.Lock()
	defer lock.Unlock()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.Adapter != "acp" || s.Spec.Subagent != nil {
		return errors.New("terminal handoff is only available for ACP agents")
	}
	if s.ControlMode() == session.ControlTerminal {
		return nil
	}
	if (s.Status() == session.Working || s.Status() == session.Blocked || s.ActiveTurn()) && !interrupt {
		return errors.New("agent_busy: switching to Terminal will interrupt the active Transcript turn")
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
		return errors.New("agent session has no resumable ACP session id")
	}
	terminal := s.Spec.ResolvedLaunch.Terminal
	if terminal == nil {
		return fmt.Errorf("no resume CLI configured for agent: %s", s.Spec.Agent)
	}
	if len(terminal.ResumeArgs) == 0 {
		return fmt.Errorf("agent has no resumable terminal command configured: %s", s.Spec.Agent)
	}
	if interrupt {
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		err = s.InterruptAndWait(wait)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	s.SetControlMode(session.ControlSwitching)
	ptySpec := cloneSpec(s.Spec)
	ptySpec.Adapter = "pty"
	ptySpec.ResolvedLaunch.Terminal.StartArgs = expand(terminal.ResumeArgs, id, s.DisplayName(), rec.CWD, *rec.ExternalSessionID)
	startPTY := func() (agentadapter.Adapter, error) {
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: id, CWD: rec.CWD, Spec: ptySpec, Log: s.Log})
	}
	err = s.SwapAdapter(ctx, startPTY, session.ControlTerminal, func() {
		if e := r.LeaveTerminal(context.Background(), id); e != nil {
			s.Record(agentadapter.ErrorEvent{Message: "failed to return to Transcript: " + e.Error()})
		}
	})
	if err == nil {
		return nil
	}
	// The ACP process was already stopped. Reload immediately so a broken CLI
	// does not strand the durable agent in switching mode.
	_ = r.reloadACP(ctx, s, rec.CWD, *rec.ExternalSessionID)
	return err
}

func (r *Registry) reloadACP(ctx context.Context, s *session.Session, cwd, externalSessionID string) error {
	startACP := func() (agentadapter.Adapter, error) {
		// session/load re-streams the conversation. Unlike a daemon restart,
		// this follows a live CLI handoff, so retaining that replay is how the
		// structured transcript catches up with messages written through the
		// resumable CLI while ACP was stopped.
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: s.ID, CWD: cwd, ResumeSessionID: externalSessionID, CaptureReplay: true, Spec: sessionSpec(s), Log: s.Log, Subagents: r.newSubagentRouter(s.ID)})
	}
	err := s.SwapAdapter(ctx, startACP, session.ControlTranscript, nil)
	if err != nil {
		// "switching" is a transient state, not a terminal error state. The CLI
		// has already been killed, so return the UI to the transcript and surface
		// the failed reload there instead of leaving the toggle spinning forever.
		s.SetControlMode(session.ControlTranscript)
		s.SetStatus(session.Error)
		s.Record(agentadapter.ErrorEvent{Message: "failed to reload ACP session: " + err.Error()})
	}
	return err
}

// RestartHarness replaces a session's agent process while retaining its durable
// Tandem row and, when available, its upstream session. Starting a new adapter
// intentionally re-evaluates Tandem's MCP server callback and runs the normal
// harness provisioning path, so newly configured servers and installed harness
// updates are picked up without restarting Tandem itself.
func (r *Registry) RestartHarness(ctx context.Context, id string) error {
	lock := r.handoffLock(id)
	lock.Lock()
	defer lock.Unlock()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.Subagent != nil {
		return errors.New("a subagent session has no harness of its own to restart")
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ClosedAt != nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	// An explicit restart re-resolves the build itself, superseding any repin
	// planned for a restored agent's first start.
	r.takeRepinOnWake(id)
	// A replacement cannot safely continue an in-flight request. Match the
	// explicit ACP/CLI handoff behavior: cancel it and clear queued prompts
	// before the old process exits.
	if s.ActiveTurn() {
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		err = s.InterruptAndWait(wait)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}

	spec := sessionSpec(s)
	resume := ""
	repinnedFrom := ""
	if spec.Adapter == "acp" {
		if rec.ExternalSessionID != nil {
			resume = *rec.ExternalSessionID
		}
		if resume == "" {
			resume = s.ExternalSessionID()
		}
		repinnedFrom = r.refreshDistribution(ctx, id, &spec, "harness_restart", true)
	} else if spec.ResolvedLaunch != nil && spec.ResolvedLaunch.Terminal != nil {
		// StartArgs may contain an old expansion. Rebuild them for this process;
		// prefer the resume command when the agent exposes one.
		args := spec.ResolvedLaunch.Terminal.StartArgs
		if len(spec.ResolvedLaunch.Terminal.ResumeArgs) > 0 && rec.ExternalSessionID != nil {
			args = spec.ResolvedLaunch.Terminal.ResumeArgs
			resume = *rec.ExternalSessionID
		}
		spec.ResolvedLaunch.Terminal.StartArgs = expand(args, id, s.DisplayName(), rec.CWD, resume)
	}
	start := func() (agentadapter.Adapter, error) {
		return r.factory.Start(ctx, agentadapter.StartRequest{SessionID: id, CWD: rec.CWD, ResumeSessionID: resume, Spec: spec, Log: s.Log, Subagents: r.newSubagentRouter(id)})
	}
	if err := s.SwapAdapter(ctx, start, session.ControlTranscript, nil); err != nil {
		// The old process is already gone. Make that visible durably rather
		// than leaving the session looking idle with no live harness behind it.
		s.SetControlMode(session.ControlTranscript)
		s.SetStatus(session.Error)
		s.Record(agentadapter.ErrorEvent{Message: "failed to restart harness: " + err.Error()})
		return fmt.Errorf("restart harness: %w", err)
	}
	if sid := s.ExternalSessionID(); sid != "" {
		_ = r.store.SetExternalSessionID(id, sid)
	}
	// Record the new pin only once the replacement has actually started, so a
	// distribution that fails to launch is not recorded as this session's.
	if repinnedFrom != "" {
		r.recordRepin(id, rec, spec, s)
	}
	return nil
}

// recordRepin persists a session's moved distribution and reports it on the
// live session. A failed write is only logged: the harness already runs the new
// build, and the next restart or wake re-resolves it again.
func (r *Registry) recordRepin(id string, rec *store.Session, spec agentadapter.Spec, s *session.Session) {
	if s != nil {
		s.SetDistribution(spec.ResolvedLaunch.Distribution)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		slog.Error("could not record repinned ACP distribution", "session", id, "error", err)
		return
	}
	rec.Spec = raw
	if err := r.store.UpsertSession(*rec); err != nil {
		slog.Error("could not persist repinned ACP distribution", "session", id, "error", err)
	}
}

// refreshDistribution re-resolves a managed ACP distribution before a harness
// process starts, updating spec in place and returning the version it moved
// away from (empty when nothing changed). trigger names the occasion in logs.
// wait makes it wait for a current build that is not installed yet; without it
// the session moves to the newest installed build while the current one builds
// in the background. Only an explicit harness restart waits: the operator asked
// to move onto the current build, whereas a wake is a prompt nobody expects to
// sit behind a fork build.
//
// A session's distribution is pinned into its spec so the code running
// underneath it never changes behind its back. It moves only at a harness
// start, before any process for the session is running, and only when the
// session sits at a turn boundary: an explicit harness restart (which
// interrupts any turn first), or the first start of an agent that was idle when
// the daemon last stopped (see planRestoreRepin). An agent restored mid-turn
// keeps its pin until the operator restarts it; its summary flags the build as
// outdated.
//
// Provisioning failures are not fatal. Starting on the distribution the session
// already had is far better than refusing to start because npm or the network
// is unavailable.
func (r *Registry) refreshDistribution(ctx context.Context, id string, spec *agentadapter.Spec, trigger string, wait bool) string {
	if spec.ResolvedLaunch == nil || spec.ResolvedLaunch.ACP == nil || len(spec.ResolvedLaunch.ACP.Args) == 0 {
		return ""
	}
	// A session persisted with a non-managed launch (e.g. omp from PATH before
	// Tandem managed it) keeps that launch; repinning would rewrite its args.
	if !runtimeinstall.ManagedLaunch(spec.Agent, spec.ResolvedLaunch.ACP.Args) {
		return ""
	}
	current := spec.ResolvedLaunch.Distribution
	resolve := runtimeinstall.ResolveManaged
	if wait {
		resolve = runtimeinstall.EnsureManaged
	}
	next, err := resolve(ctx, r.config, spec.Agent, os.Stderr)
	if err != nil {
		slog.Warn("could not re-resolve ACP distribution; keeping the pinned one",
			"session", id, "agent", spec.Agent, "trigger", trigger, "pinned_version", distributionVersion(current), "error", err)
		return ""
	}
	// Unmanaged agents launch an arbitrary command Tandem does not provision.
	if next == nil {
		return ""
	}
	entry, ok := runtimeinstall.EntryPoint(spec.Agent, next)
	if !ok {
		return ""
	}
	if current != nil && current.Path == next.Path && current.Version == next.Version &&
		spec.ResolvedLaunch.ACP.Args[0] == entry {
		return ""
	}
	from := distributionVersion(current)
	slog.Info("repinning ACP distribution",
		"session", id, "agent", spec.Agent, "trigger", trigger, "from_version", from, "to_version", next.Version,
		"to_source", next.Source, "to_path", next.Path)
	spec.ResolvedLaunch.Distribution = next
	spec.ResolvedLaunch.ACP.Args[0] = entry
	return from
}

func distributionVersion(d *agentadapter.Distribution) string {
	if d == nil {
		return "unpinned"
	}
	return d.Version
}

func (r *Registry) LeaveTerminal(ctx context.Context, id string) error {
	lock := r.handoffLock(id)
	lock.Lock()
	defer lock.Unlock()
	s := r.Get(id)
	if s == nil {
		return fmt.Errorf("no such agent: %s", id)
	}
	if s.ControlMode() == session.ControlTranscript {
		return nil
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return err
	}
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
		return errors.New("agent session has no resumable ACP session id")
	}
	s.SetControlMode(session.ControlSwitching)
	return r.reloadACP(ctx, s, rec.CWD, *rec.ExternalSessionID)
}

func (r *Registry) ResumeCLICommand(id string) (string, error) {
	s := r.Get(id)
	if s == nil {
		return "", fmt.Errorf("no such agent: %s", id)
	}
	if s.Spec.ResolvedLaunch != nil && s.Spec.ResolvedLaunch.Terminal != nil {
		return s.Spec.ResolvedLaunch.Terminal.Cmd, nil
	}
	return "", nil
}

func (r *Registry) Close(ctx context.Context, id string, force, deleteWorktree, deinitSubmodules bool) (bool, error) {
	if r.isSubagent(id) {
		return false, errSubagentClose
	}
	// Closing an agent mid-restore would let the restore relaunch it after the
	// close, so settle the restore first.
	r.awaitRestore(id)
	r.mu.RLock()
	s := r.sessions[id]
	cwd := r.cwds[id]
	r.mu.RUnlock()
	if s == nil {
		// A durable row may survive a daemon restart even when its ACP child
		// could not be restored. Let force-close clean up that orphan instead
		// of leaving an undeletable agent in the UI.
		rec, err := r.store.Session(id)
		if err != nil {
			return false, err
		}
		if rec == nil || rec.ClosedAt != nil {
			return false, nil
		}
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return false, fmt.Errorf("decode orphaned agent workspace: %w", err)
		}
		if deleteWorktree && len(r.Cohabitants(rec.CWD, id)) == 0 {
			if err := r.workspace.Teardown(ctx, spec.Workspace, rec.CWD, force, deinitSubmodules); err != nil {
				return false, err
			}
		}
		r.closeSandbox(id)
		if r.browser != nil {
			_ = r.browser.Teardown(ctx, id)
		}
		r.teardownInstances(ctx, id)
		if err := r.store.CloseSession(id); err != nil {
			return false, err
		}
		r.closeSubagents(ctx, id)
		r.removeUploads(id)
		if m := r.messagingHooks(); m != nil {
			m.SessionClosed(id)
		}
		r.runCloseHooks(id)
		return true, nil
	}
	// A worktree can host several agents (a hand-off continues in place), so it
	// only goes away with its last occupant. Everything else about the close
	// proceeds normally; the UI warns beforehand that the checkout will stay.
	// A sandbox's files go last, once nothing in it runs.
	sandboxed := s.Spec.Workspace.Kind == workspace.KindSandbox
	if deleteWorktree && !sandboxed && len(r.Cohabitants(cwd, id)) == 0 {
		if err := r.workspace.Teardown(ctx, s.Spec.Workspace, cwd, force, deinitSubmodules); err != nil {
			return false, err
		}
	}
	r.mu.Lock()
	delete(r.sessions, id)
	r.read.forget(id)
	delete(r.cwds, id)
	delete(r.ranks, id)
	delete(r.repinOnWake, id)
	r.mu.Unlock()
	if r.browser != nil {
		_ = r.browser.Teardown(ctx, id)
	}
	r.teardownInstances(ctx, id)
	if err := disposeSession(ctx, s); err != nil {
		return false, err
	}
	if sandboxed {
		r.closeSandbox(id)
		if deleteWorktree {
			if err := r.workspace.Teardown(ctx, s.Spec.Workspace, cwd, force, deinitSubmodules); err != nil {
				slog.Error("sandbox files not deleted", "session_id", id, "cwd", cwd, "error", err)
			}
		}
	}
	if err := r.store.CloseSession(id); err != nil {
		return false, err
	}
	// Removed from sessions before its adapter stopped, so no late
	// announcement can host a new child; now close the children it had.
	r.closeSubagents(ctx, id)
	r.removeUploads(id)
	if m := r.messagingHooks(); m != nil {
		m.SessionClosed(id)
	}
	r.runCloseHooks(id)
	return true, nil
}

func (r *Registry) closeSandbox(id string) {
	if r.sandboxes != nil {
		r.sandboxes.Close(id)
	}
}

func (r *Registry) DisposeAll(ctx context.Context) error {
	// An agent still restoring would otherwise start after this sweep and
	// outlive the daemon's shutdown.
	r.mu.RLock()
	restored := r.restored
	r.mu.RUnlock()
	if restored != nil {
		select {
		case <-restored:
		case <-ctx.Done():
			slog.Warn("disposing agents before restore finished", "error", ctx.Err())
		}
	}
	var errs []error
	for _, s := range r.List() {
		if r.browser != nil {
			// Daemon shutdown: detach without ending the browser so an
			// externalized (Steel) session survives for re-attach on restart.
			r.browser.Detach(s.ID)
		}
		if err := disposeSession(ctx, s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func disposeSession(ctx context.Context, s *session.Session) error {
	err := s.Dispose(ctx)
	select {
	case <-s.Done():
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		}
	}
	return err
}

// WaitForIdle implements deferred restart: it waits for active turns without
// preventing new status/event persistence, then returns false on deadline.
func (r *Registry) WaitForIdle(ctx context.Context) bool {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if r.ActiveTurnCount() == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}
