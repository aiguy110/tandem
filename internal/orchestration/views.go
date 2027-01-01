package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// TriggerView is a trigger as the browser and agents see it.
type TriggerView struct {
	ID                string        `json:"id"`
	Owner             string        `json:"owner"` // paddler slug or "user"
	Name              string        `json:"name"`
	Match             Match         `json:"match"`
	Action            TriggerAction `json:"action"`
	DebounceSec       int           `json:"debounceSec"`
	MaxPerHour        int           `json:"maxPerHour"`
	Status            string        `json:"status" ts:"TriggerStatus"`
	Reason            string        `json:"reason,omitempty"`
	ProposerSessionID string        `json:"proposerSessionId,omitempty"`
	ProposerName      string        `json:"proposerName,omitempty"`
	CreatedAt         string        `json:"createdAt"`
	LastFiredAt       string        `json:"lastFiredAt,omitempty"`
	FiresLastHour     int           `json:"firesLastHour"`
	PendingCount      int           `json:"pendingCount"`
	// Declared marks a trigger written in its paddler's paddler.md: the user
	// can only pause it; removing it from the file deletes it.
	Declared bool `json:"declared,omitempty"`
	// Replaces is, on a proposal, the trigger approval updates in place.
	Replaces string `json:"replaces,omitempty"`
}

type TimerView struct {
	ID        string `json:"id"`
	Paddler   string `json:"paddler"`
	Note      string `json:"note"`
	FireAt    string `json:"fireAt"`
	Status    string `json:"status" ts:"'armed' | 'fired' | 'cancelled'"`
	CreatedAt string `json:"createdAt"`
	// Session is "same" or "fresh" in timer_set's result for a per-thread
	// paddler: which session the timer wakes.
	Session string `json:"session,omitempty" ts:"-"`
}

type IntentView struct {
	ID          string `json:"id"`
	Paddler     string `json:"paddler"`
	Description string `json:"description"`
	Match       Match  `json:"match"`
	Action      string `json:"action" ts:"'inject' | 'wake'"`
	Status      string `json:"status" ts:"'armed' | 'fired' | 'done' | 'expired' | 'cancelled'"`
	Fires       int    `json:"fires"`
	MaxFires    int    `json:"maxFires"`
	CooldownSec int    `json:"cooldownSec"`
	LastFiredAt string `json:"lastFiredAt,omitempty"`
	ExpiresAt   string `json:"expiresAt"`
	CreatedAt   string `json:"createdAt"`
}

// Snapshot is the orchestration state the browser lists: every trigger,
// armed timers and intents, and those that finished in the last 7 days,
// and the schedules paddlers declare.
type Snapshot struct {
	Triggers  []TriggerView  `json:"triggers"`
	Timers    []TimerView    `json:"timers"`
	Intents   []IntentView   `json:"intents"`
	Schedules []ScheduleView `json:"schedules"`
}

func formatTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func (s *Service) Snapshot(context.Context) (Snapshot, error) {
	triggers, err := s.triggerViews("")
	if err != nil {
		return Snapshot{}, err
	}
	timers, err := s.timerViews("")
	if err != nil {
		return Snapshot{}, err
	}
	intents, err := s.intentViews("")
	if err != nil {
		return Snapshot{}, err
	}
	schedules, err := s.scheduleViews("")
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Triggers: triggers, Timers: timers, Intents: intents, Schedules: schedules}, nil
}

