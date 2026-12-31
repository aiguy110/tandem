// Package session owns one live adapter and its durable normalized event stream.
package session

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	proc "github.com/aiguy110/tandem/internal/process"
)

type Status string

const (
	Idle    Status = "idle"
	Working Status = "working"
	Blocked Status = "blocked"
	Error   Status = "error"
)

type Session struct {
	ID      string
	Name    string
	Spec    agentadapter.Spec
	Log     *eventlog.Log
	adapter agentadapter.Adapter

	mu        sync.RWMutex
	status    Status
	approvals map[string]agentadapter.Approval
	// approvalHandlers contains daemon-owned approvals (for example automation
	// repository grants). Adapter-owned ACP approvals are absent from this map
	// and continue through Adapter.RespondPermission.
	approvalHandlers map[string]func(string) error
	// elicitationAnswers waits for answers to daemon-owned forms, the same way.
	elicitationAnswers map[string]chan elicitation.Answer
	listeners          map[uint64]func(eventlog.LoggedEvent)
	nextListener       uint64
	turnEndListeners   map[uint64]func(TurnEnd)
	mentionListeners   map[uint64]func([]string)
	// spawnedMentions holds, by lowercased `@session:` reference, the agent-only
	// note for an agent an `@new-repo-session:` reference just spawned; the prompt
	// that mentions it consumes the note.
	spawnedMentions map[string]string
	// paddlerNoteArmed means the next prompt carries the paddler context
	// as an agent-only preamble (see paddler_note.go).
	paddlerNoteArmed bool
	active           int
	adapterUsers     int
	controlMode      string
	adapterEpoch     uint64
	disposeOnce      sync.Once
	disposeErr       error
	disposed         bool
	done             chan struct{}
	// lastActivity is when the session last appended an event or started a
	// turn; the registry hibernates agents that stay idle past a threshold.
	lastActivity time.Time
	// distribution is the managed ACP build the session's harness runs (or
	// will run when it next starts). It begins as Spec's pin and moves when
	// the registry repins the session; Spec itself is never rewritten.
	distribution *agentadapter.Distribution

	// quiet follows the running turn's final reply; promptNotes supplies
	// agent-only notes for each prompt (see quiet.go). Guarded by mu.
	quiet       quietTurn
	promptNotes []PromptNoteSource

	// waker relaunches the agent after it has been left dormant (see
	// dormant.go); nil for sessions that cannot hibernate. wakeMu serializes
	// waking against hibernating.
	waker  Waker
	wakeMu sync.Mutex

	promptMu      sync.Mutex
	promptQueue   []*queuedPrompt
	promptCurrent *queuedPrompt
	promptRunning bool
	// handoffSnapshotting rejects new prompt admission while the registry
	// quiesces this session and selects a fixed event-log cutoff.
	handoffSnapshotting bool

	// User escape-hatch shell (docs/terminal.md: the Terminal tab). Independent
	// of the agent adapter, so it survives ACP↔CLI control swaps and runs
	// concurrently with the agent. Lazily spawned on first OpenUserShell.
	shellMu      sync.Mutex
	shell        *proc.PTY
	shellCancel  context.CancelFunc
	shellDone    chan struct{}
	shellRunning bool
	// authMethods caches the agent's terminal sign-in methods from its last
	// auth_required failure, so the sign-in action works after hibernation.
	authMethods []agentadapter.TerminalAuthMethod

	// lastUsage caches the most recent context-usage report so its "updated"
	// timestamp only advances when the agent actually reported different
	// usage. usageSeeded records that the cache has been reconciled with the
	// durable log (once per session, lazily on the first usage event).
	usageMu     sync.Mutex
	lastUsage   usageReport
	usageSeeded bool

	rateLimitMu          sync.Mutex
	rateLimit            rateLimitState
	rateLimitTimer       *time.Timer
	rateLimitText        string
	rateLimitSawSubagent bool
}

// usageReport is the daemon's view of a context-usage event: the numbers the
// agent reported plus the moment they last changed.
type usageReport struct {
	Used      float64
	Size      float64
	UpdatedAt int64
	Present   bool
}

func (s *Session) DisplayName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Name
}

func (s *Session) SetDisplayName(name string) {
	s.mu.Lock()
	s.Name = name
	s.mu.Unlock()
}

// Distribution returns the managed ACP build the session is pinned to, nil for
// an unmanaged or unpinned launch.
func (s *Session) Distribution() *agentadapter.Distribution {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.distribution
}

// SetDistribution records that the session's harness now runs d.
func (s *Session) SetDistribution(d *agentadapter.Distribution) {
	s.mu.Lock()
	s.distribution = d
	s.mu.Unlock()
}

// QueuedPrompt is a prompt waiting for the active ACP turn to finish. The
// currently-running prompt is deliberately excluded from this view.
type QueuedPrompt struct {
	ID       string                     `json:"id"`
	Blocks   []agentadapter.PromptBlock `json:"blocks"`
	QueuedAt time.Time                  `json:"queuedAt"`
	// Event is the payload of the transcript event the prompt will be recorded
	// as, when that is not an ordinary user_message of Blocks: an agent message
	// or an inbox item. Clients show the queued prompt from it.
	Event json.RawMessage `json:"event,omitempty"`
}

// ErrPromptRemoved is what waiting on a queued prompt returns after someone
// removed it from the queue, or cleared the queue. It never started.
var ErrPromptRemoved = errors.New("prompt removed from queue")

type queuedPrompt struct {
	QueuedPrompt
	ctx         context.Context
	done        chan struct{}
	result      promptResult
	aside       bool
	beforeStart func(promptID string) error
	// turnEnded is set once the agent's turn is over, before the turn-end
	// callbacks run and done closes.
	turnEnded atomic.Bool
	// event, when set, is the transcript event recorded when this prompt
	// starts instead of the ordinary user_message (see EnqueuePromptWithEvent).
	event *eventlog.Event
}

type promptResult struct {
	stopReason string
	err        error
}

func (p *queuedPrompt) complete(stopReason string, err error) {
	p.result = promptResult{stopReason: stopReason, err: err}
	close(p.done)
}

var errAdapterReplaced = errors.New("agent adapter replaced during prompt")

// PromptReceipt describes whether an accepted prompt started immediately or
// was placed behind an active turn.
type PromptReceipt struct {
	ID          string
	Disposition string
	Position    int
	prompt      *queuedPrompt
}

// turnEndGrace bounds how long Wait outlasts its context for a prompt whose
// turn has already ended but whose turn-end callbacks are still running.
const turnEndGrace = 5 * time.Second

// Wait waits for the prompt and its turn-end callbacks to finish. Canceling
// this wait does not change the context the prompt was enqueued with. A turn
// that has already ended is still reported after ctx ends (bounded by
// turnEndGrace): a deferred daemon restart fires as soon as the session goes
// idle, and callers like the paddler inbox must record that the turn ran
// rather than redeliver it.
func (r PromptReceipt) Wait(ctx context.Context) (string, error) {
	select {
	case <-r.prompt.done:
		return r.prompt.result.stopReason, r.prompt.result.err
	case <-ctx.Done():
	}
	if !r.prompt.turnEnded.Load() {
		select {
		case <-r.prompt.done:
			return r.prompt.result.stopReason, r.prompt.result.err
		default:
			return "", ctx.Err()
		}
	}
	grace := time.NewTimer(turnEndGrace)
	defer grace.Stop()
	select {
	case <-r.prompt.done:
		return r.prompt.result.stopReason, r.prompt.result.err
	case <-grace.C:
		return "", ctx.Err()
	}
}

