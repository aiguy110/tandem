package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/httpserver"
	"github.com/aiguy110/tandem/internal/languagemodel"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/voice"
)

// openVoice sets up the voice that reads messages aloud, if it is enabled.
func (d *server) openVoice(ctx context.Context) error {
	if d.cfg.Voice.Enabled {
		languageModel, languageErr := languagemodel.New(d.cfg.LanguageModel)
		if languageErr != nil {
			return fmt.Errorf("configure language model for voice rendering: %w", languageErr)
		}
		languageModel.Calls = d.modelCalls
		speech, err := voice.New(d.cfg.Voice, languageModel)
		if err != nil {
			return fmt.Errorf("configure voice rendering: %w", err)
		}
		speech.Calls = d.modelCalls
		d.voiceRenderer = speech
	}
	d.httpOptions.Voice = d.voiceRenderer
	return nil
}

func transcriptMessageText(db *store.Store, sessionID string, seq int64) (string, error) {
	after := seq - 2
	if after < 0 {
		after = 0
	}
	rows, err := db.RangeEvents(sessionID, after)
	if err != nil {
		return "", err
	}
	start := 0
	if len(rows) > 0 && rows[0].Seq == seq-1 {
		if rows[0].Kind == "message_chunk" {
			return "", httpserver.ErrMessageNotFound
		}
		start = 1
	}
	if start >= len(rows) || rows[start].Seq != seq || rows[start].Kind != "message_chunk" {
		return "", httpserver.ErrMessageNotFound
	}
	var text strings.Builder
	for _, row := range rows[start:] {
		// Audio state changes are emitted asynchronously while an agent may
		// still be streaming its reply. They do not create a new transcript
		// row in the UI, so they must not split the text supplied to speech.
		if !messageBlockContinuation(row.Kind) {
			break
		}
		if row.Kind != "message_chunk" {
			continue
		}
		var event struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(row.Payload), &event); err != nil {
			return "", err
		}
		text.WriteString(event.Text)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", httpserver.ErrMessageNotFound
	}
	return text.String(), nil
}

