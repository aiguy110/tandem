package messaging

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// A user endpoint ("user:<handle>") is a person agents can message. Its
// messages are kept durably on this host; channels (a Gemini tool, a
// Telegram bridge) read them after a per-channel position and send on the
// person's behalf with a narrow credential. OwnerHandle is the Tandem user;
// other handles are people added with AddPerson (people.go).

// userAgentPrefix starts the Address.Agent of a user endpoint.
const userAgentPrefix = "user:"

// OwnerHandle is the handle of the person who runs this Tandem.
const OwnerHandle = "owner"

// UserEndpointID is the messaging endpoint ID of a user handle.
func UserEndpointID(handle string) string { return userAgentPrefix + handle }

// userHandle reports the handle when agent is a user endpoint ID.
func userHandle(agent string) (string, bool) {
	h, ok := strings.CutPrefix(agent, userAgentPrefix)
	return h, ok && h != ""
}

// ValidUserHandle reports whether h can name a user endpoint.
func ValidUserHandle(h string) bool { return refToken.MatchString(h) }

// userKnown reports whether handle names a user endpoint on this host.
func (s *Service) userKnown(handle string) (bool, error) {
	if handle == OwnerHandle {
		return true, nil
	}
	if !ValidUserHandle(handle) {
		return false, nil
	}
	p, err := s.st.PersonByHandle(handle)
	return p != nil, err
}

// userWaiters wakes long-polling readers when a user's messages change.
type userWaiters struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

// wait returns a channel closed at the next change to handle's messages.
func (w *userWaiters) wait(handle string) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = map[string]chan struct{}{}
	}
	c, ok := w.ch[handle]
	if !ok {
		c = make(chan struct{})
		w.ch[handle] = c
	}
	return c
}

func (w *userWaiters) signal(handle string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c, ok := w.ch[handle]; ok {
		close(c)
		delete(w.ch, handle)
	}
}

// admitUserMessage stores a message addressed to a user endpoint. It needs a
// link like any other recipient; links to a user are granted when the user
// messages an agent (see UserSend).
func (s *Service) admitUserMessage(ctx context.Context, env Envelope, handle string, log *slog.Logger) Result {
	log = log.With("user", handle)
	if known, err := s.userKnown(handle); err != nil {
		log.Error("user endpoint lookup failed", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "user lookup failed")
	} else if !known {
		return rejected(env.ID, ErrRecipientGone, "no such user "+handle)
	}
	to := env.To.Agent
	lock := s.lockFor(to)
	lock.Lock()
	if prior := s.priorDelivery(env.ID, log); prior != nil {
		lock.Unlock()
		return *prior
	}
	if s.Paused() {
		lock.Unlock()
		return rejected(env.ID, ErrMessagingPaused, "agent messaging is paused on this host")
	}
	plan, rej := s.planDelivery(env, log)
	if rej != nil {
		lock.Unlock()
		return *rej
	}
	if env.file != nil {
		// An upload takes a while; other messages need not wait for it.
		lock.Unlock()
		return s.pushFile(ctx, env, handle, plan.linkID, log)
	}
	now := ms(s.now())
	fromSession := ""
	if env.From.Host == s.selfID() {
		fromSession = env.FromSession
	}
	msg := store.UserMessage{
		ID: env.ID, Handle: handle, Direction: "in", ThreadID: env.ThreadID, PeerHost: env.From.Host, PeerAgent: env.From.Agent,
		PeerName: env.From.Name, Kind: env.Kind, RequestID: env.RequestID, Body: env.Body, At: now, SessionID: fromSession,
	}
	msg.Channel = s.replyChannel(msg, log)
	seq, inserted, err := s.st.AdmitUserMessage(msg, store.AgentMsgInbound{
		ID: env.ID, ToSession: to, LinkID: plan.linkID, FromHost: env.From.Host, FromAgent: env.From.Agent,
		Kind: env.Kind, Status: StatusQueued, ReceivedAt: now,
	}, env.Hop)
	lock.Unlock()
	if err != nil {
		log.Error("user message admission failed", "error", err)
		return rejected(env.ID, ErrHostUnreachable, "could not store the message")
	}
	if !inserted {
		if prior := s.priorDelivery(env.ID, log); prior != nil {
			return *prior
		}
	} else {
		log.Info("user message stored", "seq", seq, "thread_id", env.ThreadID, "reply_channel", msg.Channel)
		// The card comes first: a channel woken by the signal may clear it.
		msg.Seq = seq
		s.noteUserMessage(msg)
		s.users.signal(handle)
	}
	return Result{ID: env.ID, Status: StatusQueued}
}

