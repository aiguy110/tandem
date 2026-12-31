package daemon

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/turnread"
	"github.com/aiguy110/tandem/internal/turntriage"
)

// markHandled puts the mark on the card of one turn, named by its prompt. The
// result says why when there is no card to mark: that is normal, since the user
// or a newer turn can get there first, and must not make a script retry.
func (a *attentionProducers) markHandled(sessionID, promptID string, mark attention.TurnHandled, readSeq func(string) int64) (attention.HandleResult, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	no := func(why string) (attention.HandleResult, error) { return attention.HandleResult{Why: why}, nil }
	item, ok := a.Get(attention.TurnKind + ":" + sessionID)
	if !ok || item.ResolvedAt != 0 {
		return no("the turn has no open card: the user read or dismissed it, or it raised none")
	}
	var detail attention.TurnDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		return attention.HandleResult{}, err
	}
	match, err := a.cardShowsPrompt(item, detail.Seq, promptID, readSeq)
	if err != nil {
		return attention.HandleResult{}, err
	}
	switch {
	case !match:
		return no("the session's card is for another turn")
	case item.HiddenUntil != 0:
		return no("the user set a reminder for this turn")
	case detail.Handled != nil && !detail.Handled.Active():
		return no("the user undid an earlier mark on this turn")
	}
	detail.Handled = &mark
	if item.Details, err = json.Marshal(detail); err != nil {
		return attention.HandleResult{}, err
	}
	return attention.HandleResult{Handled: true}, a.Raise(item)
}

// cardShowsPrompt reports whether the card raised at seq stands for the turn
// that promptID started: the one that ended there or, when that one said
// nothing, the unread reply before it.
func (a *attentionProducers) cardShowsPrompt(item attention.Item, seq int64, promptID string, readSeq func(string) int64) (bool, error) {
	ended, err := turntriage.EndedPrompt(a.db, item.Subject, seq)
	if err != nil || ended == promptID {
		return err == nil, err
	}
	if item.Severity != "success" { // the card reports the failure itself
		return false, nil
	}
	turn, _, err := a.unreadTurn(item.Subject, seq, readSeq)
	return err == nil && turn.PromptID == promptID, err
}

// carried returns the details a silent turn takes over from the open card it
// replaces, since that card still stands for the same reply: its handled mark
// and the request that covers it. The caller holds turnMu.
func (a *attentionProducers) carried(sessionID string, seq int64, severity string) (kept attention.TurnDetails) {
	item, ok := a.Get(attention.TurnKind + ":" + sessionID)
	var detail attention.TurnDetails
	if !ok || item.ResolvedAt != 0 || severity != "success" ||
		json.Unmarshal(item.Details, &detail) != nil || (detail.Handled == nil && detail.CoveredByRequest == "") {
		return kept
	}
	turn, err := turntriage.ReadTurn(a.db, sessionID, seq)
	if err != nil {
		slog.Error("turn card marks dropped: turn unreadable", "session_id", sessionID, "seq", seq, "error", err)
		return kept
	}
	// Without a previous end, a user's message started the turn.
	if turn.FinalReply != "" || turn.PreviousEnd == 0 {
		return kept
	}
	slog.Info("turn card marks kept across a silent turn", "session_id", sessionID, "seq", seq,
		"handled", detail.Handled.Active(), "covered_by", detail.CoveredByRequest)
	return attention.TurnDetails{Handled: detail.Handled, CoveredByRequest: detail.CoveredByRequest}
}

// unhandle puts a handled card back in the rail.
func (a *attentionProducers) unhandle(id string) error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	item, ok := a.Get(id)
	var detail attention.TurnDetails
	if !ok || item.ResolvedAt != 0 || item.Kind != attention.TurnKind ||
		json.Unmarshal(item.Details, &detail) != nil || !detail.Handled.Active() {
		return errors.New("this turn is not marked handled")
	}
	detail.Handled.UndoneAt = time.Now().UnixMilli()
	var err error
	if item.Details, err = json.Marshal(detail); err != nil {
		return err
	}
	slog.Info("handled mark undone", "session_id", item.Subject, "seq", detail.Seq, "by_kind", detail.Handled.By.Kind, "by", detail.Handled.By.ID)
	return a.Raise(item)
}