// remoteMessageAudio renders one federated agent's clip on the host that owns
// its transcript. The tunnel carries browser-protocol JSON only, so the bytes
// come back base64-encoded and are decoded here for the ordinary audio route.
func remoteMessageAudio(ctx context.Context, svc *federation.Service, hostID, sessionID string, seq int64) (voice.Audio, error) {
	if svc == nil {
		return voice.Audio{}, errors.New("remote hosts are unavailable")
	}
	payload, err := json.Marshal(map[string]any{"t": "render_message_audio", "sessionId": sessionID, "seq": seq})
	if err != nil {
		return voice.Audio{}, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		return voice.Audio{}, err
	}
	var envelope struct {
		Error    string `json:"error"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return voice.Audio{}, fmt.Errorf("remote host returned invalid audio response: %w", err)
	}
	if envelope.Error != "" {
		return voice.Audio{}, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return voice.Audio{}, fmt.Errorf("remote host returned undecodable audio: %w", err)
	}
	if len(data) == 0 {
		return voice.Audio{}, errors.New("remote host returned no audio")
	}
	return voice.Audio{Data: data, MIMEType: envelope.MIMEType}, nil
}

// messageAudioCache owns all provider work and retained clips. The browser
// never receives provider credentials or performs provider requests; it only
// asks Tandem for a message's already-cached (or manually requested) audio.
type messageAudioCache struct {
	ctx      context.Context
	db       *store.Store
	renderer voice.Renderer
	mu       sync.Mutex
	flights  map[string]chan struct{}
	focuses  map[string]map[string]struct{}
	prepared map[string]struct{}
}

func newMessageAudioCache(ctx context.Context, db *store.Store, renderer voice.Renderer) *messageAudioCache {
	return &messageAudioCache{
		ctx: ctx, db: db, renderer: renderer,
		flights: make(map[string]chan struct{}), focuses: make(map[string]map[string]struct{}), prepared: make(map[string]struct{}),
	}
}

func audioKey(sessionID string, seq int64) string {
	return sessionID + "/" + strconv.FormatInt(seq, 10)
}

func (c *messageAudioCache) render(ctx context.Context, sessionID string, seq int64) (voice.Audio, error) {
	if c.renderer == nil {
		return voice.Audio{}, errors.New("voice rendering is not configured; run tandem setup")
	}
	if cached, err := c.db.MessageAudio(sessionID, seq); err != nil {
		return voice.Audio{}, err
	} else if cached != nil {
		c.backfillDuration(sessionID, seq, cached)
		slog.Info("voice clip cache hit", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(cached.SourceText)), "prepared_chars", len([]rune(cached.PreparedText)), "source_sha256", voiceTextDigest(cached.SourceText), "prepared_sha256", voiceTextDigest(cached.PreparedText))
		return voice.Audio{Data: cached.Data, MIMEType: cached.MIMEType, PreparationInstructions: cached.PreparationInstructions, PreparedText: cached.PreparedText}, nil
	}
	key := audioKey(sessionID, seq)
	c.mu.Lock()
	if done := c.flights[key]; done != nil {
		c.mu.Unlock()
		select {
		case <-done:
			return c.render(ctx, sessionID, seq)
		case <-ctx.Done():
			return voice.Audio{}, ctx.Err()
		}
	}
	done := make(chan struct{})
	c.flights[key] = done
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.flights, key); close(done); c.mu.Unlock() }()
	text, err := transcriptMessageText(c.db, sessionID, seq)
	if err != nil {
		return voice.Audio{}, err
	}
	slog.Info("voice preparation started", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(text)), "source_sha256", voiceTextDigest(text))
	audio, err := c.renderer.Render(modelcall.WithCaller(ctx, modelcall.CallerSession, sessionID), text)
	if err != nil {
		slog.Error("voice preparation failed", "session_id", sessionID, "seq", seq, "source_sha256", voiceTextDigest(text), "error", err)
		return voice.Audio{}, err
	}
	slog.Info("voice preparation completed", "session_id", sessionID, "seq", seq, "source_chars", len([]rune(text)), "prepared_chars", len([]rune(audio.PreparedText)), "source_sha256", voiceTextDigest(text), "prepared_sha256", voiceTextDigest(audio.PreparedText))
	durationMs, _ := voice.Duration(audio.MIMEType, audio.Data) // best effort; 0 means unknown
	if err := c.db.PutMessageAudio(store.MessageAudio{SessionID: sessionID, Seq: seq, MIMEType: audio.MIMEType, Data: audio.Data, DurationMs: durationMs, SourceText: text, PreparationInstructions: audio.PreparationInstructions, PreparedText: audio.PreparedText}); err != nil {
		return voice.Audio{}, err
	}
	slog.Info("voice clip persisted", "session_id", sessionID, "seq", seq, "audio_bytes", len(audio.Data), "duration_ms", durationMs, "prepared_sha256", voiceTextDigest(audio.PreparedText))
	return audio, nil
}

func voiceTextDigest(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum)
}

// backfillDuration computes and persists duration for a cached clip that
// predates duration computation (DurationMs == 0). It is a best-effort,
// read-triggered upgrade: any failure to parse or persist just leaves the
// clip's duration unknown for this read, to be retried on a later read.
func (c *messageAudioCache) backfillDuration(sessionID string, seq int64, cached *store.MessageAudio) int64 {
	if cached.DurationMs > 0 {
		return cached.DurationMs
	}
	durationMs, ok := voice.Duration(cached.MIMEType, cached.Data)
	if !ok || durationMs <= 0 {
		return 0
	}
	if err := c.db.UpdateMessageAudioDuration(sessionID, seq, durationMs); err != nil {
		return 0
	}
	cached.DurationMs = durationMs
	return durationMs
}

func (c *messageAudioCache) watch(s *session.Session) {
	s.OnEvent(func(le eventlog.LoggedEvent) {
		// An assistant message is a contiguous run of message_chunk events. It
		// becomes safe to render as soon as the agent moves on to another output
		// block; waiting for status=idle makes speech lag behind tool work (and
		// sometimes an entire long-running turn). The trailing run still waits
		// for idle, because it may continue streaming.
		if messageBlockBoundary(le.Event.Kind) || (le.Event.Kind == "status" && s.Status() == session.Idle) {
			c.prepare(s)
		}
	})
	c.prepare(s)
}

// isTurnStartEvent is a user_message, or a message from another agent (which
// starts or steers a turn just as a user message does).
func isTurnStartEvent(ev eventlog.Event) bool {
	switch ev.Kind {
	case "user_message":
		return true
	case "agent_message":
		var p struct {
			Direction string `json:"direction"`
		}
		return json.Unmarshal(ev.Payload, &p) == nil && p.Direction == "in"
	}
	return false
}

func messageBlockBoundary(kind string) bool {
	switch kind {
	case "thought_chunk", "tool_call", "tool_call_update", "compaction", "compaction_summary_chunk", "plan", "terminal_output", "permission_request", "elicitation_request", "error", "user_message", "agent_message", "session_message":
		return true
	default:
		return false
	}
}

func (c *messageAudioCache) setFocus(s *session.Session, clientID string, focused bool) {
	c.mu.Lock()
	if focused {
		clients := c.focuses[s.ID]
		if clients == nil {
			clients = make(map[string]struct{})
			c.focuses[s.ID] = clients
		}
		clients[clientID] = struct{}{}
	} else if clients := c.focuses[s.ID]; clients != nil {
		delete(clients, clientID)
		if len(clients) == 0 {
			delete(c.focuses, s.ID)
		}
	}
	c.mu.Unlock()
	if focused {
		c.prepare(s)
	}
}

func (c *messageAudioCache) focused(sessionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.focuses[sessionID]) > 0
}

func (c *messageAudioCache) readySeqs(sessionID string) []int64 {
	seqs, err := c.db.MessageAudioSeqs(sessionID)
	if err != nil {
		return nil
	}
	return seqs
}

// readyClips is readySeqs plus each clip's known duration, for the WS
// snapshot's audioReady field. It does not itself trigger backfill (that
// happens lazily off the render/HTTP audio-serving path, which already has
// the bytes in hand); rows not yet read through render carry durationMs=0.
func (c *messageAudioCache) readyClips(sessionID string) []store.MessageAudioClip {
	clips, err := c.db.MessageAudioClips(sessionID)
	if err != nil {
		return nil
	}
	return clips
}

// claimPreparation makes automatic rendering and its ready notification a
// once-per-process operation for each message. Turn completion, focus changes,
// reconnects, and multiple browser clients can all request preparation at the
// same time; render's flight map deduplicates provider work, but without this
// claim every caller would still emit a separate ready event and autoplay the
// same clip again.
func (c *messageAudioCache) claimPreparation(sessionID string, seq int64) bool {
	key := audioKey(sessionID, seq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.prepared[key]; exists {
		return false
	}
	c.prepared[key] = struct{}{}
	return true
}

func (c *messageAudioCache) releasePreparation(sessionID string, seq int64) {
	c.mu.Lock()
	delete(c.prepared, audioKey(sessionID, seq))
	c.mu.Unlock()
}

func (c *messageAudioCache) prepare(s *session.Session) {
	if c.renderer == nil {
		return
	}
	enabled, enabledAfterSeq, err := c.db.SessionAudioEnabled(s.ID)
	if err != nil || !enabled {
		return
	}
	seqs, err := turnMessageSeqs(s, c.focused(s.ID), enabledAfterSeq)
	if err != nil || len(seqs) == 0 {
		return
	}
	pending := make([]int64, 0, len(seqs))
	for _, seq := range seqs {
		if c.claimPreparation(s.ID, seq) {
			pending = append(pending, seq)
		}
	}
	if len(pending) == 0 {
		return
	}
	go func(seqs []int64) {
		for _, seq := range seqs {
			// A retained clip was already announced (snapshots list it). Browsers
			// autoplay on a live ready event, so announcing it again after a daemon
			// restart would replay a reply the user has heard.
			if cached, err := c.db.MessageAudio(s.ID, seq); err == nil && cached != nil {
				continue
			}
			emitAudioState(s, "rendering", seq, "", 0)
			if _, err := c.render(c.ctx, s.ID, seq); err != nil {
				slog.Warn("automatic reply audio failed", "session_id", s.ID, "seq", seq, "error", err)
				c.releasePreparation(s.ID, seq)
				emitAudioState(s, "error", seq, err.Error(), 0)
				continue
			}
			durationMs := int64(0)
			if cached, err := c.db.MessageAudio(s.ID, seq); err == nil && cached != nil {
				durationMs = cached.DurationMs
			}
			emitAudioState(s, "ready", seq, "", durationMs)
		}
	}(pending)
}

func turnMessageSeqs(s *session.Session, all bool, enabledAfterSeq int64) ([]int64, error) {
	history, err := s.Log.FullHistory()
	if err != nil {
		return nil, err
	}
	return completedMessageSeqs(history, all, enabledAfterSeq, s.Status() == session.Idle), nil
}

// completedMessageSeqs returns the first sequence number of each finished
// contiguous message_chunk block that was still open when audio was enabled or
// came later. A trailing block is only finished when the session is idle;
// otherwise it is still receiving streamed text. When idle, the turn's last
// message is included even if it predates enabling, so turning audio on speaks
// the reply the user is looking at.
func completedMessageSeqs(history []eventlog.LoggedEvent, all bool, enabledAfterSeq int64, idle bool) []int64 {
	start := 0
	for i := len(history) - 1; i >= 0; i-- {
		if isTurnStartEvent(history[i].Event) {
			start = i + 1
			break
		}
	}
	var seqs []int64
	var last int64 // the turn's final block, whether or not it was selected
	for i := start; i < len(history); {
		if history[i].Event.Kind != "message_chunk" {
			i++
			continue
		}
		// A following event closes this block. If there isn't one, the caller
		// must explicitly know the agent is idle before we speak it.
		end := i + 1
		for end < len(history) && messageBlockContinuation(history[end].Event.Kind) {
			end++
		}
		if end == len(history) && !idle {
			break
		}
		last = messageBlockSeq(history[i])
		if history[end-1].Seq > enabledAfterSeq {
			seqs = append(seqs, last)
		}
		i = end
	}
	if idle && last != 0 && (len(seqs) == 0 || seqs[len(seqs)-1] != last) {
		seqs = append(seqs, last)
	}
	if !all && len(seqs) > 1 {
		return seqs[len(seqs)-1:]
	}
	return seqs
}

// messageBlockSeq returns the sequence of a message's first chunk, which
// identifies its clip. History merges streamed chunks into one event that
// carries the last chunk's sequence and records the first as startSeq.
func messageBlockSeq(le eventlog.LoggedEvent) int64 {
	var payload struct {
		StartSeq int64 `json:"startSeq"`
	}
	if json.Unmarshal(le.Event.Payload, &payload) == nil && payload.StartSeq > 0 {
		return payload.StartSeq
	}
	return le.Seq
}

// messageBlockContinuation identifies events that are transparent inside a
// streamed assistant message: an earlier clip can finish, or the user can
// toggle audio, while the agent is still writing the current reply.
func messageBlockContinuation(kind string) bool {
	return kind == "message_chunk" || kind == "audio_state" || kind == "audio_preference"
}

func emitAudioState(s *session.Session, state string, seq int64, message string, durationMs int64) {
	s.Record(audioStateEvent{State: state, Seq: seq, Message: message, DurationMs: max(durationMs, 0)})
}