// UserSendResult is what a channel gets back for a message it sent.
type UserSendResult struct {
	ID       string `json:"id"`
	Seq      int64  `json:"seq"`
	To       string `json:"to"`
	ThreadID string `json:"threadId"`
	Status   string `json:"status"`
}

// UserSend sends body from a user endpoint to a local agent (a paddler or a
// session) on behalf of channel. allowed, when non-nil, lists the endpoint
// IDs the channel may send to. The user is the authority over its own
// links: the first message grants the link to the agent and the agent's
// link back to the user, so the agent can answer. answers, when non-nil, is
// the attention request the message replies to. files are attached to the
// message, which must then go to a paddler.
func (s *Service) UserSend(ctx context.Context, handle, channel string, allowed []string, to, body, threadID string, answers *RequestRef, files []File) (UserSendResult, error) {
	log := slog.With("user", handle, "channel", channel, "to", to, "thread_id", threadID, "body_bytes", len(body), "files", len(files))
	fail := func(code, msg string) (UserSendResult, error) {
		log.Warn("user message not sent", "code", code, "detail", msg)
		return UserSendResult{}, &Rejection{Code: code, Message: msg}
	}
	self := s.selfID()
	if self == "" {
		return fail(ErrHostUnreachable, "this host has no federation identity yet")
	}
	if known, err := s.userKnown(handle); err != nil || !known {
		return fail(ErrInvalid, "unknown user "+handle)
	}
	if strings.TrimSpace(body) == "" && len(files) == 0 {
		return fail(ErrInvalid, "body is required")
	}
	if len(body) > MaxBodyBytes {
		return fail(ErrInvalid, fmt.Sprintf("body exceeds %d bytes", MaxBodyBytes))
	}
	agent := ""
	if strings.TrimSpace(to) == "" && len(allowed) > 0 {
		agent = allowed[0]
	} else {
		var err error
		if agent, err = s.localEndpoint(to); err != nil {
			return fail(ErrInvalid, err.Error())
		}
	}
	if allowed != nil && !contains(allowed, agent) {
		return fail(ErrAccessDenied, "this channel may not message "+agent)
	}
	if _, isUser := userHandle(agent); isUser {
		return fail(ErrInvalid, "a user cannot message a user")
	}
	if _, ok := paddlerSlug(agent); !ok && len(files) > 0 {
		return fail(ErrInvalid, "files can only be sent to a paddler")
	}
	if handle != OwnerHandle {
		if ok, err := s.personMayReach(handle, agent); err != nil {
			log.Error("person grant lookup failed", "error", err)
			return fail(ErrHostUnreachable, "could not check what this person may message")
		} else if !ok {
			return fail(ErrAccessDenied, handle+" may not message "+agent)
		}
	}
	from := Address{Host: self, Agent: UserEndpointID(handle), Name: handle}
	dest := Address{Host: self, Agent: agent}
	if slug, ok := paddlerSlug(agent); ok {
		dest = s.paddlerAddress(slug)
	} else if sess := s.opts.Sessions.Get(agent); sess != nil {
		dest.Name = sess.DisplayName()
	}
	s.grantUserLinks(from, dest, log)
	hop := 0
	if threadID == "" {
		threadID = newID("thr_")
	} else if known, ok, err := s.st.AgentMsgThreadHop(from.Agent, threadID); err != nil {
		log.Warn("user thread hop lookup failed", "error", err)
	} else if ok {
		hop = known + 1
	}
	// The person speaking through a channel is who the conversation acts
	// for (owner included); the UI's own prompts carry no tag.
	env := Envelope{
		ID: newID("msg_"), ThreadID: threadID, Kind: KindSend, From: from, To: dest, Body: body, Hop: hop, SentAt: s.now().UTC().Format(time.RFC3339),
		People: []string{personTag(self, handle)}, Answers: answers, Channel: channel,
	}
	log = log.With("envelope_id", env.ID, "thread_id", threadID)
	if err := s.st.NoteAgentMsgThreadHop(from.Agent, threadID, hop); err != nil {
		log.Warn("user thread hop record failed", "error", err)
	}
	history := body
	if len(files) > 0 {
		attached, err := s.stageFiles(env.ID, files)
		if err != nil {
			log.Error("message attachments not staged", "error", err)
			return fail(ErrHostUnreachable, "could not store the attached files")
		}
		env.Attachments = attached
		history = strings.TrimSpace(body + "\n\n[Attached: " + attachmentNames(attached) + "]")
	}
	res := s.dispatch(ctx, env, "")
	if !res.OK() {
		if len(files) > 0 {
			s.dropFiles(env.ID)
		}
		return fail(res.Error, firstNonEmpty(res.Message, res.Error))
	}
	seq, err := s.st.AddUserMessage(store.UserMessage{
		ID: env.ID, Handle: handle, Direction: "out", ThreadID: threadID, PeerHost: dest.Host, PeerAgent: dest.Agent,
		PeerName: dest.Name, Kind: env.Kind, Body: history, Channel: channel, At: ms(s.now()),
	})
	if err != nil {
		// Delivered but not in the user's history; the agent has it.
		log.Error("user message history record failed", "error", err)
	} else {
		s.users.signal(handle)
	}
	log.Info("user message sent", "status", res.Status, "seq", seq)
	if handle == OwnerHandle {
		s.markUserPeerReadOn(channel, dest.Host, dest.Agent, "user_sent")
	}
	return UserSendResult{ID: env.ID, Seq: seq, To: s.Ref(dest), ThreadID: threadID, Status: res.Status}, nil
}

