package orchestration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/cron"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	maxDeclaredSchedules = 20
	maxDeclaredTriggers  = 20
	// minScheduleGap is the shortest gap between two fires of a schedule.
	minScheduleGap = 5 * time.Minute
	// schedulePrefix marks a timer_fired event that a declared schedule raised:
	// its timerId field is schedule:<name>.
	schedulePrefix = "schedule:"
	declaredReason = "Declared in identity.md"
)

// Wake is an identity's declared wake policy: the `wake:` block of its
// identity.md. It becomes live when a human approves or saves the file.
type Wake struct {
	Schedules []Schedule    `json:"schedules,omitempty"`
	Triggers  []TriggerSpec `json:"triggers,omitempty"`
}

// Schedule is a recurring wake: at each occurrence of Cron (five-field cron
// or "every <duration>", in Timezone or local time) a timer_fired item
// carrying Note arrives in the identity's inbox.
type Schedule struct {
	Name     string `json:"name"`
	Cron     string `json:"cron"`
	Timezone string `json:"timezone,omitempty"`
	Note     string `json:"note"`
}

// ParseWake decodes and validates a declared wake block for identity slug.
// raw is the block as JSON. A trigger without an action wakes the identity.
func ParseWake(slug string, raw []byte, now time.Time) (Wake, error) {
	var w Wake
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&w); err != nil {
		return w, fmt.Errorf("wake must be {schedules: [{name, cron, timezone?, note}], triggers: [{name, match, action?, debounceSec?, maxPerHour?}]}: %w", err)
	}
	if len(w.Schedules) > maxDeclaredSchedules {
		return w, fmt.Errorf("wake declares at most %d schedules", maxDeclaredSchedules)
	}
	if len(w.Triggers) > maxDeclaredTriggers {
		return w, fmt.Errorf("wake declares at most %d triggers", maxDeclaredTriggers)
	}
	seen := map[string]bool{}
	for i, sc := range w.Schedules {
		sc.Name, sc.Cron, sc.Timezone, sc.Note = strings.TrimSpace(sc.Name), strings.TrimSpace(sc.Cron), strings.TrimSpace(sc.Timezone), strings.TrimSpace(sc.Note)
		if !slugPattern.MatchString(sc.Name) {
			return w, fmt.Errorf("wake schedule %d: name must be lowercase letters, digits and hyphens (at most 48)", i+1)
		}
		if seen[sc.Name] {
			return w, fmt.Errorf("wake schedule %q is declared twice", sc.Name)
		}
		seen[sc.Name] = true
		if sc.Note == "" || utf8.RuneCountInString(sc.Note) > maxTimerNote {
			return w, fmt.Errorf("wake schedule %q needs a note of at most %d characters", sc.Name, maxTimerNote)
		}
		first, err := cron.Next(sc.Cron, sc.Timezone, now)
		if err != nil {
			return w, fmt.Errorf("wake schedule %q: %w", sc.Name, err)
		}
		second, err := cron.Next(sc.Cron, sc.Timezone, first)
		if err != nil {
			return w, fmt.Errorf("wake schedule %q: %w", sc.Name, err)
		}
		if second.Sub(first) < minScheduleGap {
			return w, fmt.Errorf("wake schedule %q fires more often than every %s", sc.Name, minScheduleGap)
		}
		w.Schedules[i] = sc
	}
	names := map[string]bool{}
	for i, spec := range w.Triggers {
		if spec.Action.Type == "" {
			spec.Action = TriggerAction{Type: ActionWakeIdentity, Slug: slug, Prompt: spec.Action.Prompt}
		}
		// The file is human-approved, so it may act beyond the identity itself.
		spec, err := spec.normalize(slug, true)
		if err != nil {
			return w, fmt.Errorf("wake trigger %d: %w", i+1, err)
		}
		if names[spec.Name] {
			return w, fmt.Errorf("wake trigger %q is declared twice", spec.Name)
		}
		names[spec.Name] = true
		w.Triggers[i] = spec
	}
	return w, nil
}

// declaredTriggerID is the stable ID of an identity's declared trigger, so
// re-saving identity.md keeps its status and fire history.
func declaredTriggerID(slug, name string) string {
	sum := sha256.Sum256([]byte(name))
	return "decl-" + slug + "-" + hex.EncodeToString(sum[:6])
}

