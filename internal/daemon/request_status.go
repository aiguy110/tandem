package daemon

import (
	"encoding/json"
	"log/slog"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/session"
)

// blockForRequest records that a session waits on a daemon-raised request (a
// secret, a browser takeover, an extra browser). Only running work can be
// blocked: a background job can raise a request after its turn ended, and
// marking that idle session blocked would make it look busy, so the composer
// would offer steering a turn that does not exist.
func blockForRequest(s *session.Session) {
	if s == nil {
		return
	}
	if status := s.Status(); status != session.Working {
		slog.Info("request raised without running work", "session_id", s.ID, "status", status, "active_turn", s.ActiveTurn())
		return
	}
	pushRequestStatus(s, session.Blocked, "raised")
}

// unblockAfterRequest restores the status of a session whose daemon-raised
// request was resolved. A session that is not blocked, or that still waits on
// a permission or another live request, keeps its status. Resolution can race
// with an interrupt, so "working" is reported only while a turn is active.
func unblockAfterRequest(s *session.Session, otherLive bool) {
	if s == nil || s.Status() != session.Blocked || otherLive || len(s.PendingApprovals()) > 0 {
		return
	}
	status := session.Idle
	if s.ActiveTurn() {
		status = session.Working
	}
	pushRequestStatus(s, status, "resolved")
}

func pushRequestStatus(s *session.Session, status session.Status, request string) {
	slog.Info("session status set for request", "session_id", s.ID, "request", request, "previous", s.Status(), "status", status, "active_turn", s.ActiveTurn())
	payload, _ := json.Marshal(map[string]any{"kind": "status", "status": status})
	s.PushEvent(eventlog.Event{Kind: "status", Payload: payload})
}
