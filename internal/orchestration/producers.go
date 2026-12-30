package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
)

// Watch observes a session's status, approvals and turn ends, and installs
// the injected-note source for its prompts. Call it for every session as it
// starts (registry.OnSessionStarted). Subagent sessions are not observed:
// their parent's events stand for them.
func (s *Service) Watch(sess *session.Session) {
	if sess.Spec.Subagent != nil {
		return
	}
	sess.SetPromptNoteSource(s.promptNotes)
	var mu sync.Mutex
	last := sess.Status()
	// limitID is the rate-limit incident already seen. Seeding it with the
	// incident the session restored keeps later transitions of an incident
	// detected before a restart from publishing again.
	limitID := latestRateLimitID(sess)
	unsubEvent := sess.OnEvent(func(le eventlog.LoggedEvent) {
		switch le.Event.Kind {
		case "status":
			var payload struct{ Status string }
			if json.Unmarshal(le.Event.Payload, &payload) != nil {
				return
			}
			mu.Lock()
			prev := session.Status(last)
			last = session.Status(payload.Status)
			mu.Unlock()
			if last == session.Idle && (prev == session.Working || prev == session.Blocked) {
				seq := le.Seq
				s.enqueue(publication{build: func() (Event, bool) {
					return s.sessionEvent(sess, KindSessionIdle, sess.ID+":"+strconv.FormatInt(seq, 10), nil, s.currentChain(sess.ID)), true
				}})
			}
		case "permission_request", "elicitation_request":
			var payload struct{ ReqID, Title string }
			if json.Unmarshal(le.Event.Payload, &payload) != nil || payload.ReqID == "" {
				return
			}
			mu.Lock()
			last = session.Blocked
			mu.Unlock()
			s.enqueue(publication{build: func() (Event, bool) {
				ev := s.sessionEvent(sess, KindSessionRequiresAction, sess.ID+":"+payload.ReqID, map[string]string{"title": payload.Title}, s.currentChain(sess.ID))
				ev.Text += " " + payload.Title
				return ev, true
			}})
		case "rate_limit":
			var payload struct {
				ID, Harness, State string
				ResetAt            int64
				Enabled            bool
			}
			// Detection logs a pending state with a new incident ID; toggling
			// auto-continue, the reset firing and a manual prompt log later
			// states of the same incident.
			if json.Unmarshal(le.Event.Payload, &payload) != nil || payload.ID == "" || payload.State != "pending" {
				return
			}
			mu.Lock()
			seen := payload.ID == limitID
			limitID = payload.ID
			mu.Unlock()
			if seen {
				return
			}
			resetAt := ""
			if payload.ResetAt > 0 {
				resetAt = time.UnixMilli(payload.ResetAt).UTC().Format(time.RFC3339)
			}
			extra := map[string]string{"harness": payload.Harness, "resetAt": resetAt, "autoContinue": strconv.FormatBool(payload.Enabled)}
			s.enqueue(publication{build: func() (Event, bool) {
				ev := s.sessionEvent(sess, KindRateLimited, sess.ID+":ratelimit:"+payload.ID, extra, s.currentChain(sess.ID))
				ev.Text += " " + payload.Harness
				return ev, true
			}})
		}
	})
	// Turn-end callbacks run on the prompt-queue goroutine: only enqueue.
	unsubTurn := sess.OnTurnEnd(func(end session.TurnEnd) {
		stopReason := end.StopReason
		if stopReason == "" && end.Err != nil {
			stopReason = "error"
		}
		chain := s.turnChain(sess.ID, end.PromptID)
		s.enqueue(publication{build: func() (Event, bool) {
			ev := s.sessionEvent(sess, KindTurnEnded, sess.ID+":"+end.PromptID, map[string]string{"promptId": end.PromptID, "stopReason": stopReason}, chain)
			ev.Text += " " + stopReason
			turns := append(s.endedTurns[sess.ID], ev)
			s.endedTurns[sess.ID] = turns[max(0, len(turns)-maxEndedTurns):]
			return ev, true
		}})
	})
	go func() {
		<-sess.Done()
		unsubEvent()
		unsubTurn()
		s.forgetSession(sess.ID)
	}()
}

// TurnJudged publishes a turn's turn_ended event again with needsUser, for the
// triggers and intents that match on it. A turn that ended before a restart
// is no longer known, and gets none.
func (s *Service) TurnJudged(sessionID, promptID string, needsUser bool) {
	s.enqueue(publication{build: func() (Event, bool) {
		for _, ev := range s.endedTurns[sessionID] {
			if ev.ID != sessionID+":"+promptID {
				continue
			}
			ev.ID += ":judged"
			ev.At, ev.Added = s.now(), fieldNeedsUser
			ev.Fields = maps.Clone(ev.Fields)
			ev.Fields[fieldNeedsUser] = strconv.FormatBool(needsUser)
			return ev, true
		}
		slog.Info("turn verdict not published: turn no longer known", "session_id", sessionID, "prompt_id", promptID)
		return Event{}, false
	}})
}

