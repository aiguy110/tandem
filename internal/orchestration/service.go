package orchestration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// maxChain is the longest causation chain an event may carry.
	maxChain = 3
	// maxFireSummaries bounds the event summaries a coalesced fire lists.
	maxFireSummaries = 20
	// maxWaitFactor caps a trailing debounce window that keeps receiving
	// matches at this many debounce periods after its first match.
	maxWaitFactor = 10
	// sessionChainGrace keeps a finished chained turn's chain for the idle
	// status that trails it.
	sessionChainGrace = 5 * time.Second
	listHistory       = 7 * 24 * time.Hour
	// maxEndedTurns is how many of a session's finished turns can still get
	// their verdict.
	maxEndedTurns = 8
	retryDelay    = time.Second
)

// Sessions is what orchestration needs from the session registry.
type Sessions interface {
	Get(id string) *session.Session
	SessionPaddler(id string) *agentadapter.PaddlerSpec
}

// Paddlers resolves the paddler session that works an inbox item.
type Paddlers interface {
	SessionFor(ctx context.Context, slug, lane string) (*session.Session, error)
	// SessionWith is SessionFor for work the user gave its own session
	// settings: lane gets a session of its own under any session policy.
	SessionWith(ctx context.Context, slug, lane string, o SessionOverrides) (*session.Session, error)
	PaddlerOfSession(sessionID string) (string, bool)
}

// SessionOverrides are settings the user chose for one session, in place of
// the paddler's own. A nil field keeps the paddler's.
type SessionOverrides struct {
	// Profile is a launch profile ID; "" is the repository's most recent one.
	Profile *string `json:"profile,omitempty"`
	// Browser is a saved browser profile; "" is the launch profile's own.
	Browser *string `json:"browser,omitempty"`
}

type Options struct {
	Store         *store.Store
	Sessions      Sessions
	Paddlers      Paddlers
	Notifications *notifications.Center
	// RunScript runs a repository script through automation, with its own
	// approval checks (the run_script trigger action). chain is the run's
	// causation chain.
	RunScript func(ctx context.Context, repo, script string, args, chain []string) error
	// ScriptEventsQueued is called after events are queued for subscribed
	// script jobs.
	ScriptEventsQueued func()
	// EventLogged is called after an event is logged for other hosts.
	EventLogged func()
	// MatchHost resolves a host's name or ID to its node ID.
	MatchHost func(selector string) (nodeID string, local bool, err error)
	// RemoteHosts lists the connected hosts whose events this one may read,
	// and ReadRemoteEvents reads a host's event log. nil disables both.
	RemoteHosts      func() []RemoteHost
	ReadRemoteEvents func(ctx context.Context, hostID string, after *store.EventCursor, kinds []string) (EventPage, error)
	// InboxWake is called after paddler inbox items are admitted.
	InboxWake func()
	// OnChange is called after triggers, timers or intents change.
	OnChange          func()
	OnTriggerProposed func(store.OrchTrigger)
	OnProposalDecided func(ProposalDecision)
	OnTriggerDeleted  func(id string)
	// RunPaddler returns the paddler a running automation script acts for
	// (its wake.agentProfile paddler:<slug>), "" for none or an unknown run.
	RunPaddler func(runID string) string
	// RunChain returns a running automation script's causation chain.
	RunChain func(runID string) []string
	// Artifacts validates dashboard ownership and current revisions.
	Artifacts DashboardArtifacts
	// DashboardChanged invalidates open dashboards after collection or pin changes.
	DashboardChanged func()
	// DashboardPinChanged refreshes the paddler roster after a pin changes.
	DashboardPinChanged func()
	// ResolvePromptSpawns spawns the agents a quick send's
	// `@new-repo-session:` and `@new-paddler-session:` references ask for,
	// links them to sess, and returns blocks with each reference rewritten
	// to the new agent's `@session:` reference. rollback (nil when nothing
	// spawned) closes them again. nil leaves references as typed.
	ResolvePromptSpawns func(ctx context.Context, sess *session.Session, blocks []agentadapter.PromptBlock) (resolved []agentadapter.PromptBlock, rollback func(), err error)
	// QuickSendDir stages quick-send attachments until they are delivered;
	// "" refuses attachments.
	QuickSendDir string
	// Files gives quick-send attachments to the session that receives them.
	Files *promptfiles.Materializer
	Token string
	Now   func() time.Time
}

