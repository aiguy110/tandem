package wsserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

var promptCommands = commands{
	"prompt":                       {run: (*connection).handlePromptRequest},
	"steer":                        {run: (*connection).handlePromptRequest},
	"aside":                        {run: (*connection).handlePromptRequest},
	"remove_queued_prompt":         {run: (*connection).removeQueuedPrompt},
	"clear_prompt_queue":           {run: (*connection).clearPromptQueue},
	"interrupt_and_clear_queue":    {run: (*connection).interruptAndClearQueue},
	"interrupt":                    {run: (*connection).interrupt},
	"set_rate_limit_auto_continue": {run: (*connection).setRateLimitAutoContinue},
	// Waits for the parent agent to take the subagent's result.
	"subagent_send_to_parent": {run: (*connection).subagentSendToParent, lane: laneOwn},
	"permission_response":     {run: (*connection).respondPermission},
	"elicitation_response":    {run: (*connection).respondElicitation},
	// Approving a vault request runs the Bitwarden CLI, which may sync.
	"resolve_secret": {run: (*connection).resolveSecret, lane: laneOwn, remoteTimeout: within(2 * time.Minute)},
}

type promptFields struct {
	// Secret is the value a human entered for resolve_secret. Never log it.
	Secret   string `json:"secret,omitempty"`
	PromptID string `json:"promptId"`
	// IncludeQueue on steer appends the session's queued prompts.
	IncludeQueue bool   `json:"includeQueue,omitempty"`
	OptionID     string `json:"optionId"`
	// Content holds the answers of an accepted form (elicitation_response).
	Content map[string]any `json:"content,omitempty"`
	Message string         `json:"message"`
}

//wire:command prompt
type promptCommand struct {
	SessionID string                     `json:"sessionId"`
	RequestID string                     `json:"requestId,omitempty"`
	Text      string                     `json:"text,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	anyCommand
}

//wire:command steer
type steerCommand struct {
	SessionID string                     `json:"sessionId"`
	RequestID string                     `json:"requestId,omitempty"`
	Text      string                     `json:"text,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	// IncludeQueue appends the session's queued prompts.
	IncludeQueue bool `json:"includeQueue,omitempty"`
	anyCommand
}

//wire:command aside
type asideCommand struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	Text      string `json:"text"`
	anyCommand
}

//wire:command remove_queued_prompt
type removeQueuedPromptCommand struct {
	SessionID string `json:"sessionId"`
	PromptID  string `json:"promptId"`
	anyCommand
}

// Delivers text (or, without it, the child's latest reply) from a subagent
// child session to its parent and wakes the parent.
//
//wire:command subagent_send_to_parent
type subagentSendToParentCommand struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text,omitempty"`
	anyCommand
}

//wire:command set_rate_limit_auto_continue
type setRateLimitAutoContinueCommand struct {
	SessionID string `json:"sessionId"`
	Enabled   bool   `json:"enabled"`
	Message   string `json:"message,omitempty"`
	anyCommand
}

//wire:command permission_response
type permissionResponseCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	OptionID  string `json:"optionId"`
	anyCommand
}

//wire:command elicitation_response
type elicitationResponseCommand struct {
	SessionID string         `json:"sessionId"`
	ReqID     string         `json:"reqId"`
	Action    string         `json:"action" ts:"'accept' | 'decline' | 'cancel'"`
	Content   map[string]any `json:"content,omitempty" ts:"Record<string, string | number | boolean | string[]>"`
	anyCommand
}

// Answers a secret_request.
//
//wire:command resolve_secret
type resolveSecretCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	Action    string `json:"action" ts:"'approve' | 'deny'"`
	// Secret is the typed value, when the usage needs one.
	Secret string `json:"secret,omitempty"`
	anyCommand
}

