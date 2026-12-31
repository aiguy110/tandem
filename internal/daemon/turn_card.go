package daemon

import (
	"cmp"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/turntriage"
)

// openTurn is an open card of a finished turn. A session's latest one has the
// ID turnCardID; those kept past newer turns have the turn's seq added to it.
type openTurn struct {
	attention.Item
	detail attention.TurnDetails
}

func turnCardID(sessionID string) string { return attention.TurnKind + ":" + sessionID }

// openTurns lists a session's open turn cards, latest turn first.
func (a *attentionProducers) openTurns(sessionID string) []openTurn {
	items := a.Open(attention.TurnKind, sessionID)
	turns := make([]openTurn, 0, len(items))
	for _, item := range items {
		turn := openTurn{Item: item}
		if err := json.Unmarshal(item.Details, &turn.detail); err != nil {
			slog.Error("turn card unreadable", "id", item.ID, "error", err)
			continue
		}
		turns = append(turns, turn)
	}
	slices.SortFunc(turns, func(x, y openTurn) int { return cmp.Compare(y.detail.Seq, x.detail.Seq) })
	return turns
}

// openTurnAt returns the open card raised at seq.
func (a *attentionProducers) openTurnAt(sessionID string, seq int64) (openTurn, bool) {
	turns := a.openTurns(sessionID)
	i := slices.IndexFunc(turns, func(t openTurn) bool { return t.detail.Seq == seq })
	if i < 0 {
		return openTurn{}, false
	}
	return turns[i], true
}

// openTurnOf returns the open card that stands for the turn promptID started.
// Without one, why says so.
func (a *attentionProducers) openTurnOf(sessionID, promptID string, readSeq func(string) int64) (turn openTurn, why string, err error) {
	turns := a.openTurns(sessionID)
	if len(turns) == 0 {
		return turn, "the turn has no open card: the user read or dismissed it, or it raised none", nil
	}
	for _, turn := range turns {
		match, err := a.cardShowsPrompt(turn.Item, turn.detail.Seq, promptID, readSeq)
		if err != nil || match {
			return turn, "", err
		}
	}
	return turn, "the session's card is for another turn", nil
}

// saveTurn stores a card's changed details.
func (a *attentionProducers) saveTurn(turn openTurn) (err error) {
	if turn.Details, err = json.Marshal(turn.detail); err != nil {
		return err
	}
	return a.Raise(turn.Item)
}

// turnResolutions is how the feed records a change that clears a turn's card.
var turnResolutions = map[string]string{
	attention.TurnRead:      "answered",
	attention.TurnReplied:   "answered",
	attention.TurnDismissed: "dismissed",
	attention.TurnReplaced:  "superseded",
}

// changeTurn records and publishes what happened to an open card, and clears
// it if clears is set. A card that stays is only once read or replied to. The
// caller holds turnMu.
func (a *attentionProducers) changeTurn(turn *openTurn, change string, clears bool, chain []string) {
	log := slog.With("id", turn.ID, "session_id", turn.Subject, "seq", turn.detail.Seq, "change", change, "cleared", clears)
	var err error
	if clears {
		err = a.Resolve(turn.ID, turnResolutions[change])
	} else {
		at := &turn.detail.ReadAt
		if change == attention.TurnReplied {
			at = &turn.detail.RepliedAt
		}
		if *at != 0 {
			return
		}
		*at = time.Now().UnixMilli()
		err = a.saveTurn(*turn)
	}
	if err != nil {
		log.Error("turn card change not saved", "error", err)
		return
	}
	promptID := turn.detail.PromptID
	if promptID == "" {
		if promptID, err = turntriage.EndedPrompt(a.db, turn.Subject, turn.detail.Seq); err != nil {
			log.Error("turn card's prompt unreadable", "error", err)
		}
	}
	log.Info("turn card changed", "prompt_id", promptID)
	if a.turnChanged != nil {
		a.turnChanged(attention.TurnChange{SessionID: turn.Subject, PromptID: promptID, Change: change, Cleared: clears, Chain: chain})
	}
}

// replaceTurn clears a card to make way for one that shows the turn that ended
// at shown. When that is the turn the old card showed, nothing happened to it.
func (a *attentionProducers) replaceTurn(turn openTurn, shown int64) {
	if turn.detail.Seq < shown {
		a.changeTurn(&turn, attention.TurnReplaced, true, nil)
	} else {
		a.resolve(turn.ID, "superseded")
	}
}

// dismissTurn clears a card the user dismissed.
func (a *attentionProducers) dismissTurn(item attention.Item) error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	for _, turn := range a.openTurns(item.Subject) {
		// A newer turn's card may have taken the ID since the user clicked.
		if turn.ID == item.ID && turn.RaisedAt == item.RaisedAt {
			a.changeTurn(&turn, attention.TurnDismissed, true, nil)
			return nil
		}
	}
	return errors.New("this notification is no longer open")
}