type Service struct {
	opts Options
	kick chan struct{}

	mu      sync.Mutex
	queue   []publication
	started bool
	done    chan struct{}
	// remoteDone is closed when the reading of other hosts' events stopped.
	remoteDone chan struct{}
	ctx        context.Context

	// Serialize visibility changes against reads of another paddler's data.
	collectionVisibility sync.RWMutex
	// chains maps an orchestration-started prompt to its causation chain;
	// sessionChains holds the chain of each session's current such turn.
	chains        map[string][]string
	sessionChains map[string]sessionChain
	// messageChains holds the chains of messages scripts are sending.
	messageChains map[string][]string
	notifySeq     int
	// endedTurns holds each session's latest turn_ended events, oldest first,
	// for verdicts still to come. Only the service goroutine uses it.
	endedTurns map[string][]Event
	// logged counts the events logged since the start. Only the service
	// goroutine uses it.
	logged int
	remote *remoteReader
}

type sessionChain struct {
	promptID string // "" for the first turn of a session a script started
	chain    []string
	until    time.Time // zero while the turn runs
}

// publication is one queued event. build runs on the service goroutine, so
// producers on latency-sensitive goroutines only enqueue.
type publication struct {
	build func() (Event, bool)
	inbox []string
	// thread is the conversation the inbox items continue ("" for a new one).
	thread string
	result chan error
}

func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{opts: opts, kick: make(chan struct{}, 1), done: make(chan struct{}), remoteDone: make(chan struct{}), chains: map[string][]string{}, sessionChains: map[string]sessionChain{}, messageChains: map[string][]string{}, endedTurns: map[string][]Event{}, remote: newRemoteReader()}
}

// Start re-raises escalation cards and starts the service goroutine, which
// fires timers that came due while the daemon was down and debounced fires
// left pending.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("orchestration already started")
	}
	s.started, s.ctx = true, ctx
	s.mu.Unlock()
	escalated, err := s.opts.Store.OrchestrationTriggers(TriggerEscalated)
	if err != nil {
		return fmt.Errorf("load escalated triggers: %w", err)
	}
	for _, t := range escalated {
		s.raiseEscalation(t)
	}
	s.sweepQuickSendStaging()
	slog.Info("orchestration started", "escalated_triggers", len(escalated))
	s.pruneEventLog()
	go s.run(ctx)
	if s.opts.RemoteHosts != nil {
		go func() {
			defer close(s.remoteDone)
			s.runRemote(ctx)
		}()
	} else {
		close(s.remoteDone)
	}
	return nil
}

// Wait blocks until the service goroutine has stopped. Cancel Start's
// context first.
func (s *Service) Wait() {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.done
		<-s.remoteDone
	}
}

func (s *Service) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) changed() {
	if s.opts.OnChange != nil {
		s.opts.OnChange()
	}
}

func (s *Service) now() time.Time { return s.opts.Now() }

// enqueue hands an event to the service goroutine without blocking.
func (s *Service) enqueue(p publication) {
	s.mu.Lock()
	s.queue = append(s.queue, p)
	s.mu.Unlock()
	s.wake()
}

func (s *Service) run(ctx context.Context) {
	defer close(s.done)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for ctx.Err() == nil {
		s.drain()
		next := s.tick()
		var due <-chan time.Time
		if !next.IsZero() {
			timer.Reset(max(time.Until(next), 0))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-s.kick:
		case <-due:
		}
		timer.Stop()
	}
	s.mu.Lock()
	pending := s.queue
	s.queue = nil
	s.mu.Unlock()
	for _, p := range pending {
		if p.result != nil {
			p.result <- ctx.Err()
		}
	}
}

