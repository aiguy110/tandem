package paddler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// Paddler statuses.
//
//ts:name PaddlerStatus
const (
	active   = "active"
	paused   = "paused"
	archived = "archived"
)

type sessions interface {
	Get(id string) *session.Session
	List() []*session.Session
	SpawnPaddler(context.Context, registry.PaddlerSpawn) (*session.Session, error)
	EnsureProfile(agent, harness string, settings agentadapter.ProfileSpec) (string, error)
	Close(context.Context, string, bool, bool, bool) (bool, error)
	OnSessionClosed(func(string))
	SessionPaddler(string) *agentadapter.PaddlerSpec
	Resume(ctx context.Context, externalSessionID, agent, cwd, source string) (*session.Session, error)
}

type Options struct {
	Store           *store.Store
	Sessions        sessions
	HomeBaseDir     string
	UserHome        string
	ProjectRoots    []string
	DirScanDepth    int
	Token           string
	Ref             func(messaging.Address) string
	HostID          func() string
	LinkRevoker     func(slug string) error
	OnChange        func()
	OnSessionClosed func(sessionID string)
	// ApplyWake makes a paddler's declared wake policy live. It runs only
	// after a human approves or saves paddler.md (and with an empty policy
	// on archive), never on files read from disk at startup.
	ApplyWake func(slug string, w orchestration.Wake) error
	// EndpointRenamed is called after a paddler's slug changed, so messaging
	// can refresh its directory and tell federated peers.
	EndpointRenamed func(from, to string)
	// ProposalDecided is called once the user's decision on a paddler
	// proposal is recorded.
	ProposalDecided func(orchestration.ProposalDecision)
	ProposalRaised  func(store.PaddlerProposal)
}

type Service struct {
	opts     Options
	gates    sync.Map // slug -> *sync.Mutex, serializes lifecycle transitions
	flightMu sync.Mutex
	flights  map[string]*flight
}

type flight struct {
	done    chan struct{}
	session *session.Session
	err     error
	manual  bool
	spawned bool
}

var _ messaging.Paddlers = (*Service)(nil)

func New(opts Options) *Service {
	if base, err := filepath.EvalSymlinks(opts.HomeBaseDir); err == nil {
		opts.HomeBaseDir = base
	}
	s := &Service{opts: opts, flights: make(map[string]*flight)}
	opts.Sessions.OnSessionClosed(s.sessionClosed)
	return s
}

func (s *Service) gate(slug string) func() {
	value, ok := s.gates.Load(slug)
	if !ok {
		value, _ = s.gates.LoadOrStore(slug, &sync.Mutex{})
	}
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Service) changed() {
	if s.opts.OnChange != nil {
		s.opts.OnChange()
	}
}

func (s *Service) audit(slug, actor, action, detail string) error {
	err := s.opts.Store.AddPaddlerAudit(store.PaddlerAudit{Slug: slug, Actor: actor, Action: action, Detail: detail})
	if err != nil {
		slog.Error("paddler audit failed", "paddler", slug, "actor", actor, "action", action, "error", err)
	} else {
		slog.Info("paddler action", "paddler", slug, "actor", actor, "action", action)
	}
	return err
}

func (s *Service) sessionClosed(id string) {
	slug, err := s.opts.Store.ClearPaddlerPrimary(id)
	if err != nil {
		slog.Error("clearing paddler primary failed", "session_id", id, "error", err)
		return
	}
	if slug != "" {
		slog.Info("paddler primary closed", "paddler", slug, "session_id", id)
	}
	if slug != "" || s.opts.Sessions.SessionPaddler(id) != nil {
		s.changed()
	}
}

func (s *Service) lookup(slug string) (*store.Paddler, error) {
	row, err := s.opts.Store.Paddler(slug)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Status == archived {
		return nil, messaging.ErrPaddlerUnknown
	}
	return row, nil
}

