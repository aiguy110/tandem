package daemon

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	attentionPermission  = "permission"
	attentionElicitation = "elicitation"
	attentionTakeover    = "browser_takeover"
	attentionWait        = "browser_blocked"
	attentionSecret      = "secret_request"
	attentionInstance    = "browser_instance_request"
)

// codexAttentionWait stays under Codex's default 60s MCP tool timeout
// (tool_timeout_sec), past which Codex abandons the call itself.
const codexAttentionWait = 50 * time.Second

// attentionAnswerWait picks how long a request_attention call with questions
// blocks: below the harness's own MCP tool-call timeout, so the agent gets
// attention.UnansweredText rather than a timeout error. omp allows 10 minutes;
// other harnesses get attention.DefaultAnswerWait.
func attentionAnswerWait(get func(string) *session.Session) func(string) time.Duration {
	return func(sessionID string) time.Duration {
		if s := get(sessionID); s != nil && strings.EqualFold(strings.TrimSpace(s.Spec.Agent), "codex") {
			return codexAttentionWait
		}
		return attention.DefaultAnswerWait
	}
}

type attentionProducers struct {
	*attention.Feed
	db *store.Store
	// requests holds the sessions' own requests. Its lock may be taken while
	// holding turnMu, never the other way round.
	requests *attention.Service
	judge    turnJudge // nil when turn triage is off
	// turnJudged publishes the verdict on a finished turn; nil in tests.
	turnJudged func(sessionID, promptID string, needsUser bool)
	// pushTurn shows a turn that needs the user on their phone; nil in tests.
	pushTurn func(item attention.Item, reply string)
	pushed   sync.Map   // session ID to the end of the last turn pushed
	judging  sync.Map   // turnKeys being judged now
	turnMu   sync.Mutex // a read must not resolve a newer turn that replaced its card
}

func (a *attentionProducers) raise(item attention.Item) {
	if err := a.Raise(item); err != nil {
		slog.Error("attention raise failed", "id", item.ID, "kind", item.Kind, "subject", item.Subject, "error", err)
	}
}

func (a *attentionProducers) resolve(id, outcome string) {
	if err := a.Resolve(id, outcome); err != nil {
		slog.Error("attention resolution failed", "id", id, "resolution", outcome, "error", err)
	}
}

// strangerAction handles a button on the card about an unlinked Telegram
// sender. Dismissing an already cleared card is not an error.
func (a *attentionProducers) strangerAction(id, action string) error {
	if action != "dismiss" {
		return fmt.Errorf("unknown Telegram notice action %q", action)
	}
	return a.Resolve(id, "dismissed")
}

func attentionDecision(approved bool) string {
	if approved {
		return "approved"
	}
	return "denied"
}

func sessionAttentionID(kind, sessionID, source string) string {
	return kind + ":" + sessionID + ":" + source
}

func (a *attentionProducers) request(kind, sessionID, source, title, message string, detail any) {
	var details json.RawMessage
	if detail != nil {
		var err error
		details, err = json.Marshal(detail)
		if err != nil {
			slog.Error("attention request details cannot be encoded", "kind", kind, "subject", sessionID, "source_ref", source, "error", err)
			return
		}
	}
	a.raise(attention.Item{ID: sessionAttentionID(kind, sessionID, source), Kind: kind, Subject: sessionID,
		SourceRef: source, Title: title, Message: message, Severity: "attention", Blocking: true, Transient: true, Details: details})
}

func (a *attentionProducers) centerChanged(n notifications.Notification, outcome string) {
	if attention.IsNotification(n.ID) { // request_attention writes the feed itself
		return
	}
	if outcome == "" {
		item := attention.FromNotification(n)
		if item.Kind == "mcp_sign_in" && item.Severity == "success" {
			if old, ok := a.Get(item.ID); ok && old.ResolvedAt == 0 && old.Blocking {
				a.resolve(item.ID, "answered")
			}
		}
		a.raise(item)
	} else {
		a.resolve("system:"+n.ID, outcome)
	}
}

type attentionTakeoverDetails struct {
	ReqID     string `json:"reqId"`
	BrowserID string `json:"browserId"`
	Reason    string `json:"reason"`
}

