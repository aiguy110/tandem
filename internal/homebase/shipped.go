package homebase

import (
	"bytes"
	"context"
	"crypto/sha1"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Scripts that come with Tandem live in the home base like the user's own, so
// they can be customized. Each version Tandem ships is a commit on
// shippedBranch, which holds nothing else; merging it into the home base brings
// an update into a customized copy.

const shippedBranch = "tandem/shipped"

//go:embed scripts/*.ts
var shippedFS embed.FS

// ShippedScripts returns the scripts of this version by path in the home base.
func ShippedScripts() (map[string][]byte, error) {
	names, err := fs.Glob(shippedFS, "scripts/*.ts")
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(names))
	for _, name := range names {
		source, err := shippedFS.ReadFile(name)
		if err != nil {
			return nil, err
		}
		files[path.Join(".tandem", name)] = source
	}
	return files, nil
}

// ShippedInstall is what InstallShipped found and did.
type ShippedInstall struct {
	// Published means this run put a new version on the shipped branch.
	Published bool
	// Merged means this run merged the shipped version into the home base.
	Merged bool
	// Conflicts are the files the user changed in the same places as the
	// shipped version. The home base is then left as it was.
	Conflicts []string

	versions map[string]bool // blob IDs of every version ever shipped
}

// IsShipped reports whether source is, unchanged, a version Tandem shipped.
func (i ShippedInstall) IsShipped(source []byte) bool {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(source))
	h.Write(source)
	return i.versions[hex.EncodeToString(h.Sum(nil))]
}

// InstallShipped commits files (by path in the repository) to the shipped
// branch and merges it into the branch checked out in dir. Everything else in
// the checkout, committed or not, stays as it is.
func InstallShipped(ctx context.Context, dir, version string, files map[string][]byte) (ShippedInstall, error) {
	return installShipped(ctx, dir, version, files, true)
}

// ShippedConflicts commits files to the shipped branch without merging them,
// and returns those the user changed in the same places.
func ShippedConflicts(ctx context.Context, dir, version string, files map[string][]byte) ([]string, error) {
	result, err := installShipped(ctx, dir, version, files, false)
	return result.Conflicts, err
}

