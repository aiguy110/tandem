package wsserver

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

var subscriptionCommands = commands{
	// The child serves every forwarded subscription on one loopback
	// socket, one at a time. A resubscribe burst after it restarts queues
	// behind replays slowed by agent restore, well past 30s in practice.
	"subscribe":   {run: (*connection).subscribe, lane: laneSubscriptions, remoteTimeout: within(3 * time.Minute)},
	"unsubscribe": {run: (*connection).unsubscribe, lane: laneSubscriptions},
}

type subscriptionFields struct {
	Channels       []string `json:"channels"`
	PagedReplay    bool     `json:"pagedReplay,omitempty"`
	TranscriptTail int      `json:"transcriptTail,omitempty"` // > 0: light snapshot (lightTranscript)
	StateSnapshot  bool     `json:"stateSnapshot,omitempty"`  // state-only snapshot (stateTranscript); overrides transcriptTail
}

// What a subscription can select.
//
//ts:name Channel
const (
	channelTranscript = "transcript"
	channelPTY        = "pty"
	channelTerminals  = "terminals"
	channelBrowser    = "browser"
	channelStatus     = "status"
)

//wire:command subscribe
type subscribeCommand struct {
	SessionID   string   `json:"sessionId"`
	Channels    []string `json:"channels,omitempty" ts:"Channel[]"`
	SinceSeq    int64    `json:"sinceSeq,omitempty"`
	PagedReplay bool     `json:"pagedReplay,omitempty"`
	BrowserID   string   `json:"browserId,omitempty"`
	Surface     string   `json:"surface,omitempty" ts:"'display'"`
	// TranscriptTail asks for a light snapshot with this many recent events.
	TranscriptTail int `json:"transcriptTail,omitempty"`
	// StateSnapshot asks for a snapshot of the state only.
	StateSnapshot bool `json:"stateSnapshot,omitempty"`
	anyCommand
}

//wire:command unsubscribe
type unsubscribeCommand struct {
	SessionID string   `json:"sessionId"`
	Channels  []string `json:"channels,omitempty" ts:"Channel[]"`
	anyCommand
}

// replayItem is one message on the replay lane. sub, when set, counts the
// item as outstanding so that subscription's live events cannot overtake it.
type replayItem struct {
	data []byte
	sub  *subscription
}

// writeReplay writes the next replay-lane message. Replay is the
// lowest-priority control lane: bulk subscription snapshots must not delay
// command acks and live events on a slow link (e.g. a phone on a tailnet).
// One message per wake-up lets the writer re-check the higher lanes between.
func (c *connection) writeReplay() bool {
	c.replayMu.Lock()
	if len(c.replayQueue) == 0 {
		c.replayMu.Unlock()
		return true
	}
	item := c.replayQueue[0]
	c.replayQueue[0] = replayItem{}
	c.replayQueue = c.replayQueue[1:]
	more := len(c.replayQueue) > 0
	c.replayMu.Unlock()
	if more {
		c.signalReplay()
	}
	c.replayBytes.Add(-int64(len(item.data)))
	c.dequeued(item.data)
	ok := c.writeMessage(item.data, "replay")
	if item.sub != nil {
		item.sub.replayPending.Add(-1)
	}
	return ok
}

func (c *connection) signalReplay() {
	select {
	case c.replayReady <- struct{}{}:
	default:
	}
}

func (c *connection) pushReplay(sub *subscription, data []byte) {
	c.replayBytes.Add(int64(len(data)))
	c.queuedBytes.Add(int64(len(data)))
	if sub != nil {
		sub.replayPending.Add(1)
	}
	c.replayMu.Lock()
	c.replayQueue = append(c.replayQueue, replayItem{data: data, sub: sub})
	c.replayMu.Unlock()
	c.signalReplay()
}

// Replay waits for byte budget instead of disconnecting a healthy client when
// recovery produces messages faster than its connection can consume them.
func (c *connection) sendReplay(sub *subscription, value wire.Message) bool {
	data := encodeMessage(value)
	if data == nil {
		return false
	}
	for c.replayBytes.Load() > 4<<20 {
		select {
		case <-c.outDrained:
		case <-c.done:
			return false
		}
	}
	select {
	case <-c.done:
		return false
	default:
	}
	c.pushReplay(sub, data)
	return true
}

