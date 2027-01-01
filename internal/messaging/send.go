package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// SendResult is what the agent-facing send/ask/reply/decline tools return.
type SendResult struct {
	// Ref is the recipient: for send/ask the agent addressed, for reply/decline
	// the agent that asked.
	Ref       string `json:"ref,omitempty"`
	ID        string `json:"id"`
	ThreadID  string `json:"threadId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	Status    string `json:"status"`
	// Note tells the agent something about how its reference resolved,
	// e.g. that the paddler it named was renamed.
	Note string `json:"note,omitempty"`
}

// renameNote explains a paddler reference that resolved by a former slug.
func renameNote(to, ref string) string {
	kind, _, slug, ok := parseRef(to)
	if !ok || kind != refPaddler || ref == "" {
		return ""
	}
	resolvedKind, _, current, ok := parseRef(ref)
	if !ok || resolvedKind != refPaddler || strings.EqualFold(current, slug) {
		return ""
	}
	return fmt.Sprintf("paddler %q was renamed to %q; use %s from now on", slug, current, ref)
}

func (s *Service) liveSession(sessionID string) (*session.Session, error) {
	sess := s.opts.Sessions.Get(sessionID)
	if sess == nil {
		if _, ok := s.scriptRun(sessionID); ok {
			return nil, scriptOnly(sessionID)
		}
		return nil, &Rejection{Code: ErrInvalid, Message: "unknown calling agent " + sessionID}
	}
	return sess, nil
}

// Send sends a message from a local agent. While the recipient has an ask
// open with the sender, the message answers it: it goes as a reply, which
// needs no link of its own (so it also reaches hosts that grant no reverse
// link). Any further message is an ordinary send over the link.
func (s *Service) Send(ctx context.Context, sessionID, to, body, threadID string) (SendResult, error) {
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return SendResult{}, err
	}
	dest, err := s.resolve(ctx, sess, to)
	if err != nil {
		// An asker on a host this host has no federation entry for (one-way
		// federation) is not resolvable, but its open ask is still answerable.
		ob := s.openObligationNamed(sess.ID, to)
		if ob == nil {
			return SendResult{}, err
		}
		dest = Address{Host: ob.AskerHost, Agent: ob.AskerAgent, Name: ob.AskerName}
	}
	if ob := s.openObligationFrom(sess.ID, dest); ob != nil {
		res, err := s.answer(ctx, sessionID, ob.RequestID, KindReply, body, false)
		var rej *Rejection
		if err == nil || !errors.As(err, &rej) || rej.Code != ErrUnknownRequest {
			if err == nil {
				s.closeObligationsFrom(ob.Session, dest)
			}
			return res, err
		}
		// The asker stopped waiting (timed out); deliver it as a plain message.
		slog.Info("agent answer to a closed ask; sending as a message instead", "session_id", sess.ID, "request_id", ob.RequestID)
	}
	threadID, hop := s.nextThread(sess.ID, threadID)
	from := s.senderAddress(sess, dest)
	env := Envelope{ThreadID: threadID, Kind: KindSend, From: from, To: dest, Body: body, Hop: hop}
	res, err := s.sendFrom(ctx, sess, env)
	if err != nil {
		return SendResult{}, err
	}
	s.closeObligationsFrom(from.Agent, dest)
	return SendResult{Ref: s.Ref(dest), ID: res.ID, ThreadID: threadID, Status: res.Status}, nil
}

// SendMessage is the agent-facing messages_send: Send, or with expectsReply
// an ask (tracked as waitingOn, with a timeout). An ask needs a link to the
// recipient; without one it still answers an ask the recipient has open,
// as a reply.
//
// With progress the message is an interim update on an ask the recipient has
// open with the sender: it travels tied to that ask, like an answer, but
// leaves it open on both sides.
func (s *Service) SendMessage(ctx context.Context, sessionID, to, body, threadID string, expectsReply, progress bool, timeoutMinutes int) (SendResult, error) {
	res, err := s.sendMessage(ctx, sessionID, to, body, threadID, expectsReply, progress, timeoutMinutes)
	if err == nil {
		res.Note = renameNote(to, res.Ref)
	}
	return res, err
}

func (s *Service) sendMessage(ctx context.Context, sessionID, to, body, threadID string, expectsReply, progress bool, timeoutMinutes int) (SendResult, error) {
	if s.opts.Sessions.Get(sessionID) == nil {
		if slug, ok := s.scriptRun(sessionID); ok {
			return s.scriptSend(ctx, sessionID, slug, to, body, threadID, expectsReply, progress)
		}
	}
	if progress {
		if expectsReply {
			return SendResult{}, &Rejection{Code: ErrInvalid, Message: "progress and expectsReply cannot be combined: a progress update answers an ask, it does not open one"}
		}
		return s.sendProgress(ctx, sessionID, to, body)
	}
	if !expectsReply {
		return s.Send(ctx, sessionID, to, body, threadID)
	}
	// A message to an agent with an ask open answers it (see Send), even when
	// its host is not in this host's federation view.
	if sess, err := s.liveSession(sessionID); err == nil {
		dest, rerr := s.resolve(ctx, sess, to)
		if (rerr == nil && s.openObligationFrom(sess.ID, dest) != nil) || (rerr != nil && s.openObligationNamed(sess.ID, to) != nil) {
			return s.Send(ctx, sessionID, to, body, threadID)
		}
	}
	res, err := s.AskInThread(ctx, sessionID, to, body, threadID, timeoutMinutes)
	var rej *Rejection
	if err == nil || !errors.As(err, &rej) || rej.Code != ErrNoLink {
		return res, err
	}
	sess, serr := s.liveSession(sessionID)
	if serr != nil {
		return SendResult{}, err
	}
	dest, rerr := s.resolve(ctx, sess, to)
	if rerr != nil || s.openObligationFrom(sess.ID, dest) == nil {
		return SendResult{}, err
	}
	slog.Info("agent ask without a link answers an open ask instead", "session_id", sess.ID, "to", dest.String())
	return s.Send(ctx, sessionID, to, body, threadID)
}

// sendProgress sends body as a progress update on the oldest ask the
// recipient has open with the calling agent.
func (s *Service) sendProgress(ctx context.Context, sessionID, to, body string) (SendResult, error) {
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return SendResult{}, err
	}
	var ob *store.AgentMsgObligation
	if dest, rerr := s.resolve(ctx, sess, to); rerr == nil {
		ob = s.openObligationFrom(sess.ID, dest)
	} else {
		ob = s.openObligationNamed(sess.ID, to)
	}
	if ob == nil {
		slog.Warn("agent progress update rejected: no open ask", "session_id", sess.ID, "to", to)
		return SendResult{}, &Rejection{Code: ErrInvalid, Message: "progress is only for an update on an ask " + to + " has open with you; it has none, so send a normal message"}
	}
	return s.answer(ctx, sessionID, ob.RequestID, KindReply, body, true)
}

// openObligationFrom returns the oldest ask peer has open with a local
// session, or nil.
func (s *Service) openObligationFrom(sessionID string, peer Address) *store.AgentMsgObligation {
	obs, err := s.sessionObligations(sessionID)
	if err != nil {
		slog.Warn("agent obligation lookup failed", "session_id", sessionID, "error", err)
		return nil
	}
	for _, ob := range obs {
		if ob.AskerHost == peer.Host && ob.AskerAgent == peer.Agent {
			return &ob
		}
	}
	return nil
}

// openObligationNamed returns the oldest open ask whose asker the recipient
// string to names, matched against the obligation itself rather than the
// federation view. Nil when none matches.
func (s *Service) openObligationNamed(sessionID, to string) *store.AgentMsgObligation {
	sel, ok := parsePeerSel(to)
	if !ok {
		return nil
	}
	obs, err := s.sessionObligations(sessionID)
	if err != nil {
		slog.Warn("agent obligation lookup failed", "session_id", sessionID, "error", err)
		return nil
	}
	names := s.hostNames()
	for _, ob := range obs {
		if sel.names(names, Address{Host: ob.AskerHost, Agent: ob.AskerAgent, Name: ob.AskerName}) {
			return &ob
		}
	}
	return nil
}

// closeObligationsFrom closes every ask peer has open with the sending
// endpoint: the asker's host stops waiting on any message from this address.
func (s *Service) closeObligationsFrom(sessionID string, peer Address) {
	closed, err := s.st.CloseAgentMsgObligationsFrom(sessionID, peer.Host, peer.Agent, ms(s.now()))
	if err != nil {
		slog.Warn("agent peer obligations could not be closed", "session_id", sessionID, "peer", peer.String(), "error", err)
	} else if closed {
		slog.Info("agent peer obligations closed", "session_id", sessionID, "peer", peer.String())
		s.summaryChanged()
	}
}

// Ask sends a message that expects an answer and returns immediately; the
// answer arrives later as an ordinary inbound message. timeoutMinutes <= 0
// means the default.
func (s *Service) Ask(ctx context.Context, sessionID, to, body string, timeoutMinutes int) (SendResult, error) {
	return s.AskInThread(ctx, sessionID, to, body, "", timeoutMinutes)
}

// AskInThread is Ask continuing threadID ("" starts a new thread).
func (s *Service) AskInThread(ctx context.Context, sessionID, to, body, threadID string, timeoutMinutes int) (SendResult, error) {
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return SendResult{}, err
	}
	dest, err := s.resolve(ctx, sess, to)
	if err != nil {
		return SendResult{}, err
	}
	timeoutSec := DefaultAskTimeoutSec
	if timeoutMinutes > 0 {
		timeoutSec = timeoutMinutes * 60
	}
	if timeoutSec > MaxAskTimeoutSec {
		timeoutSec = MaxAskTimeoutSec
	}
	threadID, hop := s.nextThread(sess.ID, threadID)
	from := s.senderAddress(sess, dest)
	env := Envelope{ThreadID: threadID, Kind: KindAsk, RequestID: newID("req_"), From: from, To: dest, Body: body, Hop: hop, TimeoutSec: timeoutSec}
	res, err := s.sendFrom(ctx, sess, env)
	if err != nil {
		return SendResult{}, err
	}
	s.closeObligationsFrom(from.Agent, dest)
	return SendResult{Ref: s.Ref(dest), ID: res.ID, ThreadID: env.ThreadID, RequestID: env.RequestID, Status: res.Status}, nil
}

func (s *Service) nextThread(sessionID, threadID string) (string, int) {
	if threadID == "" {
		return newID("thr_"), 0
	}
	hop := 0
	for _, id := range s.endpointIDs(sessionID) {
		if known, ok, err := s.st.AgentMsgThreadHop(id, threadID); err != nil {
			slog.Warn("agent thread hop lookup failed", "endpoint", id, "thread_id", threadID, "error", err)
		} else if ok {
			hop = max(hop, known+1)
		}
	}
	return threadID, hop
}

// Reply answers an inbound ask.
func (s *Service) Reply(ctx context.Context, sessionID, requestID, body string) (SendResult, error) {
	return s.answer(ctx, sessionID, requestID, KindReply, body, false)
}

// Decline refuses an inbound ask, with a reason.
func (s *Service) Decline(ctx context.Context, sessionID, requestID, reason string) (SendResult, error) {
	return s.answer(ctx, sessionID, requestID, KindDecline, reason, false)
}

// answer sends a reply or decline to an inbound ask and closes it; with
// progress it sends an interim reply and the ask stays open.
func (s *Service) answer(ctx context.Context, sessionID, requestID, kind, body string, progress bool) (SendResult, error) {
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return SendResult{}, err
	}
	ob, err := s.st.AgentMsgObligation(requestID)
	if err != nil {
		return SendResult{}, &Rejection{Code: ErrHostUnreachable, Message: "request lookup failed"}
	}
	if ob == nil || ob.Status != "open" || (ob.Session != sess.ID && ob.Session != s.endpointOf(sess.ID)) {
		return SendResult{}, &Rejection{Code: ErrUnknownRequest, Message: "you have no open request " + requestID + " to answer"}
	}
	env := Envelope{
		ThreadID: ob.ThreadID, Kind: kind, RequestID: requestID, Hop: ob.Hop + 1, Body: body, Progress: progress,
		From: s.addressFor(sess, ob.Session), To: Address{Host: ob.AskerHost, Agent: ob.AskerAgent, Name: ob.AskerName},
		Grant: ob.GrantID,
	}
	res, err := s.sendFrom(ctx, sess, env)
	if err != nil {
		var rej *Rejection
		if errors.As(err, &rej) && answerRejectionFinal(rej.Code) && !(ob.GrantID != "" && rej.Code == ErrBudgetExceeded) {
			s.closeObligation(requestID)
		} else {
			slog.Info("agent answer rejected; request stays open for a retry", "session_id", sess.ID, "request_id", requestID, "error", err)
		}
		return SendResult{}, err
	}
	if progress {
		// The agent has acknowledged the ask, which is what the reminder
		// asks for; it would otherwise still fire when this turn ends.
		if err := s.st.RemindAgentMsgObligation(requestID, ""); err != nil {
			slog.Error("agent obligation acknowledgement record failed", "request_id", requestID, "error", err)
		}
		slog.Info("agent progress update sent; request stays open", "session_id", sess.ID, "request_id", requestID)
	} else {
		s.closeObligation(requestID)
	}
	return SendResult{Ref: s.Ref(env.To), ID: res.ID, ThreadID: ob.ThreadID, RequestID: requestID, Status: res.Status}, nil
}

// answerRejectionFinal reports whether a rejected reply or decline means the
// asker can never be answered (it timed out, is gone, or refuses), so the
// obligation should close. A mistake in the answer itself (bad arguments), the
// kill switch, or a local or transient failure leaves it open: the agent can
// correct and retry, and the reminder and no_reply decline still apply.
func answerRejectionFinal(code string) bool {
	switch code {
	case ErrInvalid, ErrMessagingPaused, ErrHostUnreachable, ErrRecipientUnavailable:
		return false
	}
	return true
}

// closeObligation closes an inbound ask once it has been answered (or can no
// longer be).
func (s *Service) closeObligation(requestID string) {
	closed, err := s.st.CloseAgentMsgObligation(requestID, ms(s.now()))
	if err != nil {
		slog.Error("agent obligation close failed", "request_id", requestID, "error", err)
		return
	}
	if closed {
		slog.Info("agent obligation closed", "request_id", requestID)
		s.summaryChanged()
	}
}

// sendFrom completes env (id, timestamp), sends it, records the
// sender's transcript event, and registers the open request for an ask. A
// rejection is returned as a *Rejection error.
func (s *Service) sendFrom(ctx context.Context, sess *session.Session, env Envelope) (Result, error) {
	env.ID = newID("msg_")
	env.SentAt = s.now().UTC().Format(time.RFC3339)
	env.People = s.actingFor(sess.ID, env.ThreadID)
	env.FromSession = sess.ID
	log := slog.With("envelope_id", env.ID, "kind", env.Kind, "from", env.From.String(), "to", env.To.String(), "body_bytes", len(env.Body), "request_id", env.RequestID, "people", strings.Join(env.People, ","))
	reject := func(code, msg string) (Result, error) {
		log.Warn("agent message not sent", "code", code, "detail", msg)
		sess.Record(messageEvent{Direction: "out", Envelope: env, Status: StatusRejected, Error: code})
		return Result{}, &Rejection{Code: code, Message: msg}
	}
	if s.selfID() == "" {
		return reject(ErrHostUnreachable, "this host has no federation identity yet")
	}
	if s.Paused() {
		return reject(ErrMessagingPaused, "agent messaging is paused on this host")
	}
	if strings.TrimSpace(env.Body) == "" {
		return reject(ErrInvalid, "body is required: put the message text in the body argument")
	}
	if len(env.Body) > MaxBodyBytes {
		return reject(ErrInvalid, fmt.Sprintf("body exceeds %d bytes", MaxBodyBytes))
	}
	if env.To.Same(env.From) || (env.To.Host == env.From.Host && env.To.Agent == sess.ID) {
		return reject(ErrInvalid, "an agent cannot message itself")
	}
	if (env.Kind == KindSend || env.Kind == KindAsk) && env.To.Host == "" {
		return reject(ErrInvalid, "recipient host is required")
	}
	if rej := s.routePeer(&env); rej != nil {
		return reject(rej.Code, rej.Message)
	}
	// A reply on this thread must reach this session of a per-thread
	// paddler, and the open ask is shown on the session holding the thread;
	// record it before the ask is summarized or can be answered.
	if _, ok := paddlerSlug(env.From.Agent); ok && env.ThreadID != "" {
		if ids := s.paddlers(); ids != nil {
			ids.NoteThread(sess.ID, env.ThreadID)
		}
	}
	if env.Kind == KindAsk {
		now := s.now()
		req := store.AgentMsgRequest{
			RequestID: env.RequestID, Session: env.From.Agent, ToHost: env.To.Host, ToAgent: env.To.Agent, ToName: env.To.Name,
			ThreadID: env.ThreadID, MessageID: env.ID, Status: "open", TimeoutSec: env.TimeoutSec,
			CreatedAt: ms(now), Deadline: ms(now.Add(time.Duration(env.TimeoutSec) * time.Second)), GrantID: env.Grant,
		}
		if err := s.st.AddAgentMsgRequest(req); err != nil {
			log.Error("agent request record failed", "error", err)
			return reject(ErrHostUnreachable, "could not record the request")
		}
		s.summaryChanged()
		// An answer may only ever come by pull; start looking for it.
		s.kickPull(false)
	}
	s.noteSentHop(env, log)
	res := s.dispatch(ctx, env, sess.ID)
	if !res.OK() {
		if env.Kind == KindAsk {
			s.closeRequest(env.RequestID, "closed")
		}
		return reject(res.Error, firstNonEmpty(res.Message, res.Error))
	}
	log.Info("agent message sent", "status", res.Status)
	sess.Record(messageEvent{Direction: "out", Envelope: env, Status: res.Status})
	return res, nil
}

// noteSentHop records the thread hop of a message about to be sent. Hop 0
// opens the thread, which tells answers on it from requests (LineageRequest).
func (s *Service) noteSentHop(env Envelope, log *slog.Logger) {
	var err error
	if env.Hop == 0 {
		err = s.st.OpenAgentMsgThread(env.From.Agent, env.ThreadID)
	} else {
		err = s.st.NoteAgentMsgThreadHop(env.From.Agent, env.ThreadID, env.Hop)
	}
	if err != nil {
		log.Warn("agent thread hop record failed", "error", err)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// dispatch sends env to its recipient: straight to the local router when the
// recipient is on this host (federation is never involved), through the
// outbox otherwise. fromSession is the sending session ("" for daemon
// notices), used to report later status changes.
func (s *Service) dispatch(ctx context.Context, env Envelope, fromSession string) Result {
	if env.To.Host == s.selfID() {
		return s.Deliver(ctx, "", env)
	}
	if rej := s.routePeer(&env); rej != nil {
		return rejected(env.ID, rej.Code, rej.Message)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return rejected(env.ID, ErrInvalid, err.Error())
	}
	row := store.AgentMsgOutbox{
		ID: env.ID, FromSession: fromSession, ToHost: env.To.Host, ToAgent: env.To.Agent, Kind: env.Kind,
		RequestID: env.RequestID, Envelope: string(raw), Status: "pending", CreatedAt: ms(s.now()), NextAttemptAt: ms(s.now()), GrantID: env.Grant,
	}
	if err := s.st.AddAgentMsgOutbox(row); err != nil {
		slog.Error("agent outbox persist failed", "envelope_id", env.ID, "error", err)
		return rejected(env.ID, ErrHostUnreachable, "could not persist the message")
	}
	return s.attempt(ctx, row, env)
}

// dispatchAsync is dispatch off the caller's goroutine, for daemon-generated
// envelopes sent from callbacks that must not block.
func (s *Service) dispatchAsync(env Envelope, fromSession string) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		res := s.dispatch(s.ctx, env, fromSession)
		if !res.OK() {
			slog.Warn("agent daemon-generated message rejected", "envelope_id", env.ID, "kind", env.Kind, "to", env.To.String(), "code", res.Error, "detail", res.Message)
		}
	}()
}

// holdForPull reports whether a federation access denial of an envelope of
// this kind is non-terminal. A reply, decline or system notice answers a
// request the other host itself made, so the other host holds rights on this
// one even when this one holds none on it: the envelope waits in the outbox to
// be pulled (agent_message_pull) instead of failing.
func holdForPull(kind string) bool {
	return kind == KindReply || kind == KindDecline || kind == KindSystem
}

// linkedBack reports whether env (a send or ask) goes to an agent that holds
// a link to its sender here. Links are granted in both directions, so the
// recipient's host holds the reverse link and pulls the envelope even when
// this host has no federation rights there.
func (s *Service) linkedBack(env Envelope) bool {
	if env.Kind != KindSend && env.Kind != KindAsk {
		return false
	}
	link, err := s.st.AgentMsgLink(env.To.Host, env.To.Agent, env.From.Agent)
	return err == nil && link != nil
}

// attempt tries to deliver one outbox row to its remote host. A transport
// failure leaves it pending (to be retried or pulled); a policy rejection is
// terminal, except that a federation access denial of a reply, decline or
// system notice is held for the other host to pull.
func (s *Service) attempt(ctx context.Context, row store.AgentMsgOutbox, env Envelope) Result {
	log := slog.With("envelope_id", env.ID, "kind", env.Kind, "to", env.To.String(), "attempt", row.Attempts+1)
	if s.Paused() {
		// Held, not failed: the kill switch must not consume retries.
		log.Info("agent outbox attempt skipped: messaging paused")
		return Result{ID: env.ID, Status: StatusPending}
	}
	res, fedDenied, err := s.callRemote(ctx, env)
	now := s.now()
	hold := func(reason string) Result {
		attempts := row.Attempts + 1
		next := now.Add(outboxRetryInterval)
		if uerr := s.st.UpdateAgentMsgOutbox(env.ID, "pending", "", reason, attempts, ms(next)); uerr != nil {
			log.Error("agent outbox update failed", "error", uerr)
		}
		// The first failure is the news; later retries of the same hold are
		// routine.
		level := slog.LevelInfo
		if row.Attempts == 0 {
			level = slog.LevelWarn
		}
		log.Log(context.Background(), level, "agent message not pushed; held for pull and retry", "host_id", env.To.Host, "envelope_id", env.ID, "kind", env.Kind, "reason", reason, "next_attempt", next.Format(time.RFC3339))
		return Result{ID: env.ID, Status: StatusPending}
	}
	if err != nil {
		return hold(err.Error())
	}
	if !res.OK() {
		if fedDenied && (holdForPull(env.Kind) || s.linkedBack(env)) {
			return hold(firstNonEmpty(res.Message, res.Error))
		}
		if uerr := s.st.UpdateAgentMsgOutbox(env.ID, "failed", "", res.Error, row.Attempts+1, ms(now)); uerr != nil {
			log.Error("agent outbox update failed", "error", uerr)
		}
		log.Warn("agent message rejected by recipient host", "code", res.Error, "detail", res.Message)
		return res
	}
	if uerr := s.st.UpdateAgentMsgOutbox(env.ID, "delivered", res.Status, "", row.Attempts+1, ms(now)); uerr != nil {
		log.Error("agent outbox update failed", "error", uerr)
	}
	log.Info("agent message delivered to remote host", "status", res.Status)
	return res
}

// remoteHost finds the federation host whose stable node ID is hostID.
func (s *Service) remoteHost(hostID string) (federation.Host, bool) {
	if s.opts.Federation == nil {
		return federation.Host{}, false
	}
	var found federation.Host
	ok := false
	for _, h := range s.opts.Federation.Hosts() {
		if h.Local || h.NodeID != hostID {
			continue
		}
		if !ok || (h.Status == "connected" && found.Status != "connected") {
			found, ok = h, true
		}
	}
	return found, ok
}

// callFederation sends one browser-protocol command to the host with node ID
// hostID. A returned error is a transport failure (retry later); an
// access-policy denial is reported as a rejected Result via the second value.
func (s *Service) callFederation(ctx context.Context, hostID string, payload map[string]any) (json.RawMessage, *Result, error) {
	callCtx, cancel := context.WithTimeout(ctx, s.opts.CallTimeout)
	defer cancel()
	return s.callHost(callCtx, hostID, payload)
}

// callHost is callFederation without a deadline of its own.
func (s *Service) callHost(ctx context.Context, hostID string, payload map[string]any) (json.RawMessage, *Result, error) {
	h, ok := s.remoteHost(hostID)
	if !ok {
		return nil, nil, fmt.Errorf("no route to host %s", hostID)
	}
	if h.Status != "connected" {
		return nil, nil, fmt.Errorf("host %s is %s", hostID, h.Status)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	raw, err := s.opts.Federation.Call(ctx, h.ID, data)
	if err != nil {
		if federation.IsAccessDenied(err) {
			r := rejected("", ErrAccessDenied, err.Error())
			return nil, &r, nil
		}
		return nil, nil, err
	}
	return raw, nil, nil
}

// callRemote delivers env to its (remote) recipient host. fedDenied reports
// that the rejection came from federation's access policy on the way, rather
// than from the recipient's messaging rules.
func (s *Service) callRemote(ctx context.Context, env Envelope) (res Result, fedDenied bool, err error) {
	if env.Grant != "" {
		res, err = s.sendPeer(ctx, env)
		return res, false, err
	}
	raw, denied, err := s.callFederation(ctx, env.To.Host, map[string]any{"t": "agent_message_deliver", "envelope": env})
	if err != nil {
		return Result{}, false, err
	}
	if denied != nil {
		denied.ID = env.ID
		return *denied, true, nil
	}
	var resp struct {
		T       string `json:"t"`
		ID      string `json:"id"`
		Status  string `json:"status"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return Result{}, false, fmt.Errorf("invalid response from %s: %w", env.To.Host, err)
	}
	if resp.T != "agent_message_result" {
		// An older daemon answers an unknown command with an error ack.
		return rejected(env.ID, ErrHostUnreachable, "host "+env.To.Host+" does not support agent messaging: "+resp.Error), false, nil
	}
	if resp.Error != "" {
		return Result{ID: env.ID, Status: StatusRejected, Error: resp.Error, Message: resp.Message}, false, nil
	}
	return Result{ID: env.ID, Status: resp.Status}, false, nil
}

