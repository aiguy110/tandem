package updater

import (
	"context"
	"encoding/json"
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
	"time"
)

// reviewID is the card of the one review an upgrade can ask for.
const reviewID = "tandem-upgrade-review"

// Findings are the parts of an upgrade that the user's setup may need a look
// for (docs/upgrade-review.md).
type Findings struct {
	// Configuration means config.yml is older than ConfigVersion, the one this
	// build writes.
	Configuration bool `json:"configuration,omitempty"`
	ConfigVersion int  `json:"configVersion,omitempty"`
	// Scripts are the shipped scripts, by path in the home base, whose new
	// version conflicts with the user's changes, with that version's hash.
	Scripts map[string]string `json:"scripts,omitempty"`
	// Notes are the releases that suggest a review.
	Notes []NotesFinding `json:"notes,omitempty"`
	// Through is the newest release whose notes were considered.
	Through string `json:"through,omitempty"`
}

// NotesFinding is a release whose notes suggest a review, and of what.
type NotesFinding struct {
	Version string `json:"version"`
	Affects []Area `json:"affects"`
}

func (f Findings) empty() bool {
	return !f.Configuration && len(f.Scripts) == 0 && len(f.Notes) == 0
}

// reviewState is what the user has reviewed or dismissed. It names contents
// rather than Tandem versions, so a conflict that nobody resolves is not
// raised again by every later upgrade.
type reviewState struct {
	// Notes is the newest release whose notes are settled.
	Notes string `json:"notes,omitempty"`
	// Config is the configuration version that is settled.
	Config  int               `json:"config,omitempty"`
	Scripts map[string]string `json:"scripts,omitempty"`
}

func reviewStatePath(home string) string { return filepath.Join(home, "upgrade-review.json") }