// maxLiveReplayBytes bounds the replay lane when live events pile up behind
// a replay the client is not draining; past it the client is treated as dead.
const maxLiveReplayBytes = 64 << 20

// sendLiveReplay queues a live event behind its subscription's unwritten
// replay without waiting for byte budget (live callbacks must not block).
func (c *connection) sendLiveReplay(sub *subscription, value wire.Message) bool {
	data := encodeMessage(value)
	if data == nil {
		return false
	}
	if c.replayBytes.Load()+int64(len(data)) > maxLiveReplayBytes {
		slog.Warn("websocket replay queue full", "connection_id", c.id, "session_id", sub.s.ID, "message_bytes", len(data), "replay_bytes", c.replayBytes.Load(), "queue_bytes", c.queuedBytes.Load())
		c.closeWithReason("queue_full", nil)
		return false
	}
	c.pushReplay(sub, data)
	return true
}

func (c *connection) sendSnapshot(sub *subscription, value snapshotMessage, paged bool) bool {
	if !paged {
		return c.sendReplay(sub, value)
	}
	data := encodeMessage(value)
	if data == nil {
		return false
	}
	replayID := fmt.Sprintf("%s-%d", c.id, c.replaySequence.Add(1))
	if !c.sendReplay(sub, snapshotBoundary{T: "snapshot_start", sessionRef: value.sessionRef, ReplayID: replayID}) {
		return false
	}
	// ASCII JSON escaping in each chunk preserves UTF-8 across byte boundaries.
	// Split only at rune boundaries because chunks themselves are JSON strings.
	for len(data) > 0 {
		n := min(len(data), 128<<10)
		for n < len(data) && data[n]&0xc0 == 0x80 {
			n--
		}
		if !c.sendReplay(sub, snapshotChunkMessage{sessionRef: value.sessionRef, ReplayID: replayID, Data: string(data[:n])}) {
			return false
		}
		data = data[n:]
	}
	return c.sendReplay(sub, snapshotBoundary{T: "snapshot_end", sessionRef: value.sessionRef, ReplayID: replayID})
}

var allChannels = []string{channelTranscript, channelPTY, channelTerminals, channelBrowser, channelStatus}

func makeChannels(in []string) map[string]bool {
	if len(in) == 0 {
		in = allChannels
	}
	out := map[string]bool{}
	for _, v := range in {
		for _, known := range allChannels {
			if v == known {
				out[v] = true
			}
		}
	}
	return out
}

func channelOf(kind string) string {
	switch kind {
	case "raw_pty", "shell_pty", "shell_exit":
		return "pty"
	case "terminal_output":
		return "terminals"
	case "status":
		return "status"
	default:
		return "transcript"
	}
}

type subscription struct {
	c            *connection
	s            *session.Session
	channels     map[string]bool
	mu           sync.Mutex
	initializing bool
	pending      []eventlog.LoggedEvent
	active       atomic.Bool
	unlisten     func()
	// browserStateOff is registered for every subscription (even base, no
	// screencast) so the Browser tab enables the moment the agent provisions a
	// browser, without waiting for the pane to be opened. browserFrameOff is the
	// screencast, gated on the 'browser' channel (the focus/bandwidth rule).
	browserStateOff func()
	browserFrameOff func()
	// browserID is the instance whose screencast this subscription streams.
	browserID string
	// browserSurface is "" for the page screencast or browser.DisplaySurface.
	browserSurface string
	// replayPending counts this subscription's messages still queued on the
	// connection's replay lane.
	replayPending atomic.Int64
}

func (s *subscription) wants(ev eventlog.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channels[channelOf(ev.Kind)]
}

func (s *subscription) stop() {
	if s.active.Swap(false) {
		if s.unlisten != nil {
			s.unlisten()
		}
		s.mu.Lock()
		stateOff, frameOff := s.browserStateOff, s.browserFrameOff
		s.browserStateOff, s.browserFrameOff = nil, nil
		s.mu.Unlock()
		if frameOff != nil {
			frameOff()
		}
		if stateOff != nil {
			stateOff()
		}
	}
}