func (s *Service) homeFor(ctx context.Context, repo, slug string) (home, error) {
	if err := validateSlug(slug); err != nil {
		return home{}, err
	}
	isBase := repo == ""
	if isBase {
		repo = s.opts.HomeBaseDir
	}
	root, err := canonicalRepo(ctx, repo)
	if err != nil {
		return home{}, err
	}
	if isBase && root != repo {
		return home{}, errors.New("home-base is not the root of its Git repository")
	}
	return makeHome(root, slug, isBase), nil
}

func (s *Service) existingHome(ctx context.Context, dir string) (home, error) {
	if !filepath.IsAbs(dir) {
		return home{}, errors.New("paddler home must be an absolute path")
	}
	dir = filepath.Clean(dir)
	slug := filepath.Base(dir)
	if err := validateSlug(slug); err != nil {
		return home{}, err
	}
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != "paddlers" {
		return home{}, errors.New("paddler home must be in a paddlers directory")
	}
	// Derive the repo from the declared layout rather than asking Git to walk
	// from the home: a newly declared or removed paddler path may not exist.
	repo := filepath.Dir(parent)
	if repo == s.opts.HomeBaseDir {
		return s.homeFor(ctx, "", slug)
	}
	if filepath.Base(repo) != ".tandem" {
		return home{}, errors.New("paddler home must be in home-base or <repo>/.tandem/paddlers")
	}
	repo = filepath.Dir(repo)
	h, err := s.homeFor(ctx, repo, slug)
	if err != nil {
		return home{}, err
	}
	if h.repo != repo {
		return home{}, errors.New("paddler home must be at the root of its repository")
	}
	return h, nil
}

type CreateRequest struct {
	Slug           string   `json:"slug,omitempty"`
	Name           string   `json:"name,omitempty"`
	Card           string   `json:"card,omitempty"`
	Charter        string   `json:"charter,omitempty"`
	Home           string   `json:"home,omitempty"`
	Workspaces     []string `json:"workspaces,omitempty"`
	DefaultRepo    string   `json:"defaultRepo,omitempty"`
	Profile        string   `json:"profile,omitempty"`
	PermissionMode string   `json:"permissionMode,omitempty"`
	Browser        string   `json:"browser,omitempty"`
	SessionPolicy  string   `json:"sessionPolicy,omitempty" ts:"PaddlerSessionPolicy"`
	Memory         string   `json:"memory,omitempty"`
}

func (s *Service) Create(ctx context.Context, req CreateRequest) error {
	manifest, err := Render(Manifest{Name: req.Name, Card: req.Card, Profile: req.Profile, PermissionMode: req.PermissionMode, Browser: req.Browser, Workspaces: req.Workspaces, DefaultRepo: req.DefaultRepo, Session: req.SessionPolicy, Charter: req.Charter})
	if err != nil {
		return err
	}
	h, err := s.homeFor(ctx, req.Home, req.Slug)
	if err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(h.slug)()
	if err := s.writeDraft(ctx, h, manifest, req.Memory, "user", ""); err != nil {
		return err
	}
	err = s.opts.Store.UpsertPaddler(store.Paddler{Slug: h.slug, Home: h.dir, Status: active},
		store.PaddlerAudit{Slug: h.slug, Actor: "user", Action: "create"},
		store.PaddlerAudit{Slug: h.slug, Actor: "user", Action: "register", Detail: h.dir})
	if err != nil {
		return err
	}
	slog.Info("paddler created and registered", "paddler", h.slug, "home", h.dir)
	return s.applyWake(h.slug, manifest)
}

