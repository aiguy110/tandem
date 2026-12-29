package wsserver

import (
	"errors"
	"log/slog"
)

// lineageRequestLimit is how many of a session's latest requests are sent.
const lineageRequestLimit = 200

// handleLineage answers who started a session and who asked it for work, and,
// for another host's session, which sessions here it started.
func (c *connection) handleLineage(m clientMessage) {
	db := c.server.opts.PromptRequests
	if db == nil {
		c.commandError(m, errors.New("session lineage is unavailable"))
		return
	}
	fail := func(err error) {
		slog.Warn("session lineage read failed", "type", m.T, "session_id", m.SessionID, "origin", m.FederationOrigin, "error", err)
		c.commandError(m, err)
	}
	if m.T == "sessions_started_by" {
		if m.From == nil || m.From.Host == "" || m.From.Agent == "" {
			c.commandError(m, errors.New("from is required"))
			return
		}
		started, err := db.SessionsStartedBy(m.From.Host, m.From.Agent)
		if err != nil {
			fail(err)
			return
		}
		c.send(withCorr(map[string]any{"t": "sessions_started", "started": started}, m.CorrID))
		return
	}
	found, err := db.SessionLineage(m.SessionID, lineageRequestLimit)
	if err != nil {
		fail(err)
		return
	}
	c.send(withCorr(map[string]any{"t": "session_lineage", "sessionId": m.SessionID, "lineage": found}, m.CorrID))
}