func (c *connection) subscribe(m clientMessage) {
	started := time.Now()
	sess := c.server.opts.Registry.Get(m.SessionID)
	if sess == nil {
		c.send(ackMessage{reply: replyTo(m), Error: "no such agent: " + m.SessionID})
		return
	}
	viewID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(sess.ID, viewID) {
		viewID = browser.DefaultBrowserID
	}
	sub := &subscription{c: c, s: sess, channels: makeChannels(m.Channels), initializing: true, browserID: viewID, browserSurface: browserSurfaceOf(m)}
	sub.active.Store(true)
	sub.unlisten = sess.OnEvent(func(le eventlog.LoggedEvent) {
		if !sub.active.Load() {
			return
		}
		sub.mu.Lock()
		if !sub.channels[channelOf(le.Event.Kind)] {
			sub.mu.Unlock()
			return
		}
		if sub.initializing {
			sub.pending = append(sub.pending, le)
			sub.mu.Unlock()
			return
		}
		// Until this subscription's replay is on the wire, live events stay
		// on the replay lane behind it so a client never sees seq N+1 before
		// the snapshot ending at N.
		if sub.replayPending.Load() > 0 {
			c.sendLiveReplay(sub, newEventMessage(sess.ID, le))
			sub.mu.Unlock()
		} else {
			sub.mu.Unlock()
			c.send(newEventMessage(sess.ID, le))
		}
		// Status transitions (turn start/end, blocked/unblocked) are the
		// moments the workspace's git state is likely to have changed, so
		// refresh every client's agent list rather than waiting for the next
		// spawn/resume/terminal action to happen to recompute it.
		if le.Event.Kind == "status" {
			c.server.scheduleAgentsBroadcast()
		}
	})
	c.mu.Lock()
	old := c.subs[sess.ID]
	c.subs[sess.ID] = sub
	c.mu.Unlock()
	if old != nil {
		old.stop()
	}
	replay, err := sess.Log.ReplaySince(m.SinceSeq)
	if err != nil {
		sub.stop()
		c.send(ackMessage{reply: replyTo(m), SessionID: &m.SessionID, Error: err.Error()})
		return
	}
	boundary := int64(0)
	if replay.Source != eventlog.ReplaySnapshot {
		boundary = m.SinceSeq
	}
	if len(replay.Events) > 0 {
		boundary = replay.Events[len(replay.Events)-1].Seq
	}
	replayBytes := 0
	for _, le := range replay.Events {
		replayBytes += len(le.Event.Payload)
	}
	slog.Info("websocket replay started", "connection_id", c.id, "session_id", sess.ID, "source", replay.Source, "since_seq", m.SinceSeq, "boundary_seq", boundary, "events", len(replay.Events), "payload_bytes", replayBytes, "paged", m.PagedReplay)
	if replay.Source == eventlog.ReplaySnapshot {
		wanted := make([]eventlog.LoggedEvent, 0, len(replay.Events))
		for _, le := range replay.Events {
			if sub.wants(le.Event) {
				wanted = append(wanted, le)
			}
		}
		partial := false
		if m.StateSnapshot {
			before := len(wanted)
			wanted, partial = stateTranscript(wanted)
			slog.Debug("websocket state snapshot", "connection_id", c.id, "session_id", sess.ID, "events", before, "kept", len(wanted), "partial", partial)
		} else if m.TranscriptTail > 0 {
			before := len(wanted)
			wanted, partial = lightTranscript(wanted, m.TranscriptTail)
			slog.Debug("websocket light snapshot", "connection_id", c.id, "session_id", sess.ID, "tail", m.TranscriptTail, "events", before, "kept", len(wanted), "partial", partial)
		}
		transcript := make([]loggedEvent, 0, len(wanted))
		for _, le := range wanted {
			transcript = append(transcript, newLoggedEvent(le))
		}
		annotations, err := c.server.opts.Registry.ListAnnotations(sess.ID)
		if err != nil || annotations == nil {
			annotations = []store.Annotation{}
		}
		readySeqs := []int64{}
		if c.server.opts.AudioReadySeqs != nil {
			readySeqs = c.server.opts.AudioReadySeqs(sess.ID)
		}
		audioReady := []audioClip{}
		if c.server.opts.AudioReady != nil {
			for _, clip := range c.server.opts.AudioReady(sess.ID) {
				audioReady = append(audioReady, audioClip{Seq: clip.Seq, DurationMs: clip.DurationMs})
			}
		}
		snapshot := snapshotMessage{
			sessionRef: sessionRef{sess.ID}, Seq: boundary, Transcript: transcript, Partial: partial,
			Status: sess.Status(), ControlMode: sess.ControlMode(), PendingApprovals: sess.PendingApprovals(), QueuedPrompts: sess.QueuedPrompts(),
			Annotations: annotations, AudioReadySeqs: readySeqs, AudioReady: audioReady,
		}
		if pos, err := c.server.opts.Registry.AudioPosition(sess.ID); err == nil && pos != nil {
			snapshot.AudioPosition = &audioPosition{Seq: pos.Seq, PositionMs: pos.PositionMs, UpdatedAt: pos.UpdatedAt}
		}
		if !c.sendSnapshot(sub, snapshot, m.PagedReplay) {
			sub.stop()
			return
		}
	} else {
		for _, le := range replay.Events {
			if sub.wants(le.Event) {
				if !c.sendReplay(sub, newEventMessage(sess.ID, le)) {
					sub.stop()
					return
				}
			}
		}
	}
	// Queue events are durable for live replay, but waiting goroutines are not
	// resumable across a daemon restart. When queue history is in this replay,
	// end it with the daemon's authoritative current queue before releasing
	// buffered events.
	queuedPrompts := sess.QueuedPrompts()
	queueRelevant := len(queuedPrompts) > 0
	for _, le := range replay.Events {
		if le.Event.Kind == "prompt_queued" || le.Event.Kind == "prompt_started" || le.Event.Kind == "prompt_removed" {
			queueRelevant = true
			break
		}
	}
	if queueRelevant {
		if !c.sendReplay(sub, promptQueueMessage{sessionRef: sessionRef{sess.ID}, QueuedPrompts: queuedPrompts}) {
			sub.stop()
			return
		}
	}
	for {
		sub.mu.Lock()
		pending := sub.pending
		sub.pending = nil
		if len(pending) == 0 {
			sub.initializing = false
			sub.mu.Unlock()
			break
		}
		sub.mu.Unlock()
		for _, le := range pending {
			if le.Seq > boundary {
				if !c.sendReplay(sub, newEventMessage(sess.ID, le)) {
					sub.stop()
					return
				}
			}
		}
	}
	if c.server.opts.Browser != nil {
		// Browser active/owner state flows to every subscription so the Browser
		// tab enables (and survives a page refresh) as soon as the agent has a
		// browser, independent of whether this client is viewing the pane.
		offState := c.server.opts.Browser.OnSessionState(sess.ID, func(browserID string, state browser.BrowserState) {
			dialogs := state.Dialogs
			if dialogs == nil {
				dialogs = []browser.PendingDialog{}
			}
			c.send(browserStateMessage{
				sessionRef: sessionRef{sess.ID}, BrowserID: browserID, Active: state.Active, ControlOwner: state.ControlOwner,
				Dialogs: dialogs, AgentWaiting: state.AgentWaiting, Window: state.Window,
				NativeAvailable: state.NativeAvailable, DisplayAvailable: state.DisplayAvailable,
			})
		})
		sub.mu.Lock()
		active := sub.active.Load()
		if active {
			sub.browserStateOff = offState
		}
		sub.mu.Unlock()
		if !active {
			offState()
			return
		}
		// The screencast itself stays gated on the 'browser' channel (only the
		// focused, browser-viewing client streams frames).
		if sub.channels["browser"] {
			offFrames := c.addFrameListener(sess.ID, viewID, sub.browserSurface)
			sub.mu.Lock()
			active := sub.active.Load()
			if active {
				sub.browserFrameOff = offFrames
			}
			sub.mu.Unlock()
			if !active {
				offFrames()
				return
			}
		}
	}
	c.sendReplay(sub, ackMessage{reply: replyTo(m), SessionID: &m.SessionID})
	slog.Info("websocket replay completed", "connection_id", c.id, "session_id", sess.ID, "elapsed_ms", time.Since(started).Milliseconds(), "queue_bytes", c.queuedBytes.Load())
}

