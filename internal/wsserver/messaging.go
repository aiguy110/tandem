package wsserver

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/messaging"
)

var messagingCommands = commands{
	"list_agent_links":     {run: (*connection).handleMessaging, parallelForward: true},
	"set_agent_link":       {run: (*connection).handleMessaging},
	"delete_agent_link":    {run: (*connection).handleMessaging},
	"delete_session_link":  {run: (*connection).handleMessaging},
	"set_agent_listed":     {run: (*connection).handleMessaging},
	"get_messaging_state":  {run: (*connection).handleMessaging, parallelForward: true},
	"find_message_session": {run: (*connection).handleMessaging, parallelForward: true},
	"set_messaging_paused": {run: (*connection).handleMessaging},
	// Delivery steers or queues into an agent and a link request raises an
	// approval.
	"agent_directory":        {run: (*connection).handleMessaging, background: true},
	"agent_message_deliver":  {run: (*connection).handleMessaging, background: true},
	"agent_link_request":     {run: (*connection).handleMessaging, background: true},
	"agent_message_pull":     {run: (*connection).handleMessaging, background: true},
	"agent_message_pull_ack": {run: (*connection).handleMessaging, background: true},
	"people_admin":           {run: (*connection).handlePeopleAdmin, logReceipt: true},
}

type messagingFields struct {
	// Direction is the transcript side find_message_session looks for: "in" or "out".
	Direction string               `json:"direction,omitempty"`
	Envelope  *messaging.Envelope  `json:"envelope,omitempty"`
	Link      *messaging.LinkInput `json:"link,omitempty"`
	Requester *messaging.Address   `json:"requester,omitempty"`
	Reason    string               `json:"reason,omitempty"`
	Results   []messaging.PullAck  `json:"results,omitempty"`
	Listed    *bool                `json:"listed,omitempty"`
	Paused    *bool                `json:"paused,omitempty"`
}

//wire:command people_admin
type peopleAdminCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'list' | 'add' | 'grant' | 'revoke' | 'remove'"`
	// Person is for every action but list.
	Person string `json:"person,omitempty"`
	// Name is for add.
	Name string `json:"name,omitempty"`
	hostCommand
}

//wire:command set_agent_link
type setAgentLinkCommand struct {
	SessionID string              `json:"sessionId"`
	Link      messaging.LinkInput `json:"link"`
	hostCommand
}

//wire:command delete_agent_link delete_session_link
type deleteAgentLinkCommand struct {
	SessionID string            `json:"sessionId"`
	From      messaging.Address `json:"from"`
	hostCommand
}

//wire:command set_agent_listed
type setAgentListedCommand struct {
	SessionID string `json:"sessionId"`
	Listed    bool   `json:"listed"`
	hostCommand
}

// Which session sent ("out") or was given ("in") a message; acks its sessionId.
//
//wire:command find_message_session
type findMessageSessionCommand struct {
	ID        string `json:"id"`
	Direction string `json:"direction" ts:"'in' | 'out'"`
	hostCommand
}

//wire:command set_messaging_paused
type setMessagingPausedCommand struct {
	Paused bool `json:"paused"`
	hostCommand
}

// Messaging is the agent-messaging service the browser protocol drives
// (docs/agent-messaging.md). Federation carries these commands like any other;
// origin is the federation origin of a relayed command ("" for this host's own
// browsers).
type Messaging interface {
	Deliver(ctx context.Context, origin string, env messaging.Envelope) messaging.Result
	LocalDirectory(requester *messaging.Address, query string) []messaging.DirectoryEntry
	HandleLinkRequest(ctx context.Context, origin string, from, to messaging.Address, reason string) messaging.LinkRequestResult
	HandlePull(origin string) ([]messaging.Envelope, error)
	HandlePullAck(origin string, ids []string, results []messaging.PullAck) (int, error)
	Links(sessionID string) (messaging.LinksView, error)
	SetLink(sessionID string, in messaging.LinkInput) error
	DeleteLink(sessionID string, from messaging.Address) error
	DeleteSessionLink(sessionID string, from messaging.Address) error
	SetListed(sessionID string, listed bool) error
	MessageSession(id, direction string) (string, error)
	State() messaging.State
	SetPaused(paused bool) error
	PeopleAdmin(req messaging.PeopleAdminRequest) ([]messaging.PersonInfo, error)
}

// BroadcastAgentLinks sends a session's current links to every browser
// subscribed to it.
func (h *Handler) BroadcastAgentLinks(sessionID string) {
	if h.opts.Messaging == nil {
		return
	}
	view, err := h.opts.Messaging.Links(sessionID)
	if err != nil {
		slog.Debug("agent links broadcast skipped", "session_id", sessionID, "error", err)
		return
	}
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.mu.Lock()
		_, subscribed := c.subs[sessionID]
		c.mu.Unlock()
		if subscribed {
			c.send(newAgentLinksMessage(view))
		}
	}
}

// BroadcastMessagingState sends the host-wide messaging state (kill switch) to
// every connected browser.
func (h *Handler) BroadcastMessagingState() {
	if h.opts.Messaging == nil {
		return
	}
	h.broadcast(messagingStateMessage{Paused: h.opts.Messaging.State().Paused}, nil)
}