func New(id, name string, spec agentadapter.Spec, adapter agentadapter.Adapter, log *eventlog.Log) (*Session, error) {
	return NewWithStatus(id, name, spec, adapter, log, Idle)
}

func NewWithStatus(id, name string, spec agentadapter.Spec, adapter agentadapter.Adapter, log *eventlog.Log, status Status) (*Session, error) {
	if adapter == nil || log == nil {
		return nil, errors.New("session: adapter and event log are required")
	}
	s := &Session{ID: id, Name: name, Spec: spec, Log: log, adapter: adapter, status: status, controlMode: "transcript", lastActivity: time.Now(), approvals: map[string]agentadapter.Approval{}, approvalHandlers: map[string]func(string) error{}, elicitationAnswers: map[string]chan elicitation.Answer{}, listeners: map[uint64]func(eventlog.LoggedEvent){}, done: make(chan struct{})}
	if spec.ResolvedLaunch != nil {
		s.distribution = spec.ResolvedLaunch.Distribution
	}
	if binder, ok := adapter.(agentadapter.EventBinder); ok {
		binder.BindEventSink(s.append)
	}
	s.adapterEpoch = 1
	s.restorePaddlerNote()
	go s.pump(adapter, 1, nil)
	s.restoreRateLimit()
	return s, nil
}

func (s *Session) pump(adapter agentadapter.Adapter, epoch uint64, onExit func()) {
	const chunkInterval = 250 * time.Millisecond
	var pending eventlog.Event
	var pendingKey string
	var pendingChunks int
	var timer *time.Timer
	var timerC <-chan time.Time
	flush := func() {
		if pendingKey == "" {
			return
		}
		s.emit(pending)
		if pendingChunks > 1 {
			slog.Debug("coalesced streaming agent chunks", "session_id", s.ID, "kind", pending.Kind, "chunks", pendingChunks)
		}
		pending, pendingKey, pendingChunks = eventlog.Event{}, "", 0
		timerC = nil
	}
	handle := func(ev eventlog.Event) {
		s.mu.RLock()
		current := epoch == s.adapterEpoch
		s.mu.RUnlock()
		if !current {
			return
		}
		key, text, chunk := streamChunk(ev)
		if !chunk {
			flush()
			s.emit(ev)
			return
		}
		if pendingKey != "" && pendingKey != key {
			flush()
		}
		if pendingKey == "" {
			pending, pendingKey, pendingChunks = ev, key, 1
			if timer == nil {
				timer = time.NewTimer(chunkInterval)
			} else {
				timer.Reset(chunkInterval)
			}
			timerC = timer.C
		} else {
			pending = mergeStreamChunk(pending, text)
			pendingChunks++
		}
	}
	for {
		select {
		case ev, ok := <-adapter.Events():
			if !ok {
				flush()
				goto stopped
			}
			handle(ev)
		case <-adapter.Done():
			// ACP adapters never close Events; Done is their exit signal. Keep
			// what the adapter buffered before it stopped.
			for drained := false; !drained; {
				select {
				case ev, ok := <-adapter.Events():
					if !ok {
						drained = true
						break
					}
					handle(ev)
				default:
					drained = true
				}
			}
			flush()
			goto stopped
		case <-timerC:
			flush()
		}
	}

stopped:
	if timer != nil {
		timer.Stop()
	}
	s.mu.RLock()
	// A disposed session is on its way out with its store already closing;
	// the exit hook exists to recover a live handoff, not to resurrect one.
	current := epoch == s.adapterEpoch && !s.disposed
	s.mu.RUnlock()
	if !current {
		return
	}
	if onExit != nil {
		onExit()
		return
	}
	s.adapterExited(adapter, epoch)
}

// adapterExited handles an agent process that stopped without Tandem closing
// it (crash, external kill): every deliberate stop bumps the adapter epoch
// first. A session that can be woken is left dormant, so its next prompt
// relaunches and resumes the agent instead of failing against a dead process.
func (s *Session) adapterExited(adapter agentadapter.Adapter, epoch uint64) {
	s.mu.Lock()
	if epoch != s.adapterEpoch || s.disposed || s.adapter != adapter {
		s.mu.Unlock()
		return
	}
	if s.waker == nil || s.controlMode != "transcript" {
		mode := s.controlMode
		approvals := s.resetApprovalsLocked()
		s.mu.Unlock()
		s.expireApprovals(approvals)
		slog.Warn("agent process exited unexpectedly; session cannot be relaunched", "session_id", s.ID, "agent", s.Spec.Agent, "control_mode", mode, "pid", adapter.PID())
		return
	}
	s.adapter = newDormantAdapter(adapter.ExternalSessionID(), adapter.Capabilities())
	s.adapterEpoch++
	dormantEpoch := s.adapterEpoch
	// The dead process's turn, activity and approvals cannot complete.
	s.active = 0
	approvals := s.resetApprovalsLocked()
	s.mu.Unlock()
	s.expireApprovals(approvals)
	slog.Warn("agent process exited unexpectedly; left dormant until the next prompt", "session_id", s.ID, "agent", s.Spec.Agent, "pid", adapter.PID(), "external_session_id", adapter.ExternalSessionID())
	// Daemon shutdown signals every agent alongside the daemon, so their
	// exits land here before disposal. Hold the transcript notice briefly: a
	// stopping daemon disposes the session or exits first, and only a real
	// crash reaches the user.
	select {
	case <-time.After(adapterExitNoticeDelay):
	case <-s.done:
		return
	}
	s.mu.RLock()
	stillDormant := dormantEpoch == s.adapterEpoch && !s.disposed
	s.mu.RUnlock()
	if !stillDormant {
		return
	}
	payload, _ := json.Marshal(map[string]any{"kind": "error", "message": "The agent process exited unexpectedly. Your next prompt restarts it."})
	s.emit(eventlog.Event{Kind: "error", Payload: payload})
	s.emitStatusAfterApproval()
}

// adapterExitNoticeDelay is how long adapterExited waits before reporting a
// crash, so a daemon shutdown that killed the agent is not reported as one.
var adapterExitNoticeDelay = 2 * time.Second

// streamChunk identifies chunks that belong to the same rendered block. ACP
// adapters are free to split text at arbitrary byte boundaries; parentId is
// part of the key so subagent/tool-attributed blocks are never joined.
func streamChunk(ev eventlog.Event) (key, text string, ok bool) {
	if ev.Kind != "message_chunk" && ev.Kind != "thought_chunk" {
		return "", "", false
	}
	var payload struct {
		Text     string `json:"text"`
		ParentID string `json:"parentId"`
	}
	if json.Unmarshal(ev.Payload, &payload) != nil {
		return "", "", false
	}
	return ev.Kind + "\x00" + payload.ParentID, payload.Text, true
}

func mergeStreamChunk(ev eventlog.Event, suffix string) eventlog.Event {
	var payload map[string]any
	if json.Unmarshal(ev.Payload, &payload) != nil {
		return ev
	}
	payload["text"], _ = payload["text"].(string)
	payload["text"] = payload["text"].(string) + suffix
	ev.Payload, _ = json.Marshal(payload)
	return ev
}