func (s *Service) drain() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		p := s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()
		ev, ok := p.build()
		var err error
		if ok {
			var result store.OrchJournalResult
			result, err = s.publish(ev, p.inbox, "", p.thread)
			if err == nil && len(p.inbox) > 0 && result.Inserted && result.Admitted == 0 {
				err = ErrPaddlerUnavailable
			}
		}
		if p.result != nil {
			p.result <- err
		}
	}
}

// tick applies everything due now and returns when to look again.
func (s *Service) tick() time.Time {
	now := s.now()
	ms := now.UnixMilli()
	var next int64
	soonest := func(at int64) {
		if at > 0 && (next == 0 || at < next) {
			next = at
		}
	}
	if n, err := s.opts.Store.SweepOrchestrationIntents(ms); err != nil {
		slog.Error("orchestration intent sweep failed", "error", err)
		soonest(ms + retryDelay.Milliseconds())
	} else if n > 0 {
		slog.Info("orchestration intents changed state", "count", n)
		s.changed()
	}
	timers, err := s.opts.Store.DueOrchestrationTimers(ms)
	if err != nil {
		slog.Error("orchestration timer scan failed", "error", err)
		soonest(ms + retryDelay.Milliseconds())
	}
	for _, t := range timers {
		s.fireTimer(t, now)
	}
	schedules, err := s.opts.Store.DueOrchestrationSchedules(ms)
	if err != nil {
		slog.Error("orchestration schedule scan failed", "error", err)
		soonest(ms + retryDelay.Milliseconds())
	}
	for _, sc := range schedules {
		s.fireSchedule(sc, now)
	}
	windows, err := s.opts.Store.OrchestrationPendingWindows()
	if err != nil {
		slog.Error("orchestration trigger window scan failed", "error", err)
		soonest(ms + retryDelay.Milliseconds())
	}
	for _, w := range windows {
		debounce := int64(w.DebounceSec) * 1000
		due := min(w.Last+debounce, w.First+maxWaitFactor*debounce)
		if due <= ms {
			s.fireTrigger(w.TriggerID)
			continue
		}
		soonest(due)
	}
	if at, err := s.opts.Store.NextOrchestrationTimerAt(); err == nil {
		soonest(at)
	}
	if at, err := s.opts.Store.NextOrchestrationScheduleAt(); err == nil {
		soonest(at)
	}
	if at, err := s.opts.Store.NextOrchestrationIntentChange(); err == nil {
		soonest(at)
	}
	if next == 0 {
		return time.Time{}
	}
	// Anything still due failed to apply; retry it shortly, not in a spin.
	return time.UnixMilli(max(next, ms+retryDelay.Milliseconds()))
}

