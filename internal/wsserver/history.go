package wsserver

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/registry"
)

var historyCommands = commands{
	"search_sessions":  {run: (*connection).searchSessions, parallelForward: true},
	"cancel_search":    {run: (*connection).cancelSearch, parallelForward: true},
	"refresh_history":  {run: (*connection).refreshHistory},
	"history_status":   {run: (*connection).historyStatus, parallelForward: true},
	"embedding_status": {run: (*connection).sendEmbeddingStatus, parallelForward: true},
}

type historyFields struct {
	MaxHits  int    `json:"maxHitsPerSession"`
	TextOnly bool   `json:"textOnly"`
	SearchID string `json:"searchId"`
	Reindex  bool   `json:"reindex"`
}

//wire:command search_sessions
type searchSessionsCommand struct {
	Query   string `json:"query"`
	Limit   int    `json:"limit,omitempty"`
	MaxHits int    `json:"maxHitsPerSession,omitempty"`
	// TextOnly skips the slower semantic search.
	TextOnly bool `json:"textOnly,omitempty"`
	// SearchID names the search for cancel_search.
	SearchID string `json:"searchId,omitempty"`
	hostCommand
}

//wire:command cancel_search
type cancelSearchCommand struct {
	SearchID string `json:"searchId"`
	hostCommand
}

//wire:command refresh_history
type refreshHistoryCommand struct {
	Agent   string `json:"agent"`
	Reindex bool   `json:"reindex,omitempty"`
	anyCommand
}

//wire:command history_status
type historyStatusCommand struct {
	Agent string `json:"agent,omitempty"`
	anyCommand
}

type HistoryLifecycle interface {
	TriggerStale(string)
	Refresh(string, bool) (bool, error)
	Status(string) ([]historyimport.AgentStatus, error)
}

// HistoryEvents is implemented by a HistoryLifecycle that reports committed
// index changes, so open Resume palettes can refresh without polling.
type HistoryEvents interface {
	Subscribe(func(agent string)) func()
}

// broadcastHistoryUpdated tells every browser an agent's history index
// changed. A parent relays it with the host ID like other host-wide events.
func (h *Handler) broadcastHistoryUpdated(agent string) {
	slog.Debug("broadcasting history update", "agent", agent)
	h.broadcast(historyUpdatedMessage{Agent: agent}, nil)
}

// startSearch answers search_sessions off the command queue, so neither other
// commands nor the next keystroke's search wait for it. cancel_search with the
// same searchId stops it; the ID is looked up daemon-wide because a federated
// search and its cancellation may arrive on different connections.
func (c *connection) startSearch(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		SearchSessions(context.Context, registry.SessionSearchQuery) (registry.SessionSearchResponse, error)
	})
	if !ok {
		c.send(sessionSearchMessage{reply: replyTo(m), Error: "session history search is unsupported"})
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	if m.SearchID != "" {
		c.server.searches.Store(m.SearchID, &cancel)
	}
	go func() {
		defer cancel()
		if m.SearchID != "" {
			defer c.server.searches.CompareAndDelete(m.SearchID, &cancel)
		}
		found, err := backend.SearchSessions(ctx, registry.SessionSearchQuery{
			Query: m.Query, Limit: m.Limit, MaxHitsPerSession: m.MaxHits, TextOnly: m.TextOnly,
		})
		if err != nil {
			c.send(sessionSearchMessage{reply: replyTo(m), Error: err.Error()})
			return
		}
		c.send(sessionSearchMessage{reply: replyTo(m), Query: &m.Query, Results: found.Results, SemanticPending: found.SemanticPending})
	}()
}

func (c *connection) searchSessions(m clientMessage) {
	if c.server.opts.History != nil {
		c.server.opts.History.TriggerStale("")
	}
	c.startSearch(m)
}

func (c *connection) cancelSearch(m clientMessage) {
	if cancel, ok := c.server.searches.Load(m.SearchID); ok {
		(*cancel.(*context.CancelFunc))()
	}
	c.send(ackMessage{reply: replyTo(m)})
}

func (c *connection) refreshHistory(m clientMessage) {
	if c.server.opts.History == nil {
		c.commandError(m, errors.New("session history import is unsupported"))
		return
	}
	scheduled, err := c.server.opts.History.Refresh(m.Agent, m.Reindex)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.send(historyRefreshMessage{reply: replyTo(m), Agent: m.Agent, Reindex: m.Reindex, Scheduled: scheduled})
}

func (c *connection) historyStatus(m clientMessage) {
	if c.server.opts.History == nil {
		c.send(historyStatusMessage{reply: replyTo(m), Agents: []historyimport.AgentStatus{}})
		return
	}
	status, err := c.server.opts.History.Status(m.Agent)
	if err != nil {
		c.send(historyStatusMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(historyStatusMessage{reply: replyTo(m), Agents: status})
}

func (c *connection) sendEmbeddingStatus(m clientMessage) {
	c.send(embeddingStatusMessage{reply: replyTo(m), Status: newEmbeddingStatus(c.server.opts.Semantic)})
}
