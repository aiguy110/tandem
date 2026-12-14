package orchestration

import (
	"crypto/rand"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
)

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
