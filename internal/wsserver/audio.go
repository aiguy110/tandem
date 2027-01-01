package wsserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"time"
)

var audioCommands = commands{
	"set_audio_enabled":  {run: (*connection).setAudioEnabled},
	"set_audio_focus":    {run: (*connection).setAudioFocus},
	"set_audio_position": {run: (*connection).setAudioPosition},
	// Rendering waits on a language model and a TTS provider. A federated
	// parent multiplexes every command for this host over one loopback
	// connection, so rendering inline stalls its snapshots and playback
	// commands until they time out.
	"render_message_audio": {run: (*connection).renderMessageAudio, background: true},
}

type audioFields struct {
	Focused    bool  `json:"focused"`
	PositionMs int64 `json:"positionMs"`
}

//wire:command set_audio_enabled
type setAudioEnabledCommand struct {
	SessionID string `json:"sessionId"`
	Enabled   bool   `json:"enabled"`
	anyCommand
}

//wire:command set_audio_focus
type setAudioFocusCommand struct {
	SessionID string `json:"sessionId"`
	Focused   bool   `json:"focused"`
	anyCommand
}

//wire:command set_audio_position
type setAudioPositionCommand struct {
	SessionID  string `json:"sessionId"`
	Seq        int64  `json:"seq"`
	PositionMs int64  `json:"positionMs"`
	anyCommand
}

// renderMessageAudio answers with one message's clip inline. Only a parent
// reaching a federated agent uses this path — the tunnel carries protocol JSON
// only, so the bytes ride along base64-encoded like raw_pty and browser_frame.
func (c *connection) renderMessageAudio(m clientMessage) {
	reply := func(extra hostMessage) {
		envelope := hostMessage{"t": "message_audio", "sessionId": m.SessionID, "seq": m.Seq}
		maps.Copy(envelope, extra)
		c.sendHost(envelope.answering(m.CorrID))
	}
	if m.SessionID == "" || m.Seq < 1 {
		reply(hostMessage{"error": "sessionId and seq are required"})
		return
	}
	if c.server.opts.RenderMessageAudio == nil {
		reply(hostMessage{"error": "voice rendering is not configured; run tandem setup"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	audio, err := c.server.opts.RenderMessageAudio(ctx, m.SessionID, m.Seq)
	if err != nil {
		reply(hostMessage{"error": err.Error()})
		return
	}
	reply(hostMessage{"mimeType": audio.MIMEType, "data": base64.StdEncoding.EncodeToString(audio.Data)})
}

func (c *connection) setAudioFocus(m clientMessage) {
	clientID := fmt.Sprintf("%p", c)
	c.mu.Lock()
	previous := c.audioFocusID
	if m.Focused {
		c.audioFocusID = m.SessionID
	} else if previous == m.SessionID {
		c.audioFocusID = ""
	}
	c.mu.Unlock()
	if previous != "" && previous != m.SessionID {
		_ = c.server.opts.Registry.SetAudioFocus(previous, clientID, false)
	}
	if err := c.server.opts.Registry.SetAudioFocus(m.SessionID, clientID, m.Focused); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

// broadcastAudioPosition tells every other connection subscribed to sessionID
// (never the sender — see the set_audio_position handler) where playback
// currently stands, so a second device's player can resume from the same
// spot. It never touches the store itself: the caller already wrote the
// position and hands over the exact values written, so this stays a cheap
// in-memory fan-out even though the client throttles these to roughly one
// every 5 seconds during playback.
func (h *Handler) broadcastAudioPosition(sessionID string, seq, positionMs, updatedAt int64, sender *connection) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		if c == sender {
			continue
		}
		c.mu.Lock()
		_, subscribed := c.subs[sessionID]
		c.mu.Unlock()
		if subscribed {
			c.send(audioPositionMessage{sessionRef: sessionRef{sessionID}, audioPosition: audioPosition{Seq: seq, PositionMs: positionMs, UpdatedAt: updatedAt}})
		}
	}
}

func (c *connection) setAudioEnabled(m clientMessage) {
	if err := c.server.opts.Registry.SetAudioEnabled(m.SessionID, m.Enabled); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) setAudioPosition(m clientMessage) {
	updatedAt, err := c.server.opts.Registry.SetAudioPosition(m.SessionID, m.Seq, m.PositionMs)
	if err != nil {
		c.commandError(m, err)
		return
	}
	// The sending client already knows its own position (it's the one
	// driving playback); broadcasting back to it would just fight its
	// local clock with a slightly-stale echo. Other connections watching
	// the same agent (a second device, or a background rail view) do
	// need this to keep a resumed player in sync, so they get it.
	c.server.broadcastAudioPosition(m.SessionID, m.Seq, m.PositionMs, updatedAt, c)
	c.commandAck(m, m.SessionID)
}
