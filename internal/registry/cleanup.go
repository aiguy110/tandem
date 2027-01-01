package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
)

// DefaultCleanupIdleAfter is how long an open session must be idle before the
// cleanup list offers it.
const DefaultCleanupIdleAfter = 24 * time.Hour

const (
	cleanupInspectWorkers = 6
	diskUsageTTL          = 10 * time.Minute
	diskUsageTimeout      = 2 * time.Minute
)

// CleanupItem is one row of the stale session and worktree list
// (docs/orchestration.md). Kind "session" is an open, idle top-level session;
// kind "worktree" is a managed worktree no open session uses: left behind by a
// closed session, or registered with Git with no session record at all.
type CleanupItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind" ts:"'session' | 'worktree'"`
	SessionID string `json:"sessionId,omitempty"`
	Name      string `json:"name,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Status    string `json:"status,omitempty"`
	// Sessions names the closed sessions that worked in a worktree item.
	Sessions []string `json:"sessions,omitempty"`
	Path     string   `json:"path,omitempty"`
	Repo     string   `json:"repo,omitempty"`
	// Managed: a Tandem-provisioned worktree, which delete may remove.
	Managed bool `json:"managed"`
	// Missing: Git registers the worktree but its directory is gone.
	Missing      bool                  `json:"missing,omitempty"`
	LastActivity int64                 `json:"lastActivity,omitempty"`
	Git          *workspace.Inspection `json:"git,omitempty"`
	// InUse explains why no action may run now (a turn in progress, …).
	InUse string `json:"inUse,omitempty"`
	// Cohabitants are other open sessions in the same checkout; they block
	// delete but not archive.
	Cohabitants []string `json:"cohabitants,omitempty"`
	Error       string   `json:"error,omitempty"`
}

type CleanupReport struct {
	GeneratedAt  int64         `json:"generatedAt"`
	IdleAfterMS  int64         `json:"idleAfterMs"`
	WorktreesDir string        `json:"worktreesDir"`
	Items        []CleanupItem `json:"items" ts:"nonnull"`
}

// CleanupAction archives (closes, keeping the worktree) or deletes (closes and
// removes the worktree, keeping the branch) one cleanup item. AcceptLoss must
// equal the item's current Git.LossDigest when the removal would lose work.
type CleanupAction struct {
	Action     string `json:"action"`
	SessionID  string `json:"sessionId,omitempty"`
	Path       string `json:"path,omitempty"`
	AcceptLoss string `json:"acceptLoss,omitempty"`
}

type sessionRecord struct {
	rec  store.Session
	spec agentadapter.Spec
}

func (r *Registry) cleanupRecords() ([]sessionRecord, error) {
	rows, err := r.store.AllSessions()
	if err != nil {
		return nil, err
	}
	out := make([]sessionRecord, 0, len(rows))
	for _, rec := range rows {
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			slog.Warn("cleanup skipped session with undecodable spec", "session_id", rec.ID, "error", err)
			continue
		}
		out = append(out, sessionRecord{rec: rec, spec: spec})
	}
	return out, nil
}

// CleanupList reports open sessions idle for at least idleAfter and every
// managed worktree no open session uses, oldest activity first.
func (r *Registry) CleanupList(ctx context.Context, idleAfter time.Duration) (*CleanupReport, error) {
	start := time.Now()
	if idleAfter <= 0 {
		idleAfter = DefaultCleanupIdleAfter
	}
	records, err := r.cleanupRecords()
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(records))
	for i, sr := range records {
		ids[i] = sr.rec.ID
	}
	activity, err := r.store.LastActivity(ids)
	if err != nil {
		return nil, fmt.Errorf("read session activity: %w", err)
	}
	lastActivity := func(sr sessionRecord) int64 {
		if ts, ok := activity[sr.rec.ID]; ok {
			return ts
		}
		return sr.rec.CreatedAt
	}

	now := time.Now()
	// Items is never nil: an empty report must encode as [] so clients can
	// iterate it.
	report := &CleanupReport{GeneratedAt: now.UnixMilli(), IdleAfterMS: idleAfter.Milliseconds(), WorktreesDir: r.workspace.WorktreesDir(), Items: []CleanupItem{}}
	// Inspections run after the item list is final; jobs name items by index.
	type job struct {
		index int
		ws    workspace.Workspace
	}
	var jobs []job
	openPaths := map[string]bool{}
	closedByPath := map[string][]sessionRecord{}
	repos := map[string]bool{}
	for _, sr := range records {
		if sr.spec.Workspace.Kind == workspace.KindWorktree && sr.spec.Workspace.Repo != "" {
			repos[sr.spec.Workspace.Repo] = true
		}
		path := cleanPath(sr.rec.CWD)
		if sr.rec.ClosedAt != nil {
			if path != "" {
				closedByPath[path] = append(closedByPath[path], sr)
			}
			continue
		}
		if path != "" {
			openPaths[path] = true
		}
		if r.subagents.has(sr.rec.ID) {
			continue
		}
		last := lastActivity(sr)
		if now.Sub(time.UnixMilli(last)) < idleAfter {
			continue
		}
		ws := sr.spec.Workspace
		item := CleanupItem{
			ID: "session:" + sr.rec.ID, Kind: "session", SessionID: sr.rec.ID, Name: sr.rec.Name,
			Agent: sr.spec.Agent, Status: sr.rec.Status, Path: sr.rec.CWD, Repo: ws.Repo,
			Managed:      ws.Kind == workspace.KindWorktree && r.workspace.Managed(sr.rec.CWD),
			LastActivity: last,
		}
		if s := r.Get(sr.rec.ID); s != nil {
			item.Status = string(s.Status())
			if d := s.DisplayName(); d != "" {
				item.Name = d
			}
		}
		item.InUse = r.sessionInUse(sr.rec.ID)
		if ws.Kind == workspace.KindWorktree {
			item.Cohabitants = r.Cohabitants(sr.rec.CWD, sr.rec.ID)
			if _, err := os.Stat(sr.rec.CWD); err != nil {
				item.Missing = true
			} else {
				jobs = append(jobs, job{len(report.Items), ws})
			}
		}
		report.Items = append(report.Items, item)
	}

	worktreeItems := 0
	for repo := range repos {
		if _, err := os.Stat(repo); err != nil {
			continue
		}
		registered, err := r.workspace.ManagedWorktrees(ctx, repo)
		if err != nil {
			slog.Warn("cleanup could not list repository worktrees", "repo", repo, "error", err)
			continue
		}
		for _, wt := range registered {
			path := cleanPath(wt.Path)
			if openPaths[path] {
				continue
			}
			item := CleanupItem{ID: "worktree:" + wt.Path, Kind: "worktree", Path: wt.Path, Repo: repo, Managed: true, Missing: wt.Missing}
			ws := workspace.Workspace{Kind: workspace.KindWorktree, Repo: repo, Branch: wt.Branch}
			if closed := closedByPath[path]; len(closed) > 0 {
				// AllSessions is newest first; the latest session's
				// integration target is the one the user last worked toward.
				ws = closed[0].spec.Workspace
				for _, sr := range closed {
					item.Sessions = append(item.Sessions, sr.rec.Name)
					item.LastActivity = max(item.LastActivity, lastActivity(sr))
				}
			}
			if info, err := os.Stat(wt.Path); err == nil {
				item.LastActivity = max(item.LastActivity, info.ModTime().UnixMilli())
			}
			if !wt.Missing {
				jobs = append(jobs, job{len(report.Items), ws})
			}
			report.Items = append(report.Items, item)
			worktreeItems++
		}
	}

	sem := make(chan struct{}, cleanupInspectWorkers)
	var wg sync.WaitGroup
	for _, j := range jobs {
		item := &report.Items[j.index]
		ws := j.ws
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			in, err := r.workspace.Inspect(ctx, item.Path, ws)
			if err != nil {
				item.Error = err.Error()
				slog.Warn("cleanup inspection failed", "path", item.Path, "item", item.ID, "error", err)
				return
			}
			item.Git = in
			if item.Kind == "worktree" {
				item.LastActivity = max(item.LastActivity, in.HeadTime)
			}
		}()
	}
	wg.Wait()
	sort.SliceStable(report.Items, func(i, j int) bool { return report.Items[i].LastActivity < report.Items[j].LastActivity })
	slog.Info("cleanup list built", "items", len(report.Items), "worktree_items", worktreeItems, "repos", len(repos), "inspected", len(jobs), "idle_after", idleAfter.String(), "elapsed_ms", time.Since(start).Milliseconds())
	return report, nil
}

func cleanPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return abs
}

// sessionInUse explains why a session must not be closed now, or "".
func (r *Registry) sessionInUse(id string) string {
	s := r.Get(id)
	if s == nil {
		return ""
	}
	switch {
	case s.ActiveTurn() || s.Status() == session.Working:
		return "a turn is in progress"
	case s.Status() == session.Blocked || len(s.PendingApprovals()) > 0:
		return "waiting for approval"
	case len(s.QueuedPrompts()) > 0:
		return "prompts are queued"
	case s.RateLimitAutoContinuePending():
		return "a rate-limit auto-continue is scheduled"
	case r.hasRunningSubagents(id):
		return "a subagent is running"
	}
	return ""
}

// CleanupApply performs one archive or delete from the cleanup list. Every
// guard is re-checked here against current state, not the list the user saw.
func (r *Registry) CleanupApply(ctx context.Context, a CleanupAction) error {
	log := slog.With("action", a.Action, "session_id", a.SessionID, "path", a.Path, "accept_loss", a.AcceptLoss != "")
	log.Info("cleanup action requested")
	err := r.cleanupApply(ctx, a)
	if err != nil {
		log.Warn("cleanup action refused or failed", "error", err)
		return err
	}
	log.Info("cleanup action completed")
	return nil
}

func (r *Registry) cleanupApply(ctx context.Context, a CleanupAction) error {
	switch {
	case a.Action == "archive" && a.SessionID != "":
		if _, err := r.openCleanupSession(a.SessionID); err != nil {
			return err
		}
		return r.cleanupClose(ctx, a.SessionID, false, false, false)
	case a.Action == "delete" && a.SessionID != "":
		sr, err := r.openCleanupSession(a.SessionID)
		if err != nil {
			return err
		}
		ws := sr.spec.Workspace
		if ws.Kind != workspace.KindWorktree || !r.workspace.Managed(sr.rec.CWD) {
			return &workspace.Error{Code: "unmanaged_worktree", Detail: "this session works in a directory Tandem did not provision; archive it instead"}
		}
		if others := r.Cohabitants(sr.rec.CWD, sr.rec.ID); len(others) > 0 {
			return &workspace.Error{Code: "in_use", Detail: "other open sessions work in this worktree: " + strings.Join(others, ", ")}
		}
		if _, err := os.Stat(sr.rec.CWD); err != nil {
			return r.cleanupClose(ctx, a.SessionID, false, true, false)
		}
		in, err := r.workspace.Inspect(ctx, sr.rec.CWD, ws)
		if err != nil {
			return err
		}
		if err := checkLoss(in, a.AcceptLoss); err != nil {
			return err
		}
		submodules := len(in.Submodules) > 0
		return r.cleanupClose(ctx, a.SessionID, in.HasLoss() || submodules, true, submodules)
	case a.Action == "delete" && a.Path != "":
		return r.deleteWorktree(ctx, a.Path, a.AcceptLoss)
	}
	return fmt.Errorf("unsupported cleanup action %q", a.Action)
}

func (r *Registry) openCleanupSession(id string) (sessionRecord, error) {
	if r.subagents.has(id) {
		return sessionRecord{}, errSubagentClose
	}
	rec, err := r.store.Session(id)
	if err != nil {
		return sessionRecord{}, err
	}
	if rec == nil || rec.ClosedAt != nil {
		return sessionRecord{}, errors.New("no such open session")
	}
	var spec agentadapter.Spec
	if err := json.Unmarshal(rec.Spec, &spec); err != nil {
		return sessionRecord{}, fmt.Errorf("decode session workspace: %w", err)
	}
	if reason := r.sessionInUse(id); reason != "" {
		return sessionRecord{}, &workspace.Error{Code: "in_use", Detail: rec.Name + " is in use: " + reason}
	}
	return sessionRecord{rec: *rec, spec: spec}, nil
}

func (r *Registry) cleanupClose(ctx context.Context, id string, force, deleteWorktree, deinit bool) error {
	closed, err := r.Close(ctx, id, force, deleteWorktree, deinit)
	if err != nil {
		return err
	}
	if !closed {
		return errors.New("no such open session")
	}
	return nil
}

// checkLoss refuses a removal that would lose work unless the caller
// confirmed exactly the loss the inspection reports now.
func checkLoss(in *workspace.Inspection, accepted string) error {
	if !in.HasLoss() {
		return nil
	}
	if accepted == "" {
		return &workspace.Error{Code: "work_at_risk", Detail: lossSummary(in)}
	}
	if accepted != in.LossDigest {
		return &workspace.Error{Code: "loss_changed", Detail: "the work at risk changed since it was reviewed; refresh and confirm again"}
	}
	return nil
}

func lossSummary(in *workspace.Inspection) string {
	var parts []string
	if n := len(in.Uncommitted); n > 0 {
		parts = append(parts, fmt.Sprintf("%d uncommitted change(s)", n))
	}
	if in.AtRiskCount > 0 {
		parts = append(parts, fmt.Sprintf("%d commit(s) neither merged nor pushed", in.AtRiskCount))
	}
	for _, s := range in.Submodules {
		if s.HasWork() {
			parts = append(parts, "unsaved work in submodule "+s.Path)
		}
	}
	for _, l := range in.LeftoverModules {
		parts = append(parts, "commits on no remote or stashes in deinitialized submodule "+l.Name)
	}
	return "removing this worktree would lose " + strings.Join(parts, ", ") + "; confirm the listed loss to proceed"
}

// deleteWorktree removes (or, when its directory is gone, prunes) a managed
// worktree that no open session uses.
func (r *Registry) deleteWorktree(ctx context.Context, path, acceptLoss string) error {
	if !r.workspace.Managed(path) {
		return &workspace.Error{Code: "unmanaged_worktree", Detail: "refusing to remove a worktree outside the managed root: " + path}
	}
	if others := r.Cohabitants(path, ""); len(others) > 0 {
		return &workspace.Error{Code: "in_use", Detail: "open sessions work in this worktree: " + strings.Join(others, ", ")}
	}
	records, err := r.cleanupRecords()
	if err != nil {
		return err
	}
	target := cleanPath(path)
	var ws *workspace.Workspace
	repos := map[string]bool{}
	for _, sr := range records {
		w := sr.spec.Workspace
		if w.Kind != workspace.KindWorktree || w.Repo == "" {
			continue
		}
		repos[w.Repo] = true
		if ws == nil && cleanPath(sr.rec.CWD) == target {
			ws = &w
		}
	}
	for repo := range repos {
		if _, err := os.Stat(repo); err != nil {
			continue
		}
		registered, err := r.workspace.ManagedWorktrees(ctx, repo)
		if err != nil {
			slog.Warn("cleanup could not list repository worktrees", "repo", repo, "error", err)
			continue
		}
		for _, wt := range registered {
			if cleanPath(wt.Path) != target {
				continue
			}
			if wt.Missing {
				slog.Info("pruning missing worktree registration", "repo", repo, "path", wt.Path)
				return r.workspace.PruneWorktrees(ctx, repo)
			}
			use := workspace.Workspace{Kind: workspace.KindWorktree, Repo: repo, Branch: wt.Branch}
			if ws != nil && ws.Repo == repo {
				use = *ws
			}
			in, err := r.workspace.Inspect(ctx, wt.Path, use)
			if err != nil {
				return err
			}
			if err := checkLoss(in, acceptLoss); err != nil {
				return err
			}
			submodules := len(in.Submodules) > 0
			slog.Info("removing stale worktree", "repo", repo, "path", wt.Path, "branch", wt.Branch, "loss_accepted", in.HasLoss(), "submodules", len(in.Submodules))
			return r.workspace.Teardown(ctx, use, wt.Path, in.HasLoss() || submodules, submodules)
		}
	}
	return &workspace.Error{Code: "unknown_worktree", Detail: "not a registered worktree of any repository Tandem knows: " + path}
}

//ts:name CleanupDiskUsage
type DiskUsage struct {
	Bytes      int64 `json:"bytes"`
	Files      int   `json:"files"`
	MeasuredAt int64 `json:"measuredAt"`
}

type diskUsageCache struct {
	mu      sync.Mutex
	entries map[string]DiskUsage
	// sem bounds concurrent tree walks; created lazily.
	sem chan struct{}
}

// CleanupDiskUsage measures a managed worktree's size, serving a recent
// measurement from cache. Walks are bounded and time-limited because a large
// tree (node_modules, build output) can take seconds.
func (r *Registry) CleanupDiskUsage(ctx context.Context, path string) (DiskUsage, error) {
	return r.cleanupDisk.get(ctx, cleanPath(path), r.workspace.DiskUsage)
}

// get returns key's recent measurement, calling measure when there is none.
func (c *diskUsageCache) get(ctx context.Context, key string, measure func(context.Context, string) (int64, int, error)) (DiskUsage, error) {
	c.mu.Lock()
	if c.sem == nil {
		c.sem = make(chan struct{}, 2)
		c.entries = map[string]DiskUsage{}
	}
	if du, ok := c.entries[key]; ok && time.Since(time.UnixMilli(du.MeasuredAt)) < diskUsageTTL {
		c.mu.Unlock()
		return du, nil
	}
	sem := c.sem
	c.mu.Unlock()
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return DiskUsage{}, ctx.Err()
	}
	defer func() { <-sem }()
	ctx, cancel := context.WithTimeout(ctx, diskUsageTimeout)
	defer cancel()
	bytes, files, err := measure(ctx, key)
	if err != nil {
		return DiskUsage{}, err
	}
	du := DiskUsage{Bytes: bytes, Files: files, MeasuredAt: time.Now().UnixMilli()}
	c.mu.Lock()
	c.entries[key] = du
	c.mu.Unlock()
	return du, nil
}