// triggerViews lists every trigger, or those of one owner.
func (s *Service) triggerViews(owner string) ([]TriggerView, error) {
	rows, err := s.opts.Store.OrchestrationTriggers()
	if err != nil {
		return nil, err
	}
	stats, err := s.opts.Store.OrchestrationTriggerStats(s.now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	out := make([]TriggerView, 0, len(rows))
	for _, t := range rows {
		if owner != "" && t.Owner != owner {
			continue
		}
		var spec TriggerSpec
		if err := json.Unmarshal([]byte(t.Spec), &spec); err != nil {
			slog.Error("stored trigger spec unreadable", "trigger_id", t.ID, "error", err)
		}
		view := TriggerView{ID: t.ID, Owner: t.Owner, Name: t.Name, Match: spec.Match, Action: spec.Action, DebounceSec: t.DebounceSec, MaxPerHour: t.MaxPerHour,
			Status: t.Status, Reason: t.Reason, ProposerSessionID: t.ProposerSession, CreatedAt: formatTime(t.CreatedAt), LastFiredAt: formatTime(t.LastFiredAt),
			FiresLastHour: stats[t.ID].Fires, PendingCount: stats[t.ID].Pending, Declared: t.Declared, Replaces: t.Replaces}
		if id := t.ProposerSession; id != "" {
			name, ok := names[id]
			if !ok {
				name = id
				if rec, err := s.opts.Store.Session(id); err == nil && rec != nil && rec.Name != "" {
					name = rec.Name
				}
				names[id] = name
			}
			view.ProposerName = name
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Service) timerViews(slug string) ([]TimerView, error) {
	rows, err := s.opts.Store.OrchestrationTimers(slug, s.now().Add(-listHistory).UnixMilli())
	if err != nil {
		return nil, err
	}
	out := make([]TimerView, 0, len(rows))
	for _, t := range rows {
		out = append(out, timerView(t))
	}
	return out, nil
}

func timerView(t store.OrchTimer) TimerView {
	return TimerView{ID: t.ID, Paddler: t.Slug, Note: t.Note, FireAt: formatTime(t.FireAt), Status: t.Status, CreatedAt: formatTime(t.CreatedAt)}
}

func (s *Service) intentViews(slug string) ([]IntentView, error) {
	rows, err := s.opts.Store.OrchestrationIntents(slug, s.now().Add(-listHistory).UnixMilli())
	if err != nil {
		return nil, err
	}
	out := make([]IntentView, 0, len(rows))
	for _, in := range rows {
		out = append(out, intentView(in))
	}
	return out, nil
}

func intentView(in store.OrchIntent) IntentView {
	var match Match
	if err := json.Unmarshal([]byte(in.Match), &match); err != nil {
		slog.Error("stored intent match unreadable", "intent_id", in.ID, "error", err)
	}
	return IntentView{ID: in.ID, Paddler: in.Slug, Description: in.Description, Match: match, Action: in.Action, Status: in.Status,
		Fires: in.Fires, MaxFires: in.MaxFires, CooldownSec: in.CooldownSec, LastFiredAt: formatTime(in.LastFiredAt),
		ExpiresAt: formatTime(in.ExpiresAt), CreatedAt: formatTime(in.CreatedAt)}
}

// ResolveTrigger approves or denies a proposed trigger. spec, when set, is
// the user's edit and replaces the proposal; the user may retarget it.
// Approving a replacement updates the trigger it replaces in place, which
// keeps that trigger's ID, status and fire history.
func (s *Service) ResolveTrigger(_ context.Context, id string, approve bool, spec *TriggerSpec) error {
	t, err := s.opts.Store.OrchestrationTrigger(id)
	if err != nil {
		return err
	}
	if t == nil || t.Status != TriggerProposed {
		return errors.New("no pending trigger proposal with that id")
	}
	log := slog.With("trigger_id", id, "trigger", t.Name, "owner", t.Owner, "replaces", t.Replaces)
	decision := ProposalDecision{Proposal: ProposalTrigger, ID: id, Name: t.Name, Approved: approve, ProposerSession: t.ProposerSession, Replaces: t.Replaces}
	if t.Owner != OwnerUser {
		decision.ProposerPaddler = t.Owner
	}
	if !approve {
		if ok, err := s.opts.Store.DeleteOrchestrationTrigger(id, true); err != nil || !ok {
			return firstErr(err, "the trigger proposal was already resolved")
		}
		log.Info("trigger proposal denied")
		s.changed()
		s.PublishProposalDecision(decision)
		return nil
	}
	final := TriggerSpec{}
	if spec != nil {
		final = *spec
	} else if err := json.Unmarshal([]byte(t.Spec), &final); err != nil {
		return err
	}
	final, err = final.normalize(t.Owner, true)
	if err != nil {
		return err
	}
	data, err := json.Marshal(final)
	if err != nil {
		return err
	}
	if t.Replaces != "" {
		ok, err := s.opts.Store.ReplaceOrchestrationTrigger(id, t.Replaces, final.Name, string(data), *final.DebounceSec, *final.MaxPerHour)
		if err != nil {
			return err
		}
		if !ok {
			if p, err := s.opts.Store.OrchestrationTrigger(id); err != nil || p == nil || p.Status != TriggerProposed {
				return firstErr(err, "the trigger proposal was already resolved")
			}
			log.Warn("trigger replacement not approved: the trigger it replaces is gone")
			return fmt.Errorf("the trigger it replaces (%s) is gone; deny this proposal and ask for a new one", t.Replaces)
		}
		// Matches already waiting in the window may now fire sooner or later.
		s.wake()
	} else {
		ok, err := s.opts.Store.ApproveOrchestrationTrigger(id, final.Name, string(data), *final.DebounceSec, *final.MaxPerHour)
		if err != nil || !ok {
			return firstErr(err, "the trigger proposal was already resolved")
		}
	}
	log.Info("trigger proposal approved", "edited", spec != nil, "action", final.Action.Type, "event_kind", final.Match.Kind)
	s.changed()
	decision.Name = final.Name
	s.PublishProposalDecision(decision)
	return nil
}

// TriggerAction pauses, resumes or deletes a trigger. Resuming resets the
// hourly budget.
func (s *Service) TriggerAction(_ context.Context, id, action string) error {
	var ok bool
	var err error
	switch action {
	case "pause":
		ok, err = s.opts.Store.SetOrchestrationTriggerStatus(id, TriggerPaused, []string{TriggerActive, TriggerEscalated}, false)
	case actionResume:
		ok, err = s.opts.Store.SetOrchestrationTriggerStatus(id, TriggerActive, []string{TriggerPaused, TriggerEscalated}, true)
	case "delete":
		if t, err := s.opts.Store.OrchestrationTrigger(id); err == nil && t != nil && t.Declared {
			return errDeclared
		}
		ok, err = s.opts.Store.DeleteOrchestrationTrigger(id, false)
	default:
		return errors.New("trigger action must be pause, resume or delete")
	}
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no trigger with that id can be " + map[string]string{"pause": "paused", actionResume: "resumed", "delete": "deleted"}[action])
	}
	s.removeCard(EscalatedPrefix + id)
	if action == "delete" && s.opts.OnTriggerDeleted != nil {
		s.opts.OnTriggerDeleted(id)
	}
	slog.Info("trigger changed by user", "trigger_id", id, "action", action)
	s.changed()
	s.wake()
	return nil
}

// CancelTimer cancels any armed timer (the user's command).
func (s *Service) CancelTimer(_ context.Context, id string) error {
	return s.cancelTimer(id, "", "user")
}

func (s *Service) cancelTimer(id, slug, actor string) error {
	ok, err := s.opts.Store.CancelOrchestrationTimer(id, slug, s.now().UnixMilli())
	if err != nil || !ok {
		return firstErr(err, "no armed timer with that id")
	}
	slog.Info("timer cancelled", "timer_id", id, "actor", actor)
	s.changed()
	return nil
}

// CancelIntent cancels any armed or cooling-down intent (the user's command).
func (s *Service) CancelIntent(_ context.Context, id string) error {
	return s.cancelIntent(id, "", "user")
}

func (s *Service) cancelIntent(id, slug, actor string) error {
	ok, err := s.opts.Store.CancelOrchestrationIntent(id, slug, s.now().UnixMilli())
	if err != nil || !ok {
		return firstErr(err, "no live intent with that id")
	}
	slog.Info("intent cancelled", "intent_id", id, "actor", actor)
	s.changed()
	return nil
}

func firstErr(err error, otherwise string) error {
	if err != nil {
		return err
	}
	return errors.New(otherwise)
}