func (c *connection) handlePromptRequest(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	db := c.server.opts.PromptRequests
	if m.RequestID != "" {
		if len(m.RequestID) > 128 || db == nil {
			c.commandError(m, errors.New("prompt deduplication unavailable"))
			return
		}
		payload, _ := json.Marshal([]any{m.T, m.Text, m.Blocks, m.IncludeQueue})
		hash := sha256.Sum256(payload)
		claimed, result, err := db.ClaimPromptRequest(sess.ID, m.RequestID, hex.EncodeToString(hash[:]))
		if err != nil {
			slog.Warn("prompt request claim failed", "session_id", sess.ID, "request_id", m.RequestID, "error", err)
			c.commandError(m, err)
			return
		}
		if !claimed {
			slog.Info("duplicate prompt request reconciled", "session_id", sess.ID, "request_id", m.RequestID)
			var reply hostMessage
			if err := json.Unmarshal([]byte(result), &reply); err != nil {
				c.commandError(m, err)
				return
			}
			c.sendHost(reply.answering(m.CorrID))
			return
		}
	}
	ack := ackMessage{SessionID: &sess.ID}
	blocks := m.Blocks
	if blocks == nil {
		blocks = []agentadapter.PromptBlock{{Type: "text", Text: m.Text}}
	}
	var err error
	var spawned []spawnedNewRepoSession
	if m.T != "aside" {
		// Spawn `@new-repo-session:` references before the prompt is recorded, so
		// the transcript shows the agents they became. Spawning can take many
		// seconds, so its phases stream to the sending browser meanwhile.
		reporter := &promptProgress{c: c, corrID: m.CorrID, sessionID: sess.ID}
		blocks, spawned, err = c.server.resolveNewRepoSessions(progress.With(context.Background(), reporter.report), sess, m.FederationOrigin, blocks)
		reporter.finish()
		if err == nil && m.Blocks != nil {
			m.Blocks = blocks
		}
	}
	switch {
	case err != nil:
	case m.T == "prompt":
		receipt, e := sess.EnqueuePrompt(context.Background(), blocks)
		err = e
		ack.setReceipt(receipt)
	case m.T == "aside":
		receipt, e := sess.EnqueueAside(context.Background(), m.Text)
		err = e
		ack.setReceipt(receipt)
	case m.T == "steer":
		if m.IncludeQueue {
			var cleared int
			cleared, err = sess.SteerWithQueue(context.Background(), m.Blocks)
			ack.Cleared = &cleared
		} else {
			err = sess.Steer(context.Background(), blocks)
		}
		ack.Disposition = ptr("steered")
	}
	if err != nil && len(spawned) > 0 {
		slog.Warn("prompt with @new-repo-session: references failed; closing the agents it spawned", "session_id", sess.ID, "spawned", len(spawned), "error", err)
		if msgr, ok := c.server.opts.Messaging.(newRepoSessionMessaging); ok {
			c.server.closeNewRepoSessions(msgr, spawned)
		}
	}
	if err != nil {
		ack.Error = err.Error()
	} else if c.server.opts.OnUserPrompt != nil {
		c.server.opts.OnUserPrompt(sess.ID)
	}
	if m.RequestID != "" {
		if err := savePromptReceipt(db, sess.ID, m.RequestID, ack); err != nil {
			slog.Error("prompt receipt persistence failed", "session_id", sess.ID, "request_id", m.RequestID, "error", err)
			c.commandError(m, errors.New("prompt receipt could not be saved; check the chat and queue before retrying"))
			return
		}
		slog.Info("prompt request completed", "session_id", sess.ID, "request_id", m.RequestID, "type", m.T, "failed", err != nil)
	}
	ack.CorrID = m.CorrID
	c.send(ack)
}

// savePromptReceipt records the acknowledgement that a repeated request gets.
func savePromptReceipt(db *store.Store, sessionID, requestID string, ack ackMessage) error {
	encoded, err := wire.Encode(ack, "t", ack.MessageType())
	if err != nil {
		return err
	}
	return db.CompletePromptRequest(sessionID, requestID, string(encoded))
}

// promptProgressInterval is how often a prompt's latest spawn phase is resent
// while it lasts, so the browser's ack timeout (15 s) keeps being refreshed
// through a slow phase such as an agent runtime install.
const promptProgressInterval = 5 * time.Second

