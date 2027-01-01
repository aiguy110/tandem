package orchestration

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Trigger action types.
const (
	ActionWakePaddler   = "wake_paddler"
	ActionPromptSession = "prompt_session"
	ActionRunScript     = "run_script"
	ActionNotify        = "notify"
)

// Trigger statuses.
//
//ts:name TriggerStatus
const (
	TriggerProposed  = "proposed"
	TriggerActive    = "active"
	TriggerPaused    = "paused"
	TriggerEscalated = "escalated"
)

const (
	DefaultDebounceSec = 30
	MaxDebounceSec     = 3600
	DefaultMaxPerHour  = 6
	MaxMaxPerHour      = 60
	maxNameLen         = 80
	maxTitleLen        = 80
	maxPromptLen       = 4000
	maxReasonLen       = 500
	maxScriptArgs      = 20
)

// TriggerAction is what a trigger does when it fires. Only the fields of its
// Type apply.
//
//ts:type { type: 'wake_paddler'; slug: string; prompt?: string }
//ts:type | { type: 'prompt_session'; sessionId: string; prompt: string }
//ts:type | { type: 'run_script'; repo: string; script: string; args?: string[] }
//ts:type | { type: 'notify'; title: string; message?: string }
type TriggerAction struct {
	Type      string   `json:"type"`
	Slug      string   `json:"slug,omitempty"`
	Prompt    string   `json:"prompt,omitempty"`
	SessionID string   `json:"sessionId,omitempty"`
	Repo      string   `json:"repo,omitempty"`
	Script    string   `json:"script,omitempty"`
	Args      []string `json:"args,omitempty"`
	Title     string   `json:"title,omitempty"`
	Message   string   `json:"message,omitempty"`
}

// TriggerSpec is the editable part of a trigger. Omitted debounceSec and
// maxPerHour take their defaults.
type TriggerSpec struct {
	Name        string        `json:"name"`
	Match       Match         `json:"match"`
	Action      TriggerAction `json:"action"`
	DebounceSec *int          `json:"debounceSec,omitempty"`
	MaxPerHour  *int          `json:"maxPerHour,omitempty"`
}

// errLocalMatch refuses a trigger or intent that names a host.
var errLocalMatch = errors.New("only a script's events can name a host; triggers and intents watch this one")

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

// normalize validates spec for owner and fills its defaults. human marks a
// spec the user wrote or edited, which may wake any paddler; a paddler's
// own proposal may only wake itself.
func (spec TriggerSpec) normalize(owner string, human bool) (TriggerSpec, error) {
	spec.Name = strings.TrimSpace(spec.Name)
	if spec.Name == "" || utf8.RuneCountInString(spec.Name) > maxNameLen {
		return spec, fmt.Errorf("a trigger name is required, at most %d characters", maxNameLen)
	}
	if spec.Match.Host != "" {
		return spec, errLocalMatch
	}
	match, err := spec.Match.normalize(owner)
	if err != nil {
		return spec, err
	}
	spec.Match = match
	a := spec.Action
	switch a.Type {
	case ActionWakePaddler:
		a = TriggerAction{Type: a.Type, Slug: strings.TrimSpace(a.Slug), Prompt: strings.TrimSpace(a.Prompt)}
		if !slugPattern.MatchString(a.Slug) {
			return spec, errors.New("wake_paddler needs the slug of a paddler")
		}
		if !human && owner != OwnerUser && a.Slug != owner {
			return spec, fmt.Errorf("a paddler's trigger may only wake itself (%s); the user can retarget it when approving", owner)
		}
	case ActionPromptSession:
		a = TriggerAction{Type: a.Type, SessionID: strings.TrimSpace(a.SessionID), Prompt: strings.TrimSpace(a.Prompt)}
		if a.SessionID == "" || a.Prompt == "" {
			return spec, errors.New("prompt_session needs a sessionId and a non-empty prompt")
		}
	case ActionRunScript:
		a = TriggerAction{Type: a.Type, Repo: strings.TrimSpace(a.Repo), Script: strings.TrimSpace(a.Script), Args: a.Args}
		if !filepath.IsAbs(a.Repo) || a.Script == "" {
			return spec, errors.New("run_script needs an absolute repo path and a script path")
		}
		if len(a.Args) > maxScriptArgs {
			return spec, fmt.Errorf("run_script takes at most %d args", maxScriptArgs)
		}
	case ActionNotify:
		a = TriggerAction{Type: a.Type, Title: strings.TrimSpace(a.Title), Message: strings.TrimSpace(a.Message)}
		if a.Title == "" || utf8.RuneCountInString(a.Title) > maxTitleLen {
			return spec, fmt.Errorf("notify needs a title of at most %d characters", maxTitleLen)
		}
	default:
		return spec, fmt.Errorf("unknown action type %q (want wake_paddler, prompt_session, run_script or notify)", a.Type)
	}
	if utf8.RuneCountInString(a.Prompt) > maxPromptLen {
		return spec, fmt.Errorf("a prompt is at most %d characters", maxPromptLen)
	}
	spec.Action = a
	debounce, perHour := DefaultDebounceSec, DefaultMaxPerHour
	if spec.DebounceSec != nil {
		debounce = *spec.DebounceSec
	}
	if spec.MaxPerHour != nil {
		perHour = *spec.MaxPerHour
	}
	if debounce < 0 || debounce > MaxDebounceSec {
		return spec, fmt.Errorf("debounceSec must be between 0 and %d", MaxDebounceSec)
	}
	if perHour < 1 || perHour > MaxMaxPerHour {
		return spec, fmt.Errorf("maxPerHour must be between 1 and %d", MaxMaxPerHour)
	}
	spec.DebounceSec, spec.MaxPerHour = &debounce, &perHour
	return spec, nil
}

var dayPattern = regexp.MustCompile(`(\d+(?:\.\d+)?)d`)

// parseDuration accepts Go durations plus a d (24h) unit: 90m, 2d, 1d12h.
func parseDuration(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	var days float64
	rest := dayPattern.ReplaceAllStringFunc(text, func(m string) string {
		n, _ := strconv.ParseFloat(strings.TrimSuffix(m, "d"), 64)
		days += n
		return ""
	})
	var d time.Duration
	if rest != "" {
		var err error
		if d, err = time.ParseDuration(rest); err != nil {
			return 0, fmt.Errorf("invalid duration %q (use e.g. 90m, 36h or 2d)", text)
		}
	} else if text == "" {
		return 0, errors.New("empty duration")
	}
	return d + time.Duration(days*float64(24*time.Hour)), nil
}