// flushOutbox retries every pending outbox row. Rows older than 24 hours are
// failed and their sender told. Nothing is attempted while paused.
// Messages on peer links are retried in the background: dialing a host that
// is offline takes long, and must not hold up the others.
func (s *Service) flushOutbox(ctx context.Context, forced bool) {
	if s.Paused() {
		return
	}
	s.outboxMu.Lock()
	s.flushRows(ctx, forced, false)
	s.outboxMu.Unlock()
	if s.peers == nil || !s.peerOutboxMu.TryLock() {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer s.peerOutboxMu.Unlock()
		s.flushRows(ctx, forced, true)
	}()
}

// flushRows is flushOutbox for the rows on peer links, or for all others.
func (s *Service) flushRows(ctx context.Context, forced, onPeerLink bool) {
	rows, err := s.st.PendingAgentMsgOutbox()
	if err != nil {
		slog.Error("agent outbox scan failed", "error", err)
		return
	}
	now := s.now()
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if (row.GrantID != "") != onPeerLink {
			continue
		}
		var env Envelope
		if err := json.Unmarshal([]byte(row.Envelope), &env); err != nil {
			slog.Error("agent outbox row is unreadable; failing it", "envelope_id", row.ID, "error", err)
			_ = s.st.UpdateAgentMsgOutbox(row.ID, "failed", "", "unreadable envelope", row.Attempts, ms(now))
			continue
		}
		if now.Sub(time.UnixMilli(row.CreatedAt)) >= outboxMaxAge {
			s.failOutbox(row, env, "undeliverable for 24 hours", "undeliverable")
			continue
		}
		if !forced && ms(now) < row.NextAttemptAt {
			continue
		}
		res := s.attempt(ctx, row, env)
		switch {
		case res.Status == StatusPending:
		case res.OK():
			s.noteOutboxResolved(row, res.Status, "")
		default:
			s.failOutbox(row, env, firstNonEmpty(res.Message, res.Error), res.Error)
		}
	}
}