// lightRequestKinds pair up into open/resolved requests that the client folds
// from the whole transcript, so a light snapshot keeps every one of them.
var lightRequestKinds = map[string]bool{
	"permission_request": true, "elicitation_request": true, "elicitation_resolved": true, "takeover_request": true, "takeover_resolved": true,
	"secret_request": true, "secret_resolved": true,
	"browser_instance_request": true, "browser_instance_resolved": true,
}

// lightTranscript trims a snapshot for a session the client is not viewing:
// every request event, the latest event of each other kind (status, usage,
// capabilities, audio, ...), and the newest tail events. A client loads the
// full transcript when the session is opened. partial reports whether
// anything was dropped.
func lightTranscript(events []eventlog.LoggedEvent, tail int) ([]eventlog.LoggedEvent, bool) {
	if len(events) <= tail {
		return events, false
	}
	keep := make([]bool, len(events))
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		kind := events[i].Event.Kind
		if i >= len(events)-tail || lightRequestKinds[kind] || !seen[kind] {
			keep[i] = true
		}
		seen[kind] = true
	}
	out := make([]eventlog.LoggedEvent, 0, tail+len(seen))
	for i, le := range events {
		if keep[i] {
			out = append(out, le)
		}
	}
	return out, len(out) < len(events)
}