// grantUserLinks gives the user a link to dest and dest a link back, leaving
// existing links (perhaps paused by the user) as they are.
func (s *Service) grantUserLinks(user, dest Address, log *slog.Logger) {
	for _, l := range []struct{ from, to Address }{{user, dest}, {dest, user}} {
		existing, err := s.st.AgentMsgLink(l.from.Host, l.from.Agent, l.to.Agent)
		if err != nil {
			log.Error("user link lookup failed", "error", err)
			continue
		}
		if existing != nil {
			continue
		}
		stored, err := s.st.UpsertAgentMsgLink(store.AgentMsgLink{
			ID: newID("lnk_"), FromHost: l.from.Host, FromAgent: l.from.Agent, FromName: l.from.Name, ToSession: l.to.Agent,
			Delivery: DeliverySteer, BudgetPerHour: DefaultBudgetPerHour, MaxHops: DefaultMaxHops, Source: SourceUser,
		})
		if err != nil {
			log.Error("user link creation failed", "error", err)
			continue
		}
		log.Info("user link granted", "link_id", stored.ID, "from", l.from.String(), "to", l.to.Agent)
		s.linksChanged(l.to.Agent)
	}
}

// localEndpoint resolves what a channel names as a recipient to an endpoint
// ID on this host: "@paddler:<host>/<slug>", "@session:<host>/<id>",
// "<host>~<agent>", "paddler:<slug>" or a session ID.
func (s *Service) localEndpoint(to string) (string, error) {
	to = strings.TrimSpace(to)
	self := s.selfID()
	onSelf := func(host string) bool {
		if host == "" || strings.EqualFold(host, self) || (s.opts.LocalName != "" && strings.EqualFold(host, s.opts.LocalName)) {
			return true
		}
		id, err := matchHost(s.hostNames(), host)
		return err == nil && id == self
	}
	if kind, host, name, ok := parseRef(to); ok {
		if name == "" && !strings.Contains(to, "/") && kind != refSession {
			// "paddler:<slug>" / "user:<handle>" is a local endpoint ID, not a
			// "<host>/<name>" reference (the channel CLI's default target is one).
			host, name = "", host
		}
		if name == "" || !onSelf(host) {
			return "", fmt.Errorf("%q is not an agent on this host", to)
		}
		if kind == refPaddler {
			return PaddlerEndpointID(name), nil
		}
		if kind == refUser {
			return UserEndpointID(name), nil
		}
		return name, nil
	}
	if addr, ok := ParseAddress(to); ok {
		if addr.Host != self {
			return "", fmt.Errorf("%q is not an agent on this host", to)
		}
		return addr.Agent, nil
	}
	if to == "" {
		return "", errors.New("to is required")
	}
	return to, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// UserMessage is one message of a user's conversation as channels read it.
type UserMessage struct {
	Seq       int64  `json:"seq"`
	ID        string `json:"id"`
	Direction string `json:"direction"`
	ThreadID  string `json:"threadId,omitempty"`
	// Peer is the agent on the other side, as this host refers to it.
	Peer     string `json:"peer"`
	PeerName string `json:"peerName,omitempty"`
	// PeerEndpoint is the peer's endpoint ID when it is on this host
	// ("paddler:<slug>" or a session ID), for in-process channels.
	PeerEndpoint string `json:"-"`
	// SessionID is the session on this host that sent the message, if one did.
	SessionID string `json:"-"`
	Kind      string `json:"kind"`
	RequestID string `json:"requestId,omitempty"`
	Body      string `json:"body"`
	// Channel is the channel a message was sent through, or the one a
	// message to the user is meant for ("" when it is for any).
	Channel string `json:"channel,omitempty"`
	At      string `json:"at"`
}

// MaxUserMessagesPage bounds one read.
const MaxUserMessagesPage = 200

// UserMessages returns a user's messages after seq (oldest first, at most
// limit), waiting up to wait for the first one when there are none yet.
func (s *Service) UserMessages(ctx context.Context, handle string, after int64, threadID string, limit int, wait time.Duration) ([]UserMessage, error) {
	return s.userMessages(ctx, handle, "", after, threadID, limit, wait)
}

// userMessages is UserMessages without the messages meant for a channel
// other than channel, when that is set.
func (s *Service) userMessages(ctx context.Context, handle, channel string, after int64, threadID string, limit int, wait time.Duration) ([]UserMessage, error) {
	if limit <= 0 || limit > MaxUserMessagesPage {
		limit = MaxUserMessagesPage
	}
	var deadline <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		deadline = t.C
	}
	for {
		// Take the wake channel before reading so a message stored between
		// the read and the wait is not missed.
		changed := s.users.wait(handle)
		rows, err := s.st.UserMessages(handle, channel, after, threadID, limit)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 || deadline == nil {
			names := s.hostNames()
			self := s.selfID()
			out := make([]UserMessage, len(rows))
			for i, m := range rows {
				out[i] = UserMessage{
					Seq: m.Seq, ID: m.ID, Direction: m.Direction, ThreadID: m.ThreadID,
					Peer: refFor(names, Address{Host: m.PeerHost, Agent: m.PeerAgent, Name: m.PeerName}), PeerName: m.PeerName,
					Kind: m.Kind, RequestID: m.RequestID, Body: m.Body, Channel: m.Channel, SessionID: m.SessionID,
					At: time.UnixMilli(m.At).UTC().Format(time.RFC3339),
				}
				if m.PeerHost == self {
					out[i].PeerEndpoint = m.PeerAgent
				}
			}
			return out, nil
		}
		select {
		case <-changed:
		case <-deadline:
			deadline = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// ChannelCredential is a channel as the admin API lists it (never its
// token).
type ChannelCredential struct {
	Name       string   `json:"name"`
	User       string   `json:"user"`
	AllowedTo  []string `json:"allowedTo"`
	CreatedAt  string   `json:"createdAt"`
	LastUsedAt string   `json:"lastUsedAt,omitempty"`
}

func channelCredential(c store.MessageChannel) ChannelCredential {
	out := ChannelCredential{Name: c.Name, User: c.Handle, AllowedTo: c.AllowedTo, CreatedAt: time.UnixMilli(c.CreatedAt).UTC().Format(time.RFC3339)}
	if c.LastUsedAt > 0 {
		out.LastUsedAt = time.UnixMilli(c.LastUsedAt).UTC().Format(time.RFC3339)
	}
	return out
}

// CreateChannel issues a credential for a channel acting for handle that
// may send only to allowedTo. The token is returned once and stored hashed.
func (s *Service) CreateChannel(name, handle string, allowedTo []string) (ChannelCredential, string, error) {
	if !refToken.MatchString(name) {
		return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: "channel name must match " + refToken.String()}
	}
	if handle == "" {
		handle = OwnerHandle
	}
	if !ValidUserHandle(handle) {
		return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: "user handle must match " + refToken.String()}
	}
	if known, err := s.userKnown(handle); err != nil {
		return ChannelCredential{}, "", err
	} else if !known {
		return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: "unknown person " + handle + ": add them first with `tandem person add " + handle + " --paddler SLUG`"}
	}
	if len(allowedTo) == 0 {
		return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: "a channel needs at least one paddler it may message"}
	}
	ids := make([]string, 0, len(allowedTo))
	for _, to := range allowedTo {
		slug, err := s.localPaddler(to)
		if err != nil {
			return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: err.Error()}
		}
		id := PaddlerEndpointID(slug)
		if handle != OwnerHandle {
			if ok, err := s.st.PersonMayReach(handle, slug); err != nil {
				return ChannelCredential{}, "", err
			} else if !ok {
				return ChannelCredential{}, "", &Rejection{Code: ErrAccessDenied, Message: handle + " is not granted paddler " + slug + ": run `tandem person grant " + handle + " " + slug + "` first"}
			}
		}
		if !contains(ids, id) {
			ids = append(ids, id)
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ChannelCredential{}, "", err
	}
	token := "tch_" + base64.RawURLEncoding.EncodeToString(raw)
	c := store.MessageChannel{Name: name, Handle: handle, TokenHash: hashChannelToken(token), AllowedTo: ids, CreatedAt: ms(s.now())}
	if err := s.st.AddMessageChannel(c); err != nil {
		if errors.Is(err, store.ErrChannelExists) {
			return ChannelCredential{}, "", &Rejection{Code: ErrInvalid, Message: "channel " + name + " already exists"}
		}
		return ChannelCredential{}, "", err
	}
	slog.Info("message channel created", "channel", name, "user", handle, "allowed_to", strings.Join(ids, ","))
	return channelCredential(c), token, nil
}

// Channels lists channel credentials.
func (s *Service) Channels() ([]ChannelCredential, error) {
	rows, err := s.st.MessageChannels()
	if err != nil {
		return nil, err
	}
	out := make([]ChannelCredential, len(rows))
	for i, c := range rows {
		out[i] = channelCredential(c)
	}
	return out, nil
}

// RevokeChannel deletes a channel credential.
func (s *Service) RevokeChannel(name string) (bool, error) {
	ok, err := s.st.DeleteMessageChannel(name)
	if err == nil && ok {
		slog.Info("message channel revoked", "channel", name)
	}
	return ok, err
}

// channelFor authenticates a channel token.
func (s *Service) channelFor(token string) (*store.MessageChannel, error) {
	if !strings.HasPrefix(token, "tch_") {
		return nil, nil
	}
	return s.st.MessageChannelByTokenHash(hashChannelToken(token))
}

func hashChannelToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
