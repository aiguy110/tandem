// Package messaging implements agent-to-agent messaging (docs/agent-messaging.md):
// links, envelopes, delivery, the outbox, asks/replies, reminders, timeouts,
// the directory and the host kill switch.
package messaging

import (
	"strings"
	"time"
)

// Envelope kinds.
//
//ts:name AgentMessageKind
const (
	KindSend    = "send"
	KindAsk     = "ask"
	KindReply   = "reply"
	KindDecline = "decline"
	KindSystem  = "system"
)

// System events (Envelope.System.Event).
const (
	EventLinkApproved  = "link_approved"
	EventLinkDenied    = "link_denied"
	EventReplyReminder = "reply_reminder"
	EventNoReply       = "no_reply"
	EventTimeout       = "timeout"
	EventRecipientGone = "recipient_gone"
	EventUndeliverable = "undeliverable"
	// EventMessageRemoved tells a sender that its message was taken out of
	// the recipient's prompt queue before the agent read it. An ask gets
	// EventRecipientGone instead, which also closes the request.
	EventMessageRemoved = "message_removed"
	// EventMentionNotLinked tells an agent that agents its user mentioned
	// could not be linked to it.
	EventMentionNotLinked = "mention_not_linked"
	// EventEndpointRenamed tells a peer host that the sender's endpoint was
	// renamed from SystemInfo.Former to the envelope's From.Agent.
	EventEndpointRenamed = "endpoint_renamed"
)

// Limits and defaults.
const (
	DefaultBudgetPerHour = 60
	DefaultMaxHops       = 200
	// legacyDefaultMaxHops was DefaultMaxHops when a link allowed one
	// answer per question; approved links still at it are raised on start.
	legacyDefaultMaxHops = 20
	DefaultAskTimeoutSec = 1800
	MaxAskTimeoutSec     = 86400
	MaxBodyBytes         = 64 << 10
	maxCardLen           = 200
	maxReasonLen         = 500
	maxPendingLinkReqs   = 20
	systemAgentID        = "tandem"
	systemAgentName      = "tandem"
	metaPausedKey        = "paused"
)

const (
	outboxRetryInterval = 15 * time.Second
	outboxMaxAge        = 24 * time.Hour
	directoryCacheTTL   = 30 * time.Second
	linkRequestMaxAge   = 24 * time.Hour
	// DefaultLinkRequestWait is how long messages_request_link blocks for the
	// human's decision before answering "pending".
	DefaultLinkRequestWait = 10 * time.Minute
	pruneAfter             = 7 * 24 * time.Hour
)

// Link delivery modes.
//
//ts:name AgentLinkDelivery
const (
	DeliverySteer = "steer"
	DeliveryQueue = "queue"
)

// Link sources.
const (
	SourceUser     = "user"
	SourceApproval = "approval"
	// SourceReciprocal: created on the requester's host when its own link
	// request was approved, so the conversation runs both ways.
	SourceReciprocal = "reciprocal"
	// SourceMention: created when the user @-mentioned one agent in a prompt to
	// another; the user's mention is the approval, in both directions.
	SourceMention = "mention"
)

// Delivery result statuses and error codes. A Result carries either one of
// the statuses or an Error code.
const (
	StatusSteered = "steered"
	StatusQueued  = "queued"
	StatusStarted = "started"
	StatusPending = "pending"
	// StatusDelivered: a link outcome was handed to the tool call blocked on it.
	StatusDelivered = "delivered"
	StatusRejected  = "rejected"
	// StatusRemoved: taken out of the prompt queue before the agent read it.
	StatusRemoved = "removed"

	ErrNoLink               = "no_link"
	ErrLinkPaused           = "link_paused"
	ErrHopLimit             = "hop_limit"
	ErrBudgetExceeded       = "budget_exceeded"
	ErrMessagingPaused      = "messaging_paused"
	ErrRecipientGone        = "recipient_gone"
	ErrRecipientUnavailable = "recipient_unavailable"
	ErrUnknownRequest       = "unknown_request"
	ErrHostUnreachable      = "host_unreachable"
	ErrAccessDenied         = "access_denied"
	// ErrInviteEnded: the invite link the message belongs to expired or was
	// revoked. The message never moves to another link.
	ErrInviteEnded = "invite_ended"
	// ErrInvalid reports a malformed request (bad arguments, oversized body).
	ErrInvalid = "invalid_request"
)