// stateKinds are the events a client folds into a session's rail and
// notification state (as opposed to transcript content).
// session_config and available_commands are deliberately absent: they run to
// tens of KB per session and only the open session's composer uses them.
var stateKinds = map[string]bool{
	"status": true, "usage": true, "control_state": true,
	"prompt_capabilities": true, "aside_capabilities": true, "steering_capabilities": true,
	"audio_preference": true, "audio_state": true,
	"browser_instances": true, "browser_instance_grants": true,
}

// stateTranscript trims a snapshot for a session the client is not viewing to
// what its rail and notifications need: every request event and the latest
// event of each state kind. A client loads the full transcript when the
// session is opened. partial reports whether anything was dropped.
func stateTranscript(events []eventlog.LoggedEvent) ([]eventlog.LoggedEvent, bool) {
	keep := make([]bool, len(events))
	seen := make(map[string]bool)
	kept := 0
	for i := len(events) - 1; i >= 0; i-- {
		kind := events[i].Event.Kind
		if lightRequestKinds[kind] || (stateKinds[kind] && !seen[kind]) {
			keep[i] = true
			kept++
		}
		seen[kind] = true
	}
	out := make([]eventlog.LoggedEvent, 0, kept)
	for i, le := range events {
		if keep[i] {
			out = append(out, le)
		}
	}
	return out, len(out) < len(events)
}

func (c *connection) unsubscribe(m clientMessage) {
	c.mu.Lock()
	sub := c.subs[m.SessionID]
	c.mu.Unlock()
	var frameOff func()
	stop := false
	if sub != nil && len(m.Channels) > 0 {
		sub.mu.Lock()
		removeBrowser := false
		for _, ch := range m.Channels {
			delete(sub.channels, ch)
			if ch == "browser" {
				removeBrowser = true
			}
		}
		empty := len(sub.channels) == 0
		// Dropping the 'browser' channel stops only the screencast; the tab's
		// active-state feed stays live on the remaining base subscription.
		frameOff = sub.browserFrameOff
		if removeBrowser {
			sub.browserFrameOff = nil
		}
		sub.mu.Unlock()
		if !removeBrowser {
			frameOff = nil
		}
		if empty {
			stop = true
		}
	} else if sub != nil {
		stop = true
	}
	if stop {
		c.mu.Lock()
		if c.subs[m.SessionID] == sub {
			delete(c.subs, m.SessionID)
		}
		c.mu.Unlock()
		sub.stop()
	}
	if frameOff != nil {
		frameOff()
	}
	c.send(ackMessage{reply: replyTo(m), SessionID: &m.SessionID})
}

func wireEvent(ev eventlog.Event) json.RawMessage { b, _ := ev.NormalizedJSON(); return b }