// ApplyWake makes w the identity's live declared wake policy, replacing what
// an earlier identity.md declared. An empty w removes it (archive).
func (s *Service) ApplyWake(slug string, w Wake) error {
	now := s.now()
	triggers := make([]store.OrchTrigger, 0, len(w.Triggers))
	for _, spec := range w.Triggers {
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		triggers = append(triggers, store.OrchTrigger{ID: declaredTriggerID(slug, spec.Name), Name: spec.Name, Spec: string(data),
			DebounceSec: *spec.DebounceSec, MaxPerHour: *spec.MaxPerHour, Reason: declaredReason})
	}
	schedules := make([]store.OrchSchedule, 0, len(w.Schedules))
	for _, sc := range w.Schedules {
		next, err := cron.Next(sc.Cron, sc.Timezone, now)
		if err != nil {
			return fmt.Errorf("wake schedule %q: %w", sc.Name, err)
		}
		schedules = append(schedules, store.OrchSchedule{Name: sc.Name, Cron: sc.Cron, Timezone: sc.Timezone, Note: sc.Note, NextAt: next.UnixMilli()})
	}
	if err := s.opts.Store.ReplaceDeclaredWake(slug, triggers, schedules); err != nil {
		return err
	}
	slog.Info("identity wake policy applied", "identity", slug, "schedules", len(schedules), "triggers", len(triggers))
	s.changed()
	s.wake()
	return nil
}

// fireSchedule delivers one due schedule occurrence and moves the schedule to
// its next occurrence. Occurrences missed while the daemon was down or the
// identity paused collapse into this one fire. The event ID names the
// occurrence, so a retry after a crash between the two steps is a no-op.
func (s *Service) fireSchedule(sc store.OrchSchedule, now time.Time) {
	log := slog.With("identity", sc.Slug, "schedule", sc.Name)
	id := fmt.Sprintf("sch-%s-%s-%d", sc.Slug, sc.Name, sc.NextAt)
	ev := Event{Kind: KindTimerFired, ID: id, At: now, Fields: map[string]string{"identity": sc.Slug, "timerId": schedulePrefix + sc.Name}, Text: sc.Note, Scope: Scope{Identity: sc.Slug}}
	result, err := s.publish(ev, []string{sc.Slug}, "")
	if err != nil {
		log.Error("schedule fire failed", "error", err)
		return
	}
	next, err := cron.Next(sc.Cron, sc.Timezone, now)
	if err != nil {
		// Validated when declared; only a vanished timezone gets here.
		log.Error("schedule has no next occurrence; retrying in a day", "error", err)
		next = now.Add(24 * time.Hour)
	}
	ok, err := s.opts.Store.AdvanceOrchestrationSchedule(sc.Slug, sc.Name, sc.NextAt, now.UnixMilli(), next.UnixMilli())
	if err != nil {
		log.Error("schedule advance failed", "error", err)
		return
	}
	log.Info("schedule fired", "late_ms", now.UnixMilli()-sc.NextAt, "delivered", result.Inserted, "advanced", ok, "next_at", next.UTC().Format(time.RFC3339))
	s.changed()
}

// ScheduleView is a declared schedule as the browser and agents see it.
type ScheduleView struct {
	Identity string `json:"identity"`
	Name     string `json:"name"`
	Cron     string `json:"cron"`
	Timezone string `json:"timezone,omitempty"`
	Note     string `json:"note"`
	NextAt   string `json:"nextAt"`
	LastAt   string `json:"lastAt,omitempty"`
}

func (s *Service) scheduleViews(slug string) ([]ScheduleView, error) {
	rows, err := s.opts.Store.OrchestrationSchedules(slug)
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleView, 0, len(rows))
	for _, sc := range rows {
		out = append(out, ScheduleView{Identity: sc.Slug, Name: sc.Name, Cron: sc.Cron, Timezone: sc.Timezone, Note: sc.Note, NextAt: formatTime(sc.NextAt), LastAt: formatTime(sc.LastAt)})
	}
	return out, nil
}

// errDeclared rejects agent and user changes that identity.md owns.
var errDeclared = errors.New("this trigger is declared in the identity's identity.md; edit or remove it there")
