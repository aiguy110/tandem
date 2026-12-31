package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/aiguy110/tandem/internal/store"
)

// A paddler can attach one file to a message to a person of this host. Such
// a message is not queued for a channel to pick up: it is sent on the
// person's push channel (Telegram) while the agent waits, so that a file the
// person did not get is an error the agent sees.

// MaxFileBytes is the largest file a message can carry.
const MaxFileBytes = 20 << 20

// MaxSendBytes bounds a messages_send request: a file in base64 and the text.
const MaxSendBytes = MaxFileBytes/3*4 + 1<<20

// FilePush is a message with a file on its way to one person.
type FilePush struct {
	Handle, Slug, ThreadID, SessionID string
	Caption                           string
	File                              File
}

// SendFile sends a message with a file from a local paddler's session to a
// person of this host. It returns once the person's push channel has it.
func (s *Service) SendFile(ctx context.Context, sessionID, to, body, threadID string, file File) (SendResult, error) {
	log := slog.With("session_id", sessionID, "to", to, "thread_id", threadID, "file_bytes", len(file.Data))
	fail := func(code, msg string) (SendResult, error) {
		log.Warn("message with a file not sent", "code", code, "detail", msg)
		return SendResult{}, &Rejection{Code: code, Message: msg}
	}
	sess, err := s.liveSession(sessionID)
	if err != nil {
		return SendResult{}, err
	}
	dest, err := s.resolve(ctx, sess, to)
	if err != nil {
		return SendResult{}, err
	}
	if _, isUser := userHandle(dest.Agent); !isUser || dest.Host != s.selfID() {
		return fail(ErrInvalid, "a file can only be sent to a person of this host (@user:<host>/<handle>), not to "+s.Ref(dest))
	}
	from := s.senderAddress(sess, dest)
	if _, ok := paddlerSlug(from.Agent); !ok {
		return fail(ErrInvalid, "only a paddler's session can send files; this session speaks for no paddler")
	}
	if s.opts.PushFile == nil {
		return fail(ErrRecipientUnavailable, "this host cannot send files to people")
	}
	if len(file.Data) == 0 {
		return fail(ErrInvalid, "the file is empty")
	}
	if len(file.Data) > MaxFileBytes {
		return fail(ErrInvalid, fmt.Sprintf("the file is %d bytes; at most %d can be sent", len(file.Data), MaxFileBytes))
	}
	if file.Name == "" {
		file.Name = "file"
	}
	file.MIMEType = http.DetectContentType(file.Data)
	threadID, hop := s.nextThread(sess.ID, threadID)
	res, err := s.sendFrom(ctx, sess, Envelope{
		ThreadID: threadID, Kind: KindSend, From: from, To: dest, Body: body, Hop: hop, file: &file,
		Attachments: []Attachment{{Name: file.Name, MIMEType: file.MIMEType, Size: len(file.Data)}},
	})
	if err != nil {
		return SendResult{}, err
	}
	return SendResult{Ref: s.Ref(dest), ID: res.ID, ThreadID: threadID, Status: res.Status}, nil
}

// pushFile sends an admitted message with a file and records it as shown.
func (s *Service) pushFile(ctx context.Context, env Envelope, handle, linkID string, log *slog.Logger) Result {
	slug, ok := paddlerSlug(env.From.Agent)
	if !ok || env.From.Host != s.selfID() || s.opts.PushFile == nil {
		return rejected(env.ID, ErrInvalid, "this message cannot carry a file")
	}
	log = log.With("file_bytes", len(env.file.Data), "mime_type", env.file.MIMEType, "thread_id", env.ThreadID)
	start := s.now()
	channel, err := s.opts.PushFile(ctx, FilePush{Handle: handle, Slug: slug, ThreadID: env.ThreadID, SessionID: env.FromSession, Caption: env.Body, File: *env.file})
	if err != nil {
		log.Warn("file not delivered to a person", "error", err, "elapsed", s.now().Sub(start))
		var rej *Rejection
		if errors.As(err, &rej) {
			return rejected(env.ID, rej.Code, rej.Message)
		}
		return rejected(env.ID, ErrRecipientUnavailable, err.Error())
	}
	now := ms(s.now())
	seq, _, err := s.st.AdmitUserMessage(store.UserMessage{
		ID: env.ID, Handle: handle, Direction: "in", ThreadID: env.ThreadID, PeerHost: env.From.Host, PeerAgent: env.From.Agent,
		PeerName: env.From.Name, Kind: env.Kind, Body: env.Body + "\n\n[Attached: " + env.file.Name + "]", Channel: channel, At: now, SessionID: env.FromSession,
	}, store.AgentMsgInbound{
		ID: env.ID, ToSession: env.To.Agent, LinkID: linkID, FromHost: env.From.Host, FromAgent: env.From.Agent,
		Kind: env.Kind, Status: StatusDelivered, ReceivedAt: now,
	}, env.Hop)
	if err != nil {
		// The person has the file; an error would make the agent send it again.
		log.Error("delivered file not recorded in the message history", "error", err)
		return Result{ID: env.ID, Status: StatusDelivered}
	}
	if handle == OwnerHandle {
		// Seen on the channel, so a restart must not raise a card for it.
		if _, err := s.st.AdvanceUserCursor(OwnerHandle, webChannelCursor(env.From.Host, env.From.Agent, channel), seq); err != nil {
			log.Error("user message read position not saved", "channel", channel, "error", err)
		}
	}
	s.users.signal(handle)
	log.Info("file delivered to a person", "seq", seq, "channel", channel, "elapsed", s.now().Sub(start))
	return Result{ID: env.ID, Status: StatusDelivered}
}
