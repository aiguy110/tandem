package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

const messageReceived = "message_received"

// SetInboxWake wires the notification for new inbox entries. Wire it before
// starting services or accepting deliveries.
func (s *Service) SetInboxWake(wake func()) { s.inboxWake = wake }

// SetMessageObserver wires an observer for every non-system message this host
// accepts for a local session or paddler (orchestration's message_received).
// fromLocal reports that the sender is on this host. The observer must not
// block. Wire it before starting services or accepting deliveries.
func (s *Service) SetMessageObserver(observe func(env Envelope, fromLocal bool)) {
	s.accepted = observe
}

func (s *Service) admitPaddlerMessage(env Envelope, slug string, log *slog.Logger) Result {
	res, inserted := s.recordPaddlerMessage(env, slug, log)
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

func (s *Service) recordPaddlerMessage(env Envelope, slug string, log *slog.Logger) (Result, bool) {
	paddler, err := s.st.Paddler(slug)
	if err != nil {
		log.Error("paddler lookup failed for message admission", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "paddler lookup failed"), false
	}
	if paddler == nil || paddler.Status == "archived" {
		if prior := s.priorDelivery(env.ID, log); prior != nil {
			return *prior, false
		}
		return rejected(env.ID, ErrRecipientGone, "no such paddler "+slug), false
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
	item := store.PaddlerInboxItem{ID: env.ID, Slug: slug, Kind: messageReceived, Payload: string(payload)}
	inbound := store.AgentMsgInbound{
		ID: env.ID, ToSession: to, LinkID: plan.linkID, FromHost: env.From.Host, FromAgent: env.From.Agent,
		Kind: env.Kind, Status: StatusQueued, ReceivedAt: now, GrantID: env.Grant,
	}
	inserted, err := s.st.AdmitPaddlerMessage(item, inbound, obligation, env.ThreadID, env.Hop, env.RequestID, plan.closeAs, true)
	if errors.Is(err, store.ErrPaddlerInboxGone) {
		return rejected(env.ID, ErrRecipientGone, "no such paddler "+slug), false
	}
	if err != nil {
		log.Error("paddler message admission failed", "error", err)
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
		ThreadID: env.ThreadID, MessageID: env.ID, Hop: env.Hop, CreatedAt: at, GrantID: env.Grant,
	}
}

var errInboxBeforeTurn = errors.New("paddler inbox turn could not start")

// ConsumePaddlerMessage presents a claimed message as one full prompt turn.
// Only failures known to precede execution can be retried in this process.
func (s *Service) ConsumePaddlerMessage(ctx context.Context, item store.PaddlerInboxItem) (retry bool, err error) {
	var env Envelope
	if err := json.Unmarshal([]byte(item.Payload), &env); err != nil || item.Kind != messageReceived || env.ID != item.ID || env.To.Agent != PaddlerEndpointID(item.Slug) || env.Kind == KindSystem || !validKind(env.Kind) {
		return false, errors.New("invalid paddler inbox envelope")
	}
	if len(env.Attachments) > 0 {
		defer func() {
			if !retry {
				s.dropFiles(env.ID)
			}
		}()
	}
	if claimed, err := s.st.PaddlerInboxClaimed(item); err != nil || !claimed || ctx.Err() != nil {
		return true, errInboxBeforeTurn
	}
	if s.mayStart(env, slog.With("envelope_id", env.ID, "paddler", item.Slug)) != nil {
		return false, store.ErrPaddlerInboxRemoved
	}
	ids := s.paddlers()
	if ids == nil {
		return true, errInboxBeforeTurn
	}
	sess, err := ids.SessionFor(lineage.With(ctx, s.lineageSource(env)), item.Slug, item.Lane)
	if err != nil || sess == nil {
		return true, errInboxBeforeTurn
	}
	if err := s.st.SetPaddlerInboxSession(item, sess.ID); err != nil {
		slog.Warn("paddler inbox session not recorded", "event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "session_id", sess.ID, "error", err)
	}
	s.noteActingFor(sess.ID, env)
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: s.promptText(env, sess.ID)}}
	shown := env
	if len(env.Attachments) > 0 {
		var files []agentadapter.PromptBlock
		files, shown = s.withFiles(env, sess)
		blocks = append(blocks, files...)
	}
	receipt, err := sess.EnqueuePromptWithStart(ctx, blocks, func(disposition string) wire.Event {
		return messageEvent{Direction: "in", Envelope: shown, Status: disposition}
	}, func(promptID string) error {
		return s.startPaddlerTurn(ctx, item, sess, env, promptID)
	})
	if err != nil {
		return true, errInboxBeforeTurn
	}
	if _, err := receipt.Wait(ctx); err != nil {
		if errors.Is(err, errPeerLinkEnded) {
			return false, store.ErrPaddlerInboxRemoved
		}
		if errors.Is(err, errInboxBeforeTurn) || ctx.Err() != nil {
			return true, errInboxBeforeTurn
		}
		if errors.Is(err, session.ErrPromptRemoved) {
			s.messageRemoved(env)
			return false, store.ErrPaddlerInboxRemoved
		}
		return false, errors.New("paddler inbox prompt did not complete")
	}
	return false, nil
}

func (s *Service) startPaddlerTurn(ctx context.Context, item store.PaddlerInboxItem, sess *session.Session, env Envelope, promptID string) error {
	// A claim can be superseded while the session wakes or another prompt
	// is ahead of this one. Never send it to a rotated session or a paused
	// paddler.
	canStart := func() bool {
		if ctx.Err() != nil || sess.ControlMode() != session.ControlTranscript {
			return false
		}
		current, ok := s.paddlerOfSession(sess.ID)
		if !ok || current != item.Slug {
			return false
		}
		claimed, err := s.st.PaddlerInboxClaimed(item)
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
	if err := s.mayStart(env, slog.With("envelope_id", env.ID, "session_id", sess.ID)); err != nil {
		return err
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
	if err := s.st.ArmPaddlerInboxAsk(env.RequestID, env.ID, promptID); err != nil {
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