func (s *Session) emit(ev eventlog.Event) {
	_, _ = s.append(ev)
}

// usagePayload is the normalized "usage" event. updatedAt is daemon-owned: it
// is persisted with the event so every client (and every reconnect) reads the
// same age instead of stamping its own arrival time.
type usagePayload struct {
	Kind         string          `json:"kind"`
	Used         float64         `json:"used"`
	Size         float64         `json:"size"`
	Cost         json.RawMessage `json:"cost,omitempty"`
	Subscription bool            `json:"subscription,omitempty"`
	Markers      json.RawMessage `json:"markers,omitempty"`
	UpdatedAt    int64           `json:"updatedAt"`
}

// stampUsage attaches updatedAt to a usage event. Agents re-report usage on
// their own cadence (turn boundaries, resumes, idle pings); the timestamp only
// moves when the reported totals changed, i.e. when the model actually
// produced content, so the UI's "updated Xm ago" tracks real work rather than
// bookkeeping chatter.
func (s *Session) stampUsage(ev eventlog.Event) eventlog.Event {
	var payload usagePayload
	if json.Unmarshal(ev.Payload, &payload) != nil || payload.Kind != "usage" {
		return ev
	}
	s.usageMu.Lock()
	if !s.usageSeeded {
		s.lastUsage = s.durableUsage()
		s.usageSeeded = true
	}
	prev := s.lastUsage
	updatedAt := time.Now().UnixMilli()
	if prev.Present && prev.Used == payload.Used && prev.Size == payload.Size && prev.UpdatedAt > 0 {
		updatedAt = prev.UpdatedAt
	}
	s.lastUsage = usageReport{Used: payload.Used, Size: payload.Size, UpdatedAt: updatedAt, Present: true}
	s.usageMu.Unlock()
	payload.UpdatedAt = updatedAt
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ev
	}
	ev.Payload = encoded
	return ev
}

// durableUsage reads the last usage event persisted for this agent so a daemon
// restart does not reset every agent's usage timer.
func (s *Session) durableUsage() usageReport {
	logged, ok, err := s.Log.LatestOfKind("usage")
	if err != nil || !ok {
		return usageReport{}
	}
	var payload usagePayload
	if json.Unmarshal(logged.Event.Payload, &payload) != nil {
		return usageReport{}
	}
	updatedAt := payload.UpdatedAt
	if updatedAt <= 0 {
		// Events written before usage carried updatedAt fall back to the log's
		// own append time, which is the same moment.
		updatedAt = logged.TS
	}
	return usageReport{Used: payload.Used, Size: payload.Size, UpdatedAt: updatedAt, Present: true}
}

func (s *Session) append(ev eventlog.Event) (eventlog.LoggedEvent, error) {
	// Some harnesses return a generic RPC failure while streaming the useful
	// quota/reset explanation as ordinary assistant text. Observe that text at
	// the session boundary, where arbitrary ACP chunking has already been
	// normalized, so detection is not coupled to one adapter's error shape.
	s.observeRateLimitEvent(ev)
	if ev.Kind != "raw_pty" {
		var wire struct {
			Kind, Status, ReqID, ToolCallID, Title, Text, ParentID string
			Options                                                []agentadapter.ApprovalOption
			Elicitation                                            *elicitation.Request
			Source                                                 *agentadapter.SourceChange
		}
		if json.Unmarshal(ev.Payload, &wire) == nil {
			s.mu.Lock()
			switch wire.Kind {
			case "status":
				s.status = Status(wire.Status)
			case "permission_request", "elicitation_request":
				s.status = Blocked
				s.approvals[wire.ReqID] = agentadapter.Approval{ReqID: wire.ReqID, ToolCallID: wire.ToolCallID, Title: wire.Title, Options: wire.Options, Elicitation: wire.Elicitation, Source: wire.Source}
			case "permission_resolved", "elicitation_resolved":
				// The agent can withdraw a request on its own.
				delete(s.approvals, wire.ReqID)
			case "compaction":
				if completedCompaction(wire.Status) && agentadapter.PaddlerPreamble(s.Spec) != "" && !s.paddlerNoteArmed {
					s.paddlerNoteArmed = true
					slog.Info("paddler context re-armed after compaction", "session_id", s.ID)
				}
			}
			ev = s.observeQuietLocked(ev, wire.Kind, wire.Status, wire.Text, wire.ParentID)
			s.mu.Unlock()
		}
	}
	if ev.Kind == "usage" {
		ev = s.stampUsage(ev)
	}
	le, err := s.Log.Append(ev)
	if err != nil {
		s.mu.Lock()
		s.status = Error
		s.mu.Unlock()
		return eventlog.LoggedEvent{}, err
	}
	s.mu.Lock()
	s.lastActivity = time.Now()
	callbacks := make([]func(eventlog.LoggedEvent), 0, len(s.listeners))
	for _, cb := range s.listeners {
		callbacks = append(callbacks, cb)
	}
	s.mu.Unlock()
	for _, cb := range callbacks {
		cb(le)
	}
	return le, nil
}

func (s *Session) Status() Status     { s.mu.RLock(); defer s.mu.RUnlock(); return s.status }
func (s *Session) SetStatus(v Status) { s.mu.Lock(); s.status = v; s.mu.Unlock() }

// AppendEvent lets daemon-owned services enter the same durable event stream
// as adapter updates and observe persistence failures.
func (s *Session) AppendEvent(ev eventlog.Event) (eventlog.LoggedEvent, error) {
	return s.append(ev)
}

// PushEvent is the best-effort form retained for auxiliary services whose
// state is recoverable without this event (notably browser takeover).
func (s *Session) PushEvent(ev eventlog.Event) { _, _ = s.AppendEvent(ev) }
func (s *Session) ExternalSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adapter.ExternalSessionID()
}
func (s *Session) PID() int { s.mu.RLock(); defer s.mu.RUnlock(); return s.adapter.PID() }
func (s *Session) Capabilities() agentadapter.Capabilities {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adapter.Capabilities()
}
func (s *Session) ControlMode() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.controlMode }
func (s *Session) ActiveTurn() bool    { s.mu.RLock(); defer s.mu.RUnlock(); return s.active > 0 }
func (s *Session) QueuedPrompts() []QueuedPrompt {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	out := make([]QueuedPrompt, len(s.promptQueue))
	for i, prompt := range s.promptQueue {
		out[i] = prompt.QueuedPrompt
		out[i].Blocks = append([]agentadapter.PromptBlock(nil), prompt.Blocks...)
	}
	return out
}
func (s *Session) PendingApprovals() []agentadapter.Approval {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]agentadapter.Approval, 0, len(s.approvals))
	for _, a := range s.approvals {
		out = append(out, a)
	}
	return out
}

