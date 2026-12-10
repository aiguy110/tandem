package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const messageReceived = "message_received"

// SetInboxWake wires the notification for new inbox entries. Wire it before
// starting services or accepting deliveries.
func (s *Service) SetInboxWake(wake func()) { s.inboxWake = wake }

// SetMessageObserver wires an observer for every non-system message this host
// accepts for a local session or identity (orchestration's message_received).
// fromLocal reports that the sender is on this host. The observer must not
// block. Wire it before starting services or accepting deliveries.
func (s *Service) SetMessageObserver(observe func(env Envelope, fromLocal bool)) {
	s.accepted = observe
}

func (s *Service) admitIdentityMessage(env Envelope, slug string, log *slog.Logger) Result {
	res, inserted := s.recordIdentityMessage(env, slug, log)
	if inserted {
		// Notify only after committing and releasing the endpoint lock. No
		// follow-up work can turn a committed admission into a rejection.
		if s.inboxWake != nil {
			s.inboxWake()
		}
		s.summaryChanged()
	}
	return res
}

func (s *Service) recordIdentityMessage(env Envelope, slug string, log *slog.Logger) (Result, bool) {
	identity, err := s.st.Identity(slug)
	if err != nil {
		log.Error("identity lookup failed for message admission", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "identity lookup failed"), false
	}
	if identity == nil || identity.Status == "archived" {
		if prior := s.priorDelivery(env.ID, log); prior != nil {
			return *prior, false
		}
		return rejected(env.ID, ErrRecipientGone, "no such identity "+slug), false
	}
	// The transaction rechecks lifecycle; don't allocate endpoint locks
	// for unregistered addresses.
	to := env.To.Agent
	lock := s.lockFor(to)
	lock.Lock()
	defer lock.Unlock()
	if prior := s.priorDelivery(env.ID, log); prior != nil {
		return *prior, false
	}
	if s.Paused() {
		return rejected(env.ID, ErrMessagingPaused, "agent messaging is paused on this host"), false
	}
	plan, rej := s.planDelivery(env, log)
	if rej != nil {
		return *rej, false
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return rejected(env.ID, ErrInvalid, "could not encode the envelope"), false
	}
	now := ms(s.now())
	var obligation *store.AgentMsgObligation
	if env.Kind == KindAsk {
		ob := inboundObligation(env, now)
		obligation = &ob
	}
	item := store.IdentityInboxItem{ID: env.ID, Slug: slug, Kind: messageReceived, Payload: string(payload)}
	inbound := store.AgentMsgInbound{
		ID: env.ID, ToSession: to, LinkID: plan.linkID, FromHost: env.From.Host, FromAgent: env.From.Agent,
		Kind: env.Kind, Status: StatusQueued, ReceivedAt: now,
	}
	inserted, err := s.st.AdmitIdentityMessage(item, inbound, obligation, env.ThreadID, env.Hop, env.RequestID, plan.closeAs, true)
	if errors.Is(err, store.ErrIdentityInboxGone) {
		return rejected(env.ID, ErrRecipientGone, "no such identity "+slug), false
	}
	if err != nil {
		log.Error("identity message admission failed", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "could not queue the message"), false
	}
	if !inserted {
		// A direct delivery to a different endpoint may have committed the
		// same ID after our lookup. Preserve its original disposition.
		if prior := s.priorDelivery(env.ID, log); prior != nil && prior.OK() {
			return *prior, false
		}
	}
	return Result{ID: env.ID, Status: StatusQueued}, inserted
}

func inboundObligation(env Envelope, at int64) store.AgentMsgObligation {
	return store.AgentMsgObligation{
		RequestID: env.RequestID, Session: env.To.Agent, AskerHost: env.From.Host, AskerAgent: env.From.Agent, AskerName: env.From.Name,
		ThreadID: env.ThreadID, MessageID: env.ID, Hop: env.Hop, CreatedAt: at,
	}
}

var errInboxBeforeTurn = errors.New("identity inbox turn could not start")