func (s *Service) writeDraft(ctx context.Context, h home, paddlerMd, memoryMd, actor, reason string) error {
	if _, err := Parse(h.slug, paddlerMd); err != nil {
		return err
	}
	if err := checkMemory("", memoryMd); err != nil {
		return err
	}
	row, err := s.opts.Store.Paddler(h.slug)
	if err != nil {
		return err
	}
	if row != nil {
		return fmt.Errorf("paddler %q is already registered; use its existing home", h.slug)
	}
	unlock := h.lock()
	defer unlock()
	if _, err := os.Lstat(filepath.Join(h.dir, paddlerFile)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		// If the Git commit succeeded but registration failed, the same
		// draft may retry. Never overwrite an unrelated declaration.
		f, readErr := h.files()
		msg, gitErr := git(ctx, h.repo, "log", "-1", "--format=%B", "--", h.rel(h.dir))
		if readErr == nil && gitErr == nil && f.PaddlerMd == paddlerMd && f.MemoryMd == memoryMd &&
			strings.TrimSpace(msg) == strings.TrimSpace(commitMessage(h.slug, "create", actor, reason)) {
			return nil
		}
		return fmt.Errorf("paddler files already exist at %s; register them instead", h.dir)
	}
	return h.write(ctx, "create", actor, reason, &paddlerMd, &memoryMd, nil)
}

func (s *Service) Register(ctx context.Context, path string) error {
	h, err := s.existingHome(ctx, path)
	if err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(h.slug)()
	row, err := s.opts.Store.Paddler(h.slug)
	if err != nil {
		return err
	}
	if row != nil && row.Home != h.dir {
		return fmt.Errorf("paddler %q is already registered at %s", h.slug, row.Home)
	}
	unlock := h.lock()
	f, err := h.files()
	unlock()
	if err != nil {
		return err
	}
	if _, err := Parse(h.slug, f.PaddlerMd); err != nil {
		return err
	}
	if err := checkMemory(f.MemoryMd, f.MemoryMd); err != nil {
		return err
	}
	if row != nil && row.Status != archived {
		return nil
	}
	err = s.opts.Store.UpsertPaddler(store.Paddler{Slug: h.slug, Home: h.dir, Status: active},
		store.PaddlerAudit{Slug: h.slug, Actor: "user", Action: "register", Detail: h.dir})
	if err != nil {
		return err
	}
	slog.Info("paddler registered", "paddler", h.slug, "home", h.dir)
	return s.applyWake(h.slug, f.PaddlerMd)
}

func (s *Service) Action(ctx context.Context, slug, action string) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	if action == "new_session" {
		_, err := s.startPrimary(ctx, slug, nil, true)
		return err
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.opts.Store.Paddler(slug)
	if err != nil {
		return err
	}
	if row == nil || (row.Status == archived && action != "delete" && action != "archive") {
		return messaging.ErrPaddlerUnknown
	}
	switch action {
	case "pause", "resume":
		status := paused
		if action == "resume" {
			status = active
		}
		if err := s.opts.Store.SetPaddlerStatus(slug, status); err != nil {
			return err
		}
		return s.audit(slug, "user", action, "")
	case "reset_memory":
		empty := ""
		return s.update(ctx, row.Home, nil, &empty, "reset")
	case "archive", "delete":
		if err := s.archive(ctx, row); err != nil {
			return err
		}
		if action == "archive" {
			return nil
		}
		h, err := s.existingHome(ctx, row.Home)
		if err != nil {
			return err
		}
		defer h.lock()()
		if err := h.delete(ctx); err != nil {
			return err
		}
		if err := s.opts.Store.DeletePaddler(slug); err != nil {
			return err
		}
		return s.audit(slug, "user", "delete", row.Home)
	default:
		return fmt.Errorf("unknown paddler action %q", action)
	}
}

// Reorder moves a paddler next to target in the roster order the rail
// shows: after it when after is set, else before it.
func (s *Service) Reorder(ctx context.Context, slug, target string, after bool) error {
	if err := s.opts.Store.ReorderPaddler(slug, target, after); err != nil {
		slog.Warn("paddler reorder failed", "paddler", slug, "target", target, "after", after, "error", err)
		return err
	}
	slog.Info("paddler reordered", "paddler", slug, "target", target, "after", after)
	s.changed()
	return nil
}