// ValidatePrompt performs the synchronous prompt checks required by the wire
// protocol. In particular, image failures must be reported before a user
// message is persisted or an ACP turn starts.
func (s *Session) ValidatePrompt(blocks []agentadapter.PromptBlock) error {
	if len(blocks) == 0 {
		return errors.New("prompt must contain at least one block")
	}
	images := 0
	for _, block := range blocks {
		switch block.Type {
		case "text":
		case "quote":
			// A transcript annotation citation; flattened to text before the
			// adapter sees it (flattenQuoteBlocks), but valid at the wire/session
			// boundary since the persisted user_message keeps it structured.
		case "image":
			images++
			if !s.adapter.Capabilities().Image {
				return errors.New("this agent does not support image prompts")
			}
		default:
			return errors.New("invalid prompt block type " + block.Type)
		}
	}
	if images > assets.MaxPromptImages {
		return fmt.Errorf("prompt may contain at most %d images", assets.MaxPromptImages)
	}
	if validator, ok := s.adapter.(interface {
		ValidatePrompt([]agentadapter.PromptBlock) error
	}); ok {
		// The adapter only understands text/image, so flatten quote blocks the
		// same way executePrompt does before handing them to the adapter's
		// validator; otherwise a valid transcript annotation is rejected as an
		// "invalid prompt block type" here.
		return validator.ValidatePrompt(flattenQuoteBlocks(blocks))
	}
	return nil
}

func (s *Session) Prompt(ctx context.Context, blocks []agentadapter.PromptBlock) (string, error) {
	receipt, err := s.EnqueuePrompt(ctx, blocks)
	if err != nil {
		return "", err
	}
	return receipt.Wait(ctx)
}

// Steer injects a user message into the active adapter turn without entering
// the daemon prompt queue.
func (s *Session) Steer(ctx context.Context, blocks []agentadapter.PromptBlock) error {
	return s.SteerWithEvent(ctx, blocks, nil)
}

// SteerWithEvent is Steer, but records the event ev("steered") builds in the
// transcript instead of the usual user_message when ev is non-nil. Agent
// messaging uses it so a message from another agent is not presented as
// something the user typed.
func (s *Session) SteerWithEvent(ctx context.Context, blocks []agentadapter.PromptBlock, ev func(disposition string) eventlog.Event) error {
	if s.ControlMode() != "transcript" {
		return errors.New("agent session is controlled by the terminal")
	}
	if !s.Capabilities().Steering {
		return errors.New("this agent does not support steering")
	}
	if err := s.ValidatePrompt(blocks); err != nil {
		return err
	}
	s.promptMu.Lock()
	if s.handoffSnapshotting {
		s.promptMu.Unlock()
		return errors.New("agent hand-off snapshot is in progress")
	}
	defer s.promptMu.Unlock()
	return s.steerLocked(ctx, blocks, ev)
}

// SteerWithQueue steers leading (e.g. annotation quotes) followed by every
// queued user prompt into the active turn as one message, and removes those
// prompts from the queue. It holds the prompt lock throughout, so a queued
// prompt cannot also start as its own turn. Asides and agent-link messages
// stay queued: they are not something the user typed. It returns how many
// queued prompts were steered.
func (s *Session) SteerWithQueue(ctx context.Context, leading []agentadapter.PromptBlock) (int, error) {
	if s.ControlMode() != "transcript" {
		return 0, errors.New("agent session is controlled by the terminal")
	}
	if !s.Capabilities().Steering {
		return 0, errors.New("this agent does not support steering")
	}
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	if s.handoffSnapshotting {
		return 0, errors.New("agent hand-off snapshot is in progress")
	}
	blocks := append([]agentadapter.PromptBlock(nil), leading...)
	var taken []*queuedPrompt
	for _, prompt := range s.promptQueue {
		if prompt.aside || prompt.event != nil {
			continue
		}
		if len(taken) > 0 || (len(blocks) > 0 && blocks[len(blocks)-1].Type == "text") {
			blocks = append(blocks, agentadapter.PromptBlock{Type: "text", Text: "\n\n"})
		}
		blocks = append(blocks, prompt.Blocks...)
		taken = append(taken, prompt)
	}
	if len(blocks) == 0 {
		return 0, errors.New("nothing to steer: the prompt box and queue are empty")
	}
	if err := s.ValidatePrompt(blocks); err != nil {
		return 0, err
	}
	if err := s.steerLocked(ctx, blocks, nil); err != nil {
		return 0, err
	}
	kept := s.promptQueue[:0]
	for _, prompt := range s.promptQueue {
		steered := false
		for _, t := range taken {
			steered = steered || t == prompt
		}
		if !steered {
			kept = append(kept, prompt)
			continue
		}
		prompt.complete("", errors.New("prompt steered into the current turn"))
		s.emitPromptQueueEvent("prompt_removed", prompt.QueuedPrompt, 0)
	}
	s.promptQueue = kept
	slog.Info("queued prompts steered into current turn", "session_id", s.ID, "steered", len(taken), "still_queued", len(kept))
	return len(taken), nil
}

// steerLocked sends blocks to the adapter's active turn and records them.
// The caller holds promptMu.
func (s *Session) steerLocked(ctx context.Context, blocks []agentadapter.PromptBlock, ev func(disposition string) eventlog.Event) error {
	outbound := flattenQuoteBlocks(blocks)
	if ev == nil {
		// Only text the user typed; a relayed agent message carries its own
		// reply instructions.
		outbound = s.WithSessionMentionNote(outbound)
	}
	record := func() {
		if ev != nil {
			s.emit(ev("steered"))
			return
		}
		text := ""
		for _, block := range blocks {
			if block.Type == "text" {
				text += block.Text
			}
		}
		payload, _ := json.Marshal(map[string]any{"kind": "user_message", "text": text, "blocks": blocks})
		s.emit(eventlog.Event{Kind: "user_message", Payload: payload})
	}
	// An ACP child steer is session/prompt: the RPC response arrives at
	// turn end, not on acceptance. Record before it can start streaming.
	if async, ok := s.adapter.(interface {
		SteerAfterAdmission(context.Context, []agentadapter.PromptBlock, func()) error
	}); ok {
		return async.SteerAfterAdmission(ctx, outbound, record)
	}
	steerer, ok := s.adapter.(agentadapter.SteeringAdapter)
	if !ok {
		return errors.New("this agent does not support steering")
	}
	if err := steerer.Steer(ctx, outbound); err != nil {
		return err
	}
	record()
	return nil
}

// EnqueuePrompt accepts a prompt immediately and executes accepted prompts in
// FIFO order. ACP still sees exactly one session/prompt request at a time.
func (s *Session) EnqueuePrompt(ctx context.Context, blocks []agentadapter.PromptBlock) (PromptReceipt, error) {
	return s.EnqueuePromptWithEvent(ctx, blocks, nil)
}

// EnqueuePromptWithEvent is EnqueuePrompt, but records the event ev builds in
// the transcript when the prompt starts instead of the usual user_message when
// ev is non-nil. ev receives the prompt's disposition ("queued" or "started").
func (s *Session) EnqueuePromptWithEvent(ctx context.Context, blocks []agentadapter.PromptBlock, ev func(disposition string) eventlog.Event) (PromptReceipt, error) {
	return s.enqueuePrompt(ctx, blocks, ev, nil, false)
}

// EnqueuePromptWithStart is EnqueuePromptWithEvent with a pre-turn hook. The
// hook receives the prompt's queue ID and runs without session locks, just
// before the prompt is executed. If the hook rejects it, no turn is started
// and Wait returns the hook's error.
func (s *Session) EnqueuePromptWithStart(ctx context.Context, blocks []agentadapter.PromptBlock, ev func(disposition string) eventlog.Event, beforeStart func(promptID string) error) (PromptReceipt, error) {
	return s.enqueuePrompt(ctx, blocks, ev, beforeStart, false)
}

