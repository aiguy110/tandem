package wsserver

import (
	"encoding/json"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

// This file has the parts messages are made of, the acknowledgement, and the
// messages about one session. messages_host.go has the rest.

// message is part of every message. A parent that relays a child host's
// message adds the child's ID to it.
type message struct {
	HostID string `json:"hostId,omitempty"`
}

// reply is a message that may answer a command. The same message without a
// corrId is a broadcast.
type reply struct {
	message
	CorrID json.RawMessage `json:"corrId,omitempty" ts:"string"`
}

// replyTo is the reply to m.
func replyTo(m clientMessage) reply { return reply{CorrID: m.CorrID} }

// sessionRef names the session a message is about.
type sessionRef struct {
	SessionID string `json:"sessionId"`
}

func (r sessionRef) session() string { return r.SessionID }

// encodeMessage returns nil, after logging, for a message that cannot be
// encoded. agentId repeats sessionId for peers of the release before it.
func encodeMessage(v wire.Message) []byte {
	var data []byte
	var err error
	sessionID := ""
	if s, ok := v.(interface{ session() string }); ok {
		sessionID = s.session()
	}
	if sessionID != "" {
		data, err = wire.Encode(v, "t", v.MessageType(), "agentId", sessionID)
	} else {
		data, err = wire.Encode(v, "t", v.MessageType())
	}
	if err != nil {
		slog.Error("websocket message could not be encoded", "type", v.MessageType(), "session_id", sessionID, "error", err)
		return nil
	}
	return data
}

// hostMessage is a message no browser type describes: one relayed from another
// host as it came, or one that only another host reads.
type hostMessage map[string]any

// answering makes the message the reply to the command with corrID, if any.
func (m hostMessage) answering(corrID json.RawMessage) hostMessage {
	if len(corrID) > 0 {
		m["corrId"] = corrID
	}
	return m
}

func (m hostMessage) encode() []byte {
	normalizeSessionEnvelope(m)
	data, err := json.Marshal(m)
	if err != nil {
		slog.Error("host message could not be encoded", "type", m["t"], "session_id", m["sessionId"], "error", err)
		return nil
	}
	return data
}

// normalizeSessionEnvelope keeps browser and federation peers interoperable
// across the agentId -> sessionId protocol migration. sessionId is canonical;
// agentId is deliberately retained as a one-release compatibility alias.
func normalizeSessionEnvelope(envelope hostMessage) {
	sessionID, _ := envelope["sessionId"].(string)
	legacyID, _ := envelope["agentId"].(string)
	if sessionID == "" && legacyID != "" {
		envelope["sessionId"] = legacyID
		sessionID = legacyID
	}
	if sessionID != "" && legacyID == "" {
		envelope["agentId"] = sessionID
	}
}

func ptr[T any](v T) *T { return &v }

// ackMessage ends a command that has no reply of its own, and any command that
// failed.
type ackMessage struct {
	reply
	OK *bool `json:"ok,omitempty"`
	// The session the command was about or started.
	SessionID *string `json:"sessionId,omitempty"`
	// dashboard_spawn: the `@session:` reference of the new session.
	Ref   string `json:"ref,omitempty"`
	Error string `json:"error,omitempty"`
	// What became of a prompt; empty and 0 if it was refused.
	PromptID    *string `json:"promptId,omitempty"`
	Disposition *string `json:"disposition,omitempty" ts:"'started' | 'queued' | 'steered' | ''"`
	Position    *int    `json:"position,omitempty"`
	// How many queued prompts the command removed from the queue.
	Cleared *int `json:"cleared,omitempty"`
	// quick_send: the inbox item's state. dashboard_spawn:
	// 'dashboard_spawn_uncertain' if a failed launch could not be undone.
	State *string `json:"state,omitempty"`
	// subagent_send_to_parent: how the parent got the text.
	Delivery *string `json:"delivery,omitempty"`
	// The session's annotations after a command that changed them.
	Annotations []store.Annotation `json:"annotations,omitzero"`
	// quick_send: the item's ID and paddler.
	ID   string `json:"id,omitempty"`
	Slug string `json:"slug,omitempty"`
}

func (ackMessage) MessageType() string { return "ack" }

func (a ackMessage) session() string {
	if a.SessionID == nil {
		return ""
	}
	return *a.SessionID
}

func (a *ackMessage) setReceipt(r session.PromptReceipt) {
	a.PromptID, a.Disposition, a.Position = &r.ID, &r.Disposition, &r.Position
}

type pongMessage struct{ reply }

func (pongMessage) MessageType() string { return "pong" }

// loggedEvent is one entry of a session's event log.
type loggedEvent struct {
	Seq int64 `json:"seq"`
	// When the daemon recorded the event (Unix ms); older hosts omit it.
	TS    int64           `json:"ts" ts:"optional"`
	Event json.RawMessage `json:"event" ts:"SessionEvent"`
}

func newLoggedEvent(le eventlog.LoggedEvent) loggedEvent {
	return loggedEvent{Seq: le.Seq, TS: le.TS, Event: wireEvent(le.Event)}
}

type eventMessage struct {
	message
	sessionRef
	loggedEvent
}

func (eventMessage) MessageType() string { return "event" }

func newEventMessage(sessionID string, le eventlog.LoggedEvent) eventMessage {
	return eventMessage{sessionRef: sessionRef{sessionID}, loggedEvent: newLoggedEvent(le)}
}

// snapshotMessage is a session's state, to which events with a seq above its
// own apply.
type snapshotMessage struct {
	message
	sessionRef
	Seq              int64                   `json:"seq"`
	Transcript       []loggedEvent           `json:"transcript" ts:"nonnull"`
	Status           session.Status          `json:"status"`
	ControlMode      string                  `json:"controlMode" ts:"ControlMode"`
	PendingApprovals []agentadapter.Approval `json:"pendingApprovals" ts:"nonnull"`
	QueuedPrompts    []session.QueuedPrompt  `json:"queuedPrompts" ts:"nonnull"`
	Annotations      []store.Annotation      `json:"annotations" ts:"optional,nonnull"`
	// The messages with rendered audio; null if there are none.
	AudioReadySeqs []int64        `json:"audioReadySeqs" ts:"optional"`
	AudioReady     []audioClip    `json:"audioReady" ts:"optional,nonnull"`
	AudioPosition  *audioPosition `json:"audioPosition,omitempty"`
	// The transcript leaves events out (see the subscribe command's
	// transcriptTail and stateSnapshot).
	Partial bool `json:"partial,omitempty"`
}

func (snapshotMessage) MessageType() string { return "snapshot" }

// audioClip is a message's rendered audio. A duration of 0 is unknown.
type audioClip struct {
	Seq        int64 `json:"seq"`
	DurationMs int64 `json:"durationMs"`
}

// audioPosition is where playback of a session's messages stands.
type audioPosition struct {
	Seq        int64 `json:"seq"`
	PositionMs int64 `json:"positionMs"`
	UpdatedAt  int64 `json:"updatedAt"`
}

type audioPositionMessage struct {
	message
	sessionRef
	audioPosition
}

func (audioPositionMessage) MessageType() string { return "audio_position" }

// snapshotBoundary encloses the snapshot_chunks of one paged snapshot.
//
//wire:tags snapshot_start snapshot_end
type snapshotBoundary struct {
	T string `json:"-"`
	message
	sessionRef
	ReplayID string `json:"replayId"`
}

func (b snapshotBoundary) MessageType() string { return b.T }

// snapshotChunkMessage has a part of the JSON of a snapshot message.
type snapshotChunkMessage struct {
	message
	sessionRef
	ReplayID string `json:"replayId"`
	Data     string `json:"data"`
}

func (snapshotChunkMessage) MessageType() string { return "snapshot_chunk" }

type promptQueueMessage struct {
	message
	sessionRef
	QueuedPrompts []session.QueuedPrompt `json:"queuedPrompts" ts:"nonnull"`
}

func (promptQueueMessage) MessageType() string { return "prompt_queue" }

type annotationsMessage struct {
	message
	sessionRef
	Annotations []store.Annotation `json:"annotations" ts:"nonnull"`
}

func (annotationsMessage) MessageType() string { return "annotations" }

type agentClosedMessage struct {
	message
	sessionRef
}

func (agentClosedMessage) MessageType() string { return "agent_closed" }

// promptProgressMessage is a phase of the `@new-repo-session:` spawns a prompt
// asked for; resent periodically while it lasts.
type promptProgressMessage struct {
	reply
	sessionRef
	Phase string `json:"phase"`
}

func (promptProgressMessage) MessageType() string { return "prompt_progress" }

// resubscribeMessage: a remote host reconnected and dropped these
// subscriptions; subscribe again.
type resubscribeMessage struct {
	HostID     string   `json:"hostId"`
	SessionIDs []string `json:"sessionIds" ts:"nonnull"`
}

func (resubscribeMessage) MessageType() string { return "resubscribe" }

type browserFrameMessage struct {
	message
	sessionRef
	BrowserID string `json:"browserId" ts:"optional"`
	// Absent for the page, 'display' for the browser's whole display.
	Surface string                     `json:"surface,omitempty" ts:"'display'"`
	DataB64 string                     `json:"dataB64"`
	Meta    browser.ScreencastMetadata `json:"meta"`
}

func (browserFrameMessage) MessageType() string { return "browser_frame" }

type browserStateMessage struct {
	message
	sessionRef
	BrowserID    string                  `json:"browserId" ts:"optional"`
	Active       bool                    `json:"active"`
	ControlOwner browser.ControlOwner    `json:"controlOwner"`
	Dialogs      []browser.PendingDialog `json:"dialogs" ts:"optional,nonnull"`
	// An agent's browser tool call waits because the user holds control.
	AgentWaiting bool `json:"agentWaiting" ts:"optional"`
	// 'native' while the browser shows as a window on the daemon's host.
	Window           string `json:"window" ts:"optional,'native' | ''"`
	NativeAvailable  bool   `json:"nativeAvailable" ts:"optional"`
	DisplayAvailable bool   `json:"displayAvailable" ts:"optional"`
}

func (browserStateMessage) MessageType() string { return "browser_state" }

// browserPagesMessage lacks browserId and data if the host has no browsers.
type browserPagesMessage struct {
	reply
	sessionRef
	BrowserID string                `json:"browserId,omitempty"`
	Data      *browser.BrowserPages `json:"data,omitempty"`
	Error     string                `json:"error,omitempty"`
}

func (browserPagesMessage) MessageType() string { return "browser_pages" }