// ErrRenameBusy refuses a rename while one of the paddler's sessions is
// working.
var ErrRenameBusy = errors.New("a session of this paddler is working; rename it when its sessions are idle")

// Rename changes a paddler's slug. The paddler keeps everything it owns:
// its home moves to the new slug's directory (one commit), and every stored
// row keyed by the slug moves with it. Its live sessions carry the old slug in
// their system prompt, so they are closed; the next wake starts fresh ones.
// The old slug stays a former slug of the paddler: references to it keep
// resolving (messaging, automation wakes, collections) until another paddler
// registers it.
func (s *Service) Rename(ctx context.Context, slug, newSlug string) error {
	newSlug = strings.TrimSpace(newSlug)
	if err := validateSlug(slug); err != nil {
		return err
	}
	if err := validateSlug(newSlug); err != nil {
		return err
	}
	if slug == newSlug {
		return errors.New("the new slug is the paddler's current slug")
	}
	// Lock both slugs in a fixed order: the new one must not be registered
	// concurrently, and a reverse rename must not deadlock.
	first, second := slug, newSlug
	if second < first {
		first, second = second, first
	}
	defer s.changed()
	defer s.gate(first)()
	defer s.gate(second)()
	log := slog.With("paddler", slug, "new_slug", newSlug)
	row, err := s.opts.Store.Paddler(slug)
	if err != nil {
		return err
	}
	if row == nil || row.Status == archived {
		return messaging.ErrPaddlerUnknown
	}
	if taken, err := s.opts.Store.Paddler(newSlug); err != nil {
		return err
	} else if taken != nil {
		return fmt.Errorf("paddler %q is already registered", newSlug)
	}
	live := s.liveSessions(row)
	for _, agent := range live {
		release, ok := agent.HoldIdleForPaddlerRename()
		if !ok {
			log.Info("paddler rename refused: a session is working", "session_id", agent.ID)
			return ErrRenameBusy
		}
		defer release()
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return err
	}
	for _, agent := range live {
		if err := s.close(ctx, agent.ID); err != nil {
			return err
		}
	}
	unlock := h.lock()
	next, err := h.rename(ctx, newSlug)
	if err != nil {
		unlock()
		log.Error("paddler home rename failed", "home", h.dir, "error", err)
		return err
	}
	host := ""
	if s.opts.HostID != nil {
		host = s.opts.HostID()
	}
	if err := s.opts.Store.RenamePaddler(store.PaddlerRename{From: slug, To: newSlug, Home: next.dir, SelfHost: host}); err != nil {
		log.Error("paddler rename failed after its home moved; rolling back", "home", next.dir, "error", err)
		_, rollbackErr := next.rename(context.WithoutCancel(ctx), slug)
		unlock()
		return errors.Join(err, rollbackErr)
	}
	unlock()
	log.Info("paddler renamed", "home", next.dir, "closed_sessions", len(live))
	if s.opts.EndpointRenamed != nil {
		s.opts.EndpointRenamed(slug, newSlug)
	}
	return nil
}

// liveSessions lists the paddler's live sessions: its primary and any
// thread or promoted session speaking for it.
func (s *Service) liveSessions(row *store.Paddler) []*session.Session {
	var out []*session.Session
	seen := map[string]bool{}
	if primary := s.livePrimary(row); primary != nil {
		out, seen[primary.ID] = append(out, primary), true
	}
	for _, agent := range s.opts.Sessions.List() {
		if seen[agent.ID] {
			continue
		}
		if ident := s.opts.Sessions.SessionPaddler(agent.ID); ident != nil && ident.Slug == row.Slug {
			out, seen[agent.ID] = append(out, agent), true
		}
	}
	return out
}