func (s *Session) enqueuePrompt(ctx context.Context, blocks []agentadapter.PromptBlock, ev func(disposition string) eventlog.Event, beforeStart func(string) error, idleOnly bool) (PromptReceipt, error) {
	if s.ControlMode() != "transcript" {
		return PromptReceipt{}, errors.New("agent session is controlled by the terminal")
	}
	if err := s.ValidatePrompt(blocks); err != nil {
		return PromptReceipt{}, err
	}
	prompt := &queuedPrompt{
		QueuedPrompt: QueuedPrompt{ID: newPromptID(), Blocks: append([]agentadapter.PromptBlock(nil), blocks...), QueuedAt: time.Now().UTC()},
		ctx:          ctx,
		done:         make(chan struct{}),
		beforeStart:  beforeStart,
	}
	s.promptMu.Lock()
	if idleOnly && !s.idleForRotationLocked() {
		s.promptMu.Unlock()
		return PromptReceipt{}, ErrNotIdleForRotation
	}
	if s.handoffSnapshotting {
		s.promptMu.Unlock()
		return PromptReceipt{}, errors.New("agent hand-off snapshot is in progress")
	}
	disposition := "queued"
	position := len(s.promptQueue) + 1
	startRunner := !s.promptRunning
	if startRunner {
		disposition = "started"
		position = 0
		s.promptRunning = true
		s.promptCurrent = prompt
	} else {
		s.promptQueue = append(s.promptQueue, prompt)
	}
	if ev != nil {
		event := ev(disposition)
		prompt.event = &event
		prompt.Event = event.Payload
	}
	if disposition == "queued" {
		s.emitPromptQueueEvent("prompt_queued", prompt.QueuedPrompt, position)
	}
	s.promptMu.Unlock()
	if startRunner {
		go s.runPromptQueue()
	}
	slog.Info("agent prompt accepted", "session_id", s.ID, "prompt_id", prompt.ID, "disposition", disposition, "position", position, "blocks", len(blocks))
	return PromptReceipt{ID: prompt.ID, Disposition: disposition, Position: position, prompt: prompt}, nil
}

// EnqueueAside serializes an ACP session/fork question with ordinary turns.
// The question and fork output are durable aside events, never user/message
// events in the parent agent conversation.
func (s *Session) EnqueueAside(ctx context.Context, text string) (PromptReceipt, error) {
	if s.ControlMode() != "transcript" {
		return PromptReceipt{}, errors.New("agent session is controlled by the terminal")
	}
	if !s.Capabilities().ForkSession {
		return PromptReceipt{}, errors.New("this agent does not support context-isolated asides")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return PromptReceipt{}, errors.New("aside question is required")
	}
	prompt := &queuedPrompt{
		QueuedPrompt: QueuedPrompt{ID: newPromptID(), Blocks: []agentadapter.PromptBlock{{Type: "text", Text: text}}, QueuedAt: time.Now().UTC()},
		ctx:          ctx, done: make(chan struct{}), aside: true,
	}
	s.promptMu.Lock()
	if s.handoffSnapshotting {
		s.promptMu.Unlock()
		return PromptReceipt{}, errors.New("agent hand-off snapshot is in progress")
	}
	disposition, position := "queued", len(s.promptQueue)+1
	startRunner := !s.promptRunning
	if startRunner {
		disposition, position = "started", 0
		s.promptRunning, s.promptCurrent = true, prompt
	} else {
		s.promptQueue = append(s.promptQueue, prompt)
	}
	s.promptMu.Unlock()
	if startRunner {
		go s.runPromptQueue()
	}
	slog.Info("agent aside accepted", "session_id", s.ID, "aside_id", prompt.ID, "disposition", disposition, "position", position)
	return PromptReceipt{ID: prompt.ID, Disposition: disposition, Position: position, prompt: prompt}, nil
}

func (s *Session) runPromptQueue() {
	for {
		s.promptMu.Lock()
		prompt := s.promptCurrent
		s.promptMu.Unlock()
		var stopReason string
		var err error
		if !prompt.aside {
			s.beginQuietTurn(prompt.ID)
		}
		if prompt.beforeStart != nil {
			err = prompt.beforeStart(prompt.ID)
		}
		if err != nil {
			s.emitPromptQueueEvent("prompt_removed", prompt.QueuedPrompt, 0)
		} else {
			if prompt.aside {
				stopReason, err = s.executeAside(prompt.ctx, prompt.ID, prompt.Blocks)
			} else {
				s.emitPromptQueueEvent("prompt_started", prompt.QueuedPrompt, 0)
				stopReason, err = s.executePrompt(prompt.ctx, prompt.Blocks, prompt.event)
			}
			if err != nil && !errors.Is(err, errAdapterReplaced) {
				// The error event is observed by the rate-limit detector in append,
				// together with the tail of this turn's assistant text.
				payload := map[string]any{"kind": "error", "message": err.Error(), "promptId": prompt.ID}
				var authErr *agentadapter.AuthRequiredError
				if errors.As(err, &authErr) {
					s.rememberAuthMethods(authErr.Methods)
					payload["authRequired"] = true
					payload["authMethods"] = authMethodSummaries(authErr.Methods)
				}
				encoded, _ := json.Marshal(payload)
				s.emit(eventlog.Event{Kind: "error", Payload: encoded})
			}
			prompt.turnEnded.Store(true)
			if !prompt.aside {
				s.notifyTurnEnd(TurnEnd{PromptID: prompt.ID, StopReason: stopReason, Err: err})
			}
		}

		s.promptMu.Lock()
		if len(s.promptQueue) == 0 {
			s.promptCurrent = nil
			s.promptRunning = false
			s.promptMu.Unlock()
			prompt.complete(stopReason, err)
			return
		}
		s.promptCurrent = s.promptQueue[0]
		s.promptQueue = s.promptQueue[1:]
		s.promptMu.Unlock()
		prompt.complete(stopReason, err)
	}
}

