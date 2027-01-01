package acpadapter

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

// tempWriteRoot is the directory agents may always write below without an
// outside-workspace approval. A variable so tests can point it elsewhere.
var tempWriteRoot = "/tmp"

// writeTempFile writes path when it lies below tempWriteRoot, contained by an
// os.Root so a symlink planted under /tmp cannot redirect the write elsewhere.
// It reports false, with no error, when path is not below tempWriteRoot or the
// contained write would escape it; the caller then asks the user as usual.
func writeTempFile(path, content string) (bool, error) {
	rel, err := filepath.Rel(tempWriteRoot, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil
	}
	tmp, err := workspacefs.Open(tempWriteRoot)
	if err != nil {
		return false, err
	}
	defer tmp.Close()
	err = tmp.WriteTextFile(rel, content)
	if workspacefs.IsPathEscape(err) {
		slog.Warn("acp temp-dir write escapes temp root; asking for approval", "path", path, "error", err)
		return false, nil
	}
	return true, err
}

// Option IDs of the approval Tandem raises when an agent's fs/read_text_file
// or fs/write_text_file names a path outside the workspace.
const (
	outsideAllowOnce = "outside_allow_once"
	outsideAllowDir  = "outside_allow_dir"
	outsideAllowAll  = "outside_allow_all"
	outsideReject    = "outside_reject"
	// outsideAllowPaddler prefixes one option per directory a paddler-wide
	// grant may cover; the suffix indexes paddlerGrantDirs.
	outsideAllowPaddler = "outside_allow_paddler_"
)

// PaddlerFileGrants persists directories every session of a paddler may
// access outside its workspace (store.Store implements it).
type PaddlerFileGrants interface {
	// SessionPaddlerFileGrants reports the paddler sessionID speaks for ("" for
	// none) and its granted directories.
	SessionPaddlerFileGrants(sessionID string) (slug string, dirs []string, err error)
	AddPaddlerFileGrant(slug, dir, actor string) error
}

// paddlerGrantDirs lists dir and its ancestors, nearest first, stopping below
// the filesystem root: the directories a paddler-wide grant may cover.
func paddlerGrantDirs(dir string) []string {
	var dirs []string
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		dirs = append(dirs, d)
	}
	return dirs
}

// OutsideGrants records a session's standing approvals for ACP filesystem
// access outside its workspace: whole directory trees, or everything.
type OutsideGrants struct {
	mu   sync.Mutex
	all  bool
	dirs []string
}

func (g *OutsideGrants) allows(path string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.all {
		return true
	}
	for _, dir := range g.dirs {
		if within(dir, path) {
			return true
		}
	}
	return false
}

func (g *OutsideGrants) allowDir(dir string) {
	g.mu.Lock()
	g.dirs = append(g.dirs, dir)
	g.mu.Unlock()
}

func (g *OutsideGrants) allowAll() {
	g.mu.Lock()
	g.all = true
	g.mu.Unlock()
}

func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// OutsideGrantRegistry keeps each Tandem session's grants for the daemon's
// lifetime, so they survive the agent process being stopped and relaunched.
type OutsideGrantRegistry struct {
	mu     sync.Mutex
	grants map[string]*OutsideGrants
}

func NewOutsideGrantRegistry() *OutsideGrantRegistry {
	return &OutsideGrantRegistry{grants: make(map[string]*OutsideGrants)}
}

// For returns sessionID's grants, creating them on first use.
func (r *OutsideGrantRegistry) For(sessionID string) *OutsideGrants {
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.grants[sessionID]
	if g == nil {
		g = &OutsideGrants{}
		r.grants[sessionID] = g
	}
	return g
}

// outsideDenied is returned to the agent when the user refuses access.
type outsideDenied struct{ path string }

func (e *outsideDenied) Error() string {
	return "the user denied access outside the workspace: " + e.path
}
func (e *outsideDenied) JSONRPCCode() int { return invalidParams }

