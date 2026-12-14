package orchestration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

// Notification card IDs and browser-only action IDs (see the step 3 wire
// contract). Browser-only actions are never sent to the daemon.
const (
	NotifyPrefix    = "orch-notify:"
	EscalatedPrefix = "orch-escalated:"

	actionOpenTriggers = "ui:open-triggers"
	actionFocusSession = "ui:focus-session:"
	actionOpenPaddler  = "ui:open-paddler:"
	actionDismiss      = "dismiss"
	actionResume       = "resume"

	cardTitleLimit   = 80
	cardMessageLimit = 200
)

// IsNotification reports whether a system notification ID is orchestration's.
func IsNotification(id string) bool {
	return strings.HasPrefix(id, NotifyPrefix) || strings.HasPrefix(id, EscalatedPrefix)
}

func (s *Service) notify(fire *store.OrchTriggerFire, a TriggerAction, chain []string) {
	if s.opts.Notifications == nil {
		return
	}
	message := a.Message
	if message == "" {
		message = fmt.Sprintf("%d matching event(s). Latest: %s.", fire.Total, strings.TrimSuffix(fire.Summaries[len(fire.Summaries)-1], "."))
	}
	actions := make([]notifications.Action, 0, 3)
	if id := first(fire.SessionIDs); id != "" {
		actions = append(actions, notifications.Action{ID: actionFocusSession + id, Label: "Open session", Primary: true})
	}
	actions = append(actions, notifications.Action{ID: actionOpenTriggers, Label: "Review triggers", Primary: len(actions) == 0},
		notifications.Action{ID: actionDismiss, Label: "Dismiss"})
	s.opts.Notifications.Upsert(notifications.Notification{
		ID: NotifyPrefix + fire.Trigger.ID + ":" + strconv.Itoa(fire.N), Severity: "attention",
		Title: cardText(a.Title, cardTitleLimit), Message: cardText(message, cardMessageLimit), Actions: actions, Chain: chain,
	})
}

func (s *Service) raiseEscalation(t store.OrchTrigger) {
	if s.opts.Notifications == nil {
		return
	}
	actions := []notifications.Action{{ID: actionOpenTriggers, Label: "Review triggers", Primary: true}, {ID: actionResume, Label: "Resume"}}
	if t.Owner != OwnerUser {
		actions = append(actions, notifications.Action{ID: actionOpenPaddler + t.Owner, Label: "Open paddler"})
	}
	s.opts.Notifications.Upsert(notifications.Notification{
		ID: EscalatedPrefix + t.ID, Severity: "attention",
		Title:   cardText("Trigger "+quote(t.Name)+" stopped firing", cardTitleLimit),
		Message: cardText(fmt.Sprintf("It used its budget of %d fires an hour. Resume it to reset the budget, or review it.", t.MaxPerHour), cardMessageLimit),
		Actions: append(actions, notifications.Action{ID: actionDismiss, Label: "Dismiss"}),
	})
}

func (s *Service) removeCard(id string) {
	if s.opts.Notifications != nil {
		s.opts.Notifications.Remove(id)
	}
}

// HandleNotificationAction handles daemon-side actions on orchestration cards:
// dismiss, and resume on an escalation card.
func (s *Service) HandleNotificationAction(ctx context.Context, id, action string) (string, error) {
	slog.Info("orchestration notification action", "notification_id", id, "action", action)
	switch {
	case action == actionDismiss:
		s.removeCard(id)
		return "", nil
	case action == actionResume && strings.HasPrefix(id, EscalatedPrefix):
		return "", s.TriggerAction(ctx, strings.TrimPrefix(id, EscalatedPrefix), actionResume)
	}
	return "", errors.New("unknown orchestration notification action " + action)
}