func loadReviewState(home string) (reviewState, error) {
	var state reviewState
	data, err := os.ReadFile(reviewStatePath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil {
		return reviewState{}, fmt.Errorf("read %s: %w", reviewStatePath(home), err)
	}
	return state, nil
}

// Unsettled drops what the user of home has already reviewed or dismissed from
// candidate, and adds the notes that are newer than the ones settled. A home
// with no record has settled none.
func Unsettled(home string, candidate Findings, notes []Notes) (Findings, error) {
	state, err := loadReviewState(home)
	if err != nil {
		return Findings{}, err
	}
	found := candidate
	found.Configuration = candidate.Configuration && candidate.ConfigVersion > state.Config
	found.Scripts = maps.Clone(candidate.Scripts)
	maps.DeleteFunc(found.Scripts, func(name, hash string) bool { return state.Scripts[name] == hash })
	if len(notes) > 0 {
		found.Through = notes[len(notes)-1].Version
	}
	if state.Notes != "" {
		if notes, err = NotesSince(notes, state.Notes); err != nil {
			return Findings{}, err
		}
	}
	for _, one := range notes {
		if one.Review == ReviewSuggested {
			found.Notes = append(found.Notes, NotesFinding{Version: one.Version, Affects: one.Affects})
		}
	}
	return found, nil
}

// settle records f as reviewed or dismissed.
func settle(home string, f Findings) error {
	state, err := loadReviewState(home)
	if err != nil {
		// Findings come back at most once more; never settling would be worse.
		slog.Warn("replacing unreadable upgrade review state", "error", err)
	}
	before := state
	before.Scripts = maps.Clone(state.Scripts)
	if f.Through != "" {
		newer := state.Notes == ""
		if !newer {
			// A downgrade does not bring back notes that are settled.
			if newer, err = newerVersion(state.Notes, f.Through); err != nil {
				return err
			}
		}
		if newer {
			state.Notes = f.Through
		}
	}
	if f.Configuration {
		state.Config = max(state.Config, f.ConfigVersion)
	}
	if len(f.Scripts) > 0 && state.Scripts == nil {
		state.Scripts = map[string]string{}
	}
	maps.Copy(state.Scripts, f.Scripts)
	if state.Notes == before.Notes && state.Config == before.Config && maps.Equal(state.Scripts, before.Scripts) {
		return nil
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	target := reviewStatePath(home)
	if err := os.WriteFile(target+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(target+".tmp", target)
}

// relevant keeps what this host uses. Something that cannot be checked counts
// as used.
func (s *Service) relevant(f Findings) Findings {
	inUse := func(what string, check func() (bool, error)) bool {
		used, err := check()
		if err != nil {
			slog.Warn("upgrade review could not tell whether something is in use", "what", what, "error", err)
			return true
		}
		return used
	}
	if s.opts.ScriptInUse != nil {
		f.Scripts = maps.Clone(f.Scripts)
		maps.DeleteFunc(f.Scripts, func(name, _ string) bool {
			return !inUse(name, func() (bool, error) { return s.opts.ScriptInUse(name) })
		})
	}
	if s.opts.AreaInUse != nil {
		used := map[Area]bool{}
		var notes []NotesFinding
		for _, one := range f.Notes {
			var affects []Area
			for _, area := range one.Affects {
				if _, known := used[area]; !known {
					used[area] = inUse(string(area), func() (bool, error) { return s.opts.AreaInUse(area) })
				}
				if used[area] {
					affects = append(affects, area)
				}
			}
			if len(affects) > 0 {
				notes = append(notes, NotesFinding{Version: one.Version, Affects: affects})
			}
		}
		f.Notes = notes
	}
	return f
}

// reasons lists f for the user. holds means the restart waits for the
// configuration.
func (f Findings) reasons(holds bool) []string {
	var out []string
	if f.Configuration {
		if holds {
			out = append(out, "Configuration: config.yml needs a review before Tandem restarts.")
		} else {
			out = append(out, "Configuration: config.yml was written for an older version.")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(f.Scripts)) {
		out = append(out, fmt.Sprintf("Script: the update of %s conflicts with your changes. Your version keeps running.", path.Base(name)))
	}
	if len(f.Notes) > 0 {
		versions := make([]string, len(f.Notes))
		var areas []string
		for i, one := range f.Notes {
			versions[i] = one.Version
			for _, area := range one.Affects {
				if !slices.Contains(areas, string(area)) {
					areas = append(areas, string(area))
				}
			}
		}
		out = append(out, fmt.Sprintf("Release notes: changes in %s may affect your %s.", list(versions), list(areas)))
	}
	return out
}

func list(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// prompt is the task of the agent that handles f. holds means the new version
// is installed but not running.
func (f Findings) prompt(home, homeBase, executable, version string, holds bool) string {
	var b strings.Builder
	if holds {
		fmt.Fprintf(&b, "Tandem %s is installed here and waits for a restart; the previous version is still running.", version)
	} else {
		fmt.Fprintf(&b, "This Tandem installation was upgraded to %s.", version)
	}
	b.WriteString(" Review what the upgrade means for the user's setup. Explain what you find and propose changes, but change configuration, scripts or paddlers only after the user agrees. If nothing needs to change, say so. The tandem skill describes how Tandem works. The review covers:\n")
	if f.Configuration {
		ref := "master"
		if !developmentVersion.MatchString(version) && !isUnversionedDevelopmentVersion(version) {
			ref = version
		}
		fmt.Fprintf(&b, `
- Configuration: %s was written for an older version. Read the guide at https://github.com/aiguy110/tandem/blob/%s/docs/setup-agent.md. Preserve unrelated agent and harness settings. The file can hold API keys, so do not print them. Once the user agrees that the configuration is complete, run "%s setup --complete".`, filepath.Join(home, "config.yml"), ref, executable)
		if holds {
			b.WriteString(" Tandem then offers the restart.")
		}
		b.WriteString("\n")
	}
	if len(f.Scripts) > 0 {
		fmt.Fprintf(&b, `
- Scripts: the new version of %s conflicts with the user's changes. In the home base repository (%s), merge the branch tandem/shipped and resolve the conflicts so that the user's changes keep working. Tandem commits to that checkout too, so do not leave a merge half done there. Test with scripts_evaluate and propose the result with scripts_preapprove {path, registerSchedule: true}. The user's version keeps running until they approve yours.`, list(slices.Sorted(maps.Keys(f.Scripts))), homeBase)
		if holds {
			b.WriteString(" The merged script may need the new version of Tandem, so propose it after the restart.")
		}
		b.WriteString("\n")
	}
	if len(f.Notes) > 0 {
		b.WriteString("\n- Release notes: read each of these and check whether what they affect here should change.\n")
		for _, one := range f.Notes {
			areas := make([]string, len(one.Affects))
			for i, area := range one.Affects {
				areas[i] = string(area)
			}
			fmt.Fprintf(&b, "  - \"%s release-notes %s\" (affects %s)\n", executable, one.Version, list(areas))
		}
	}
	return b.String()
}

// cwd is where the agent works. Scripts can be proposed only from the
// repository they are in.
func (f Findings) cwd(home, homeBase string) string {
	inHomeBase := len(f.Scripts) > 0
	for _, one := range f.Notes {
		inHomeBase = inHomeBase || slices.Contains(one.Affects, AreaScripts) || slices.Contains(one.Affects, AreaPaddlers)
	}
	if inHomeBase {
		if info, err := os.Stat(homeBase); err == nil && info.IsDir() {
			return homeBase
		}
	}
	return home
}

// UpdatedBinaryFindings asks the replacement executable what its upgrade needs
// a review for: only it has the new release notes and scripts.
func UpdatedBinaryFindings(executable string) (Findings, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, executable, "setup", "--upgrade-review").Output()
	if err != nil {
		return Findings{}, err
	}
	var found Findings
	if err := json.Unmarshal(output, &found); err != nil {
		return Findings{}, fmt.Errorf("decode upgrade review: %w", err)
	}
	return found, nil
}
