package messaging

import (
	"log/slog"

	"github.com/aiguy110/tandem/internal/lineage"
)

// lineageSource is who sent env, for the lineage of the session that takes it.
func (s *Service) lineageSource(env Envelope) lineage.Source {
	src := lineage.Source{
		Kind: lineage.Message, Host: env.From.Host, Agent: env.From.Agent, Session: env.FromSession, Name: env.From.Name,
		ThreadID: env.ThreadID, MessageID: env.ID,
	}
	if src.Host == s.selfID() {
		src.Host = ""
	}
	_, isPaddler := paddlerSlug(src.Agent)
	_, isUser := userHandle(src.Agent)
	if src.Session == "" && !isPaddler && !isUser {
		// A host that does not name the sending session still names a
		// session that sends as itself.
		src.Session = src.Agent
	}
	return src
}

// LineageRequest returns who asked when env, which a session here took, is a
// request for work. Answers are not: a reply or decline, or a further message
// from an agent on a thread the recipient opened itself.
func (s *Service) LineageRequest(env Envelope) (lineage.Source, bool) {
	switch env.Kind {
	case KindAsk:
	case KindSend:
		if _, isUser := userHandle(env.From.Agent); isUser {
			break
		}
		opened, err := s.st.AgentMsgThreadOpened(env.To.Agent, env.ThreadID)
		if err != nil {
			slog.Warn("agent thread opener lookup failed; counting the message as a request", "envelope_id", env.ID, "thread_id", env.ThreadID, "error", err)
		}
		if opened {
			return lineage.Source{}, false
		}
	default:
		return lineage.Source{}, false
	}
	return s.lineageSource(env), true
}