// latestRateLimitID is the incident ID of the session's last logged
// rate_limit event, "" for none.
func latestRateLimitID(sess *session.Session) string {
	logged, ok, err := sess.Log.LatestOfKind("rate_limit")
	if err != nil || !ok {
		return ""
	}
	var payload struct{ ID string }
	_ = json.Unmarshal(logged.Event.Payload, &payload)
	return payload.ID
}

// Proposal kinds, the proposal field of proposal_decided.
const (
	ProposalPaddler = "paddler"
	ProposalTrigger = "trigger"
)

// ProposalDecision is the user's recorded decision on a paddler or trigger
// proposal.
type ProposalDecision struct {
	Proposal string // ProposalPaddler or ProposalTrigger
	ID       string
	// Name is the paddler slug or the trigger name.
	Name            string
	Approved        bool
	ProposerSession string
	// ProposerPaddler is the proposer session's paddler, "" for none.
	ProposerPaddler string
	// Replaces is the trigger a replacement proposal updates in place.
	Replaces string
}

// PublishProposalDecision publishes proposal_decided. Call it only once the
// decision is recorded.
func (s *Service) PublishProposalDecision(d ProposalDecision) {
	if s.opts.OnProposalDecided != nil {
		s.opts.OnProposalDecided(d)
	}
	outcome := "denied"
	if d.Approved {
		outcome = "approved"
	}
	ev := Event{Kind: KindProposalDecided, ID: "proposal:" + d.ID, At: s.now(),
		Fields: map[string]string{"proposal": d.Proposal, "proposalId": d.ID, "name": d.Name, "outcome": outcome,
			"proposerSession": d.ProposerSession, "proposerPaddler": d.ProposerPaddler, "replaces": d.Replaces},
		Text:  d.Name + " " + outcome,
		Scope: Scope{SessionID: d.ProposerSession, Paddler: d.ProposerPaddler}}
	s.enqueue(publication{build: func() (Event, bool) { return ev, true }})
}

// sessionEvent builds a session event with its common fields.
func (s *Service) sessionEvent(sess *session.Session, kind, id string, extra map[string]string, chain []string) Event {
	name := sess.DisplayName()
	repo := sess.Spec.Workspace.Repo
	if repo == "" {
		repo = sess.Spec.Workspace.CWD
	}
	// A live paddler spec avoids a registry lookup; a promoted session's
	// paddler is only on its stored spec.
	ident := sess.Spec.Paddler
	if ident == nil {
		ident = s.opts.Sessions.SessionPaddler(sess.ID)
	}
	slug := ""
	if ident != nil {
		slug = ident.Slug
	}
	fields := map[string]string{"sessionId": sess.ID, "sessionName": name, "repo": repo, "paddler": slug}
	for k, v := range extra {
		fields[k] = v
	}
	return Event{Kind: kind, ID: id, At: s.now(), Fields: fields, Text: name, Scope: Scope{SessionID: sess.ID, Paddler: slug, Repo: repo}, Chain: chain}
}

// Message describes an inbound agent message this host accepted.
type Message struct {
	ID       string
	To, From string // display references of recipient and sender
	// ToAgent is the recipient endpoint: a session ID or "paddler:<slug>".
	ToAgent string
	// FromSession is the sending session when it is local, else "".
	FromSession string
	Kind        string
	ThreadID    string
	Body        string
}

// PublishMessage publishes message_received for an accepted message.
func (s *Service) PublishMessage(m Message) {
	s.mu.Lock()
	scriptChain := s.messageChains[m.ID]
	s.mu.Unlock()
	s.enqueue(publication{build: func() (Event, bool) {
		ev := Event{Kind: KindMessageReceived, ID: m.ID, At: s.now(),
			Fields: map[string]string{"to": m.To, "from": m.From, "messageKind": m.Kind, "threadId": m.ThreadID},
			Text:   m.Body, PrivateText: true}
		if slug, ok := strings.CutPrefix(m.ToAgent, "paddler:"); ok {
			ev.Scope.Paddler = slug
		} else {
			ev.Scope.SessionID = m.ToAgent
			if ident := s.opts.Sessions.SessionPaddler(m.ToAgent); ident != nil {
				ev.Scope.Paddler = ident.Slug
			}
			if sess := s.opts.Sessions.Get(m.ToAgent); sess != nil {
				ev.Scope.Repo = sess.Spec.Workspace.Repo
			}
		}
		if m.FromSession != "" {
			ev.Chain = s.currentChain(m.FromSession)
		} else {
			ev.Chain = scriptChain
		}
		return ev, true
	}})
}

