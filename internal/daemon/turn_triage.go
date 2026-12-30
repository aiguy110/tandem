package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
	triageSweepEvery = 5 * time.Minute
	maxReminderDelay = 366 * 24 * time.Hour
	// turnPushWindow is how old a turn may be when its verdict arrives and
	// still be pushed: the backlog also judges cards from long ago.
	turnPushWindow  = time.Hour
	turnPushTimeout = 30 * time.Second
)

var errNoFinalReply = errors.New("no final reply")

// turnJudge gives a verdict on a finished turn. It bounds its own requests.
type turnJudge interface {
	Judge(context.Context, turntriage.Turn) (turntriage.Verdict, error)
}

func newTurnJudge(cfg config.TurnTriageConfig, router turntriage.Router) turnJudge {
	if !cfg.Enabled {
		return nil
	}
	client, err := turntriage.New(cfg, router)
	if err != nil {
		slog.Error("turn triage disabled: bad configuration", "error", err)
		return nil
	}
	slog.Info("turn triage enabled", "backend", cfg.Backend, "endpoint", cfg.Endpoint, "model", cfg.Model, "timeout", cfg.Timeout)
	return client
}

// unreadTurn returns the turn a card raised at seq stands for, and the event at
// which that turn ended. A turn that said nothing, such as a paddler's memory
// flush, replaces the card of the one before it, so the last reply the user has
// not read counts instead.
func (a *attentionProducers) unreadTurn(sessionID string, seq int64, readSeq func(string) int64) (turn turntriage.Turn, end int64, err error) {
	end = seq
	turn, err = turntriage.ReadTurn(a.db, sessionID, end)
	for err == nil && turn.FinalReply == "" && turn.PreviousEnd > readSeq(sessionID) {
		end = turn.PreviousEnd
		turn, err = turntriage.ReadTurn(a.db, sessionID, end)
	}
	return turn, end, err
}

// turnKey names one finished turn.
type turnKey struct {
	sessionID string
	seq       int64
}

// triageTurn judges the turn that ended at seq and places its card. On any
// failure the card stays as it was raised, for a triageBacklog to try again;
// errNoFinalReply means there is nothing to judge.
func (a *attentionProducers) triageTurn(sessionID string, seq int64, readSeq func(string) int64) error {
	key := turnKey{sessionID, seq}
	if _, busy := a.judging.LoadOrStore(key, true); busy {
		return nil
	}
	defer a.judging.Delete(key)
	log := slog.With("session_id", sessionID, "seq", seq)
	turn, end, err := a.unreadTurn(sessionID, seq, readSeq)
	if err != nil {
		log.Error("turn triage could not read the turn", "error", err)
		return err
	}
	if turn.FinalReply == "" {
		log.Info("turn triage skipped", "reason", errNoFinalReply)
		return errNoFinalReply
	}
	start := time.Now()
	v, err := a.judge.Judge(context.Background(), turn)
	if err != nil {
		log.Warn("turn triage failed", "duration_ms", time.Since(start).Milliseconds(), "error", err)
		return err
	}
	score := v.Score()
	if err := a.db.PutTurnVerdict(store.TurnVerdict{SessionID: sessionID, Seq: seq, JudgedAt: time.Now().UnixMilli(),
		Bin: v.Bin, Probabilities: v.Probabilities, Needs: v.Needs, Awaited: v.Awaited, Score: score, Folded: v.Folded(),
		Model: v.Model, Backend: v.Backend, Questions: turntriage.QuestionsVersion}); err != nil {
		log.Error("turn verdict not saved", "error", err)
	}
	needsUser := v.NeedsUser()
	placed, err := a.placeTurn(sessionID, seq, attention.TurnTriage{Bin: v.Bin, Score: score, Folded: v.Folded(), NeedsUser: &needsUser})
	if err != nil {
		log.Error("turn verdict not applied", "error", err)
	}
	if a.turnJudged != nil && turn.PromptID != "" {
		a.turnJudged(sessionID, turn.PromptID, needsUser)
	}
	if placed && needsUser {
		a.push(sessionID, end, turn, log)
	}
	log.Info("turn triaged", "bin", v.Bin, "score", score, "needs", v.Needs, "needs_user", needsUser, "awaited", v.Awaited, "folded", v.Folded(),
		"card_updated", placed, "model", v.Model, "backend", v.Backend, "duration_ms", time.Since(start).Milliseconds())
	return nil
}

// push shows the turn on the user's phone, unless the agent already reached
// someone about it: with a message, or with a request that is still open. end
// is the event at which the turn ended.
func (a *attentionProducers) push(sessionID string, end int64, turn turntriage.Turn, log *slog.Logger) {
	if a.pushTurn == nil {
		return
	}
	item, ok := a.Get(attention.TurnKind + ":" + sessionID)
	var detail attention.TurnDetails
	_ = json.Unmarshal(item.Details, &detail)
	skip := ""
	switch {
	case !ok || item.ResolvedAt != 0:
		skip = "card closed"
	case detail.Handled.Active() && detail.Handled.CoveredBy != nil && detail.Handled.CoveredBy.SessionID != "":
		skip = "covered by another session's turn"
	case time.Since(time.UnixMilli(item.RaisedAt)) > turnPushWindow:
		skip = "too old"
	case turn.MessagedPerson:
		skip = "agent sent a message"
	case slices.ContainsFunc(a.List("open", 0, nil), func(i attention.Item) bool {
		return i.Kind == "request_attention" && i.Subject == sessionID
	}):
		skip = "open request"
	}
	if skip != "" {
		log.Info("turn not pushed", "reason", skip)
		return
	}
	// A silent turn raises a new card for the same reply.
	if last, ok := a.pushed.Swap(sessionID, end); ok && last == end {
		log.Info("turn not pushed", "reason", "already pushed")
		return
	}
	a.pushTurn(item, turn.FinalReply)
}

