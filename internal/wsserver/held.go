package wsserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/wire"
)

var heldCommands = commands{
	"hold_message":  {run: (*connection).handleHeld, background: true, parallelForward: true, logReceipt: true},
	"held_messages": {run: (*connection).handleHeld, background: true, parallelForward: true},
	"held_remove":   {run: (*connection).handleHeld, background: true, parallelForward: true, logReceipt: true},
	"held_resume":   {run: (*connection).handleHeld, background: true, parallelForward: true, logReceipt: true},
}

type heldFields struct {
	// HeldToken says which mention of a held message InviteID replaces.
	HeldToken string `json:"heldToken,omitempty"`
}

// id makes a repeat harmless. attachments and settings are for quick sends.
//
//wire:command hold_message
type holdMessageCommand struct {
	ID string `json:"id"`
	inviteAgent
	Text        string                     `json:"text,omitempty"`
	Blocks      []agentadapter.PromptBlock `json:"blocks,omitempty"`
	Attachments []quickSendAttachment      `json:"attachments,omitempty"`
	Settings    *paddler.Settings          `json:"settings,omitempty"`
	hostCommand
}

// Ties the mention heldToken to another invite, or retries a failed message.
//
//wire:command held_resume
type heldResumeCommand struct {
	ID        string `json:"id"`
	HeldToken string `json:"heldToken,omitempty"`
	InviteID  string `json:"inviteId,omitempty"`
	hostCommand
}

// Held keeps messages until the agent invites they mention are redeemed.
type Held interface {
	Hold(id, agent string, p held.Payload, uploads []orchestration.QuickSendAttachment) (held.Info, error)
	List() ([]held.Info, error)
	Remove(id string) error
	Resume(id, token, inviteID string) (held.Info, error)
}

// handleHeld serves the held-message commands (docs/ws-protocol.md, "Agent
// invites").
func (c *connection) handleHeld(m clientMessage) {
	svc := c.server.opts.Held
	if svc == nil {
		c.commandError(m, errors.New("waiting messages are unavailable on this host"))
		return
	}
	var out wire.Message
	var err error
	switch m.T {
	case "hold_message":
		var info held.Info
		info, err = c.holdMessage(svc, m)
		out = heldMessage{T: m.T, reply: replyTo(m), OK: true, Held: info}
	case "held_messages":
		var infos []held.Info
		infos, err = svc.List()
		out = heldListMessage{reply: replyTo(m), OK: true, Messages: infos}
	case "held_remove":
		err = svc.Remove(m.ID)
		out = heldRemoveMessage{reply: replyTo(m), OK: true}
	case "held_resume":
		var info held.Info
		info, err = svc.Resume(m.ID, m.HeldToken, m.InviteID)
		out = heldMessage{T: m.T, reply: replyTo(m), OK: true, Held: info}
	}
	if err != nil {
		slog.Warn("held message command failed", "type", m.T, "held_id", m.ID, "session_id", m.SessionID, "paddler", m.Slug, "grant", m.InviteID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(out)
}

func (c *connection) holdMessage(svc Held, m clientMessage) (held.Info, error) {
	p := held.Payload{Text: m.Text, Blocks: m.Blocks}
	if !quickSendIDPattern.MatchString(m.ID) {
		return held.Info{}, errors.New("id must be 1-128 letters, digits, - or _")
	}
	if m.Slug == "" {
		if m.SessionID == "" || c.server.opts.Registry.Get(m.SessionID) == nil {
			return held.Info{}, fmt.Errorf("no such agent: %s", m.SessionID)
		}
		if len(m.Attachments) > 0 || m.Settings != nil {
			return held.Info{}, errors.New("attachments and settings are for quick sends")
		}
		return svc.Hold(m.ID, m.SessionID, p, nil)
	}
	if len(m.Blocks) > 0 || strings.TrimSpace(m.Text) == "" || len(m.Text) > maxQuickSendText {
		return held.Info{}, errors.New("a quick send needs text, of at most 64 KiB")
	}
	uploads, err := quickSendFiles(m.Attachments)
	if err != nil {
		return held.Info{}, err
	}
	if m.Settings != nil {
		if c.server.opts.Paddlers == nil {
			return held.Info{}, errors.New("paddlers are unavailable")
		}
		if p.Session, err = c.server.opts.Paddlers.SessionOverrides(*m.Settings); err != nil {
			return held.Info{}, err
		}
		if m.Settings.Launch != nil {
			// The settings may have become a new launch profile.
			c.server.broadcastProfiles(m.T)
		}
	}
	return svc.Hold(m.ID, messaging.PaddlerEndpointID(m.Slug), p, uploads)
}

// PromptOnce queues a user's prompt to a session of this host as if a browser
// had sent it. A request ID that was used already is not sent again; its first
// result is returned.
func (h *Handler) PromptOnce(ctx context.Context, sessionID, requestID string, blocks []agentadapter.PromptBlock) error {
	sess := h.opts.Registry.Get(sessionID)
	if sess == nil {
		return errors.New("the session is not open")
	}
	db := h.opts.PromptRequests
	payload, _ := json.Marshal(blocks)
	hash := sha256.Sum256(payload)
	claimed, result, err := db.ClaimPromptRequest(sess.ID, requestID, hex.EncodeToString(hash[:]))
	if err != nil {
		return err
	}
	if !claimed {
		slog.Info("duplicate prompt request reconciled", "session_id", sess.ID, "request_id", requestID)
		var reply struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(result), &reply); err != nil {
			return err
		}
		if reply.Error != "" {
			return errors.New(reply.Error)
		}
		return nil
	}
	ack := ackMessage{SessionID: &sess.ID}
	blocks, spawned, err := h.resolveNewRepoSessions(ctx, sess, "", blocks)
	if err == nil {
		receipt, e := sess.EnqueuePrompt(ctx, blocks)
		err = e
		ack.setReceipt(receipt)
	}
	if err != nil {
		ack.Error = err.Error()
		if msgr, ok := h.opts.Messaging.(newRepoSessionMessaging); ok && len(spawned) > 0 {
			slog.Warn("prompt with @new-repo-session: references failed; closing the agents it spawned", "session_id", sess.ID, "spawned", len(spawned), "error", err)
			h.closeNewRepoSessions(msgr, spawned)
		}
	} else if h.opts.OnUserPrompt != nil {
		h.opts.OnUserPrompt(sess.ID)
	}
	if e := savePromptReceipt(db, sess.ID, requestID, ack); e != nil {
		slog.Error("prompt receipt persistence failed", "session_id", sess.ID, "request_id", requestID, "error", e)
	}
	slog.Info("prompt request completed", "session_id", sess.ID, "request_id", requestID, "type", "held", "failed", err != nil)
	return err
}
