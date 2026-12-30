// Package agentskills installs the agent skills that ship inside the Tandem
// binary. Each skill is written to $TANDEM_HOME/skills/<name>, which the
// daemon owns and rewrites when a new release changes the content, and is
// linked into the user-global skills directory (~/.agents/skills) that
// Claude Code, Codex, Pi and omp read. The link is created only when nothing
// is there yet: an existing directory or a link elsewhere is the user's.
package agentskills

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

//go:embed all:tandem all:make-proposal
var files embed.FS

// Names lists the bundled skills.
var Names = []string{"tandem", "make-proposal"}

// Install writes every bundled skill under tandemHome/skills and links it
// into skillsDir. An empty skillsDir skips linking. Errors are per skill and
// joined; a failure never stops the other skills.
func Install(tandemHome, skillsDir string) error {
	var errs []error
	for _, name := range Names {
		dst := filepath.Join(tandemHome, "skills", name)
		changed, err := sync(name, dst)
		if err != nil {
			errs = append(errs, fmt.Errorf("install skill %s: %w", name, err))
			continue
		}
		if changed {
			slog.Info("agent skill installed", "skill", name, "path", dst)
		}
		if skillsDir != "" {
			if err := link(filepath.Join(skillsDir, name), dst); err != nil {
				errs = append(errs, fmt.Errorf("link skill %s: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// sync makes dst hold exactly the embedded tree for name. Unchanged files are
// not rewritten; files the release no longer ships are removed.
func sync(name, dst string) (bool, error) {
	src, err := fs.Sub(files, name)
	if err != nil {
		return false, err
	}
	want := map[string]bool{}
	changed := false
	err = fs.WalkDir(src, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		want[rel] = true
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		body, err := fs.ReadFile(src, rel)
		if err != nil {
			return err
		}
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, body) {
			return nil
		}
		changed = true
		tmp := target + ".tmp"
		if err := os.WriteFile(tmp, body, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, target)
	})
	if err != nil {
		return changed, err
	}
	var stale []string
	err = filepath.WalkDir(dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dst, path)
		if !want[filepath.ToSlash(rel)] {
			stale = append(stale, path)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	for _, path := range stale {
		changed = true
		if rmErr := os.RemoveAll(path); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
	}
	return changed, err
}

// link points at -> target unless something already occupies at.
func link(at, target string) error {
	info, err := os.Lstat(at)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if cur, _ := os.Readlink(at); cur == target {
				return nil
			}
		}
		slog.Warn("agent skill not linked: path is taken", "path", at, "skill_dir", target)
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(target, at); err != nil {
		return err
	}
	slog.Info("agent skill linked", "path", at, "skill_dir", target)
	return nil
}
