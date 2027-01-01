package paddler

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/store"
)

type MessagingLink struct {
	Peer     messaging.Address `json:"peer"`
	Outgoing bool              `json:"outgoing,omitempty"`
	Paused   bool              `json:"paused,omitempty"`
}

//ts:name PaddlerView
type View struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	Card           string `json:"card,omitempty"`
	Status         string `json:"status" ts:"PaddlerStatus"`
	Home           string `json:"home"`
	HomeRepo       string `json:"homeRepo"`
	Ref            string `json:"ref"`
	Profile        string `json:"profile,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	// Browser is the saved browser profile (id or name) each session's default
	// browser starts from.
	Browser string `json:"browser,omitempty"`
	// Sandbox (config.yml `sandboxes`) is what its sessions run in instead of
	// on the host.
	Sandbox             string          `json:"sandbox,omitempty"`
	Workspaces          []string        `json:"workspaces" ts:"nonnull"`
	DefaultRepo         string          `json:"defaultRepo,omitempty"`
	SessionPolicy       string          `json:"sessionPolicy" ts:"PaddlerSessionPolicy"`
	PrimarySessionID    string          `json:"primarySessionId,omitempty"`
	DashboardArtifactID string          `json:"dashboardArtifactId,omitempty"`
	SessionIDs          []string        `json:"sessionIds" ts:"nonnull"`
	LastActivity        string          `json:"lastActivity,omitempty"`
	LinkCount           int             `json:"linkCount"`
	Links               []MessagingLink `json:"links,omitempty"`
	InboxPending        int             `json:"inboxPending,omitempty"`
	InboxFailed         int             `json:"inboxFailed,omitempty"`
	MemoryBytes         int             `json:"memoryBytes"`
	MemoryLimit         int             `json:"memoryLimit"`
	CreatedAt           string          `json:"createdAt"`
	Error               string          `json:"error,omitempty"`
}

//ts:name AvailablePaddler
type Available struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Card     string `json:"card,omitempty"`
	Home     string `json:"home"`
	HomeRepo string `json:"homeRepo"`
	Error    string `json:"error,omitempty"`
}

type Roster struct {
	Paddlers  []View      `json:"paddlers"`
	Available []Available `json:"available"`
	Proposals []Proposal  `json:"proposals"`
}

func formatTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// recordedHome reconstructs a home recorded by create or register. Both
// kinds of home are stored canonically; listing needs no Git subprocess.
func (s *Service) recordedHome(row store.Paddler) home {
	repo := filepath.Dir(filepath.Dir(row.Home))
	if repo != s.opts.HomeBaseDir && filepath.Base(repo) == ".tandem" {
		repo = filepath.Dir(repo)
	}
	return home{slug: row.Slug, dir: row.Home, repo: repo}
}

func (s *Service) paddlerMetadata(h home) (Manifest, int, error) {
	defer h.lock()()
	if err := h.checkPath(); err != nil {
		return Manifest{}, 0, err
	}
	manifest, err := os.ReadFile(filepath.Join(h.dir, paddlerFile))
	if err != nil {
		return Manifest{}, 0, err
	}
	m, err := s.parseManifest(h.slug, string(manifest))
	memory, statErr := os.Stat(filepath.Join(h.dir, memoryFile))
	if statErr == nil {
		return m, int(memory.Size()), err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return m, 0, err
	}
	return m, 0, errors.Join(err, statErr)
}

func (s *Service) ListPaddlers() []messaging.PaddlerEndpoint {
	rows, err := s.opts.Store.Paddlers()
	if err != nil {
		slog.Error("list paddler endpoints failed", "error", err)
		return nil
	}
	out := make([]messaging.PaddlerEndpoint, 0, len(rows))
	for _, row := range rows {
		if row.Status == archived {
			continue
		}
		e := messaging.PaddlerEndpoint{Slug: row.Slug, Name: row.Slug, Status: row.Status}
		e.FormerSlugs, err = s.opts.Store.FormerPaddlerSlugs(row.Slug)
		if err != nil {
			slog.Warn("paddler former slugs lookup failed", "paddler", row.Slug, "error", err)
		}
		if m, _, err := s.paddlerMetadata(s.recordedHome(row)); err == nil {
			e.Name, e.Card = m.Name, m.Card
		}
		if agent := s.livePrimary(&row); agent != nil {
			e.PrimarySession = agent.ID
		}
		out = append(out, e)
	}
	return out
}

func (s *Service) List(ctx context.Context) (Roster, error) {
	rows, err := s.opts.Store.Paddlers()
	if err != nil {
		return Roster{}, err
	}
	proposals, err := s.proposals()
	if err != nil {
		return Roster{}, err
	}
	roster := Roster{Paddlers: make([]View, 0, len(rows)), Available: []Available{}, Proposals: proposals}
	linked, err := s.opts.Store.AllAgentMsgLinks()
	if err != nil {
		return Roster{}, err
	}
	inboxes, err := s.opts.Store.PaddlerInboxCounts()
	if err != nil {
		return Roster{}, err
	}
	existing := make(map[string]string, len(rows))
	names := make(map[string]string, len(rows))
	type activity struct {
		ids  []string
		last time.Time
	}
	live := make(map[string]activity, len(rows))
	primaryOwner := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.PrimarySession != "" {
			primaryOwner[row.PrimarySession] = row.Slug
		}
	}
	if len(rows) > 0 {
		for _, agent := range s.opts.Sessions.List() {
			names[agent.ID] = agent.DisplayName()
			slug := primaryOwner[agent.ID]
			if ident := agent.Spec.Paddler; ident != nil {
				slug = ident.Slug
			}
			if slug == "" {
				continue
			}
			cur := live[slug]
			cur.ids = append(cur.ids, agent.ID)
			if at := agent.LastActivity(); at.After(cur.last) {
				cur.last = at
			}
			live[slug] = cur
		}
	}
	host := "local"
	if s.opts.HostID != nil {
		host = s.opts.HostID()
	}
	for _, row := range rows {
		existing[row.Slug] = row.Status
		if row.Status == archived {
			continue
		}
		h := s.recordedHome(row)
		v := View{Slug: row.Slug, Name: row.Slug, Status: row.Status, Home: h.dir, HomeRepo: h.repo, SessionPolicy: persistent, MemoryLimit: MemoryLimit, CreatedAt: formatTime(row.CreatedAt), Workspaces: []string{}, SessionIDs: []string{}}
		v.DashboardArtifactID = row.DashboardArtifactID
		v.LastActivity = formatTime(row.UpdatedAt)
		inbox := inboxes[row.Slug]
		v.InboxPending, v.InboxFailed = inbox.Pending, inbox.Failed
		m, bytes, err := s.paddlerMetadata(h)
		v.MemoryBytes = bytes
		if err != nil {
			v.Error = err.Error()
		} else {
			v.Name, v.Card, v.Profile, v.PermissionMode, v.Browser, v.DefaultRepo, v.SessionPolicy = m.Name, m.Card, m.Profile, m.PermissionMode, m.Browser, m.DefaultRepo, m.Session
			v.Sandbox = m.Sandbox
			if m.Workspaces != nil {
				v.Workspaces = m.Workspaces
			}
		}
		endpoint := messaging.PaddlerEndpointID(row.Slug)
		v.Ref = "@paddler:" + host + "/" + row.Slug
		if s.opts.Ref != nil {
			v.Ref = s.opts.Ref(messaging.Address{Host: host, Agent: endpoint, Name: v.Name})
		}
		if a, ok := live[row.Slug]; ok {
			v.SessionIDs = a.ids
			slices.Sort(v.SessionIDs)
			v.LastActivity = a.last.UTC().Format(time.RFC3339Nano)
		}
		if agent := s.livePrimary(&row); agent != nil {
			v.PrimarySessionID = agent.ID
		}
		for _, link := range linked {
			if link.ToSession == endpoint {
				v.Links = append(v.Links, MessagingLink{
					Peer:   messaging.Address{Host: link.FromHost, Agent: link.FromAgent, Name: link.FromName},
					Paused: link.Paused,
				})
			} else if link.FromHost == host && link.FromAgent == endpoint {
				v.Links = append(v.Links, MessagingLink{
					Peer:     messaging.Address{Host: host, Agent: link.ToSession, Name: names[link.ToSession]},
					Outgoing: true,
					Paused:   link.Paused,
				})
			}
		}
		v.LinkCount = len(v.Links)
		roster.Paddlers = append(roster.Paddlers, v)
	}
	roster.Available = s.discover(ctx, existing)
	return roster, ctx.Err()
}

func (s *Service) discover(ctx context.Context, existing map[string]string) []Available {
	out := []Available{}
	seen := map[string]bool{}
	scan := func(repo string, base bool) {
		parent := filepath.Dir(makeHome(repo, "slug", base).dir)
		if seen[parent] {
			return
		}
		seen[parent] = true
		entries, err := os.ReadDir(parent)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("discover paddler homes failed", "path", parent, "error", err)
			}
			return
		}
		for _, entry := range entries {
			slug := entry.Name()
			if !entry.IsDir() || !slugPattern.MatchString(slug) {
				continue
			}
			status := existing[slug]
			if status != "" && status != archived {
				continue
			}
			h := makeHome(repo, slug, base)
			if _, err := os.Lstat(filepath.Join(h.dir, paddlerFile)); errors.Is(err, os.ErrNotExist) {
				continue
			}
			row := Available{Slug: slug, Name: slug, Home: h.dir, HomeRepo: h.repo}
			if m, _, err := s.paddlerMetadata(h); err != nil {
				row.Error = err.Error()
			} else {
				row.Name, row.Card = m.Name, m.Card
			}
			out = append(out, row)
		}
	}
	if base, err := filepath.EvalSymlinks(s.opts.HomeBaseDir); err == nil {
		scan(base, true)
	}
	for _, root := range s.opts.ProjectRoots {
		abs, err := filepath.Abs(expandHome(root, s.opts.UserHome))
		if err != nil {
			continue
		}
		root, err = filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		var walk func(string, int)
		walk = func(dir string, depth int) {
			if ctx.Err() != nil {
				return
			}
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				scan(dir, false)
				return
			}
			if depth >= s.opts.DirScanDepth {
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, entry := range entries {
				name := entry.Name()
				if !entry.IsDir() || strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
					continue
				}
				walk(filepath.Join(dir, name), depth+1)
			}
		}
		walk(root, 0)
	}
	slices.SortFunc(out, func(a, b Available) int {
		if diff := strings.Compare(a.Slug, b.Slug); diff != 0 {
			return diff
		}
		return strings.Compare(a.Home, b.Home)
	})
	return out
}