func (s *Session) executeAside(ctx context.Context, id string, blocks []agentadapter.PromptBlock) (string, error) {
	if err := s.ensureAwake(ctx); err != nil {
		return "", err
	}
	s.mu.RLock()
	asides, ok := s.adapter.(agentadapter.AsideAdapter)
	s.mu.RUnlock()
	if !ok {
		return "", errors.New("this agent does not support context-isolated asides")
	}
	question := blocks[0].Text
	started := time.Now()
	slog.Info("agent aside started", "session_id", s.ID, "aside_id", id)
	payload, _ := json.Marshal(map[string]any{"kind": "aside_started", "asideId": id, "question": question})
	s.emit(eventlog.Event{Kind: "aside_started", Payload: payload})
	stopReason, err := asides.Aside(ctx, id, blocks)
	completed := map[string]any{"kind": "aside_completed", "asideId": id, "stopReason": stopReason}
	if err != nil {
		completed["error"] = err.Error()
	}
	payload, _ = json.Marshal(completed)
	s.emit(eventlog.Event{Kind: "aside_completed", Payload: payload})
	if err != nil {
		slog.Warn("agent aside failed", "session_id", s.ID, "aside_id", id, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
	} else {
		slog.Info("agent aside completed", "session_id", s.ID, "aside_id", id, "stop_reason", stopReason, "elapsed_ms", time.Since(started).Milliseconds())
	}
	return stopReason, err
}

func (s *Session) executePrompt(ctx context.Context, blocks []agentadapter.PromptBlock, override *eventlog.Event) (string, error) {
	// Wake before recording the message: whether the harness session can be
	// resumed is judged by whether the transcript already holds a prompt.
	if s.Dormant() {
		s.emitStatus(Working)
		if err := s.ensureAwake(ctx); err != nil {
			s.emitStatus(Idle)
			return "", err
		}
	}
	s.mu.Lock()
	s.active++
	epoch := s.adapterEpoch
	adapter := s.adapter
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		// SwapAdapter resets activity for the replacement. Do not let a late
		// return from the disposed adapter make the counter negative.
		if epoch == s.adapterEpoch && s.active > 0 {
			s.active--
		}
		s.mu.Unlock()
	}()
	text := ""
	for _, b := range blocks {
		if b.Type == "text" {
			text += b.Text
		}
	}
	if override != nil {
		s.emit(*override)
	} else {
		payload, _ := json.Marshal(map[string]any{"kind": "user_message", "text": text, "blocks": blocks})
		s.emit(eventlog.Event{Kind: "user_message", Payload: payload})
	}
	slog.Info("agent prompt started", "session_id", s.ID, "adapter_epoch", epoch, "blocks", len(blocks))
	outbound := flattenQuoteBlocks(blocks)
	if override == nil {
		outbound = s.WithSessionMentionNote(outbound)
	}
	outbound = s.withPromptNotes(outbound)
	outbound = s.withPaddlerNote(outbound)
	stopReason, err := adapter.Prompt(ctx, outbound)
	s.mu.RLock()
	replaced := epoch != s.adapterEpoch
	s.mu.RUnlock()
	if replaced {
		slog.Warn("agent prompt returned after adapter replacement", "session_id", s.ID, "adapter_epoch", epoch, "error", err)
		return "", errAdapterReplaced
	}
	if err != nil {
		slog.Warn("agent prompt failed", "session_id", s.ID, "adapter_epoch", epoch, "error", err)
	} else {
		slog.Info("agent prompt completed", "session_id", s.ID, "adapter_epoch", epoch, "stop_reason", stopReason)
	}
	return stopReason, err
}

// flattenQuoteBlocks converts each "quote" block (a transcript annotation) into
// a text block rendering a citation of the original text plus the user's note,
// since ACP adapters only understand text/image content. Non-quote blocks pass
// through unchanged. The caller is responsible for persisting the original,
// unflattened blocks in the user_message event; this only prepares what is
// handed to the adapter (docs/transcript-annotations.md).
func flattenQuoteBlocks(blocks []agentadapter.PromptBlock) []agentadapter.PromptBlock {
	out := make([]agentadapter.PromptBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != "quote" {
			out = append(out, b)
			continue
		}
		out = append(out, agentadapter.PromptBlock{
			Type: "text",
			Text: fmt.Sprintf("> [%s] \"%s\"\n  %s", b.Role, b.Quote, b.Comment),
		})
	}
	return out
}

// RemoveQueuedPrompt removes a prompt that has not started yet.
func (s *Session) RemoveQueuedPrompt(id string) bool {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	for i, prompt := range s.promptQueue {
		if prompt.ID != id {
			continue
		}
		s.promptQueue = append(s.promptQueue[:i], s.promptQueue[i+1:]...)
		s.promptRemovedLocked(prompt, "removed")
		return true
	}
	return false
}

// promptRemovedLocked settles a prompt someone took out of the queue. The
// caller holds promptMu.
func (s *Session) promptRemovedLocked(prompt *queuedPrompt, action string) {
	kind := "user_message"
	if prompt.aside {
		kind = "aside"
	} else if prompt.event != nil {
		kind = prompt.event.Kind
	}
	slog.Info("queued prompt removed before it started", "session_id", s.ID, "prompt_id", prompt.ID, "action", action, "kind", kind, "waited_ms", time.Since(prompt.QueuedAt).Milliseconds())
	prompt.complete("", ErrPromptRemoved)
	s.emitPromptQueueEvent("prompt_removed", prompt.QueuedPrompt, 0)
}

// ClearPromptQueue removes every prompt that has not started yet.
func (s *Session) ClearPromptQueue() int {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	prompts := s.promptQueue
	s.promptQueue = nil
	for _, prompt := range prompts {
		s.promptRemovedLocked(prompt, "cleared")
	}
	return len(prompts)
}

func (s *Session) emitPromptQueueEvent(kind string, prompt QueuedPrompt, position int) {
	fields := map[string]any{"kind": kind, "promptId": prompt.ID, "blocks": prompt.Blocks, "queuedAt": prompt.QueuedAt, "position": position}
	if kind == "prompt_queued" && prompt.Event != nil {
		fields["event"] = prompt.Event
	}
	payload, _ := json.Marshal(fields)
	s.emit(eventlog.Event{Kind: kind, Payload: payload})
}

func newPromptID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("prompt-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("prompt-%x", raw[:])
}
func (s *Session) SendInput(b []byte) error       { return s.adapter.SendInput(b) }
func (s *Session) Resize(cols, rows uint16) error { return s.adapter.Resize(cols, rows) }
func (s *Session) RespondPermission(reqID, optionID string) error {
	s.mu.Lock()
	approval := s.approvals[reqID]
	if handler := s.approvalHandlers[reqID]; handler != nil {
		if err := handler(optionID); err != nil {
			s.mu.Unlock()
			return err
		}
		delete(s.approvalHandlers, reqID)
		delete(s.approvals, reqID)
		s.mu.Unlock()
		s.permissionResolved(reqID, permissionOutcome(approval, optionID))
		s.emitStatusAfterApproval()
		return nil
	}
	adapter := s.adapter
	s.mu.Unlock()
	if err := adapter.RespondPermission(reqID, optionID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.approvals, reqID)
	s.mu.Unlock()
	s.permissionResolved(reqID, permissionOutcome(approval, optionID))
	return nil
}

// RespondElicitation answers a form raised by the agent, one of its MCP
// servers or the daemon. via names where the user answered when that was not
// this host's own UI: a federated host's ID or "telegram".
func (s *Session) RespondElicitation(reqID string, answer elicitation.Answer, via string) error {
	s.mu.Lock()
	approval, known := s.approvals[reqID]
	if known {
		if approval.Elicitation == nil {
			s.mu.Unlock()
			return fmt.Errorf("%s asks for a permission, not a form", reqID)
		}
		checked, err := approval.Elicitation.Check(answer)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		answer = checked
	}
	owned := s.elicitationAnswers[reqID]
	if owned != nil {
		delete(s.elicitationAnswers, reqID)
		delete(s.approvals, reqID)
		owned <- answer
	}
	adapter := s.adapter
	s.mu.Unlock()
	if owned == nil {
		if err := adapter.RespondElicitation(reqID, answer); err != nil {
			return err
		}
	}
	if !known {
		// A subagent's form, answered through its parent: the child records it.
		return nil
	}
	s.elicitationResolved(reqID, approval.Elicitation, answer, via)
	if owned != nil {
		s.emitStatusAfterApproval()
	}
	return nil
}

