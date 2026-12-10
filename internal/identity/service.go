package identity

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
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	active   = "active"
	paused   = "paused"
	archived = "archived"
)

type sessions interface {
	Get(id string) *session.Session
	List() []*session.Session
	SpawnIdentity(context.Context, registry.IdentitySpawn) (*session.Session, error)
	Close(context.Context, string, bool, bool, bool) (bool, error)
	OnSessionClosed(func(string))
	SessionIdentity(string) *agentadapter.IdentitySpec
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
	// ApplyWake makes an identity's declared wake policy live. It runs only
	// after a human approves or saves identity.md (and with an empty policy
	// on archive), never on files read from disk at startup.
	ApplyWake func(slug string, w orchestration.Wake) error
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

var _ messaging.Identities = (*Service)(nil)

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
	err := s.opts.Store.AddIdentityAudit(store.IdentityAudit{Slug: slug, Actor: actor, Action: action, Detail: detail})
	if err != nil {
		slog.Error("identity audit failed", "identity", slug, "actor", actor, "action", action, "error", err)
	} else {
		slog.Info("identity action", "identity", slug, "actor", actor, "action", action)
	}
	return err
}

func (s *Service) sessionClosed(id string) {
	slug, err := s.opts.Store.ClearIdentityPrimary(id)
	if err != nil {
		slog.Error("clearing identity primary failed", "session_id", id, "error", err)
		return
	}
	if slug != "" {
		slog.Info("identity primary closed", "identity", slug, "session_id", id)
	}
	if slug != "" || s.opts.Sessions.SessionIdentity(id) != nil {
		s.changed()
	}
}

