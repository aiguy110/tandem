package orchestration

import (
	"crypto/rand"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
)

// PublishTurnChange publishes what happened to a finished turn's card. Unlike
// attention_resolved, it also covers a card that was read or replied to but
// stays, and names the turn.
func (s *Service) PublishTurnChange(c attention.TurnChange) {
	id, chain := rand.Text(), c.Chain
	if c.Change == attention.TurnReplaced {
		chain = s.currentChain(c.SessionID)
	}
	s.enqueue(publication{build: func() (Event, bool) {
		sess := s.opts.Sessions.Get(c.SessionID)
		if sess == nil {
			slog.Info("turn card change not published: session gone", "session_id", c.SessionID, "prompt_id", c.PromptID, "change", c.Change)
			return Event{}, false
		}
		return s.sessionEvent(sess, KindTurnCardChanged, id, map[string]string{
			"promptId": c.PromptID, "change": c.Change, "cleared": strconv.FormatBool(c.Cleared)}, chain), true
	}})
}

// PublishAttention enqueues a persisted feed transition. Source payloads and
// human-facing copy may contain private material and never enter the bus.
func (s *Service) PublishAttention(item attention.Item) {
	kind, at := KindAttentionRaised, item.RaisedAt
	if item.ResolvedAt != 0 {
		kind, at = KindAttentionResolved, item.ResolvedAt
	}
	fields := map[string]string{"kind": item.Kind, "subject": item.Subject, "itemId": item.ID,
		"sourceRef": item.SourceRef, "blocking": strconv.FormatBool(item.Blocking)}
	if item.Resolution != "" {
		fields["resolution"] = item.Resolution
	}
	id := rand.Text()
	chain := item.Chain
	if attention.SessionKind(item.Kind) && len(chain) == 0 && item.ResolvedAt == 0 {
		chain = s.currentChain(item.Subject)
	}
	s.enqueue(publication{build: func() (Event, bool) {
		var scope Scope
		if attention.SessionKind(item.Kind) {
			scope.SessionID = item.Subject
			if sess := s.opts.Sessions.Get(item.Subject); sess != nil {
				scope = s.sessionEvent(sess, kind, id, nil, nil).Scope
			}
		} else if slug, ok := strings.CutPrefix(item.Subject, "paddler:"); ok {
			scope.Paddler = slug
		}
		return Event{Kind: kind, ID: id, At: time.UnixMilli(at), Fields: fields, Scope: scope, Chain: chain}, true
	}})
}
