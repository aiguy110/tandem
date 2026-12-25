package paddler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const paddlerFile = "paddler.md"
const memoryFile = "MEMORY.md"
const notesDir = "notes"

// noteSegment is one component of a notes/-relative path. A leading dot is
// rejected, which also excludes "." and "..".
var noteSegment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)

var errStaleProposalBase = errors.New("paddler.md changed since this revision was proposed; submit a new proposal against the current file")

type home struct{ slug, dir, repo string }

var repoLocks sync.Map // canonical repository path -> *sync.Mutex

func (h home) lock() func() {
	v, ok := repoLocks.Load(h.repo)
	if !ok {
		v, _ = repoLocks.LoadOrStore(h.repo, &sync.Mutex{})
	}
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_LITERAL_PATHSPECS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s in %s: %w: %s", args[0], dir, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func canonicalRepo(ctx context.Context, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("paddler repo must be an absolute path")
	}
	root, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(strings.TrimSuffix(root, "\n"))
}

func makeHome(repo, slug string, homeBase bool) home {
	parent := filepath.Join(repo, ".tandem", "paddlers")
	if homeBase {
		parent = filepath.Join(repo, "paddlers")
	}
	return home{slug: slug, dir: filepath.Join(parent, slug), repo: repo}
}

func (h home) rel(path string) string {
	rel, _ := filepath.Rel(h.repo, path)
	return rel
}

// checkPath accepts only real directories in the home layout and regular
// paddler files. In particular, Git and the daemon must agree about which
// files are being changed when a home contains a symlink.
func (h home) checkPath() error {
	for dir := h.dir; dir != h.repo; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("paddler home path %s is not a directory", dir)
		}
	}
	for _, name := range []string{paddlerFile, memoryFile} {
		path := filepath.Join(h.dir, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("paddler file %s is not a regular file", path)
		}
	}
	return nil
}

func (h home) files() (Files, error) {
	f := Files{Slug: h.slug}
	manifest, err := h.manifest()
	if err != nil {
		return f, err
	}
	f.PaddlerMd = manifest
	f.MemoryMd, err = h.memory()
	return f, err
}

func (h home) manifest() (string, error) {
	if err := h.checkPath(); err != nil {
		return "", err
	}
	manifest, err := os.ReadFile(filepath.Join(h.dir, paddlerFile))
	return string(manifest), err
}

func (h home) memory() (string, error) {
	memory, err := os.ReadFile(filepath.Join(h.dir, memoryFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return string(memory), nil
}

// notePath resolves a notes/-relative name (a leading "notes/" is accepted)
// to its file in the home. Existing components must be real directories and
// the note itself a regular file, so a write cannot follow a symlink.
func (h home) notePath(name string) (string, string, error) {
	name = strings.TrimPrefix(name, notesDir+"/")
	parts := strings.Split(name, "/")
	if len(parts) > 4 {
		return "", "", errors.New("note paths may be at most 4 components deep")
	}
	for _, part := range parts {
		if !noteSegment.MatchString(part) {
			return "", "", fmt.Errorf("invalid note path %q: use letters, digits, '.', '_' and '-' per component, no leading dot", name)
		}
	}
	if err := h.checkPath(); err != nil {
		return "", "", err
	}
	path := filepath.Join(h.dir, notesDir)
	for i, part := range append([]string{""}, parts...) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", "", err
		}
		if last := i == len(parts); last && !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("note %s is not a regular file", name)
		} else if !last && !info.IsDir() {
			return "", "", fmt.Errorf("note path component %s is not a directory", path)
		}
	}
	return name, filepath.Join(h.dir, notesDir, filepath.Join(parts...)), nil
}

// notes lists the regular files under notes/, relative to it.
func (h home) notes() ([]string, error) {
	root := filepath.Join(h.dir, notesDir)
	out := []string{}
	if info, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fmt.Errorf("paddler notes path %s is not a directory", root)
	}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			rel, _ := filepath.Rel(root, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out, err
}