// shownTurn returns the prompt and end of the turn whose reply the card for
// the turn that ended at seq shows: an earlier unread one if that said nothing.
func (a *attentionProducers) shownTurn(sessionID string, seq int64, severity string, readSeq func(string) int64) (promptID string, end int64) {
	if severity == "success" {
		turn, end, err := a.unreadTurn(sessionID, seq, readSeq)
		if err != nil {
			slog.Error("finished turn unreadable", "session_id", sessionID, "seq", seq, "error", err)
		} else if turn.FinalReply != "" {
			return turn.PromptID, end
		}
	}
	promptID, err := turntriage.EndedPrompt(a.db, sessionID, seq)
	if err != nil {
		slog.Error("finished turn's prompt unreadable", "session_id", sessionID, "seq", seq, "error", err)
	}
	return promptID, seq
}

// makeWay settles a session's open cards before the turn that ended at seq
// raises its own, which shows the turn that ended at shown. Cards that wait
// for the user's reply or dismissal are kept unless the user started the turn.
// It returns false when the turn said nothing and the latest card is kept, so
// that no new card is needed. The caller holds turnMu.
func (a *attentionProducers) makeWay(sessionID string, seq, shown int64, severity string) bool {
	turns := a.openTurns(sessionID)
	if !slices.ContainsFunc(turns, func(t openTurn) bool { return t.detail.Held() }) {
		return true
	}
	log := slog.With("session_id", sessionID, "seq", seq)
	byUser, err := turntriage.UserStarted(a.db, sessionID, seq)
	if err != nil {
		log.Error("turn start unreadable; keeping the cards that wait for the user", "error", err)
	}
	if byUser {
		for _, turn := range turns {
			a.replaceTurn(turn, shown)
		}
		return true
	}
	id := turnCardID(sessionID)
	for _, turn := range turns {
		if turn.ID != id || !turn.detail.Held() {
			continue
		}
		if severity == "success" {
			ended, err := turntriage.ReadTurn(a.db, sessionID, seq)
			if err != nil {
				log.Error("finished turn unreadable; raising its card", "error", err)
			} else if ended.FinalReply == "" {
				log.Info("turn card kept over a silent turn", "kept_seq", turn.detail.Seq, "clear_on", turn.detail.ClearsOn())
				return false
			}
		}
		kept := fmt.Sprintf("%s:%d", id, turn.detail.Seq)
		if err := a.Rename(id, kept); err != nil {
			log.Error("turn card not kept", "kept_seq", turn.detail.Seq, "error", err)
			continue
		}
		log.Info("turn card kept past a newer turn", "id", kept, "kept_seq", turn.detail.Seq, "clear_on", turn.detail.ClearsOn())
	}
	return true
}

// setTurnCard applies a script's wishes to the card of one turn. As with
// markHandled, a missing card is not an error.
func (a *attentionProducers) setTurnCard(req attention.TurnCardRequest, readSeq func(string) int64) (attention.TurnCardResult, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	turn, why, err := a.openTurnOf(req.SessionID, req.PromptID, readSeq)
	if err != nil || why != "" {
		return attention.TurnCardResult{Why: why}, err
	}
	turn.detail.Policy = req.Apply(turn.detail.Policy)
	switch req.ClearOn {
	case attention.ClearOnReply, attention.ClearOnDismiss:
		// The card has to wait in the rail, not in the Handled list.
		if turn.detail.Handled.Active() {
			turn.detail.Handled = nil
		}
	case attention.ClearOnRead:
		if turn.HiddenUntil == 0 && turn.detail.Seq <= readSeq(req.SessionID) {
			a.changeTurn(&turn, attention.TurnRead, true, req.Chain)
			return attention.TurnCardResult{Updated: true}, nil
		}
	}
	return attention.TurnCardResult{Updated: true}, a.saveTurn(turn)
}

// turnCardHandler serves turn_card_set.
type turnCardHandler struct {
	*attentionProducers
	token   string
	readSeq func(string) int64
	// runName names a running script, or returns "". The user's approval of
	// its tool is checked where the script calls it.
	runName func(id string) string
	// runChain returns what led to a run, for the events its change publishes.
	runChain func(id string) []string
}

func (h turnCardHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	var req attention.TurnCardRequest
	fail := func(status int, message string) {
		slog.Warn("turn card change refused", "run_id", req.RunID, "session_id", req.SessionID, "prompt_id", req.PromptID, "status", status, "error", message)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid turn card request: "+err.Error())
		return
	}
	name := h.runName(req.RunID)
	if name == "" {
		fail(http.StatusForbidden, "only a running automation script can set turn cards")
		return
	}
	if err := req.Validate(); err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	if req.Bin != "" && !turntriage.ValidBin(req.Bin) {
		fail(http.StatusBadRequest, fmt.Sprintf("unknown bin %q", req.Bin))
		return
	}
	req.Chain = h.runChain(req.RunID)
	result, err := h.setTurnCard(req, h.readSeq)
	if err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	slog.Info("turn card change requested", "script", name, "run_id", req.RunID, "session_id", req.SessionID, "prompt_id", req.PromptID,
		"bin", req.Bin, "clear_on", req.ClearOn, "has_score", req.Score != nil, "has_folded", req.Folded != nil, "has_summary", req.Summary != nil, "has_detail", req.Detail != nil,
		"updated", result.Updated, "why", result.Why)
	_ = json.NewEncoder(w).Encode(result)
}
