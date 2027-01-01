// Package registry is the authoritative in-memory owner of live agents.
package registry

import (
	"errors"
	"path/filepath"
	"sort"

	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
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

// Registry ties the parts below together. Each part owns its state and the
// lock guarding it, in its own file, and no other file touches that lock. A
// part never calls back into the Registry or takes another part's lock while
// it holds its own, except for roster, which calls nothing. So Registry
// methods may call parts in any order; they only have to take a per-session
// handoffs lock, which spans a whole operation, before anything else.
type Registry struct {
	// Set once in New.
	store              *store.Store
	config             config.Config
	workspace          *workspace.Manager
	factory            agentadapter.Factory
	browser            *browser.Broker
	sandboxes          *sandbox.Manager
	ring               int
	onSession          func(*session.Session)
	onAudioPreference  func(*session.Session, bool)
	onAudioFocus       func(*session.Session, string, bool)
	onSubagentsChanged func()

	roster *roster
	// rail is the order of the sessions rail.
	rail *railOrder
	// handoffs serializes the operations that replace or reconfigure one
	// session's harness.
	handoffs  keyedLocks
	repins    repinPlans
	hooks     hooks
	read      readMarkers
	titles    titles
	subagents *subagentTree
	instances *browserInstances

	quota        quotaCache
	spawnOptions spawnOptionsCache
	external     externalCache
	catalog      catalogCache
	gitCache     gitStateCache
	cleanupDisk  diskUsageCache
}

// CWD returns a live agent's working directory, or "".
func (r *Registry) CWD(id string) string {
	_, cwd := r.roster.lookup(id)
	return cwd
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
	rail, err := newRailOrder(o.Store)
	if err != nil {
		return nil, err
	}
	cap := o.RingCapacity
	if cap == 0 {
		cap = 1000
	}
	sessions := newRoster(known, max)
	return &Registry{
		store: o.Store, config: o.Config, workspace: o.Workspace, factory: o.Factory,
		browser: o.Browser, sandboxes: o.Sandboxes, ring: cap,
		onSession: o.OnSession, onAudioPreference: o.OnAudioPreference, onAudioFocus: o.OnAudioFocus, onSubagentsChanged: o.OnSubagentsChanged,
		roster: sessions, rail: rail,
		titles:    titles{store: o.Store, roster: sessions},
		subagents: newSubagentTree(all),
		instances: newBrowserInstances(o.Store),
	}, nil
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
	return r.roster.get(id)
}

func (r *Registry) List() []*session.Session { return r.roster.list() }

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

func (r *Registry) ActiveTurnCount() int {
	n := 0
	for _, s := range r.List() {
		if s.ActiveTurn() {
			n++
		}
	}
	return n
}