// writeNote creates, replaces or (content nil) deletes one note and commits
// only that path. A failed commit restores the previous file.
func (h home) writeNote(ctx context.Context, action, actor, reason, path string, content *string) (changed bool, err error) {
	old, readErr := os.ReadFile(path)
	existed := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return false, readErr
	}
	if content == nil && !existed {
		return false, errors.New("note does not exist")
	}
	if content != nil && existed && string(old) == *content {
		return false, nil
	}
	rel := h.rel(path)
	defer func() {
		if err == nil {
			return
		}
		if existed {
			err = errors.Join(err, os.WriteFile(path, old, 0o644))
		} else if e := os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, e := git(rollback, h.repo, "reset", "-q", "--", rel)
		err = errors.Join(err, e)
	}()
	if content == nil {
		if err := os.Remove(path); err != nil {
			return false, err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return false, err
		}
		if err := os.WriteFile(path, []byte(*content), 0o644); err != nil {
			return false, err
		}
	}
	if _, err := git(ctx, h.repo, "add", "-f", "-A", "--", rel); err != nil {
		return false, err
	}
	return true, h.commit(ctx, action, actor, reason, rel)
}

func commitMessage(slug, action, actor, reason string) string {
	subject := "paddler(" + slug + "): " + action
	var body []string
	if actor != "" && actor != "user" {
		body = append(body, "Session: "+actor)
	}
	if reason != "" {
		body = append(body, "Reason: "+reason)
	}
	if len(body) == 0 {
		return subject
	}
	return subject + "\n\n" + strings.Join(body, "\n")
}

func (h home) commit(ctx context.Context, action, actor, reason string, paths ...string) error {
	args := []string{"-c", "user.name=Tandem", "-c", "user.email=tandem@localhost", "commit", "-m", commitMessage(h.slug, action, actor, reason)}
	_, err := git(ctx, h.repo, append(append(args, "--"), paths...)...)
	if err == nil {
		slog.Info("paddler files committed", "paddler", h.slug, "action", action, "session_id", actor, "repo", h.repo)
	}
	return err
}

func (h home) write(ctx context.Context, action, actor, reason string, manifest, memory, base *string) (err error) {
	if err := h.checkPath(); err != nil {
		return err
	}
	if base == nil {
		if err := os.MkdirAll(h.dir, 0o755); err != nil {
			return err
		}
	}
	paths := make([]string, 0, 2)
	type original struct {
		path    string
		data    []byte
		existed bool
	}
	var originals []original
	var untracked []string
	// Failed commits must leave the operation retryable. In particular, an
	// unsuccessful create must not leave a draft mistaken for a declaration.
	defer func() {
		if err == nil {
			return
		}
		for _, file := range originals {
			if file.existed {
				err = errors.Join(err, os.WriteFile(file.path, file.data, 0o644))
			} else if e := os.Remove(file.path); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, e)
			}
		}
		if len(untracked) != 0 {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, e := git(rollback, h.repo, append([]string{"rm", "--cached", "-f", "--ignore-unmatch", "--"}, untracked...)...)
			err = errors.Join(err, e)
		}
	}()
	for _, item := range []struct {
		name string
		text *string
	}{{paddlerFile, manifest}, {memoryFile, memory}} {
		if item.text == nil {
			continue
		}
		path := filepath.Join(h.dir, item.name)
		data, readErr := os.ReadFile(path)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return readErr
		}
		if item.name == paddlerFile && base != nil && (readErr != nil || string(data) != *base) {
			return errStaleProposalBase
		}
		if readErr != nil || string(data) != *item.text {
			originals = append(originals, original{path: path, data: data, existed: readErr == nil})
			if err := os.WriteFile(path, []byte(*item.text), 0o644); err != nil {
				return err
			}
		}
		paths = append(paths, h.rel(path))
	}
	if len(paths) == 0 {
		return nil
	}
	index, err := git(ctx, h.repo, append([]string{"ls-files", "-z", "--"}, paths...)...)
	if err != nil {
		return err
	}
	tracked := strings.Split(index, "\x00")
	for _, path := range paths {
		if !slices.Contains(tracked, path) {
			untracked = append(untracked, path)
		}
	}
	if len(untracked) != 0 {
		if _, err := git(ctx, h.repo, append([]string{"add", "-f", "-N", "--"}, untracked...)...); err != nil {
			return err
		}
	}
	diff, err := git(ctx, h.repo, append([]string{"diff", "--name-only", "HEAD", "--"}, paths...)...)
	// A brand-new repo can have no HEAD. A commit is still possible there.
	if err == nil && diff == "" {
		return nil
	}
	return h.commit(ctx, action, actor, reason, paths...)
}