func (s *Session) elicitationResolved(reqID string, request *elicitation.Request, answer elicitation.Answer, via string) {
	resolution := map[string]string{elicitation.ActionAccept: "answered", elicitation.ActionDecline: "declined", elicitation.ActionCancel: "dismissed"}[answer.Action]
	slog.Info("elicitation answered", "session_id", s.ID, "req_id", reqID, "server", request.Server, "action", answer.Action, "via", via, "waited_ms", time.Now().UnixMilli()-request.RaisedAt)
	event := map[string]any{"kind": "elicitation_resolved", "reqId": reqID, "resolution": resolution}
	if len(answer.Content) > 0 {
		event["content"] = answer.Content
	}
	if via != "" {
		event["via"] = via
	}
	payload, err := json.Marshal(event)
	if err != nil {
		slog.Error("elicitation answer cannot be recorded", "session_id", s.ID, "req_id", reqID, "error", err)
		return
	}
	s.emit(eventlog.Event{Kind: "elicitation_resolved", Payload: payload})
}

// RequestElicitation shows a form the daemon itself holds, such as one from an
// MCP server behind the sandbox gateway, and blocks until the user answers,
// the context ends or the session closes.
func (s *Session) RequestElicitation(ctx context.Context, reqID string, request elicitation.Request) (elicitation.Answer, error) {
	answers := make(chan elicitation.Answer, 1)
	if request.RaisedAt == 0 {
		request.RaisedAt = time.Now().UnixMilli()
	}
	s.mu.Lock()
	if _, exists := s.approvals[reqID]; exists {
		s.mu.Unlock()
		return elicitation.Answer{}, fmt.Errorf("request already pending: %s", reqID)
	}
	s.elicitationAnswers[reqID] = answers
	s.mu.Unlock()
	payload, err := json.Marshal(map[string]any{
		"kind": "elicitation_request", "reqId": reqID, "toolCallId": reqID,
		"title": request.Title(), "options": []agentadapter.ApprovalOption{}, "elicitation": request,
	})
	if err != nil {
		return elicitation.Answer{}, err
	}
	slog.Info("elicitation raised", "session_id", s.ID, "req_id", reqID, "server", request.Server, "fields", len(request.Fields))
	s.emit(eventlog.Event{Kind: "elicitation_request", Payload: payload})
	select {
	case answer := <-answers:
		return answer, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-s.done:
		err = errors.New("session closed while awaiting an answer")
	}
	s.mu.Lock()
	_, pending := s.elicitationAnswers[reqID]
	delete(s.elicitationAnswers, reqID)
	delete(s.approvals, reqID)
	s.mu.Unlock()
	if pending {
		s.expireApprovals(map[string]agentadapter.Approval{reqID: {ReqID: reqID, Elicitation: &request}})
		s.emitStatusAfterApproval()
	}
	return elicitation.Answer{}, err
}

func permissionOutcome(approval agentadapter.Approval, optionID string) string {
	for _, option := range approval.Options {
		if option.OptionID != optionID {
			continue
		}
		switch option.Kind {
		case "allow_once", "allow_always":
			return "approved"
		case "reject_once", "reject_always":
			return "denied"
		}
	}
	switch optionID {
	case "allow":
		return "approved"
	case "deny":
		return "denied"
	default:
		return "answered"
	}
}

func (s *Session) permissionResolved(reqID, resolution string) {
	payload, _ := json.Marshal(map[string]string{"kind": "permission_resolved", "reqId": reqID, "resolution": resolution})
	s.emit(eventlog.Event{Kind: "permission_resolved", Payload: payload})
}

// resetApprovalsLocked drops the approvals of the agent's process and returns
// them. Daemon-owned permissions stay: their requester still waits, and gives up
// through its own context when the process it serves is gone. Daemon-owned forms
// are cancelled, because they belong to a tool call of the agent.
func (s *Session) resetApprovalsLocked() map[string]agentadapter.Approval {
	dropped := make(map[string]agentadapter.Approval)
	for id, approval := range s.approvals {
		if s.approvalHandlers[id] == nil {
			dropped[id] = approval
			delete(s.approvals, id)
		}
	}
	for _, answers := range s.elicitationAnswers {
		answers <- elicitation.Answer{Action: elicitation.ActionCancel}
	}
	clear(s.elicitationAnswers)
	return dropped
}

func (s *Session) expireApprovals(approvals map[string]agentadapter.Approval) {
	for id, approval := range approvals {
		if request := approval.Elicitation; request != nil {
			slog.Info("elicitation expired", "session_id", s.ID, "req_id", id, "server", request.Server, "waited_ms", time.Now().UnixMilli()-request.RaisedAt)
			payload, _ := json.Marshal(map[string]string{"kind": "elicitation_resolved", "reqId": id, "resolution": "expired"})
			s.emit(eventlog.Event{Kind: "elicitation_resolved", Payload: payload})
			continue
		}
		s.permissionResolved(id, "expired")
	}
}

// RequestPermission presents a daemon-owned approval through the same durable
// approvals queue used by ACP. It blocks until the user selects an option, the
// context is canceled, or the session closes. The request's ReqID must be
// unique within the session while it is pending; ToolCallID is ignored.
func (s *Session) RequestPermission(ctx context.Context, request agentadapter.Approval) (string, error) {
	reqID, options := request.ReqID, request.Options
	if reqID == "" || request.Title == "" || len(options) == 0 {
		return "", errors.New("permission request requires reqID, title, and options")
	}
	choice := make(chan string, 1)
	s.mu.Lock()
	if _, exists := s.approvals[reqID]; exists {
		s.mu.Unlock()
		return "", fmt.Errorf("permission request already pending: %s", reqID)
	}
	s.approvalHandlers[reqID] = func(optionID string) error {
		for _, option := range options {
			if option.OptionID == optionID {
				choice <- optionID
				return nil
			}
		}
		return fmt.Errorf("unknown permission option: %s", optionID)
	}
	s.mu.Unlock()
	request.ToolCallID = reqID
	payload, _ := json.Marshal(struct {
		Kind string `json:"kind"`
		agentadapter.Approval
	}{"permission_request", request})
	s.emit(eventlog.Event{Kind: "permission_request", Payload: payload})

	select {
	case optionID := <-choice:
		return optionID, nil
	case <-ctx.Done():
		s.cancelExternalApproval(reqID)
		return "", ctx.Err()
	case <-s.done:
		s.cancelExternalApproval(reqID)
		return "", errors.New("session closed while awaiting permission")
	}
}

func (s *Session) cancelExternalApproval(reqID string) {
	s.mu.Lock()
	_, pending := s.approvalHandlers[reqID]
	delete(s.approvalHandlers, reqID)
	delete(s.approvals, reqID)
	s.mu.Unlock()
	if pending {
		s.permissionResolved(reqID, "expired")
		s.emitStatusAfterApproval()
	}
}