func (s *Service) lookup(slug string) (*store.Identity, error) {
	row, err := s.opts.Store.Identity(slug)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Status == archived {
		return nil, messaging.ErrIdentityUnknown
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
		return home{}, errors.New("identity home must be an absolute path")
	}
	dir = filepath.Clean(dir)
	slug := filepath.Base(dir)
	if err := validateSlug(slug); err != nil {
		return home{}, err
	}
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != "identities" {
		return home{}, errors.New("identity home must be in an identities directory")
	}
	// Derive the repo from the declared layout rather than asking Git to walk
	// from the home: a newly declared or removed identity path may not exist.
	repo := filepath.Dir(parent)
	if repo == s.opts.HomeBaseDir {
		return s.homeFor(ctx, "", slug)
	}
	if filepath.Base(repo) != ".tandem" {
		return home{}, errors.New("identity home must be in home-base or <repo>/.tandem/identities")
	}
	repo = filepath.Dir(repo)
	h, err := s.homeFor(ctx, repo, slug)
	if err != nil {
		return home{}, err
	}
	if h.repo != repo {
		return home{}, errors.New("identity home must be at the root of its repository")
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
	SessionPolicy  string   `json:"sessionPolicy,omitempty"`
	Memory         string   `json:"memory,omitempty"`
}

func (s *Service) Create(ctx context.Context, req CreateRequest) error {
	manifest, err := Render(Manifest{Name: req.Name, Card: req.Card, Profile: req.Profile, PermissionMode: req.PermissionMode, Workspaces: req.Workspaces, DefaultRepo: req.DefaultRepo, Session: req.SessionPolicy, Charter: req.Charter})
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
	err = s.opts.Store.UpsertIdentity(store.Identity{Slug: h.slug, Home: h.dir, Status: active},
		store.IdentityAudit{Slug: h.slug, Actor: "user", Action: "create"},
		store.IdentityAudit{Slug: h.slug, Actor: "user", Action: "register", Detail: h.dir})
	if err != nil {
		return err
	}
	slog.Info("identity created and registered", "identity", h.slug, "home", h.dir)
	return s.applyWake(h.slug, manifest)
}

func (s *Service) writeDraft(ctx context.Context, h home, identityMd, memoryMd, actor, reason string) error {
	if _, err := Parse(h.slug, identityMd); err != nil {
		return err
	}
	if err := checkMemory("", memoryMd); err != nil {
		return err
	}
	row, err := s.opts.Store.Identity(h.slug)
	if err != nil {
		return err
	}
	if row != nil {
		return fmt.Errorf("identity %q is already registered; use its existing home", h.slug)
	}
	unlock := h.lock()
	defer unlock()
	if _, err := os.Lstat(filepath.Join(h.dir, identityFile)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		// If the Git commit succeeded but registration failed, the same
		// draft may retry. Never overwrite an unrelated declaration.
		f, readErr := h.files()
		msg, gitErr := git(ctx, h.repo, "log", "-1", "--format=%B", "--", h.rel(h.dir))
		if readErr == nil && gitErr == nil && f.IdentityMd == identityMd && f.MemoryMd == memoryMd &&
			strings.TrimSpace(msg) == strings.TrimSpace(commitMessage(h.slug, "create", actor, reason)) {
			return nil
		}
		return fmt.Errorf("identity files already exist at %s; register them instead", h.dir)
	}
	return h.write(ctx, "create", actor, reason, &identityMd, &memoryMd)
}

func (s *Service) Register(ctx context.Context, path string) error {
	h, err := s.existingHome(ctx, path)
	if err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(h.slug)()
	row, err := s.opts.Store.Identity(h.slug)
	if err != nil {
		return err
	}
	if row != nil && row.Home != h.dir {
		return fmt.Errorf("identity %q is already registered at %s", h.slug, row.Home)
	}
	unlock := h.lock()
	f, err := h.files()
	unlock()
	if err != nil {
		return err
	}
	if _, err := Parse(h.slug, f.IdentityMd); err != nil {
		return err
	}
	if err := checkMemory(f.MemoryMd, f.MemoryMd); err != nil {
		return err
	}
	if row != nil && row.Status != archived {
		return nil
	}
	err = s.opts.Store.UpsertIdentity(store.Identity{Slug: h.slug, Home: h.dir, Status: active},
		store.IdentityAudit{Slug: h.slug, Actor: "user", Action: "register", Detail: h.dir})
	if err != nil {
		return err
	}
	slog.Info("identity registered", "identity", h.slug, "home", h.dir)
	return s.applyWake(h.slug, f.IdentityMd)
}

func (s *Service) Action(ctx context.Context, slug, action string) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	if action == "new_session" {
		_, err := s.Rotate(ctx, slug, "")
		return err
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.opts.Store.Identity(slug)
	if err != nil {
		return err
	}
	if row == nil || (row.Status == archived && action != "delete" && action != "archive") {
		return messaging.ErrIdentityUnknown
	}
	switch action {
	case "pause", "resume":
		status := paused
		if action == "resume" {
			status = active
		}
		if err := s.opts.Store.SetIdentityStatus(slug, status); err != nil {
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
		if err := s.opts.Store.DeleteIdentity(slug); err != nil {
			return err
		}
		return s.audit(slug, "user", "delete", row.Home)
	default:
		return fmt.Errorf("unknown identity action %q", action)
	}
}

func (s *Service) archive(ctx context.Context, row *store.Identity) error {
	if row.Status != archived {
		if err := s.opts.Store.SetIdentityStatus(row.Slug, archived); err != nil {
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
		ident := s.opts.Sessions.SessionIdentity(agent.ID)
		if ident == nil || ident.Slug != row.Slug {
			continue
		}
		if err := s.close(ctx, agent.ID); err != nil {
			return err
		}
	}
	if s.opts.LinkRevoker != nil {
		if err := s.opts.LinkRevoker(row.Slug); err != nil {
			return fmt.Errorf("revoke identity links: %w", err)
		}
	}
	if s.opts.ApplyWake != nil {
		if err := s.opts.ApplyWake(row.Slug, orchestration.Wake{}); err != nil {
			return fmt.Errorf("remove identity wake policy: %w", err)
		}
	}
	return s.opts.Store.SetIdentityPrimary(row.Slug, "")
}

// applyWake makes the wake policy declared in identityMd live. The file is
// already saved, so a failure here leaves the old policy in force.
func (s *Service) applyWake(slug, identityMd string) error {
	if s.opts.ApplyWake == nil {
		return nil
	}
	m, err := Parse(slug, identityMd)
	if err == nil {
		err = s.opts.ApplyWake(slug, m.WakeSpec)
	}
	if err != nil {
		slog.Error("identity wake policy not applied", "identity", slug, "error", err)
		return fmt.Errorf("identity.md was saved, but its wake policy was not applied: %w", err)
	}
	return nil
}

func (s *Service) close(ctx context.Context, id string) error {
	closed, err := s.opts.Sessions.Close(ctx, id, true, false, false)
	if err != nil {
		return fmt.Errorf("close identity session %s: %w", id, err)
	}
	if closed && s.opts.OnSessionClosed != nil {
		s.opts.OnSessionClosed(id)
	}
	return nil
}

func (s *Service) IdentityOfPrimary(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	slug, err := s.opts.Store.IdentitySlugForPrimary(id)
	if err != nil {
		slog.Error("look up identity primary failed", "session_id", id, "error", err)
		return "", false
	}
	return slug, slug != "" && s.opts.Sessions.Get(id) != nil
}

func (s *Service) WakePrimary(ctx context.Context, slug string) (*session.Session, error) {
	return s.startPrimary(ctx, slug, "", false)
}

// Rotate replaces an identity's primary. A nonempty repo overrides the
// charter's workspace selection for the replacement session.
func (s *Service) Rotate(ctx context.Context, slug, repo string) (*session.Session, error) {
	return s.startPrimary(ctx, slug, repo, true)
}

func (s *Service) startPrimary(ctx context.Context, slug, repo string, manual bool) (*session.Session, error) {
	if err := validateSlug(slug); err != nil {
		return nil, messaging.ErrIdentityUnknown
	}
	for {
		s.flightMu.Lock()
		if f := s.flights[slug]; f != nil {
			s.flightMu.Unlock()
			select {
			case <-f.done:
				if manual && !f.manual && !f.spawned {
					// A wake that reused a primary (or was denied while
					// paused) does not satisfy an explicit rotation.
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
						return nil, messaging.ErrIdentityPaused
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
		f.session, f.err = s.ensurePrimary(ctx, slug, repo, f)
		s.flightMu.Lock()
		delete(s.flights, slug)
		close(f.done)
		s.flightMu.Unlock()
		return f.session, f.err
	}
}

func (s *Service) ensurePrimary(ctx context.Context, slug, repo string, f *flight) (*session.Session, error) {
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
		return nil, messaging.ErrIdentityPaused
	}
	old := s.livePrimary(row)
	if old == nil && row.PrimarySession != "" {
		if _, err := s.opts.Store.ClearIdentityPrimary(row.PrimarySession); err != nil {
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
		switch m.Session {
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
	for old != nil {
		if err := waitIdle(ctx, old); err != nil {
			return nil, err
		}
		if s.opts.Sessions.Get(old.ID) == nil {
			break
		}
		err := flush(ctx, old)
		if errors.Is(err, session.ErrNotIdleForRotation) {
			continue
		}
		if err != nil {
			slog.Warn("identity memory flush failed; rotating anyway", "identity", slug, "session_id", old.ID, "error", err)
			_ = s.audit(slug, old.ID, "flush_failed", err.Error())
		}
		break
	}
	m, snapshot, err := s.snapshot(h)
	if err != nil {
		return nil, err
	}
	if repo == "" {
		repo = m.DefaultRepo
	}
	if repo == "" && len(m.Workspaces) > 0 {
		repo = m.Workspaces[0]
	}
	if repo == "" {
		repo = h.repo
	}
	fresh, err := s.opts.Sessions.SpawnIdentity(ctx, registry.IdentitySpawn{Repo: repo, Profile: m.Profile, PermissionMode: m.PermissionMode, Identity: agentadapter.IdentitySpec{Slug: slug, Primary: true, Context: snapshot}})
	if err != nil {
		return nil, err
	}
	action := "wake"
	if f.manual || old != nil {
		action = "rotate"
	}
	row.PrimarySession = fresh.ID
	if err := s.opts.Store.UpsertIdentity(*row, store.IdentityAudit{Slug: slug, Actor: "user", Action: action, Detail: fresh.ID}); err != nil {
		return nil, errors.Join(err, s.close(context.WithoutCancel(ctx), fresh.ID))
	}
	changed = true
	f.spawned = true
	if s.opts.Sessions.Get(fresh.ID) == nil {
		s.sessionClosed(fresh.ID)
		return nil, errors.New("new identity session closed during launch")
	}
	if old != nil {
		if err := s.close(context.WithoutCancel(ctx), old.ID); err != nil {
			slog.Error("former identity primary could not be closed", "identity", slug, "session_id", old.ID, "error", err)
		}
	}
	slog.Info("identity primary ready", "identity", slug, "session_id", fresh.ID, "action", action, "duration", time.Since(started))
	return fresh, nil
}

func (s *Service) livePrimary(row *store.Identity) *session.Session {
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

func flush(ctx context.Context, agent *session.Session) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stop, err := agent.PromptWithEventWhenIdle(ctx, []agentadapter.PromptBlock{{Type: "text", Text: flushPrompt}}, eventlog.Event{Kind: "identity_flush", Payload: []byte(`{"kind":"identity_flush"}`)})
	if err == nil && stop != "" && stop != "end_turn" {
		return fmt.Errorf("memory flush ended with %s", stop)
	}
	return err
}

func (s *Service) manifest(h home) (Manifest, error) {
	defer h.lock()()
	f, err := h.files()
	if err != nil {
		return Manifest{}, err
	}
	return s.parseManifest(h.slug, f.IdentityMd)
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
	m, err := s.parseManifest(h.slug, f.IdentityMd)
	if err != nil {
		return m, "", err
	}
	if err := checkMemory(f.MemoryMd, f.MemoryMd); err != nil {
		return m, "", err
	}
	var text strings.Builder
	fmt.Fprintf(&text, "## Tandem identity: %s (%s)\n\n### Charter\n\n%s\n\n### MEMORY.md\n\n%s", m.Name, h.slug, m.Charter, f.MemoryMd)
	notesDir := filepath.Join(h.dir, "notes")
	if info, err := os.Lstat(notesDir); err == nil && info.IsDir() {
		text.WriteString("\n\n### Notes\n")
		err := filepath.WalkDir(notesDir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				fmt.Fprintf(&text, "\n- %s", h.rel(path))
			}
			return nil
		})
		if err != nil {
			return m, "", err
		}
	}
	text.WriteString("\n\nThis is the identity context snapshot for this session. Keep durable learning in your identity's home memory with the tandem-identities tools memory_add, memory_patch, and memory_remove; give a reason for each change. Do not edit a copy of MEMORY.md in your worktree.")
	return m, text.String(), nil
}
