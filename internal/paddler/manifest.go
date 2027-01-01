package paddler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"gopkg.in/yaml.v3"
)

const (
	MemoryLimit = paddlermcp.MemoryLimit
	NoteLimit   = paddlermcp.NoteLimit
)

// When a paddler's messages continue a session and when they start another.
//
//ts:name PaddlerSessionPolicy
const (
	persistent = "persistent"
	daily      = "daily"
	perWake    = "per-wake"
	perThread  = "per-thread"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

func validateSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return errors.New("paddler slug must start with a lowercase letter or digit and contain at most 48 lowercase letters, digits, or hyphens")
	}
	return nil
}

type Manifest struct {
	Name           string `yaml:"name,omitempty"`
	Card           string `yaml:"card,omitempty"`
	Profile        string `yaml:"profile,omitempty"`
	PermissionMode string `yaml:"permissionMode,omitempty"`
	// Browser names the saved browser profile (id or unique name) every
	// session of the paddler starts its default browser from.
	Browser string `yaml:"browser,omitempty"`
	// Sandbox names the sandbox (config.yml `sandboxes`) every session of the
	// paddler runs in instead of on the host.
	Sandbox     string   `yaml:"sandbox,omitempty"`
	Workspaces  []string `yaml:"workspaces,omitempty"`
	DefaultRepo string   `yaml:"defaultRepo,omitempty"`
	Session     string   `yaml:"session,omitempty"`
	QuietHours  string   `yaml:"quietHours,omitempty"`
	// Wake is the declared wake policy (schedules and triggers), kept raw so
	// Render round-trips it; WakeSpec is its validated form.
	Wake     map[string]any     `yaml:"wake,omitempty"`
	WakeSpec orchestration.Wake `yaml:"-"`
	Charter  string             `yaml:"-"`
}

// splitFrontmatter separates paddler.md's YAML frontmatter from its charter.
func splitFrontmatter(text string) (front, charter string, err error) {
	line, rest, _ := strings.Cut(text, "\n")
	if strings.TrimSuffix(line, "\r") != "---" {
		return "", "", errors.New("paddler.md must start with YAML frontmatter delimited by --- lines")
	}
	end := 0
	for remaining := rest; ; {
		line, next, more := strings.Cut(remaining, "\n")
		if strings.TrimSuffix(line, "\r") == "---" {
			return rest[:end], next, nil
		}
		if !more {
			return "", "", errors.New("paddler.md frontmatter is missing its closing --- line")
		}
		end += len(line) + 1
		remaining = next
	}
}

func Parse(slug, text string) (Manifest, error) {
	var m Manifest
	front, charter, err := splitFrontmatter(text)
	if err != nil {
		return m, err
	}
	m.Charter = charter
	d := yaml.NewDecoder(strings.NewReader(front))
	d.KnownFields(true)
	if err := d.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return m, fmt.Errorf("paddler.md frontmatter: %w", err)
	}
	if m.Name == "" {
		m.Name = slug
	}
	if m.Session == "" {
		m.Session = persistent
	}
	switch m.Session {
	case persistent, daily, perWake, perThread:
	default:
		return m, fmt.Errorf("unknown paddler session policy %q", m.Session)
	}
	if strings.ContainsAny(m.Card, "\r\n") {
		return m, errors.New("paddler card must be one line")
	}
	if m.Wake != nil {
		raw, err := json.Marshal(m.Wake)
		if err != nil {
			return m, fmt.Errorf("paddler.md wake: %w", err)
		}
		if m.WakeSpec, err = orchestration.ParseWake(slug, raw, time.Now()); err != nil {
			return m, fmt.Errorf("paddler.md wake: %w", err)
		}
	}
	return m, nil
}

func Render(m Manifest) (string, error) {
	frontmatter, err := yaml.Marshal(m)
	if err != nil {
		return "", err
	}
	return "---\n" + string(frontmatter) + "---\n" + m.Charter, nil
}

func expandHome(path, home string) string {
	if path == "~" {
		return home
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return path
}

func checkMemory(current, next string) error {
	if len(next) <= MemoryLimit {
		return nil
	}
	return fmt.Errorf("MEMORY.md would be %d bytes (limit %d). Make room without losing context: move detail that is still useful into a note with note_write (e.g. notes/<topic>.md) and replace it in MEMORY.md with a one-line pointer via memory_patch; use memory_remove only for entries that no longer matter. Then retry. Current MEMORY.md:\n\n%s", len(next), MemoryLimit, current)
}
