package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"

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
		case "permission_request":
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
			ev := s.sessionEvent(sess, KindTurnEnded, sess.ID+":"+end.PromptID, map[string]string{"stopReason": stopReason}, chain)
			ev.Text += " " + stopReason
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

// sessionEvent builds a session event with its common fields.
func (s *Service) sessionEvent(sess *session.Session, kind, id string, extra map[string]string, chain []string) Event {
	name := sess.DisplayName()
	repo := sess.Spec.Workspace.Repo
	if repo == "" {
		repo = sess.Spec.Workspace.CWD
	}
	// A live identity spec avoids a registry lookup; a promoted session's
	// identity is only on its stored spec.
	ident := sess.Spec.Identity
	if ident == nil {
		ident = s.opts.Sessions.SessionIdentity(sess.ID)
	}
	slug := ""
	if ident != nil {
		slug = ident.Slug
	}
	fields := map[string]string{"sessionId": sess.ID, "sessionName": name, "repo": repo, "identity": slug}
	for k, v := range extra {
		fields[k] = v
	}
	return Event{Kind: kind, ID: id, At: s.now(), Fields: fields, Text: name, Scope: Scope{SessionID: sess.ID, Identity: slug, Repo: repo}, Chain: chain}
}

// Message describes an inbound agent message this host accepted.
type Message struct {
	ID       string
	To, From string // display references of recipient and sender
	// ToAgent is the recipient endpoint: a session ID or "identity:<slug>".
	ToAgent string
	// FromSession is the sending session when it is local, else "".
	FromSession string
	Kind        string
	ThreadID    string
	Body        string
}

// PublishMessage publishes message_received for an accepted message.
func (s *Service) PublishMessage(m Message) {
	s.enqueue(publication{build: func() (Event, bool) {
		ev := Event{Kind: KindMessageReceived, ID: m.ID, At: s.now(),
			Fields: map[string]string{"to": m.To, "from": m.From, "messageKind": m.Kind, "threadId": m.ThreadID},
			Text:   m.Body, PrivateText: true}
		if slug, ok := strings.CutPrefix(m.ToAgent, "identity:"); ok {
			ev.Scope.Identity = slug
		} else {
			ev.Scope.SessionID = m.ToAgent
			if ident := s.opts.Sessions.SessionIdentity(m.ToAgent); ident != nil {
				ev.Scope.Identity = ident.Slug
			}
			if sess := s.opts.Sessions.Get(m.ToAgent); sess != nil {
				ev.Scope.Repo = sess.Spec.Workspace.Repo
			}
		}
		if m.FromSession != "" {
			ev.Chain = s.currentChain(m.FromSession)
		}
		return ev, true
	}})
}

// ScriptReport describes a finished automation run.
type ScriptReport struct {
	RunID   string
	Repo    string
	Script  string
	Outcome string
	// Wake is the run's effective wake profile, "" for none.
	Wake string
	// Context is the report context (only its first 4 KiB is matched).
	Context string
	// Handoff is the prompt and run metadata an identity wake receives.
	Handoff string
}

const scriptContextLimit = 4 << 10

// ErrIdentityUnavailable reports a wake for a missing or archived identity.
var ErrIdentityUnavailable = errors.New("identity is missing or archived")

// PublishScriptReport publishes script_reported. A wake profile written as
// identity:<slug> also queues the report in that identity's inbox; the call
// then waits until that is durable and reports ErrIdentityUnavailable when
// the identity cannot receive it.
func (s *Service) PublishScriptReport(ctx context.Context, r ScriptReport) error {
	slug, wakeIdentity := strings.CutPrefix(r.Wake, "identity:")
	ev := Event{Kind: KindScriptReported, ID: r.RunID, At: s.now(),
		Fields: map[string]string{"repo": r.Repo, "script": r.Script, "outcome": r.Outcome, "wake": r.Wake},
		Text:   r.Script + " " + truncateBytes(r.Context, scriptContextLimit), Scope: Scope{Repo: r.Repo}}
	if !wakeIdentity {
		s.enqueue(publication{build: func() (Event, bool) { return ev, true }})
		return nil
	}
	if !slugPattern.MatchString(slug) {
		return ErrIdentityUnavailable
	}
	row, err := s.opts.Store.Identity(slug)
	if err != nil {
		return err
	}
	if row == nil || row.Status == "archived" {
		return ErrIdentityUnavailable
	}
	ev.Scope.Identity, ev.Detail = slug, r.Handoff
	result := make(chan error, 1)
	s.enqueue(publication{build: func() (Event, bool) { return ev, true }, inbox: []string{slug}, result: result})
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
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