// publish matches ev against active triggers, live intents and script
// subscriptions, and journals it with its deliveries. direct paddlers receive
// the event itself as an inbox item, continuing thread when set; fireTimer
// marks the timer that produced it (its thread wins).
func (s *Service) publish(ev Event, direct []string, fireTimer, thread string) (store.OrchJournalResult, error) {
	var result store.OrchJournalResult
	log := slog.With("event_kind", ev.Kind, "event_id", ev.ID, "chain", ev.Chain)
	if len(ev.Chain) > maxChain {
		log.Warn("orchestration event dropped: causation chain too long")
		return result, nil
	}
	if ev.At.IsZero() {
		ev.At = s.now()
	}
	s.logEvent(ev)
	triggers, err := s.opts.Store.OrchestrationTriggers(TriggerActive)
	if err != nil {
		log.Error("orchestration trigger load failed", "error", err)
		return result, err
	}
	intents, err := s.opts.Store.LiveOrchestrationIntents(ev.At.UnixMilli())
	if err != nil {
		log.Error("orchestration intent load failed", "error", err)
		return result, err
	}
	subj := newSubject(ev)
	var chainJSON string
	if len(ev.Chain) > 0 {
		data, _ := json.Marshal(ev.Chain)
		chainJSON = string(data)
	}
	journal := store.OrchJournal{Kind: ev.Kind, ID: ev.ID, Inbox: direct, Thread: thread, FireTimer: fireTimer, NoteLimit: maxNotes, At: ev.At.UnixMilli()}
	for _, t := range triggers {
		if slices.Contains(ev.Chain, t.ID) {
			continue
		}
		var spec TriggerSpec
		if err := json.Unmarshal([]byte(t.Spec), &spec); err != nil {
			log.Error("stored trigger spec unreadable", "trigger_id", t.ID, "error", err)
			continue
		}
		if spec.Match.matches(subj, t.Owner) {
			journal.Triggers = append(journal.Triggers, store.OrchTriggerMatch{TriggerID: t.ID, Summary: ev.summary(t.Owner), Chain: chainJSON, SessionID: ev.Scope.SessionID})
		}
	}
	for _, in := range intents {
		if slices.Contains(ev.Chain, in.ID) {
			continue
		}
		var match Match
		if err := json.Unmarshal([]byte(in.Match), &match); err != nil {
			log.Error("stored intent match unreadable", "intent_id", in.ID, "error", err)
			continue
		}
		if !match.matches(subj, in.Slug) {
			continue
		}
		m := store.OrchIntentMatch{IntentID: in.ID}
		if in.Action == IntentWake {
			payload, _ := json.Marshal(Fired{Source: "intent", ID: in.ID, Name: in.Description, Summaries: []string{ev.summary(in.Slug)}, Total: 1,
				Chain: appendChain(ev.Chain, in.ID), SessionID: ev.Scope.SessionID})
			m.Inbox = &store.PaddlerInboxItem{Kind: InboxIntentFired, ID: in.ID, Payload: string(payload)}
		} else {
			m.Note = intentNote(in.Description, ev.summary(in.Slug))
		}
		journal.Intents = append(journal.Intents, m)
	}
	if journal.Jobs, err = s.subscribers(log, subj, chainJSON); err != nil {
		log.Error("script subscription matching failed", "error", err)
		return result, err
	}
	if len(journal.Triggers) == 0 && len(journal.Intents) == 0 && len(journal.Jobs) == 0 && len(direct) == 0 {
		return result, nil
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return result, err
	}
	journal.Payload = string(payload)
	result, err = s.opts.Store.JournalOrchestrationEvent(journal)
	if err != nil {
		log.Error("orchestration event journal failed", "error", err)
		return result, err
	}
	if !result.Inserted {
		log.Debug("orchestration event already journaled")
		return result, nil
	}
	log.Info("orchestration event journaled", "triggers", len(journal.Triggers), "intents_fired", result.FiredIntents, "script_jobs", len(journal.Jobs), "inbox_items", result.Admitted)
	if len(journal.Jobs) > 0 && s.opts.ScriptEventsQueued != nil {
		s.opts.ScriptEventsQueued()
	}
	if result.Admitted > 0 && s.opts.InboxWake != nil {
		s.opts.InboxWake()
	}
	if len(journal.Triggers) > 0 || len(result.FiredIntents) > 0 {
		s.changed()
	}
	return result, nil
}

func appendChain(chain []string, id string) []string {
	out := make([]string, 0, len(chain)+1)
	out = append(out, chain...)
	if !slices.Contains(out, id) {
		out = append(out, id)
	}
	return out
}

// Fired is the inbox payload of a trigger or intent fire.
type Fired struct {
	Source    string   `json:"source"` // trigger | intent
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Prompt    string   `json:"prompt,omitempty"`
	Summaries []string `json:"summaries"`
	Total     int      `json:"total"`
	Chain     []string `json:"chain,omitempty"`
	SessionID string   `json:"sessionId,omitempty"`
}