// Address names an agent: the stable federation node ID of its host plus a
// session ID or an "paddler:<slug>" endpoint ID. Name is informational.
//
//ts:name AgentAddress
type Address struct {
	Host  string `json:"host"`
	Agent string `json:"agent"`
	Name  string `json:"name,omitempty"`
}

// String is the canonical "<host>~<agent>" form.
func (a Address) String() string { return a.Host + "~" + a.Agent }

// Same reports whether a and b name the same agent (ignoring Name).
func (a Address) Same(b Address) bool { return a.Host == b.Host && a.Agent == b.Agent }

// ParseAddress parses "<host>~<agent>".
func ParseAddress(raw string) (Address, bool) {
	host, agent, ok := strings.Cut(strings.TrimSpace(raw), "~")
	if !ok || host == "" || agent == "" {
		return Address{}, false
	}
	return Address{Host: host, Agent: agent}, true
}

// SystemInfo marks a kind=system envelope (or a decline made by the daemon).
//
//ts:name AgentSystemInfo
type SystemInfo struct {
	Event string `json:"event"`
	// Former lists the endpoint IDs an endpoint_renamed sender had before.
	Former []string `json:"former,omitempty"`
	// MessageID is the sender's message a message_removed is about.
	MessageID string `json:"messageId,omitempty"`
}

// Envelope is the unit of agent messaging.
//
//ts:name AgentEnvelope
type Envelope struct {
	ID         string      `json:"id"`
	ThreadID   string      `json:"threadId"`
	Kind       string      `json:"kind" ts:"AgentMessageKind"`
	RequestID  string      `json:"requestId,omitempty"`
	From       Address     `json:"from"`
	To         Address     `json:"to"`
	Body       string      `json:"body"`
	Hop        int         `json:"hop"`
	SentAt     string      `json:"sentAt"`
	TimeoutSec int         `json:"timeoutSec,omitempty"`
	System     *SystemInfo `json:"system,omitempty"`
	// Progress marks a reply as an interim update: the ask stays open.
	Progress bool `json:"progress,omitempty"`
	// People lists the persons the sender acts for, each "<hostId>/<handle>"
	// (see people.go). The receiving host rejects a person it has not
	// authorized.
	People []string `json:"people,omitempty"`
	// Answers is the attention request a user's message replies to, set by
	// a channel that shows them. It is ignored on any other message.
	Answers *RequestRef `json:"answers,omitempty"`
	// Channel names the channel a person of this host sent the message
	// through. It is dropped from any other message.
	Channel string `json:"channel,omitempty"`
	// Attachments are files a person sent through a channel of this host.
	// They are dropped from any other message.
	Attachments []Attachment `json:"attachments,omitempty"`
	// FromSession is the session on the sender's host that sent the message,
	// also when From is the paddler it speaks for. It only names the session
	// to link to; what the message may do rests on From.
	FromSession string `json:"fromSession,omitempty"`
	// Grant is the peer link the message travels on (see peers.go), "" for a
	// message within the fleet. The receiving host sets it from the
	// connection, never from the message.
	Grant string `json:"grant,omitempty"`
	// file is the file SendFile attached. It never leaves this process.
	file *File
}

// RequestRef is a request_attention card as the user saw it when replying.
//
//ts:name AgentRequestRef
type RequestRef struct {
	// Session is the ID of the session that raised it.
	Session string `json:"session"`
	Title   string `json:"title"`
	Body    string `json:"body,omitempty"`
	// Turn means it is the final reply of a turn rather than a request.
	Turn bool `json:"turn,omitempty"`
	// Closed reports that the request was no longer open.
	Closed bool `json:"closed,omitempty"`
}

// Result is the outcome of delivering one envelope. Status is one of
// steered|queued|started (accepted) or pending (sender side, held in the
// outbox); on a rejection Status is "rejected" and Error holds the code.
type Result struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// Message is a human-readable explanation of Error; it is not part of the
	// wire contract and may be empty.
	Message string `json:"message,omitempty"`
}

// OK reports whether the envelope was accepted (or is safely held).
func (r Result) OK() bool { return r.Error == "" }

func rejected(id, code, message string) Result {
	return Result{ID: id, Status: StatusRejected, Error: code, Message: message}
}

