package daemon

import (
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// watchRequests records the requests a session takes from messages and
// orchestration (docs/session-overview.md, "Lineage"), as their transcript
// events are logged. What the user types in the session is not recorded: its
// transcript already says so. Subagents take work from their parent only.
func watchRequests(db *store.Store, messages *messaging.Service, sess *session.Session) {
	if sess.Spec.Subagent != nil {
		return
	}
	// Steered messages arrive on other goroutines than the turn they join.
	var mu sync.Mutex
	turn := ""
	unsubscribe := sess.OnEvent(func(le eventlog.LoggedEvent) {
		var src lineage.Source
		switch le.Event.Kind {
		case "prompt_started":
			var payload struct{ PromptID string }
			if json.Unmarshal(le.Event.Payload, &payload) == nil {
				mu.Lock()
				turn = payload.PromptID
				mu.Unlock()
			}
			return
		case "agent_message":
			var payload struct {
				Direction string
				Envelope  messaging.Envelope
			}
			if json.Unmarshal(le.Event.Payload, &payload) != nil || payload.Direction != "in" {
				return
			}
			var ok bool
			if src, ok = messages.LineageRequest(payload.Envelope); !ok {
				return
			}
		case "user_message":
			var payload struct {
				Orchestration struct{ Lineage *lineage.Source }
			}
			if json.Unmarshal(le.Event.Payload, &payload) != nil || payload.Orchestration.Lineage == nil {
				return
			}
			src = *payload.Orchestration.Lineage
		default:
			return
		}
		mu.Lock()
		promptID := turn
		mu.Unlock()
		log := slog.With("session_id", sess.ID, "seq", le.Seq, "prompt_id", promptID, "kind", src.Kind, "host", src.Host, "from", src.Agent, "from_session", src.Session, "thread_id", src.ThreadID, "message_id", src.MessageID)
		if err := db.AddSessionRequest(sess.ID, le.Seq, promptID, src); err != nil {
			log.Error("session request not recorded", "error", err)
			return
		}
		log.Info("session request recorded")
	})
	go func() {
		<-sess.Done()
		unsubscribe()
	}()
}
