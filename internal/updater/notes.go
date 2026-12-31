package updater

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Review says whether an upgrade past a release should offer an agent to check
// the user's setup.
type Review string

const (
	ReviewNone      Review = "none"
	ReviewSuggested Review = "suggested"
)

// Area is a part of the user's setup that a release can affect.
type Area string

const (
	AreaConfiguration Area = "configuration"
	AreaScripts       Area = "scripts"
	AreaPaddlers      Area = "paddlers"
)

// Notes are the written notes of one release (docs/releases/<version>.md).
type Notes struct {
	Version string `yaml:"-"`
	Review  Review `yaml:"review"`
	Affects []Area `yaml:"affects"`
	// Text is Markdown, and is also the text of the GitHub release.
	Text string `yaml:"-"`
}

// LoadNotes reads every vX.Y.Z.md in files, oldest release first.
func LoadNotes(files fs.FS) ([]Notes, error) {
	names, err := fs.Glob(files, "docs/releases/v*.md")
	if err != nil {
		return nil, err
	}
	all := make([]Notes, 0, len(names))
	versions := make(map[string]version, len(names))
	for _, name := range names {
		data, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, err
		}
		tag := strings.TrimSuffix(path.Base(name), ".md")
		parsed, err := parseVersion(tag)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		notes, err := parseNotes(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		notes.Version = tag
		versions[tag] = parsed
		all = append(all, notes)
	}
	slices.SortFunc(all, func(a, b Notes) int { return versions[a.Version].compare(versions[b.Version]) })
	return all, nil
}

// NotesSince returns the notes of releases newer than current, which may be a
// source build's version such as v0.8.0.f1817c0c.
func NotesSince(all []Notes, current string) ([]Notes, error) {
	var newer []Notes
	for _, notes := range all {
		after, err := newerVersion(current, notes.Version)
		if err != nil {
			return nil, err
		}
		if after {
			newer = append(newer, notes)
		}
	}
	return newer, nil
}

func parseNotes(data []byte) (Notes, error) {
	notes := Notes{Review: ReviewNone}
	rest, ok := bytes.CutPrefix(data, []byte("---\n"))
	if !ok {
		return notes, errors.New(`must start with a "---" header`)
	}
	header, text, ok := bytes.Cut(rest, []byte("\n---\n"))
	if !ok {
		return notes, errors.New(`header has no closing "---"`)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(header))
	decoder.KnownFields(true)
	if err := decoder.Decode(&notes); err != nil {
		return notes, fmt.Errorf("header: %w", err)
	}
	if notes.Review != ReviewNone && notes.Review != ReviewSuggested {
		return notes, fmt.Errorf("review is %q, want none or suggested", notes.Review)
	}
	for _, area := range notes.Affects {
		if area != AreaConfiguration && area != AreaScripts && area != AreaPaddlers {
			return notes, fmt.Errorf("affects has %q, want configuration, scripts or paddlers", area)
		}
	}
	if notes.Review == ReviewSuggested && len(notes.Affects) == 0 {
		return notes, errors.New("a suggested review must say what the release affects")
	}
	notes.Text = strings.TrimSpace(string(text))
	if notes.Text == "" {
		return notes, errors.New("has no text")
	}
	return notes, nil
}