func (a *attentionProducers) browserGrabbed(key string) {
	sessionID, browserID := browser.SplitInstanceKey(key)
	blocking := true
	for _, item := range a.List("open", 0, &blocking) {
		if item.Kind != attentionTakeover || item.Subject != sessionID {
			continue
		}
		var req attentionTakeoverDetails
		if json.Unmarshal(item.Details, &req) == nil && req.BrowserID == browserID {
			a.resolve(item.ID, "answered")
		}
	}
}

func (a *attentionProducers) browserState(key string, state browser.BrowserState) {
	sessionID, browserID := browser.SplitInstanceKey(key)
	if state.AgentWaiting {
		a.request(attentionWait, sessionID, browserID, "Agent waiting for browser control", "Release the browser to let the agent continue.", nil)
		return
	}
	id := sessionAttentionID(attentionWait, sessionID, browserID)
	switch {
	case state.WaitDismissed:
		a.resolve(id, "dismissed")
	case state.ControlOwner == browser.ControlAgent:
		a.resolve(id, "answered")
	default:
		a.resolve(id, "expired")
	}
}

func (a *attentionProducers) watchSession(s *session.Session, readSeq func(string) int64) {
	var mu sync.Mutex
	mu.Lock()
	last := s.Status()
	permission := func(p agentadapter.Approval) {
		if p.Elicitation != nil {
			a.request(attentionElicitation, s.ID, p.ReqID, p.Title, "", p)
			return
		}
		a.request(attentionPermission, s.ID, p.ReqID, "Permission requested", "", p)
	}
	unsub := s.OnEvent(func(le eventlog.LoggedEvent) {
		switch le.Event.Kind {
		case "permission_request", "permission_resolved", "elicitation_request", "elicitation_resolved", "status", "error":
		default:
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch le.Event.Kind {
		case "permission_request", "elicitation_request":
			var p agentadapter.Approval
			if json.Unmarshal(le.Event.Payload, &p) == nil && p.ReqID != "" {
				permission(p)
				last = session.Blocked
			}
		case "permission_resolved", "elicitation_resolved":
			var p struct{ ReqID, Resolution string }
			if json.Unmarshal(le.Event.Payload, &p) == nil && p.ReqID != "" {
				kind := attentionPermission
				if le.Event.Kind == "elicitation_resolved" {
					kind = attentionElicitation
				}
				a.resolve(sessionAttentionID(kind, s.ID, p.ReqID), p.Resolution)
			}
		case "status", "error":
			var p struct {
				Status session.Status
				Quiet  bool
			}
			if le.Event.Kind == "error" {
				p.Status = session.Error
			} else if json.Unmarshal(le.Event.Payload, &p) != nil {
				return
			}
			prev := last
			last = p.Status
			if (last == session.Idle || last == session.Error) && (prev == session.Working || prev == session.Blocked) {
				a.requests.TurnEnded(s.ID, le.Seq)
			}
			if p.Quiet || s.Spec.Subagent != nil || le.Seq <= readSeq(s.ID) {
				return
			}
			switch {
			case last == session.Error && prev != session.Error:
				a.completeTurn(s.ID, le.Seq, "Turn failed", "failure", readSeq)
			case last == session.Idle && prev == session.Working:
				a.completeTurn(s.ID, le.Seq, "Turn complete", "success", readSeq)
			}
		}
	})
	for _, p := range s.PendingApprovals() {
		permission(p)
	}
	mu.Unlock()
	go func() {
		<-s.Done()
		unsub()
	}()
}

func (a *attentionProducers) completeTurn(sessionID string, seq int64, title, severity string, readSeq func(string) int64) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	if seq <= readSeq(sessionID) {
		return
	}
	id := attention.TurnKind + ":" + sessionID
	detail := a.carried(sessionID, seq, severity)
	detail.Seq = seq
	// A failure is always shown: the request does not tell the user about it.
	if severity == "success" {
		if raised := a.requests.RaisedIn(sessionID, seq); len(raised) > 0 {
			detail.CoveredByRequest = raised[0].ID
			slog.Info("finished turn covered by request", "session_id", sessionID, "seq", seq, "request", raised[0].ID, "requests", len(raised))
		}
	}
	a.resolve(id, "superseded")
	details, _ := json.Marshal(detail)
	a.raise(attention.Item{ID: id, Kind: attention.TurnKind, Subject: sessionID, SourceRef: sessionID, Title: title, Severity: severity, Details: details})
	if a.judge != nil && severity == "success" {
		go a.triageTurn(sessionID, seq, readSeq)
	}
}