func (h home) history(ctx context.Context) ([]Commit, error) {
	const sep = "\x00"
	text, err := git(ctx, h.repo, "log", "-100", "--format=%H%x00%s%x00%aI", "--", h.rel(h.dir))
	if err != nil {
		return nil, err
	}
	out := []Commit{}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		fields := strings.Split(line, sep)
		if len(fields) == 3 {
			out = append(out, Commit{SHA: fields[0], Subject: fields[1], At: fields[2]})
		}
	}
	return out, nil
}

var commitID = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

func (h home) revert(ctx context.Context, sha string) error {
	if !commitID.MatchString(sha) {
		return errors.New("invalid paddler commit SHA")
	}
	if err := h.checkPath(); err != nil {
		return err
	}
	rel := h.rel(h.dir)
	full, err := git(ctx, h.repo, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	full = strings.TrimSpace(full)
	changed, err := git(ctx, h.repo, "log", "-1", "--format=%H", full, "--", rel)
	if err != nil {
		return err
	}
	if strings.TrimSpace(changed) != full {
		return errors.New("commit did not change this paddler home")
	}
	parent, err := git(ctx, h.repo, "rev-list", "--parents", "-n", "1", full)
	if err != nil {
		return err
	}
	fields := strings.Fields(parent)
	if len(fields) > 1 {
		entry, err := git(ctx, h.repo, "ls-tree", "-l", fields[1], "--", h.rel(filepath.Join(h.dir, memoryFile)))
		if err != nil {
			return err
		}
		if parts := strings.Fields(entry); len(parts) >= 4 {
			size, err := strconv.ParseInt(parts[3], 10, 64)
			if err != nil || (parts[0] != "100644" && parts[0] != "100755") {
				return errors.New("history contains a non-regular MEMORY.md")
			}
			if size > MemoryLimit {
				return fmt.Errorf("historical MEMORY.md is %d bytes (limit %d); consolidate it before restoring it", size, MemoryLimit)
			}
		}
		if _, err := git(ctx, h.repo, "restore", "--source="+fields[1], "--staged", "--worktree", "--", rel); err != nil {
			return err
		}
	} else if _, err := git(ctx, h.repo, "rm", "-rf", "--ignore-unmatch", "--", rel); err != nil {
		return err
	}
	diff, err := git(ctx, h.repo, "diff", "--name-only", "HEAD", "--", rel)
	if err != nil || diff == "" {
		return err
	}
	return h.commit(ctx, "revert "+full[:7], "user", "", rel)
}

// rename moves the home to the sibling directory named slug and commits the
// move. It returns the new home.
func (h home) rename(ctx context.Context, slug string) (home, error) {
	next := home{slug: slug, dir: filepath.Join(filepath.Dir(h.dir), slug), repo: h.repo}
	if err := h.checkPath(); err != nil {
		return home{}, err
	}
	if err := next.checkPath(); err != nil {
		return home{}, err
	}
	if _, err := os.Lstat(next.dir); err == nil {
		return home{}, fmt.Errorf("paddler home %s already exists", next.dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return home{}, err
	}
	from, to := h.rel(h.dir), next.rel(next.dir)
	if _, err := git(ctx, h.repo, "mv", "--", from, to); err != nil {
		return home{}, err
	}
	if err := next.commit(ctx, "rename", "user", "renamed from "+h.slug, from, to); err != nil {
		_, rollbackErr := git(context.WithoutCancel(ctx), h.repo, "mv", "--", to, from)
		return home{}, errors.Join(err, rollbackErr)
	}
	return next, nil
}

func (h home) delete(ctx context.Context) error {
	if err := h.checkPath(); err != nil {
		return err
	}
	rel := h.rel(h.dir)
	if _, err := git(ctx, h.repo, "rm", "-rf", "--ignore-unmatch", "--", rel); err != nil {
		return err
	}
	// A previous attempt may already have staged the removal before the
	// commit failed. Compare with HEAD, not the output of git rm.
	diff, err := git(ctx, h.repo, "diff", "--cached", "--name-only", "--", rel)
	if err != nil {
		return err
	}
	if diff != "" {
		if err := h.commit(ctx, "delete", "user", "", rel); err != nil {
			return err
		}
	}
	return os.RemoveAll(h.dir)
}
