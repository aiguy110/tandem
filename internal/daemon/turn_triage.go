package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/wsserver"
)

const (
	turnTriageTimeout = 90 * time.Second
	maxReminderDelay  = 366 * 24 * time.Hour
)

// turnJudge gives a verdict on a finished turn.
type turnJudge interface {
	Judge(context.Context, turntriage.Turn) (turntriage.Verdict, error)
}

// turnCardTriage places a turn-end card in the rail.
type turnCardTriage struct {
	Bin       string  `json:"bin"`
	Score     float64 `json:"score"`
	Folded    bool    `json:"folded,omitempty"`
	Corrected bool    `json:"corrected,omitempty"`
}

func newTurnJudge(cfg config.TurnTriageConfig) turnJudge {
	if !cfg.Enabled {
		return nil
	}
	client, err := turntriage.New(cfg)
	if err != nil {
		slog.Error("turn triage disabled: bad configuration", "error", err)
		return nil
	}
	slog.Info("turn triage enabled", "endpoint", cfg.Endpoint, "model", cfg.Model)
	return client
}

// unreadTurn returns the turn a card raised at seq stands for. A turn that said
// nothing, such as a paddler's memory flush, replaces the card of the one
// before it, so the last reply the user has not read counts instead.
func (a *attentionProducers) unreadTurn(sessionID string, seq int64, readSeq func(string) int64) (turntriage.Turn, error) {
	turn, err := turntriage.ReadTurn(a.db, sessionID, seq)
	for err == nil && turn.FinalReply == "" && turn.PreviousEnd > readSeq(sessionID) {
		turn, err = turntriage.ReadTurn(a.db, sessionID, turn.PreviousEnd)
	}
	return turn, err
}

// triageTurn judges the turn that ended at seq and places its card. On any
// failure the card stays as it was raised.
func (a *attentionProducers) triageTurn(sessionID string, seq int64, readSeq func(string) int64) {
	log := slog.With("session_id", sessionID, "seq", seq)
	turn, err := a.unreadTurn(sessionID, seq, readSeq)
	if err != nil {
		log.Error("turn triage could not read the turn", "error", err)
		return
	}
	if turn.FinalReply == "" {
		log.Info("turn triage skipped", "reason", "no final reply")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnTriageTimeout)
	defer cancel()
	start := time.Now()
	v, err := a.judge.Judge(ctx, turn)
	if err != nil {
		log.Warn("turn triage failed", "duration_ms", time.Since(start).Milliseconds(), "error", err)
		return
	}
	score := v.Score()
	if err := a.db.PutTurnVerdict(store.TurnVerdict{SessionID: sessionID, Seq: seq, JudgedAt: time.Now().UnixMilli(),
		Bin: v.Bin, Probabilities: v.Probabilities, Needs: v.Needs, Awaited: v.Awaited, Score: score, Folded: v.Folded(),
		Model: v.Model, Backend: v.Backend, Questions: turntriage.QuestionsVersion}); err != nil {
		log.Error("turn verdict not saved", "error", err)
	}
	placed, err := a.placeTurn(sessionID, seq, turnCardTriage{Bin: v.Bin, Score: score, Folded: v.Folded()})
	if err != nil {
		log.Error("turn verdict not applied", "error", err)
	}
	log.Info("turn triaged", "bin", v.Bin, "score", score, "needs", v.Needs, "awaited", v.Awaited, "folded", v.Folded(),
		"card_updated", placed, "model", v.Model, "backend", v.Backend, "duration_ms", time.Since(start).Milliseconds())
}

// placeTurn updates the card of the turn that ended at seq. It reports false
// when that card is gone: read, dismissed, or replaced by a newer turn.
func (a *attentionProducers) placeTurn(sessionID string, seq int64, triage turnCardTriage) (bool, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	item, ok := a.Get(attentionTurn + ":" + sessionID)
	if !ok || item.ResolvedAt != 0 {
		return false, nil
	}
	var detail attentionTurnDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		return false, err
	}
	if detail.Seq != seq {
		return false, nil
	}
	detail.Triage = &triage
	var err error
	if item.Details, err = json.Marshal(detail); err != nil {
		return false, err
	}
	return true, a.Raise(item)
}