// promptProgress forwards the phases of a prompt's `@new-repo-session:` spawns
// to the browser that sent it as `prompt_progress` messages correlated with the
// prompt's corrId.
type promptProgress struct {
	c         *connection
	corrID    json.RawMessage
	sessionID string

	mu      sync.Mutex
	phase   string
	done    bool
	started bool
	stop    chan struct{}
}

func (p *promptProgress) report(phase string) {
	p.mu.Lock()
	if p.done {
		// A spawned adapter may keep a context derived from the prompt's.
		p.mu.Unlock()
		return
	}
	p.phase = phase
	if !p.started {
		p.started = true
		p.stop = make(chan struct{})
		go p.heartbeat(p.stop)
	}
	p.mu.Unlock()
	slog.Info("prompt progress", "session_id", p.sessionID, "corr_id", strings.Trim(string(p.corrID), `"`), "phase", phase)
	p.send(phase)
}

func (p *promptProgress) send(phase string) {
	p.c.send(promptProgressMessage{reply: reply{CorrID: p.corrID}, sessionRef: sessionRef{p.sessionID}, Phase: phase})
}

func (p *promptProgress) heartbeat(stop <-chan struct{}) {
	ticker := time.NewTicker(promptProgressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			p.mu.Lock()
			phase := p.phase
			p.mu.Unlock()
			p.send(phase)
		}
	}
}

// finish stops reporting; it runs before the prompt's ack is sent.
func (p *promptProgress) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	if p.stop != nil {
		close(p.stop)
	}
}

func (c *connection) removeQueuedPrompt(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if m.PromptID == "" || !sess.RemoveQueuedPrompt(m.PromptID) {
		c.commandError(m, errors.New("queued prompt not found"))
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) clearPromptQueue(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	count := sess.ClearPromptQueue()
	c.send(ackMessage{reply: replyTo(m), SessionID: &sess.ID, Cleared: &count})
}

func (c *connection) interruptAndClearQueue(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	count := sess.ClearPromptQueue()
	if err := sess.Interrupt(); err != nil {
		c.commandError(m, err)
		return
	}
	c.send(ackMessage{reply: replyTo(m), SessionID: &sess.ID, Cleared: &count})
}

func (c *connection) interrupt(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if err := sess.Interrupt(); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) setRateLimitAutoContinue(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if err := sess.SetRateLimitAutoContinue(m.Enabled, m.Message); err != nil {
		slog.Warn("browser wake-up request rejected", "session_id", sess.ID, "enabled", m.Enabled, "error", err)
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
	slog.Debug("browser wake-up request acknowledged", "session_id", sess.ID, "enabled", m.Enabled, "has_queued_message", m.Message != "")
}

func (c *connection) subagentSendToParent(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	delivery, err := c.server.opts.Registry.SubagentSendToParent(context.Background(), m.SessionID, m.Text)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.send(ackMessage{reply: replyTo(m), OK: ptr(true), SessionID: &m.SessionID, Delivery: &delivery})
}

func (c *connection) respondPermission(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if err := sess.RespondPermission(m.ReqID, m.OptionID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) respondElicitation(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if err := sess.RespondElicitation(m.ReqID, elicitation.Answer{Action: m.Action, Content: m.Content}, m.FederationOrigin); err != nil {
		slog.Warn("elicitation answer refused", "session_id", sess.ID, "req_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) resolveSecret(m clientMessage) {
	if _, ok := c.requireSession(m); !ok {
		return
	}
	if c.server.opts.ResolveSecret == nil {
		c.commandError(m, errors.New("secret requests are unavailable"))
		return
	}
	if m.Action != "approve" && m.Action != "deny" {
		c.commandError(m, errors.New("action must be approve or deny"))
		return
	}
	if err := c.server.opts.ResolveSecret(m.SessionID, m.ReqID, []byte(m.Secret), m.Action == "deny"); err != nil {
		slog.Warn("resolve secret request failed", "session_id", m.SessionID, "request_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin, "err", err)
		c.commandError(m, err)
		return
	}
	slog.Info("secret request resolved by user", "session_id", m.SessionID, "request_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin)
	c.commandAck(m, m.SessionID)
}