func (s *Service) archive(ctx context.Context, row *store.Paddler) error {
	if row.Status != archived {
		if err := s.opts.Store.SetPaddlerStatus(row.Slug, archived); err != nil {
			return err
		}
		if err := s.audit(row.Slug, "user", "archive", ""); err != nil {
			return err
		}
	}
	if primary := s.livePrimary(row); primary != nil {
		if err := s.close(ctx, primary.ID); err != nil {
			return err
		}
	}
	for _, agent := range s.opts.Sessions.List() {
		ident := s.opts.Sessions.SessionPaddler(agent.ID)
		if ident == nil || ident.Slug != row.Slug {
			continue
		}
		if err := s.close(ctx, agent.ID); err != nil {
			return err
		}
	}
	if s.opts.LinkRevoker != nil {
		if err := s.opts.LinkRevoker(row.Slug); err != nil {
			return fmt.Errorf("revoke paddler links: %w", err)
		}
	}
	if s.opts.ApplyWake != nil {
		if err := s.opts.ApplyWake(row.Slug, orchestration.Wake{}); err != nil {
			return fmt.Errorf("remove paddler wake policy: %w", err)
		}
	}
	return s.opts.Store.SetPaddlerPrimary(row.Slug, "")
}

// applyWake makes the session policy's inbox lanes and the wake policy
// declared in paddlerMd live. The file is already saved, so a failure here
// leaves the old wake policy in force.
func (s *Service) applyWake(slug, paddlerMd string) error {
	m, err := Parse(slug, paddlerMd)
	if err == nil {
		s.syncLanes(slug, m)
	}
	if s.opts.ApplyWake == nil {
		return nil
	}
	if err == nil {
		err = s.opts.ApplyWake(slug, m.WakeSpec)
	}
	if err != nil {
		slog.Error("paddler wake policy not applied", "paddler", slug, "error", err)
		return fmt.Errorf("paddler.md was saved, but its wake policy was not applied: %w", err)
	}
	return nil
}

func (s *Service) close(ctx context.Context, id string) error {
	closed, err := s.opts.Sessions.Close(ctx, id, true, false, false)
	if err != nil {
		return fmt.Errorf("close paddler session %s: %w", id, err)
	}
	if closed && s.opts.OnSessionClosed != nil {
		s.opts.OnSessionClosed(id)
	}
	return nil
}

// Launch replaces a paddler's primary with a session started the way the user
// configured it (workspace, harness, settings, name) instead of with the
// charter's defaults.
func (s *Service) Launch(ctx context.Context, slug string, launch agentadapter.Spec) (*session.Session, error) {
	if launch.Adapter == "pty" {
		return nil, errors.New("a paddler session needs a transcript (ACP) connection, not a direct terminal")
	}
	return s.startPrimary(ctx, slug, &launch, true)
}