// requestCleared shows the card of the turn that a request covered, unless
// another request from the same turn still covers it. A request the user
// answered takes the turn's card with it.
func (a *attentionProducers) requestCleared(request attention.Item) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	item, ok := a.Get(attention.TurnKind + ":" + request.Subject)
	var detail attention.TurnDetails
	if !ok || item.ResolvedAt != 0 || json.Unmarshal(item.Details, &detail) != nil || detail.CoveredByRequest != request.ID {
		return
	}
	if request.Resolution == "answered" {
		a.resolve(item.ID, "answered")
		return
	}
	detail.CoveredByRequest = ""
	var raised attention.RequestDetails
	if json.Unmarshal(request.Details, &raised) == nil && raised.TurnSeq != 0 {
		if others := a.requests.RaisedIn(request.Subject, raised.TurnSeq); len(others) > 0 {
			detail.CoveredByRequest = others[0].ID
		}
	}
	item.Details, _ = json.Marshal(detail)
	a.raise(item)
	slog.Info("covered turn updated", "session_id", request.Subject, "seq", detail.Seq, "cleared", request.ID,
		"resolution", request.Resolution, "covered_by", detail.CoveredByRequest)
}

func (a *attentionProducers) readTurn(sessionID string, seq int64) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	id := attention.TurnKind + ":" + sessionID
	item, ok := a.Get(id)
	// A card set to remind the user again comes back even if they read the turn.
	if !ok || item.ResolvedAt != 0 || item.HiddenUntil != 0 {
		return
	}
	var detail attention.TurnDetails
	if json.Unmarshal(item.Details, &detail) == nil && detail.Seq <= seq {
		a.resolve(id, "answered")
	}
}

func (a *attentionProducers) sessionClosed(sessionID string) {
	for _, item := range a.List("open", 0, nil) {
		if item.Kind != "request_attention" && attention.SessionKind(item.Kind) && item.Subject == sessionID {
			a.resolve(item.ID, "expired")
		}
	}
}

func (a *attentionProducers) proposerName(id string) string {
	if rec, err := a.db.Session(id); err == nil && rec != nil && rec.Name != "" {
		return rec.Name
	}
	return id
}

func (a *attentionProducers) paddlerProposal(p store.PaddlerProposal) {
	name := p.Slug
	if m, err := paddler.Parse(p.Slug, p.PaddlerMd); err == nil && m.Name != "" {
		name = m.Name
	}
	kind := "Paddler proposal"
	message := "New standing paddler"
	if p.BasePaddlerMd != nil {
		kind = "Paddler self-revision"
		message = "Review proposed changes to paddler.md"
	} else if p.Promote {
		message = "Promote this session to a standing paddler"
	}
	a.raise(attention.Item{ID: "paddler_proposal:" + p.ID, Kind: "paddler_proposal", Subject: "paddler:" + p.Slug,
		SourceRef: p.ID, RaisedAt: p.CreatedAt, Title: kind + ": " + name + " from " + a.proposerName(p.ProposerSession),
		Message: message, Severity: "attention", Blocking: true})
}

func (a *attentionProducers) triggerProposal(p store.OrchTrigger) {
	subject := "host:local"
	if p.Owner != orchestration.OwnerUser {
		subject = "paddler:" + p.Owner
	}
	name := a.proposerName(p.ProposerSession)
	if name == "" {
		name = p.Owner
	}
	kind := "Trigger proposal"
	if p.Replaces != "" {
		kind = "Trigger change"
	}
	a.raise(attention.Item{ID: "trigger_proposal:" + p.ID, Kind: "trigger_proposal", Subject: subject,
		SourceRef: p.ID, RaisedAt: p.CreatedAt, Title: kind + ": " + p.Name + " from " + name,
		Message: p.Reason, Severity: "attention", Blocking: true})
}