// emitStatusAfterApproval records the status a session returns to when a
// daemon-owned approval resolves: still blocked while others are pending,
// working while a turn runs, otherwise idle. (A daemon-owned approval can be
// raised against an idle agent, for example an agent-messaging link request;
// reporting "working" there would leave the session looking busy forever.)
func (s *Session) emitStatusAfterApproval() {
	status := "working"
	s.mu.RLock()
	pending := len(s.approvals)
	active := s.active > 0
	s.mu.RUnlock()
	switch {
	case pending > 0:
		status = "blocked"
	case !active:
		status = "idle"
	}
	payload, _ := json.Marshal(map[string]any{"kind": "status", "status": status})
	s.emit(eventlog.Event{Kind: "status", Payload: payload})
}
func (s *Session) Interrupt() error {
	s.mu.RLock()
	a := s.adapter
	s.mu.RUnlock()
	if err := a.Interrupt(); err != nil {
		slog.Warn("agent interrupt failed", "session_id", s.ID, "error", err)
		return err
	}
	slog.Info("agent interrupt requested", "session_id", s.ID, "active_turn", s.ActiveTurn())
	s.mu.Lock()
	approvals := s.resetApprovalsLocked()
	s.mu.Unlock()
	s.expireApprovals(approvals)
	return nil
}

// SetMode and SetConfigOption expose ACP's live session configuration without
// making those structured-only operations part of every adapter implementation.
func (s *Session) SetMode(ctx context.Context, modeID string) error {
	if err := s.ensureAwake(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	a := s.adapter
	s.mu.RUnlock()
	configurable, ok := a.(interface {
		SetMode(context.Context, string) error
	})
	if !ok {
		return errors.New("agent does not support session modes")
	}
	return configurable.SetMode(ctx, modeID)
}

func (s *Session) SetConfigOption(ctx context.Context, configID string, value any) error {
	if err := s.ensureAwake(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	a := s.adapter
	s.mu.RUnlock()
	configurable, ok := a.(interface {
		SetConfigOption(context.Context, string, any) error
	})
	if !ok {
		return errors.New("agent does not support session config options")
	}
	return configurable.SetConfigOption(ctx, configID, value)
}

func (s *Session) SetPersistedSessionConfig(config json.RawMessage) {
	s.mu.Lock()
	s.Spec.SessionConfig = append(json.RawMessage(nil), config...)
	s.mu.Unlock()
}

// InterruptAndWait requests ACP cancellation and gives the active prompt a
// bounded window to resolve before its process is replaced during handoff.
func (s *Session) InterruptAndWait(ctx context.Context) error {
	// A terminal handoff cannot safely carry structured prompts across the ACP
	// adapter swap. Cancel the current turn and reject anything still waiting.
	s.ClearPromptQueue()
	if err := s.Interrupt(); err != nil {
		return err
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for s.promptInFlight() || s.ActiveTurn() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

func (s *Session) promptInFlight() bool {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	return s.promptRunning
}

// BeginHandoffSnapshot temporarily closes prompt admission so the registry can
// cancel any already-accepted work and take an atomic transcript snapshot.
// The returned release must be called after the cutoff history has been read.
func (s *Session) BeginHandoffSnapshot() (wasActive bool, release func()) {
	s.promptMu.Lock()
	s.handoffSnapshotting = true
	wasActive = s.promptRunning
	s.promptMu.Unlock()
	var once sync.Once
	return wasActive, func() {
		once.Do(func() {
			s.promptMu.Lock()
			s.handoffSnapshotting = false
			s.promptMu.Unlock()
		})
	}
}

// WaitForEventDrain waits until the durable event head has remained unchanged
// for quiet. It closes the small gap between a prompt settling and the adapter
// event pump flushing its final buffered update before a hand-off snapshot.
func (s *Session) WaitForEventDrain(ctx context.Context, quiet time.Duration) (int64, error) {
	if quiet <= 0 {
		return s.Log.Head(), nil
	}
	head := s.Log.Head()
	timer := time.NewTimer(quiet)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
			if next := s.Log.Head(); next != head {
				head = next
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(quiet)
			}
		case <-timer.C:
			return head, nil
		}
	}
}

func (s *Session) SetControlMode(mode string) {
	s.mu.Lock()
	s.controlMode = mode
	s.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{"kind": "control_state", "mode": mode})
	s.emit(eventlog.Event{Kind: "control_state", Payload: payload})
}

// SwapAdapter disposes the current process, starts its replacement, and keeps
// the Session/event log/listeners intact. The start callback is deliberately
// invoked after disposal so ACP and its resumable CLI never own one session at
// the same time. A caller can invoke SwapAdapter again to recover a failed start.
func (s *Session) SwapAdapter(ctx context.Context, start func() (agentadapter.Adapter, error), mode string, onExit func()) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("session: disposed")
	}
	s.adapterEpoch++
	old := s.adapter
	s.mu.Unlock()
	if err := old.Close(ctx); err != nil {
		return err
	}
	a, err := start()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.adapter = a
	s.adapterEpoch++
	epoch := s.adapterEpoch
	// Adapter-local lifecycle state must not leak across the handoff. In
	// particular, a prompt that failed to acknowledge cancellation before its
	// process was killed must not leave the replacement looking mid-turn.
	s.active = 0
	s.status = Idle
	approvals := s.resetApprovalsLocked()
	s.mu.Unlock()
	s.expireApprovals(approvals)
	if binder, ok := a.(agentadapter.EventBinder); ok {
		binder.BindEventSink(s.append)
	}
	go s.pump(a, epoch, onExit)
	s.SetControlMode(mode)
	s.emitStatusAfterApproval()
	return nil
}
func (s *Session) OnEvent(cb func(eventlog.LoggedEvent)) func() {
	s.mu.Lock()
	id := s.nextListener
	s.nextListener++
	s.listeners[id] = cb
	s.mu.Unlock()
	return func() { s.mu.Lock(); delete(s.listeners, id); s.mu.Unlock() }
}
func (s *Session) Dispose(ctx context.Context) error {
	s.disposeOnce.Do(func() {
		s.rateLimitMu.Lock()
		if s.rateLimitTimer != nil {
			s.rateLimitTimer.Stop()
			s.rateLimitTimer = nil
		}
		s.rateLimitMu.Unlock()
		s.CloseUserShell()
		s.ClearPromptQueue()
		s.mu.Lock()
		s.adapterEpoch++
		s.disposed = true
		a := s.adapter
		s.mu.Unlock()
		s.disposeErr = a.Close(ctx)
		close(s.done)
	})
	return s.disposeErr
}
func (s *Session) Done() <-chan struct{} { return s.done }

// TurnEnd describes one finished daemon-queue prompt turn.
type TurnEnd struct {
	// PromptID is the queue ID of the prompt whose turn ended (the ID in its
	// PromptReceipt).
	PromptID   string
	StopReason string
	Err        error
}

// OnTurnEnd registers cb to run after every prompt turn ends (not asides),
// before the next queued prompt starts. cb runs on the prompt-queue goroutine,
// so it may enqueue more prompts but must not block for long. The returned
// function unregisters it.
func (s *Session) OnTurnEnd(cb func(TurnEnd)) func() {
	s.mu.Lock()
	if s.turnEndListeners == nil {
		s.turnEndListeners = map[uint64]func(TurnEnd){}
	}
	id := s.nextListener
	s.nextListener++
	s.turnEndListeners[id] = cb
	s.mu.Unlock()
	return func() { s.mu.Lock(); delete(s.turnEndListeners, id); s.mu.Unlock() }
}

func (s *Session) notifyTurnEnd(end TurnEnd) {
	s.mu.RLock()
	callbacks := make([]func(TurnEnd), 0, len(s.turnEndListeners))
	for _, cb := range s.turnEndListeners {
		callbacks = append(callbacks, cb)
	}
	s.mu.RUnlock()
	for _, cb := range callbacks {
		cb(end)
	}
}