func (s *Service) fireTrigger(id string) {
	var spec TriggerSpec
	var chain []string
	now := s.now()
	fire, err := s.opts.Store.FireOrchestrationTrigger(id, now.UnixMilli(), maxFireSummaries, now.Add(-time.Hour).UnixMilli(), func(f *store.OrchTriggerFire) *store.PaddlerInboxItem {
		if err := json.Unmarshal([]byte(f.Trigger.Spec), &spec); err != nil {
			return nil
		}
		chain = fireChain(f)
		if spec.Action.Type != ActionWakePaddler {
			return nil
		}
		payload, _ := json.Marshal(Fired{Source: "trigger", ID: f.Trigger.ID, Name: f.Trigger.Name, Prompt: spec.Action.Prompt,
			Summaries: f.Summaries, Total: f.Total, Chain: chain, SessionID: first(f.SessionIDs)})
		return &store.PaddlerInboxItem{Kind: InboxTriggerFired, ID: f.Trigger.ID + ":" + strconv.Itoa(f.N), Slug: spec.Action.Slug, Payload: string(payload)}
	})
	log := slog.With("trigger_id", id)
	if err != nil {
		log.Error("trigger fire failed", "error", err)
		return
	}
	if fire == nil {
		return
	}
	defer s.changed()
	log = log.With("trigger", fire.Trigger.Name, "owner", fire.Trigger.Owner, "events", fire.Total)
	if fire.Escalated {
		log.Warn("trigger escalated: hourly fire budget spent", "max_per_hour", fire.Trigger.MaxPerHour)
		s.raiseEscalation(fire.Trigger)
		return
	}
	if spec.Action.Type == "" {
		if err := json.Unmarshal([]byte(fire.Trigger.Spec), &spec); err != nil {
			log.Error("stored trigger spec unreadable", "error", err)
			return
		}
		chain = fireChain(fire)
	}
	log = log.With("action", spec.Action.Type, "fire", fire.N)
	switch spec.Action.Type {
	case ActionWakePaddler:
		if fire.InboxGone {
			log.Warn("trigger fire not delivered: paddler missing or archived", "paddler", spec.Action.Slug)
			return
		}
		log.Info("trigger fired into paddler inbox", "paddler", spec.Action.Slug)
		if s.opts.InboxWake != nil {
			s.opts.InboxWake()
		}
	case ActionPromptSession:
		s.promptSession(log, fire, spec.Action, chain)
	case ActionRunScript:
		if s.opts.RunScript == nil {
			log.Warn("trigger fire skipped: automation unavailable")
			return
		}
		a := spec.Action
		ctx := s.context()
		go func() {
			if err := s.opts.RunScript(ctx, a.Repo, a.Script, a.Args, chain); err != nil {
				log.Warn("trigger script run failed", "repo", a.Repo, "script", a.Script, "error", err)
				return
			}
			log.Info("trigger script run finished", "repo", a.Repo, "script", a.Script)
		}()
	case ActionNotify:
		s.notify(fire, spec.Action, chain)
		log.Info("trigger posted a notification")
	}
}

