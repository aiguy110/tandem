// Package uploads stores browser-selected files for an agent: in a per-session
// scratch directory outside its repository by default, or in a
// repository-relative directory the workspace opts into.
package uploads

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiguy110/tandem/internal/workspacefs"
)

const SettingsPath = ".tandem/settings.json"

type settings struct {
	Uploads struct {
		Directory string `json:"directory"`
	} `json:"uploads"`
}

// SessionDir is the scratch directory under root holding one session's
// uploads. It lives outside the session's repository so uploads never make
// the worktree dirty, and is removed when the session closes.
func SessionDir(root, sessionID string) string {
	if root == "" || sessionID == "" {
		return ""
	}
	return filepath.Join(root, safeName(sessionID))
}

// Save stores data for the agent working in workspace and returns the path to
// tell it. By default the file goes to scratch (see SessionDir) and the path
// is absolute. A workspace that sets
// {"uploads":{"directory":"relative/path"}} in .tandem/settings.json keeps
// uploads in that repository-relative directory instead, and the path is
// workspace-relative.
func Save(workspace, scratch, name string, data []byte) (string, error) {
	dir, configured, err := directory(workspace)
	if err != nil {
		return "", err
	}
	name = safeName(name)
	if !configured {
		return saveScratch(scratch, name, data)
	}
	fsys, err := workspacefs.Open(workspace)
	if err != nil {
		return "", err
	}
	defer fsys.Close()
	for n := 0; n < 10_000; n++ {
		candidate := uniqueName(name, n)
		rel := filepath.Join(dir, candidate)
		if err := fsys.WriteFile(rel, data, true); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return "", fmt.Errorf("write uploaded file: %w", err)
		}
		return filepath.ToSlash(rel), nil
	}
	return "", errors.New("could not find an unused upload filename")
}

// saveScratch writes data below scratch without replacing an existing file,
// contained by an os.Root so a planted symlink cannot redirect the write.
func saveScratch(scratch, name string, data []byte) (string, error) {
	if scratch == "" {
		return "", errors.New("upload scratch directory is not configured")
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return "", fmt.Errorf("create upload directory: %w", err)
	}
	root, err := os.OpenRoot(scratch)
	if err != nil {
		return "", fmt.Errorf("open upload directory: %w", err)
	}
	defer root.Close()
	for n := range 10_000 {
		candidate := uniqueName(name, n)
		f, err := root.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("write uploaded file: %w", err)
		}
		_, err = f.Write(data)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = root.Remove(candidate)
			return "", fmt.Errorf("write uploaded file: %w", err)
		}
		return filepath.Join(scratch, candidate), nil
	}
	return "", errors.New("could not find an unused upload filename")
}

// HasConfiguredDirectory reports whether this workspace explicitly opts into
// retaining uploads inside the repository.
func HasConfiguredDirectory(workspace string) (bool, error) {
	_, configured, err := directory(workspace)
	return configured, err
}

func directory(workspace string) (string, bool, error) {
	data, err := workspacefs.Open(workspace)
	if err != nil {
		return "", false, err
	}
	defer data.Close()
	text, err := data.ReadTextFile(SettingsPath, nil, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ".", false, nil
		}
		return "", false, fmt.Errorf("read %s: %w", SettingsPath, err)
	}
	var config settings
	if err := json.Unmarshal([]byte(text), &config); err != nil {
		return "", false, fmt.Errorf("parse %s: %w", SettingsPath, err)
	}
	dir := strings.TrimSpace(config.Uploads.Directory)
	if dir == "" {
		return ".", false, nil
	}
	if filepath.IsAbs(dir) {
		return "", false, errors.New("upload directory must be repository-relative")
	}
	dir = filepath.Clean(dir)
	if dir == ".." || strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
		return "", false, errors.New("upload directory escapes repository")
	}
	return dir, true, nil
}

func safeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." {
		return "upload"
	}
	return name
}

func uniqueName(name string, n int) string {
	if n == 0 {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s (%d)%s", base, n, ext)
}