// noteOutboxResolved tells the sending session an envelope it had seen as
// pending was finally delivered.
func (s *Service) noteOutboxResolved(row store.AgentMsgOutbox, status, errCode string) {
	if row.FromSession == "" {
		return
	}
	if sess := s.opts.Sessions.Get(row.FromSession); sess != nil {
		sess.Record(messageStatusEvent{ID: row.ID, Status: status, Error: errCode})
	}
}

// failOutbox gives up on an envelope: it is marked failed, a pending ask is
// closed, the sender's transcript is updated and the sender is told with a
// system/undeliverable notice.
func (s *Service) failOutbox(row store.AgentMsgOutbox, env Envelope, reason, code string) {
	slog.Warn("agent outbox giving up on envelope", "envelope_id", row.ID, "kind", row.Kind, "to_host", row.ToHost, "reason", reason, "code", code)
	if err := s.st.UpdateAgentMsgOutbox(row.ID, "failed", "", code, row.Attempts, ms(s.now())); err != nil {
		slog.Error("agent outbox update failed", "envelope_id", row.ID, "error", err)
	}
	if env.Kind == KindAsk {
		s.closeRequest(env.RequestID, "closed")
	}
	if row.FromSession == "" {
		return
	}
	status := "undeliverable"
	if code != "" && code != "undeliverable" {
		status = StatusRejected
	}
	s.noteOutboxResolved(row, status, code)
	if env.Kind == KindSystem {
		return
	}
	body := fmt.Sprintf("Your %s message %s to %s could not be delivered: %s.", env.Kind, env.ID, s.Ref(env.To), reason)
	s.deliverSystem(env.From.Agent, EventUndeliverable, body, env.RequestID, env.ThreadID, s.systemAddress())
}
