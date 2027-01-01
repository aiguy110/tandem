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
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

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