// ConsumeIdentityMessage presents a claimed message as one full prompt turn.
// Only failures known to precede execution can be retried in this process.
func (s *Service) ConsumeIdentityMessage(ctx context.Context, item store.IdentityInboxItem) (bool, error) {
	var env Envelope
	if err := json.Unmarshal([]byte(item.Payload), &env); err != nil || item.Kind != messageReceived || env.ID != item.ID || env.To.Agent != IdentityEndpointID(item.Slug) || env.Kind == KindSystem || !validKind(env.Kind) {
		return false, errors.New("invalid identity inbox envelope")
	}
	if claimed, err := s.st.IdentityInboxClaimed(item); err != nil || !claimed || ctx.Err() != nil {
		return true, errInboxBeforeTurn
	}
	ids := s.identities()
	if ids == nil {
		return true, errInboxBeforeTurn
	}
	sess, err := ids.WakePrimary(ctx, item.Slug)
	if err != nil || sess == nil {
		return true, errInboxBeforeTurn
	}
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: s.promptText(env)}}
	receipt, err := sess.EnqueuePromptWithStart(ctx, blocks, func(disposition string) eventlog.Event {
		return agentMessageEvent("in", env, disposition, "")
	}, func(promptID string) error {
		return s.startIdentityTurn(ctx, item, sess, env, promptID)
	})
	if err != nil {
		return true, errInboxBeforeTurn
	}
	if _, err := receipt.Wait(ctx); err != nil {
		if errors.Is(err, errInboxBeforeTurn) || ctx.Err() != nil {
			return true, errInboxBeforeTurn
		}
		return false, errors.New("identity inbox prompt did not complete")
	}
	return false, nil
}

func (s *Service) startIdentityTurn(ctx context.Context, item store.IdentityInboxItem, sess *session.Session, env Envelope, promptID string) error {
	// A claim can be superseded while the primary wakes or another prompt
	// is ahead of this one. Never send it to a rotated or paused primary.
	canStart := func() bool {
		if ctx.Err() != nil || sess.ControlMode() != "transcript" {
			return false
		}
		current, ok := s.identityOfPrimary(sess.ID)
		if !ok || current != item.Slug {
			return false
		}
		claimed, err := s.st.IdentityInboxClaimed(item)
		return err == nil && claimed
	}
	if !canStart() {
		return errInboxBeforeTurn
	}
	if sess.Dormant() {
		if err := sess.Wake(ctx); err != nil || !canStart() {
			return errInboxBeforeTurn
		}
	}
	if env.Kind != KindAsk {
		return nil
	}
	// Arm before the agent can answer, under the same lock that serializes
	// turn-end reminders. Neither this lock nor the endpoint's admission
	// lock is held while the turn runs.
	lock := s.lockFor(sess.ID)
	lock.Lock()
	defer lock.Unlock()
	if s.inboxAskExpired(env) {
		s.closeObligation(env.RequestID)
		return nil
	}
	if err := s.st.ArmIdentityInboxAsk(env.RequestID, env.ID, promptID); err != nil {
		return errInboxBeforeTurn
	}
	s.summaryChanged()
	return nil
}

func (s *Service) inboxAskExpired(env Envelope) bool {
	if env.From.Host == s.selfID() {
		// The local asker has the exact (unrounded) authoritative deadline.
		if req, err := s.st.AgentMsgRequest(env.RequestID); err == nil && req != nil && req.MessageID == env.ID {
			return req.Status != "open" || req.Deadline <= ms(s.now())
		}
	}
	// On remote asks the sender still enforces its own request. Its envelope
	// also tells us when not to arm a reminder after a long wait here.
	sent, err := time.Parse(time.RFC3339, env.SentAt)
	if err != nil {
		return false
	}
	seconds := env.TimeoutSec
	if seconds <= 0 {
		seconds = DefaultAskTimeoutSec
	}
	return !s.now().Before(sent.Add(time.Duration(min(seconds, MaxAskTimeoutSec)) * time.Second))
}