func (s *Service) context() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func fireChain(f *store.OrchTriggerFire) []string {
	var chain []string
	for _, raw := range f.Chains {
		var ids []string
		if json.Unmarshal([]byte(raw), &ids) == nil {
			for _, id := range ids {
				if !slices.Contains(chain, id) {
					chain = append(chain, id)
				}
			}
		}
	}
	return appendChain(chain, f.Trigger.ID)
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// renderSummaries lists a fire's events for a prompt.
func renderSummaries(summaries []string, total int) string {
	var b strings.Builder
	for _, line := range summaries {
		b.WriteString("- " + line + "\n")
	}
	if more := total - len(summaries); more > 0 {
		fmt.Fprintf(&b, "- …and %d earlier event(s)\n", more)
	}
	return b.String()
}

func (s *Service) promptSession(log *slog.Logger, fire *store.OrchTriggerFire, a TriggerAction, chain []string) {
	sess := s.opts.Sessions.Get(a.SessionID)
	if sess == nil {
		log.Info("trigger fire skipped: target session is gone", "session_id", a.SessionID)
		return
	}
	text := a.Prompt + "\n\n[Tandem trigger " + quote(fire.Trigger.Name) + " fired for " + strconv.Itoa(fire.Total) + " event(s):]\n" + renderSummaries(fire.Summaries, fire.Total)
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: text}}
	marker := agentadapter.OrchestrationMarker{Source: "trigger", ID: fire.Trigger.ID, Name: fire.Trigger.Name,
		Lineage: lineage.Source{Kind: lineage.Trigger, Name: fire.Trigger.Name, MessageID: fire.Trigger.ID + ":" + strconv.Itoa(fire.N)}}
	receipt, err := sess.EnqueuePromptWithStart(context.WithoutCancel(s.context()), blocks, promptEvent(text, blocks, marker), func(promptID string) error {
		s.startChain(sess.ID, promptID, chain)
		return nil
	})
	if err != nil {
		log.Warn("trigger prompt not queued", "session_id", sess.ID, "error", err)
		return
	}
	log.Info("trigger prompt queued", "session_id", sess.ID, "prompt_id", receipt.ID, "disposition", receipt.Disposition)
}

func (s *Service) fireTimer(t store.OrchTimer, now time.Time) {
	ev := Event{Kind: KindTimerFired, ID: t.ID, At: now, Fields: map[string]string{"paddler": t.Slug, "timerId": t.ID}, Text: t.Note, Scope: Scope{Paddler: t.Slug}}
	if t.SetBy != "" {
		ev.Detail = "Session " + t.SetBy + " set this timer at " + formatTime(t.CreatedAt) + ". You are a fresh session without its context."
	}
	result, err := s.publish(ev, []string{t.Slug}, t.ID, "")
	if err != nil {
		slog.Error("timer fire failed", "timer_id", t.ID, "paddler", t.Slug, "error", err)
		return
	}
	slog.Info("timer fired", "timer_id", t.ID, "paddler", t.Slug, "late_ms", now.UnixMilli()-t.FireAt, "delivered", result.Inserted)
	s.changed()
}

// startChain records that an orchestration-started prompt is starting.
func (s *Service) startChain(sessionID, promptID string, chain []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chains[promptID] = chain
	s.sessionChains[sessionID] = sessionChain{promptID: promptID, chain: chain}
}

// turnChain returns and forgets the chain of a finished prompt, leaving the
// session's chain in place briefly for the trailing idle status.
func (s *Service) turnChain(sessionID, promptID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	chain, ok := s.chains[promptID]
	delete(s.chains, promptID)
	if c, exists := s.sessionChains[sessionID]; exists {
		if c.promptID == "" {
			c.promptID, chain, ok = promptID, c.chain, true
		}
		if c.promptID == promptID {
			c.until = s.now().Add(sessionChainGrace)
			s.sessionChains[sessionID] = c
		} else {
			delete(s.sessionChains, sessionID)
		}
	}
	if !ok {
		return nil
	}
	return chain
}

// currentChain is the chain of the session's running (or just finished)
// orchestration-started turn.
func (s *Service) currentChain(sessionID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.sessionChains[sessionID]
	if !ok {
		return nil
	}
	if !c.until.IsZero() && s.now().After(c.until) {
		delete(s.sessionChains, sessionID)
		return nil
	}
	return c.chain
}

func (s *Service) forgetSession(sessionID string) {
	s.mu.Lock()
	delete(s.sessionChains, sessionID)
	s.mu.Unlock()
	s.enqueue(publication{build: func() (Event, bool) {
		delete(s.endedTurns, sessionID)
		return Event{}, false
	}})
}

func newID(prefix string) string { return prefix + "-" + strings.ToLower(rand.Text()[:16]) }