// automationAttentionID is one scheduled-script job's attention item for one
// alert kind.
func automationAttentionID(kind, jobID string) string {
	return "automation_job:" + kind + ":" + jobID
}

var automationAlertTitles = map[string]string{
	automation.JobAlertBroken:       "Scheduled script paused",
	automation.JobAlertDrifted:      "Scheduled script out of date",
	automation.JobAlertSuppressed:   "Scheduled script held by its wake session",
	automation.JobAlertWakeFailed:   "Scheduled script could not wake its agent",
	automation.JobAlertEventsFailed: "Script keeps failing on its events",
}

func (a *attentionProducers) automationAlert(alert automation.JobAlert, repo string) {
	name := alert.Job.Name
	if name == "" {
		name = filepath.Base(alert.Job.ScriptPath)
	}
	details, _ := json.Marshal(map[string]string{"alert": alert.Kind, "jobId": alert.Job.ID, "repositoryId": alert.Job.RepositoryID})
	a.raise(attention.Item{ID: automationAttentionID(alert.Kind, alert.Job.ID), Kind: "automation_job", Subject: "host:local",
		SourceRef: alert.Job.ID, Title: automationAlertTitles[alert.Kind] + ": " + name + " (" + filepath.Base(repo) + ")",
		Message: alert.Detail, Severity: "attention", Details: details})
}

func (a *attentionProducers) automationAlertsCleared(jobID string, kinds []string) {
	for _, kind := range kinds {
		id := automationAttentionID(kind, jobID)
		if item, ok := a.Get(id); ok && item.ResolvedAt == 0 {
			a.resolve(id, "resolved")
		}
	}
}

func (a *attentionProducers) proposalDecided(p orchestration.ProposalDecision) {
	a.resolve(p.Proposal+"_proposal:"+p.ID, attentionDecision(p.Approved))
}

// Reconcile proposal rows created before this feature or committed immediately
// before an unclean shutdown. Restore actionable Center cards from the feed.
func (a *attentionProducers) restore(center *notifications.Center) error {
	ps, err := a.db.PendingPaddlerProposals()
	if err != nil {
		return err
	}
	ts, err := a.db.OrchestrationTriggers(orchestration.TriggerProposed)
	if err != nil {
		return err
	}
	pending := make(map[string]bool, len(ps)+len(ts))
	for _, p := range ps {
		pending["paddler_proposal:"+p.ID] = true
		a.paddlerProposal(p)
	}
	for _, p := range ts {
		pending["trigger_proposal:"+p.ID] = true
		a.triggerProposal(p)
	}
	for _, item := range a.List("open", 0, nil) {
		switch item.Kind {
		case "paddler_proposal", "trigger_proposal":
			if !pending[item.ID] {
				a.resolve(item.ID, "superseded")
			}
		case attention.TurnKind:
			rec, err := a.db.Session(item.Subject)
			if err != nil {
				return err
			}
			if rec == nil || rec.ClosedAt != nil {
				a.resolve(item.ID, "expired")
				continue
			}
			// The daemon may have stopped between clearing the request and
			// updating the turn it covered.
			var detail attention.TurnDetails
			if json.Unmarshal(item.Details, &detail) != nil || detail.CoveredByRequest == "" {
				continue
			}
			if request, ok := a.Get(detail.CoveredByRequest); !ok || request.ResolvedAt != 0 {
				slog.Info("covered turn updated", "session_id", item.Subject, "seq", detail.Seq, "cleared", detail.CoveredByRequest)
				detail.CoveredByRequest = ""
				item.Details, _ = json.Marshal(detail)
				a.raise(item)
			}
		case "orchestration":
			var detail struct{ Actions []notifications.Action }
			if len(item.Details) != 0 {
				_ = json.Unmarshal(item.Details, &detail)
			}
			center.Upsert(notifications.Notification{ID: strings.TrimPrefix(item.ID, "system:"), Title: item.Title,
				Message: item.Message, Severity: item.Severity, Actions: detail.Actions})
		}
	}
	return nil
}