// startPrimary returns the paddler's primary, starting one if needed; manual
// always replaces it. launch, when set, overrides the charter's defaults.
func (s *Service) startPrimary(ctx context.Context, slug string, launch *agentadapter.Spec, manual bool) (*session.Session, error) {
	if err := validateSlug(slug); err != nil {
		return nil, messaging.ErrPaddlerUnknown
	}
	for {
		s.flightMu.Lock()
		if f := s.flights[slug]; f != nil {
			s.flightMu.Unlock()
			select {
			case <-f.done:
				if launch != nil || manual && !f.manual && !f.spawned {
					// A wake that reused a primary (or was denied while
					// paused) does not satisfy an explicit rotation, and no
					// other start satisfies one with its own settings.
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					continue
				}
				if !manual && f.manual && f.err == nil {
					row, err := s.lookup(slug)
					if err != nil {
						return nil, err
					}
					if row.Status == paused {
						return nil, messaging.ErrPaddlerPaused
					}
				}
				return f.session, f.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		f := &flight{done: make(chan struct{}), manual: manual}
		s.flights[slug] = f
		s.flightMu.Unlock()
		f.session, f.err = s.ensurePrimary(ctx, slug, launch, f)
		s.flightMu.Lock()
		delete(s.flights, slug)
		close(f.done)
		s.flightMu.Unlock()
		return f.session, f.err
	}
}

func (s *Service) ensurePrimary(ctx context.Context, slug string, launch *agentadapter.Spec, f *flight) (*session.Session, error) {
	changed := false
	defer func() {
		if changed {
			s.changed()
		}
	}()
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return nil, err
	}
	if row.Status == paused && !f.manual {
		return nil, messaging.ErrPaddlerPaused
	}
	old := s.livePrimary(row)
	if old == nil && row.PrimarySession != "" {
		if _, err := s.opts.Store.ClearPaddlerPrimary(row.PrimarySession); err != nil {
			return nil, err
		}
		changed = true
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return nil, err
	}
	if old != nil && !f.manual {
		m, err := s.manifest(h)
		if err != nil {
			return nil, err
		}
		policy := m.Session
		if !sandboxMatches(m, old) {
			// The manifest confined (or freed) the paddler since.
			policy = "rotate"
		}
		switch policy {
		case "rotate":
		case perWake:
			if !old.IdleForRotation() {
				return old, nil
			}
		case daily:
			rec, err := s.opts.Store.Session(old.ID)
			if err != nil {
				return nil, err
			}
			now := time.Now()
			midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
			if rec == nil || rec.CreatedAt >= midnight.UnixMilli() {
				return old, nil
			}
		default:
			return old, nil
		}
	}
	started := time.Now()
	if old != nil && !old.IdleForRotation() {
		progress.Report(ctx, "Waiting for "+old.DisplayName()+" to finish its turn…")
	}
	for old != nil {
		if err := waitIdle(ctx, old); err != nil {
			return nil, err
		}
		if s.opts.Sessions.Get(old.ID) == nil {
			break
		}
		progress.Report(ctx, "Letting "+old.DisplayName()+" save its memory…")
		err := flush(ctx, old)
		if errors.Is(err, session.ErrNotIdleForRotation) {
			continue
		}
		if err != nil {
			slog.Warn("paddler memory flush failed; rotating anyway", "paddler", slug, "session_id", old.ID, "error", err)
			_ = s.audit(slug, old.ID, "flush_failed", err.Error())
		}
		break
	}
	m, snapshot, err := s.snapshot(h)
	if err != nil {
		return nil, err
	}
	fresh, err := s.opts.Sessions.SpawnPaddler(ctx, registry.PaddlerSpawn{Launch: launch, Repo: s.workspaceFor(m, h), Profile: m.Profile, PermissionMode: m.PermissionMode, Browser: m.Browser, Sandbox: m.Sandbox, Paddler: agentadapter.PaddlerSpec{Slug: slug, Primary: true, Context: snapshot}})
	if err != nil {
		return nil, err
	}
	action := "wake"
	if f.manual || old != nil {
		action = "rotate"
	}
	row.PrimarySession = fresh.ID
	if err := s.opts.Store.UpsertPaddler(*row, store.PaddlerAudit{Slug: slug, Actor: "user", Action: action, Detail: fresh.ID}); err != nil {
		return nil, errors.Join(err, s.close(context.WithoutCancel(ctx), fresh.ID))
	}
	changed = true
	f.spawned = true
	if s.opts.Sessions.Get(fresh.ID) == nil {
		s.sessionClosed(fresh.ID)
		return nil, errors.New("new paddler session closed during launch")
	}
	if old != nil {
		if err := s.close(context.WithoutCancel(ctx), old.ID); err != nil {
			slog.Error("former paddler primary could not be closed", "paddler", slug, "session_id", old.ID, "error", err)
		}
	}
	slog.Info("paddler primary ready", "paddler", slug, "session_id", fresh.ID, "action", action, "duration", time.Since(started))
	return fresh, nil
}

// sandboxMatches reports whether agent runs where the manifest says the
// paddler's sessions run.
func sandboxMatches(m Manifest, agent *session.Session) bool {
	return agent.Spec.Workspace.Sandbox == m.Sandbox
}

func (s *Service) livePrimary(row *store.Paddler) *session.Session {
	if row.PrimarySession == "" {
		return nil
	}
	return s.opts.Sessions.Get(row.PrimarySession)
}

func waitIdle(ctx context.Context, agent *session.Session) error {
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for !agent.IdleForRotation() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-agent.Done():
			return nil
		case <-timer.C:
		}
	}
	return ctx.Err()
}