// handlePeopleAdmin lists or changes the people who may message this host's
// paddlers. Only a browser (or a host with admin access) sends it; agents have
// no tool for it, so granting access stays with the user.
func (c *connection) handlePeopleAdmin(m clientMessage) {
	svc := c.server.opts.Messaging
	if svc == nil {
		c.commandError(m, errors.New("agent messaging is unavailable"))
		return
	}
	people, err := svc.PeopleAdmin(messaging.PeopleAdminRequest{Action: m.Action, Person: m.Person, Name: m.Name, Slug: m.Slug})
	if err != nil {
		slog.Warn("people browser action failed", "action", m.Action, "person", m.Person, "paddler", m.Slug, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
		return
	}
	if m.Action != "list" {
		slog.Info("people browser action applied", "action", m.Action, "person", m.Person, "paddler", m.Slug, "origin", m.FederationOrigin)
	}
	c.send(peopleAdminMessage{reply: replyTo(m), People: people})
}

// handleMessaging serves the agent-messaging commands. Browser-originated
// commands are trusted like any other; commands relayed by federation have
// already passed the executing host's access-level check, and carry the
// requesting host as FederationOrigin.
func (c *connection) handleMessaging(m clientMessage) {
	svc := c.server.opts.Messaging
	if svc == nil {
		c.commandError(m, errors.New("agent messaging is unavailable"))
		return
	}
	switch m.T {
	case "list_agent_links":
		view, err := svc.Links(m.SessionID)
		if err != nil {
			c.commandError(m, err)
			return
		}
		links := newAgentLinksMessage(view)
		links.CorrID = m.CorrID
		c.send(links)
	case "set_agent_link":
		if m.Link == nil {
			c.commandError(m, errors.New("link is required"))
			return
		}
		link := *m.Link
		link.Origin = m.FederationOrigin
		if err := svc.SetLink(m.SessionID, link); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
		c.server.BroadcastAgentLinks(m.SessionID)
	case "delete_agent_link", "delete_session_link":
		if m.From == nil {
			c.commandError(m, errors.New("from is required"))
			return
		}
		remove := svc.DeleteLink
		if m.T == "delete_session_link" {
			remove = svc.DeleteSessionLink
		}
		if err := remove(m.SessionID, *m.From); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
		c.server.BroadcastAgentLinks(m.SessionID)
	case "set_agent_listed":
		if m.Listed == nil {
			c.commandError(m, errors.New("listed is required"))
			return
		}
		if err := svc.SetListed(m.SessionID, *m.Listed); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
		c.server.BroadcastAgentLinks(m.SessionID)
	case "find_message_session":
		sessionID, err := svc.MessageSession(m.ID, m.Direction)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sessionID)
	case "get_messaging_state":
		c.send(messagingStateMessage{reply: replyTo(m), Paused: svc.State().Paused})
	case "set_messaging_paused":
		if m.Paused == nil {
			c.commandError(m, errors.New("paused is required"))
			return
		}
		if err := svc.SetPaused(*m.Paused); err != nil {
			c.commandError(m, err)
			return
		}
		c.send(ackMessage{reply: replyTo(m)})
		c.server.BroadcastMessagingState()
	case "agent_directory":
		entries := svc.LocalDirectory(m.Requester, m.Query)
		c.sendHost(hostMessage{"t": "agent_directory", "entries": entries}.answering(m.CorrID))
	case "agent_message_deliver":
		if m.Envelope == nil {
			c.commandError(m, errors.New("envelope is required"))
			return
		}
		res := svc.Deliver(context.Background(), m.FederationOrigin, *m.Envelope)
		reply := hostMessage{"t": "agent_message_result", "id": res.ID, "status": res.Status}
		if res.Error != "" {
			reply["error"] = res.Error
			if res.Message != "" {
				reply["message"] = res.Message
			}
		}
		c.sendHost(reply.answering(m.CorrID))
	case "agent_message_pull":
		// The caller's identity is the federation origin and nothing else;
		// requester is only checked against it.
		if m.Requester != nil && m.Requester.Host != m.FederationOrigin {
			slog.Warn("agent pull refused: requester does not match the federation origin", "origin", m.FederationOrigin, "requester", m.Requester.Host)
			c.commandError(m, errors.New("requester does not match the requesting host"))
			return
		}
		envelopes, err := svc.HandlePull(m.FederationOrigin)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.sendHost(hostMessage{"t": "agent_message_pull_result", "envelopes": envelopes}.answering(m.CorrID))
	case "agent_message_pull_ack":
		changed, err := svc.HandlePullAck(m.FederationOrigin, m.IDs, m.Results)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.sendHost(hostMessage{"t": "agent_message_pull_ack_result", "applied": changed}.answering(m.CorrID))
	case "agent_link_request":
		if m.From == nil || m.To == nil {
			c.commandError(m, errors.New("from and to are required"))
			return
		}
		res := svc.HandleLinkRequest(context.Background(), m.FederationOrigin, *m.From, *m.To, m.Reason)
		reply := hostMessage{"t": "agent_link_request_result", "status": res.Status}
		if res.Error != "" {
			reply["error"] = res.Error
			if res.Message != "" {
				reply["message"] = res.Message
			}
		}
		c.sendHost(reply.answering(m.CorrID))
	}
}