// Error implements error for a rejected Result so tool layers can return it.
type Rejection struct {
	Code    string
	Message string
}

func (e *Rejection) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// Link is the wire form of a stored link.
//
//ts:name AgentLink
type Link struct {
	ID            string  `json:"id"`
	From          Address `json:"from"`
	To            string  `json:"to"`
	Delivery      string  `json:"delivery" ts:"AgentLinkDelivery"`
	BudgetPerHour int     `json:"budgetPerHour"`
	MaxHops       int     `json:"maxHops"`
	Paused        bool    `json:"paused"`
	Source        string  `json:"source"`
	CreatedAt     string  `json:"createdAt"`
	UsedLastHour  int     `json:"usedLastHour"`
}

// LinkInput is what a human sets on a link (set_agent_link).
//
//ts:name AgentLinkInput
type LinkInput struct {
	From          Address `json:"from"`
	Delivery      string  `json:"delivery" ts:"AgentLinkDelivery"`
	BudgetPerHour int     `json:"budgetPerHour"`
	MaxHops       int     `json:"maxHops"`
	Paused        bool    `json:"paused"`
	// Origin is the federation origin of the command setting the link, empty
	// for this host's own user. It is never read from the link itself.
	Origin string `json:"-"`
}

// LinksView is the reply to list_agent_links.
type LinksView struct {
	SessionID string `json:"sessionId"`
	// Endpoint is the address the agent sends as: its paddler's when it
	// speaks for one, else its own. Older hosts leave it empty.
	Endpoint Address `json:"endpoint"`
	Links    []Link  `json:"links"`
	Listed   bool    `json:"listed"`
	Card     string  `json:"card"`
}

// LinkPeer is one inbound link as agent summaries carry it: the sender that
// may message the session, and whether that link is paused.
//
//ts:name AgentLinkPeer
type LinkPeer struct {
	From   Address `json:"from"`
	Paused bool    `json:"paused,omitempty"`
}

// State is the host-wide messaging state.
type State struct {
	Paused bool `json:"paused"`
	// HostID is this daemon's stable host ID, the one agent addresses use.
	HostID string `json:"hostId"`
}

// WaitingOn is one open outbound ask in an agent summary.
//
//ts:name AgentWaitingOn
type WaitingOn struct {
	RequestID string  `json:"requestId"`
	To        Address `json:"to"`
	Since     string  `json:"since"`
	Deadline  string  `json:"deadline"`
}

// DirectoryEntry is one agent in the directory.
type DirectoryEntry struct {
	// Ref is the canonical agent reference "@session:<host>/<agent>" as the
	// host that built the list names things (Service.Ref); agents pass it as
	// the `to` of the other messaging tools.
	Ref     string  `json:"ref"`
	Address Address `json:"address"`
	// HostName is the display name of the host, when known.
	HostName   string `json:"hostName,omitempty"`
	Agent      string `json:"agent"`
	Repo       string `json:"repo"`
	CWD        string `json:"cwd"`
	Card       string `json:"card"`
	Status     string `json:"status"`
	CanMessage bool   `json:"canMessage"`
	// FormerNames are names the agent held before it was renamed, newest
	// first. References formatted under them still resolve to the agent.
	FormerNames []string `json:"formerNames,omitempty"`
	// Threads are the paddler threads the session holds, most recently active
	// first. Only the paddler itself sees them, on its own sessions.
	Threads []string `json:"threads,omitempty"`
}

// LinkRequestResult is the reply to agent_link_request.
type LinkRequestResult struct {
	// Status is "pending" (awaiting the human), or, when the call blocked for
	// the decision, "approved" or "denied".
	Status string `json:"status"`
	// Note is a human-readable explanation to show the agent (the outcome
	// notice for a decision, or why the call returned still pending).
	Note string `json:"note,omitempty"`
	// Ref is the reference of the agent the request was about.
	Ref   string `json:"ref,omitempty"`
	Error string `json:"error,omitempty"`
	// Message explains Error; not part of the wire contract.
	Message string `json:"message,omitempty"`
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func rfc3339(unixMilli int64) string {
	return time.UnixMilli(unixMilli).UTC().Format(time.RFC3339)
}

// cleanLabel makes a name safe to embed in a quoted prompt attribute.
func cleanLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '"', '<', '>', '\n', '\r', '\t':
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