// authorizeOutside asks the user whether the agent may access requested,
// which lies outside the workspace, unless a standing grant already covers
// it. It blocks the service request until the user answers or the turn ends,
// and returns the absolute path to operate on.
func (a *Adapter) authorizeOutside(ctx context.Context, acpSessionID, op, requested string) (string, error) {
	path := a.cfg.WorkspaceFS.Abs(requested)
	if a.cfg.UploadDir != "" && within(a.cfg.UploadDir, path) {
		slog.Info("acp outside-workspace file access allowed in the session's upload directory", "session", a.cfg.SessionID, "op", op, "path", path)
		return path, nil
	}
	if a.outside.allows(path) {
		slog.Info("acp outside-workspace file access allowed by standing grant", "session", a.cfg.SessionID, "op", op, "path", path)
		return path, nil
	}
	var slug string
	if grants := a.cfg.PaddlerFileGrants; grants != nil {
		var dirs []string
		var err error
		if slug, dirs, err = grants.SessionPaddlerFileGrants(a.cfg.SessionID); err != nil {
			// Fail closed: without the grants the user is asked as usual.
			slog.Warn("acp outside-workspace paddler grants unavailable", "session", a.cfg.SessionID, "op", op, "path", path, "error", err)
			slug = ""
		}
		for _, d := range dirs {
			if within(d, path) {
				slog.Info("acp outside-workspace file access allowed by paddler grant", "session", a.cfg.SessionID, "paddler", slug, "op", op, "path", path, "grant", d)
				return path, nil
			}
		}
	}
	dir := filepath.Dir(path)
	reqID := fmt.Sprintf("perm_%d", permissionCounter.Add(1))
	verb := "Read"
	if op == "write" {
		verb = "Write"
	}
	title := fmt.Sprintf("%s %s, outside the workspace %s. \"Allow for this directory\" covers %s.", verb, path, a.cfg.WorkspaceFS.Root(), dir)
	options := []ApprovalOption{
		{OptionID: outsideAllowOnce, Name: "Allow once", Kind: "allow_once"},
		{OptionID: outsideAllowDir, Name: "Allow for this directory", Kind: "allow_always"},
		{OptionID: outsideAllowAll, Name: "Allow all", Kind: "allow_always"},
		{OptionID: outsideReject, Name: "Deny", Kind: "reject_once"},
	}
	// The paddler-wide options come after Deny: clients that pick the first
	// option whose name looks like a refusal must not land on a path.
	var paddlerDirs []string
	if slug != "" {
		paddlerDirs = paddlerGrantDirs(dir)
		group := "Always allow for paddler " + slug + " under"
		for i, d := range paddlerDirs {
			options = append(options, ApprovalOption{OptionID: outsideAllowPaddler + strconv.Itoa(i), Name: d, Kind: "allow_always", Group: group})
		}
		if len(paddlerDirs) > 0 {
			title += fmt.Sprintf(" A paddler grant covers the chosen directory for every session of %s, now and later.", slug)
		}
	}
	choice := make(chan string, 1)
	a.mu.Lock()
	a.permissions[reqID] = pendingPermission{local: choice, sessionID: acpSessionID, approval: Approval{ReqID: reqID, ToolCallID: reqID, Title: title, Options: options}}
	a.mu.Unlock()
	slog.Info("acp outside-workspace file access awaiting approval", "session", a.cfg.SessionID, "req_id", reqID, "op", op, "path", path)
	a.emit(agentadapter.PermissionRequestEvent{ReqID: reqID, ToolCallID: reqID, Title: title, Options: options})

	var optionID string
	select {
	case optionID = <-choice:
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.permissions, reqID)
		a.mu.Unlock()
		slog.Info("acp outside-workspace file access approval abandoned", "session", a.cfg.SessionID, "req_id", reqID, "op", op, "path", path, "error", ctx.Err())
		return "", ctx.Err()
	}
	slog.Info("acp outside-workspace file access answered", "session", a.cfg.SessionID, "req_id", reqID, "op", op, "path", path, "option", optionID)
	switch optionID {
	case outsideAllowOnce:
	case outsideAllowDir:
		a.outside.allowDir(dir)
	case outsideAllowAll:
		a.outside.allowAll()
	default:
		i, err := strconv.Atoi(strings.TrimPrefix(optionID, outsideAllowPaddler))
		if !strings.HasPrefix(optionID, outsideAllowPaddler) || err != nil || i < 0 || i >= len(paddlerDirs) {
			return "", &outsideDenied{path: path}
		}
		granted := paddlerDirs[i]
		if err := a.cfg.PaddlerFileGrants.AddPaddlerFileGrant(slug, granted, "user"); err != nil {
			// The user allowed this access either way; a failed save only
			// narrows the grant to this session.
			a.outside.allowDir(granted)
			slog.Error("acp outside-workspace paddler grant not saved", "session", a.cfg.SessionID, "paddler", slug, "grant", granted, "error", err)
		} else {
			slog.Info("acp outside-workspace paddler grant saved", "session", a.cfg.SessionID, "paddler", slug, "grant", granted)
		}
	}
	return path, nil
}