// turnAnswered closes a pushed turn's card once the user replied to it from
// their phone.
func (a *attentionProducers) turnAnswered(shown attention.Item) {
	a.userPrompted(shown.Subject)
	var detail attention.TurnDetails
	if json.Unmarshal(shown.Details, &detail) == nil {
		a.readTurn(shown.Subject, detail.Seq)
	}
}

// triageBacklog scores turn-end cards that have no verdict: those raised before
// triage was turned on, and those whose request failed.
type triageBacklog struct {
	*attentionProducers
	readSeq  func(string) int64
	silent   map[turnKey]bool // turns with nothing to judge
	failures map[turnKey]int
}

func newTriageBacklog(a *attentionProducers, readSeq func(string) int64) *triageBacklog {
	return &triageBacklog{attentionProducers: a, readSeq: readSeq, silent: map[turnKey]bool{}, failures: map[turnKey]int{}}
}

func (b *triageBacklog) run(ctx context.Context) {
	tick := time.NewTicker(triageSweepEvery)
	defer tick.Stop()
	for {
		b.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// unscored lists the open cards still waiting for a verdict, newest first.
// Those that failed before come last, so one bad turn can't hold up the rest.
func (b *triageBacklog) unscored() []turnKey {
	items := b.List("open", 0, nil)
	slices.SortStableFunc(items, func(x, y attention.Item) int { return cmp.Compare(y.RaisedAt, x.RaisedAt) })
	var turns []turnKey
	for _, item := range items {
		if key, ok := unscoredTurn(item); ok && !b.silent[key] {
			turns = append(turns, key)
		}
	}
	slices.SortStableFunc(turns, func(x, y turnKey) int { return cmp.Compare(b.failures[x], b.failures[y]) })
	return turns
}

func unscoredTurn(item attention.Item) (turnKey, bool) {
	var detail attention.TurnDetails
	if item.Kind != attention.TurnKind || item.Severity != "success" || item.ResolvedAt != 0 ||
		json.Unmarshal(item.Details, &detail) != nil || detail.Triage != nil {
		return turnKey{}, false
	}
	return turnKey{item.Subject, detail.Seq}, true
}

// sweep scores the backlog one turn at a time. It stops at the first failure,
// since the endpoint is probably down.
func (b *triageBacklog) sweep(ctx context.Context) {
	turns := b.unscored()
	if len(turns) == 0 {
		return
	}
	slog.Info("turn triage backlog started", "cards", len(turns))
	for i, key := range turns {
		if ctx.Err() != nil {
			return
		}
		// The card may have been read, replaced or scored since it was listed.
		item, ok := b.Get(attention.TurnKind + ":" + key.sessionID)
		if current, open := unscoredTurn(item); !ok || !open || current != key {
			continue
		}
		switch err := b.triageTurn(key.sessionID, key.seq, b.readSeq); {
		case err == nil:
			delete(b.failures, key)
		case errors.Is(err, errNoFinalReply):
			b.silent[key] = true
		default:
			b.failures[key]++
			slog.Warn("turn triage backlog paused", "remaining", len(turns)-i, "retry_in", triageSweepEvery, "error", err)
			return
		}
	}
	slog.Info("turn triage backlog finished", "cards", len(turns))
}

// placeTurn updates the card of the turn that ended at seq. It reports false
// when that card is gone: read, dismissed, or replaced by a newer turn.
func (a *attentionProducers) placeTurn(sessionID string, seq int64, triage attention.TurnTriage) (bool, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	item, ok := a.Get(attention.TurnKind + ":" + sessionID)
	if !ok || item.ResolvedAt != 0 {
		return false, nil
	}
	var detail attention.TurnDetails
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
	var detail attention.TurnDetails
	if item.Kind != attention.TurnKind || json.Unmarshal(item.Details, &detail) != nil || detail.Triage == nil {
		return errors.New("this notification has no verdict to correct")
	}
	triage := *detail.Triage
	triage.Corrected = true
	needsUser := false
	switch {
	case bin != "" && rank == "" && turntriage.ValidBin(bin):
		triage.Bin, triage.Folded = bin, false
		needsUser = bin == turntriage.BinBlocked || bin == turntriage.BinNeedsDecision
	case bin == "" && rank == "higher":
		triage.Score, triage.Folded = 1, false
		needsUser = true
	case bin == "" && rank == "lower":
		triage.Score, triage.Folded = 0, true
	default:
		return fmt.Errorf("unknown correction: bin %q, rank %q", bin, rank)
	}
	triage.NeedsUser = &needsUser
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
	id := attention.TurnKind + ":" + sessionID
	if item, ok := a.Get(id); ok && item.ResolvedAt == 0 && item.HiddenUntil != 0 {
		a.resolve(id, "answered")
	}
}

// updateCard carries out a rail card's menu command. act runs a card's own
// notification action.
func (a *attentionProducers) updateCard(ctx context.Context, u wsserver.AttentionUpdate, act func(ctx context.Context, id, action string) (string, error)) error {
	if u.Action == "open" {
		return a.OpenScriptNotification(u.ID, u.Version)
	}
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
		// The reminder must come back to the rail, not to the Handled list.
		if attention.IsHandled(item) {
			if err := a.unhandle(item.ID); err != nil {
				return err
			}
		}
		return a.Hide(item.ID, u.Until)
	case "unhandle":
		return a.unhandle(item.ID)
	case "dismiss":
		if item.Kind == attention.TurnKind || item.Kind == telegram.StrangerKind || item.Kind == attention.ScriptNotificationKind {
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