// turnHandler serves turn_mark_handled.
type turnHandler struct {
	*attentionProducers
	token   string
	readSeq func(string) int64
	// caller names the running script or paddler behind an ID, and reports
	// false for anyone else. The user's approval of a script's tool is
	// checked where the script calls it.
	caller      func(id string) (attention.HandledBy, bool)
	paddlerName func(slug string) string
	hosts       hostClient
}

func (h turnHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	var req attention.HandleRequest
	fail := func(status int, message string) {
		slog.Warn("handled mark refused", "caller", req.CallerID, "session_id", req.SessionID, "prompt_id", req.PromptID, "status", status, "error", message)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid request body")
		return
	}
	by, ok := h.caller(req.CallerID)
	if !ok {
		fail(http.StatusForbidden, "only a running automation script or a paddler can mark turns handled")
		return
	}
	var err error
	if req.Host, err = h.hosts.resolve(req.Host); err == nil && req.CoveredBy != nil {
		req.CoveredBy.Name = ""
		req.CoveredBy.Host, err = h.hosts.resolve(req.CoveredBy.Host)
	}
	if err == nil {
		err = req.Validate()
	}
	if err == nil && req.CoveredBy != nil {
		err = h.resolveCover(r.Context(), req)
	}
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	mark := attention.TurnHandled{By: by, Reason: req.Reason, CoveredBy: req.CoveredBy, At: time.Now().UnixMilli()}
	var result attention.HandleResult
	if req.Host == "" {
		result, err = h.markHandled(req.SessionID, req.PromptID, mark, h.readSeq)
	} else {
		remote := attention.RemoteHandleRequest{HandleRequest: req, By: by}
		remote.CallerID, remote.Host = "", ""
		if remote.CoveredBy != nil && remote.CoveredBy.Host == "" {
			cover := *remote.CoveredBy
			cover.Host = h.hosts.SelfID()
			remote.CoveredBy = &cover
		}
		err = h.hosts.request(r.Context(), req.Host, hostMarkTurn, remote, &result)
	}
	if err != nil {
		status := http.StatusInternalServerError
		if req.Host != "" {
			status = http.StatusBadGateway
		}
		fail(status, err.Error())
		return
	}
	logMark(req, mark, result)
	_ = json.NewEncoder(w).Encode(result)
}

func logMark(req attention.HandleRequest, mark attention.TurnHandled, result attention.HandleResult) {
	var cover attention.CoveredBy
	if mark.CoveredBy != nil {
		cover = *mark.CoveredBy
	}
	slog.Info("turn mark requested", "host", req.Host, "session_id", req.SessionID, "prompt_id", req.PromptID, "handled", result.Handled, "why", result.Why,
		"by_host", mark.By.Host, "by_kind", mark.By.Kind, "by", mark.By.ID, "caller", req.CallerID,
		"cover_host", cover.Host, "cover_dashboard", cover.Dashboard, "cover_session", cover.SessionID)
}

// resolveCover checks that what covers the turn exists, and names it. Hosts
// in req are resolved. The turn's own host checks what it has itself.
func (h turnHandler) resolveCover(ctx context.Context, req attention.HandleRequest) error {
	c := req.CoveredBy
	switch {
	case c.Host == "":
		return h.nameCover(c)
	case c.Host == req.Host:
		return nil
	case c.Dashboard != "":
		return errors.New("a covering dashboard must be on this host or on the turn's")
	}
	noTools := 0
	var turn turnread.Turn
	if err := h.hosts.request(ctx, c.Host, hostReadTurn, turnread.Request{SessionID: c.SessionID, PromptID: c.PromptID, ToolChars: &noTools}, &turn); err != nil {
		return fmt.Errorf("covering turn: %w", err)
	}
	c.Name = boundName(cmp.Or(turn.SessionName, c.SessionID))
	return nil
}

// nameCover checks that what covers a turn exists, and names it.
func (h turnHandler) nameCover(c *attention.CoveredBy) error {
	if c.Dashboard != "" {
		row, err := h.db.Paddler(c.Dashboard)
		if err != nil {
			return err
		}
		if row == nil || row.Status == "archived" || row.DashboardArtifactID == "" {
			return fmt.Errorf("paddler %q has no dashboard on this host", c.Dashboard)
		}
		c.Name = h.paddlerName(c.Dashboard)
		return nil
	}
	rec, err := h.db.Session(c.SessionID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("covering session %q does not exist on this host", c.SessionID)
	}
	c.Name = h.proposerName(c.SessionID)
	return nil
}