// ScriptReport describes a finished automation run.
type ScriptReport struct {
	RunID   string `json:"runId"`
	Repo    string `json:"repo"`
	Script  string `json:"script"`
	Outcome string `json:"outcome"`
	// Host is the node ID of the host the script ran on, "" for this one. The
	// receiving host sets it.
	Host string `json:"-"`
	// Wake is the run's effective wake profile, "" for none.
	Wake string `json:"wake"`
	// Context is the report context (only its first 4 KiB is matched).
	Context string `json:"context,omitempty"`
	// Handoff is the prompt and run metadata a paddler wake receives.
	Handoff string `json:"handoff,omitempty"`
	// Thread names one of several wakes of the run; "" is the script's own
	// thread.
	Thread string `json:"thread,omitempty"`
	// Chain is the run's causation chain, which means nothing on another host.
	Chain []string `json:"-"`
}

// EventID identifies the report on the bus: a run with named wakes reports
// once per thread.
func (r ScriptReport) EventID() string {
	if r.Thread == "" {
		return r.RunID
	}
	return r.RunID + "/" + r.Thread
}

const scriptContextLimit = 4 << 10

// ErrPaddlerUnavailable reports a wake for a missing or archived paddler.
var ErrPaddlerUnavailable = errors.New("paddler is missing or archived")

// ScriptThread is the paddler thread the reports of one script continue, so a per-thread paddler works a script's reports in one session (reloaded
// or replaced if it closed) instead of starting a session per run.
// name, when set, is a thread of its own within the script.
func ScriptThread(repo, script, name string) string {
	thread := "script:" + repo + ":" + script
	if name != "" {
		thread += ":" + name
	}
	return thread
}

// PublishScriptReport publishes script_reported. A wake profile written as
// paddler:<slug> also queues the report in that paddler's inbox; the call
// then waits until that is durable and reports ErrPaddlerUnavailable when
// the paddler cannot receive it.
func (s *Service) PublishScriptReport(ctx context.Context, r ScriptReport) error {
	slug, wakePaddler := strings.CutPrefix(r.Wake, "paddler:")
	ev := Event{Kind: KindScriptReported, ID: r.EventID(), At: s.now(),
		Fields: map[string]string{"repo": r.Repo, "script": r.Script, "outcome": r.Outcome, "wake": r.Wake},
		Text:   r.Script + " " + truncateBytes(r.Context, scriptContextLimit), Scope: Scope{Repo: r.Repo}, Chain: r.Chain}
	if r.Thread != "" {
		ev.Fields["thread"] = r.Thread
	}
	if r.Host != "" {
		ev.Fields["host"] = r.Host
	}
	if !wakePaddler {
		s.enqueue(publication{build: func() (Event, bool) { return ev, true }})
		return nil
	}
	if !slugPattern.MatchString(slug) {
		return ErrPaddlerUnavailable
	}
	row, err := s.opts.Store.PaddlerByRef(slug)
	if err != nil {
		return err
	}
	if row == nil || row.Status == "archived" {
		return ErrPaddlerUnavailable
	}
	slug = row.Slug
	ev.Fields["wake"] = "paddler:" + slug
	ev.Scope.Paddler, ev.Detail = slug, r.Handoff
	result := make(chan error, 1)
	s.enqueue(publication{build: func() (Event, bool) { return ev, true }, inbox: []string{slug}, thread: ScriptThread(r.Repo, r.Script, r.Thread), result: result})
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AutomationAlert is a scheduled-script job alert.
type AutomationAlert struct {
	Kind   string // KindAutomationJob*
	Key    string // identifies this occurrence; republishing it is a no-op
	JobID  string
	Repo   string
	Script string
	Detail string
}

// PublishAutomationAlert publishes an automation_job_* event. The job is in
// its chain, so a script never receives an alert about itself.
func (s *Service) PublishAutomationAlert(a AutomationAlert) {
	ev := Event{Kind: a.Kind, ID: a.JobID + ":" + a.Key, At: s.now(),
		Fields: map[string]string{"repo": a.Repo, "script": a.Script, "jobId": a.JobID},
		Text:   a.Detail, Scope: Scope{Repo: a.Repo}, Chain: []string{a.JobID}}
	s.enqueue(publication{build: func() (Event, bool) { return ev, true }})
}

// PublishSourceUpdateDiverged publishes a source_update_diverged event: an
// update of the source checkout repo to release could not fast-forward.
// Every attempt is a distinct event, so a retry after a failed merge wakes
// its triggers again.
func (s *Service) PublishSourceUpdateDiverged(repo, release, detail string) {
	at := s.now()
	ev := Event{Kind: KindSourceUpdateDiverged, ID: "update:" + repo + ":" + release + ":" + strconv.FormatInt(at.UnixNano(), 10), At: at,
		Fields: map[string]string{"repo": repo, "release": release},
		Text:   detail, Scope: Scope{Repo: repo},
		Detail: "Merge the upstream branch into this checkout, verify it, push it, and redeploy; then the user's Tandem update can be retried."}
	s.enqueue(publication{build: func() (Event, bool) { return ev, true }})
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