// correctTurn applies and records the user's correction of a card's place.
// The card then stays put until it is read or replaced.
func (a *attentionProducers) correctTurn(item attention.Item, bin, rank string) error {
	var detail attentionTurnDetails
	if item.Kind != attentionTurn || json.Unmarshal(item.Details, &detail) != nil || detail.Triage == nil {
		return errors.New("this notification has no verdict to correct")
	}
	triage := *detail.Triage
	triage.Corrected = true
	switch {
	case bin != "" && rank == "" && turntriage.ValidBin(bin):
		triage.Bin, triage.Folded = bin, false
	case bin == "" && rank == "higher":
		triage.Score, triage.Folded = 1, false
	case bin == "" && rank == "lower":
		triage.Score, triage.Folded = 0, true
	default:
		return fmt.Errorf("unknown correction: bin %q, rank %q", bin, rank)
	}
	if err := a.db.CorrectTurnVerdict(item.Subject, detail.Seq, bin, rank, time.Now().UnixMilli()); err != nil {
		return err
	}
	slog.Info("turn verdict corrected", "session_id", item.Subject, "seq", detail.Seq,
		"from_bin", detail.Triage.Bin, "score", detail.Triage.Score, "to_bin", bin, "rank", rank)
	_, err := a.placeTurn(item.Subject, detail.Seq, triage)
	return err
}

// userPrompted notes the user's reply for tuning, and drops a reminder about
// the turn they just replied to.
func (a *attentionProducers) userPrompted(sessionID string) {
	if a.judge != nil {
		if err := a.db.MarkTurnReplied(sessionID, time.Now().UnixMilli()); err != nil {
			slog.Error("reply to turn not recorded", "session_id", sessionID, "error", err)
		}
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	id := attentionTurn + ":" + sessionID
	if item, ok := a.Get(id); ok && item.ResolvedAt == 0 && item.HiddenUntil != 0 {
		a.resolve(id, "answered")
	}
}

// updateCard carries out a rail card's menu command. act runs a card's own
// notification action.
func (a *attentionProducers) updateCard(ctx context.Context, u wsserver.AttentionUpdate, act func(ctx context.Context, id, action string) (string, error)) error {
	item, ok := a.Get(u.ID)
	if !ok || item.ResolvedAt != 0 {
		return errors.New("this notification is no longer open")
	}
	slog.Info("attention card command", "id", item.ID, "kind", item.Kind, "subject", item.Subject, "action", u.Action, "until", u.Until)
	switch u.Action {
	case "correct":
		return a.correctTurn(item, u.Bin, u.Rank)
	case "remind":
		now := time.Now()
		if u.Until <= now.UnixMilli() || u.Until > now.Add(maxReminderDelay).UnixMilli() {
			return errors.New("the reminder time must be within the next year")
		}
		return a.Hide(item.ID, u.Until)
	case "dismiss":
		if item.Kind == attentionTurn || item.Kind == telegram.StrangerKind {
			return a.Resolve(item.ID, "dismissed")
		}
		if attention.IsNotification(item.ID) {
			_, err := act(ctx, item.ID, "dismiss")
			return err
		}
		var detail struct{ Actions []notifications.Action }
		if json.Unmarshal(item.Details, &detail) == nil {
			for _, action := range detail.Actions {
				if action.ID == "dismiss" {
					_, err := act(ctx, item.SourceRef, action.ID)
					return err
				}
			}
		}
		// Anything else still waits for an answer: hide only its card.
		return a.Hide(item.ID, attention.HiddenForGood)
	}
	return fmt.Errorf("unknown attention action %q", u.Action)
}