func installShipped(ctx context.Context, dir, version string, files map[string][]byte, apply bool) (ShippedInstall, error) {
	var result ShippedInstall
	if !isGitInstalled() || !isGitRepo(dir) {
		return result, errors.New("the home base is not a Git repository")
	}
	scratch, err := os.MkdirTemp("", "tandem-shipped-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(scratch)
	r := shippedRepo{ctx: ctx, dir: dir, scratch: scratch}

	theirs := map[string]string{}
	for name, source := range files {
		if theirs[name], err = r.run(source, "hash-object", "-w", "--stdin"); err != nil {
			return result, err
		}
	}
	tip, tipErr := r.git("rev-parse", "--verify", "--quiet", "refs/heads/"+shippedBranch)
	current := map[string]string{}
	if tipErr == nil {
		if current, err = r.tree(tip); err != nil {
			return result, err
		}
	}
	if tipErr != nil || !maps.Equal(current, theirs) {
		if tip, err = r.publish(tip, version, theirs); err != nil {
			return result, fmt.Errorf("commit the shipped scripts: %w", err)
		}
		result.Published = true
		slog.Info("shipped scripts committed", "branch", shippedBranch, "commit", tip, "version", version)
	}
	if result.versions, err = r.versions(); err != nil {
		return result, err
	}

	// An agent may commit to the home base at the same moment.
	for attempt := 1; ; attempt++ {
		result.Merged, result.Conflicts, err = r.merge(tip, version, theirs, apply)
		if err == nil || attempt == 3 || ctx.Err() != nil {
			break
		}
		slog.Warn("merging the shipped scripts failed; trying again", "attempt", attempt, "commit", tip, "error", err)
	}
	if err != nil {
		return result, fmt.Errorf("merge the shipped scripts: %w", err)
	}
	if result.Merged {
		slog.Info("shipped scripts merged into the home base", "commit", tip, "version", version)
	} else if len(result.Conflicts) > 0 {
		slog.Warn("shipped scripts conflict with the home base's copies, which stay as they are", "commit", tip, "version", version, "files", result.Conflicts)
	}
	return result, nil
}

type shippedRepo struct {
	ctx          context.Context
	dir, scratch string
}

// run returns trimmed stdout. The daemon's own commits need no user identity
// and run no hooks.
func (r shippedRepo) run(stdin []byte, args ...string) (string, error) {
	out, err := r.output(stdin, false, args...)
	return strings.TrimSpace(string(out)), err
}

func (r shippedRepo) git(args ...string) (string, error) { return r.run(nil, args...) }

// output runs git, with its index in scratch instead of the checkout's when
// scratchIndex is set.
func (r shippedRepo) output(stdin []byte, scratchIndex bool, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(r.ctx, "git", append([]string{"-c", "user.name=Tandem", "-c", "user.email=tandem@localhost",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "log.showRoot=true"}, args...)...)
	cmd.Dir, cmd.Stdin = r.dir, bytes.NewReader(stdin)
	if scratchIndex {
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(r.scratch, "index"))
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// tree returns the blob IDs in a commit by path: all of them, or only paths'.
func (r shippedRepo) tree(commit string, paths ...string) (map[string]string, error) {
	out, err := r.output(nil, false, append([]string{"ls-tree", "-r", "-z", commit, "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	blobs := map[string]string{}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		if fields := strings.Fields(meta); ok && len(fields) == 3 {
			blobs[name] = fields[2]
		}
	}
	return blobs, nil
}

// commitTree commits base's tree (empty for none) with blobs written over it.
// An empty blob ID removes the file.
func (r shippedRepo) commitTree(base, message string, blobs map[string]string, parents ...string) (string, error) {
	readTree := []string{"read-tree", "--empty"}
	if base != "" {
		readTree = []string{"read-tree", base}
	}
	if _, err := r.output(nil, true, readTree...); err != nil {
		return "", err
	}
	var index bytes.Buffer
	for name, blob := range blobs {
		if blob == "" {
			fmt.Fprintf(&index, "0 %s\t%s\x00", strings.Repeat("0", 40), name)
		} else {
			fmt.Fprintf(&index, "100644 %s\t%s\x00", blob, name)
		}
	}
	if _, err := r.output(index.Bytes(), true, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := r.output(nil, true, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", strings.TrimSpace(string(tree)), "-m", message}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return r.git(args...)
}

func (r shippedRepo) publish(tip, version string, blobs map[string]string) (string, error) {
	var parents []string
	if tip != "" {
		parents = []string{tip}
	}
	commit, err := r.commitTree("", "Scripts shipped with Tandem "+version, blobs, parents...)
	if err != nil {
		return "", err
	}
	_, err = r.git("update-ref", "refs/heads/"+shippedBranch, commit, tip)
	return commit, err
}

// versions returns the blob IDs of every file ever committed to the shipped
// branch.
func (r shippedRepo) versions() (map[string]bool, error) {
	out, err := r.git("log", "--format=", "--raw", "--no-abbrev", "refs/heads/"+shippedBranch, "--")
	if err != nil {
		return nil, err
	}
	blobs := map[string]bool{}
	for line := range strings.Lines(out) {
		if fields := strings.Fields(line); len(fields) >= 5 {
			blobs[fields[3]] = true
		}
	}
	return blobs, nil
}

// merge merges the shipped commit into the checked-out branch, unless it is
// already in there, a file conflicts, or apply is false.
func (r shippedRepo) merge(shipped, version string, theirs map[string]string, apply bool) (merged bool, conflicts []string, err error) {
	head, err := r.git("rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		// No commit yet, so nothing to merge with.
		if !apply {
			return false, nil, nil
		}
		_, err = r.git("merge", "--ff-only", "--quiet", shipped)
		return err == nil, nil, err
	}
	base := map[string]string{}
	if mergeBase, err := r.git("merge-base", head, shipped); err == nil {
		if mergeBase == shipped {
			return false, nil, nil
		}
		if base, err = r.tree(mergeBase); err != nil {
			return false, nil, err
		}
		// Merging a commit of the branch brings in the whole home base when
		// someone merged that into the branch; only shipped files matter.
		maps.DeleteFunc(base, func(name, _ string) bool { return !strings.HasPrefix(name, ".tandem/scripts/") })
	}
	names := slices.Sorted(maps.Keys(theirs))
	for name := range base {
		if _, ok := theirs[name]; !ok {
			names = append(names, name)
		}
	}
	ours, err := r.tree(head, names...)
	if err != nil {
		return false, nil, err
	}
	var uncommitted []string
	result := map[string]string{}
	for _, name := range names {
		dirty, err := r.git("status", "--porcelain", "--", name)
		if err != nil {
			return false, nil, err
		}
		if dirty != "" {
			uncommitted = append(uncommitted, name)
			source, err := os.ReadFile(filepath.Join(r.dir, name))
			if err == nil {
				ours[name], err = r.run(source, "hash-object", "-w", "--stdin")
			} else if errors.Is(err, fs.ErrNotExist) {
				ours[name], err = "", nil
			}
			if err != nil {
				return false, nil, err
			}
		}
		blob, clean, err := r.mergeFile(ours[name], base[name], theirs[name])
		if err != nil {
			return false, nil, fmt.Errorf("%s: %w", name, err)
		}
		if !clean {
			conflicts = append(conflicts, name)
		}
		result[name] = blob
	}
	if len(conflicts) > 0 || !apply {
		return false, conflicts, nil
	}
	if len(uncommitted) > 0 {
		// Git does not merge over uncommitted changes.
		if _, err := r.git(append([]string{"add", "--all", "--"}, uncommitted...)...); err != nil {
			return false, nil, err
		}
		if _, err := r.git(append([]string{"commit", "--quiet", "-m", "Save changes before a Tandem update", "--"}, uncommitted...)...); err != nil {
			return false, nil, err
		}
		slog.Info("uncommitted script changes committed before a merge", "files", uncommitted)
		if head, err = r.git("rev-parse", "--verify", "HEAD"); err != nil {
			return false, nil, err
		}
	}
	commit, err := r.commitTree(head, "Merge the scripts shipped with Tandem "+version, result, head, shipped)
	if err != nil {
		return false, nil, err
	}
	_, err = r.git("merge", "--ff-only", "--quiet", commit)
	return err == nil, nil, err
}

// mergeFile merges two versions of a file; "" is a file that is not there. A
// file the user deleted stays deleted, and one they changed outlives its
// removal from Tandem.
func (r shippedRepo) mergeFile(ours, base, theirs string) (blob string, clean bool, err error) {
	switch {
	case ours == theirs || theirs == base:
		return ours, true, nil
	case ours == base:
		return theirs, true, nil
	case ours == "" || theirs == "":
		return ours, true, nil
	}
	args := []string{"merge-file", "-p", "--quiet"}
	for i, id := range []string{ours, base, theirs} {
		var source []byte
		if id != "" {
			if source, err = r.output(nil, false, "cat-file", "blob", id); err != nil {
				return "", false, err
			}
		}
		file := filepath.Join(r.scratch, fmt.Sprint(i))
		if err := os.WriteFile(file, source, 0o600); err != nil {
			return "", false, err
		}
		args = append(args, file)
	}
	merged, err := r.output(nil, false, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() < 128 {
		return "", false, nil // the exit code counts the conflicts
	}
	if err != nil {
		return "", false, err
	}
	blob, err = r.run(merged, "hash-object", "-w", "--stdin")
	return blob, true, err
}