const flushPrompt = "Before this session is replaced, save anything durable via memory_add/memory_patch; reply NO_REPLY if nothing."

// flushEvent marks the turn in which a session about to be replaced saves what
// it knows.
type flushEvent struct{}

func (flushEvent) EventKind() string { return "paddler_flush" }

func flush(ctx context.Context, agent *session.Session) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stop, err := agent.PromptWithEventWhenIdle(ctx, []agentadapter.PromptBlock{{Type: "text", Text: flushPrompt}}, flushEvent{})
	if err == nil && stop != "" && stop != "end_turn" {
		return fmt.Errorf("memory flush ended with %s", stop)
	}
	return err
}

// QuotaLaunch returns the repository and saved profile reference a fresh
// session uses. Host usage is not representative of a sandbox's credentials.
func (s *Service) QuotaLaunch(ctx context.Context, slug string) (repo, profile string, err error) {
	row, err := s.lookup(slug)
	if err != nil {
		return "", "", err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return "", "", err
	}
	m, err := s.manifest(h)
	if err != nil {
		return "", "", err
	}
	if m.Sandbox != "" {
		return "", "", fmt.Errorf("host quota cannot be used for sandbox %q", m.Sandbox)
	}
	return s.workspaceFor(m, h), m.Profile, nil
}

func (s *Service) manifest(h home) (Manifest, error) {
	defer h.lock()()
	f, err := h.files()
	if err != nil {
		return Manifest{}, err
	}
	return s.parseManifest(h.slug, f.PaddlerMd)
}

func (s *Service) parseManifest(slug, text string) (Manifest, error) {
	m, err := Parse(slug, text)
	for i, path := range m.Workspaces {
		m.Workspaces[i] = expandHome(path, s.opts.UserHome)
	}
	m.DefaultRepo = expandHome(m.DefaultRepo, s.opts.UserHome)
	return m, err
}

func (s *Service) snapshot(h home) (Manifest, string, error) {
	defer h.lock()()
	f, err := h.files()
	if err != nil {
		return Manifest{}, "", err
	}
	m, err := s.parseManifest(h.slug, f.PaddlerMd)
	if err != nil {
		return m, "", err
	}
	if err := checkMemory(f.MemoryMd, f.MemoryMd); err != nil {
		return m, "", err
	}
	var text strings.Builder
	fmt.Fprintf(&text, "## Tandem paddler: %s (%s)\n\n### Charter\n\n%s\n\n### MEMORY.md\n\n%s", m.Name, h.slug, m.Charter, f.MemoryMd)
	notes, err := h.notes()
	if err != nil {
		return m, "", err
	}
	if len(notes) != 0 {
		text.WriteString("\n\n### Notes\n\nRead these with the tandem-paddlers tool note_read when the work needs them.\n")
		for _, note := range notes {
			fmt.Fprintf(&text, "\n- %s", note)
		}
	}
	text.WriteString("\n\nThis is the paddler context snapshot for this session. Keep durable learning in your paddler's home memory with the tandem-paddlers tools memory_add, memory_patch, and memory_remove, and put longer detail in notes with note_write, pointed to from MEMORY.md; give a reason for each change. Do not edit a copy of MEMORY.md or notes in your worktree.")
	return m, text.String(), nil
}
