package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/store"
)

// A link request to a paddler with no open session has no session to raise
// its approval on, and must not start one. It shows instead as a card in the
// notifications rail of the paddler's own host, which only that host and its
// parents see: the requester's host is never asked. The card is only a view
// of the stored request, which is claimed when the user decides.

// LinkCardPrefix starts the notification ID of a link request card; the rest
// is the stored request's ID.
const LinkCardPrefix = "linkreq:"

const (
	linkCardAllow = "allow"
	linkCardDeny  = "deny"
)

// linkCards holds the request IDs that have a card up.
type linkCards struct {
	mu sync.Mutex
	m  map[string]struct{}
}

// IsLinkRequestNotification reports whether id names a link request card.
func IsLinkRequestNotification(id string) bool { return strings.HasPrefix(id, LinkCardPrefix) }

// raiseLinkCard shows the card for a pending inbound request to a paddler.
func (s *Service) raiseLinkCard(row store.AgentMsgLinkRequest) {
	slug, _ := paddlerSlug(row.Session)
	peer := Address{Host: row.PeerHost, Agent: row.PeerAgent, Name: row.PeerName}
	s.linkCards.mu.Lock()
	defer s.linkCards.mu.Unlock()
	if s.linkCards.m == nil {
		s.linkCards.m = map[string]struct{}{}
	}
	s.linkCards.m[row.ID] = struct{}{}
	s.opts.Notifications.Upsert(notifications.Notification{
		ID: LinkCardPrefix + row.ID, Severity: "attention",
		Title:   fmt.Sprintf("%s wants to message paddler %s", s.Ref(peer), s.paddlerAddress(slug).Name),
		Message: "Agent-provided reason (untrusted): " + row.Reason,
		Actions: []notifications.Action{{ID: linkCardAllow, Label: "Allow", Primary: true}, {ID: linkCardDeny, Label: "Deny"}},
	})
	slog.Info("agent link approval raised as a card: the paddler has no open session", "link_request_id", row.ID, "paddler", slug, "from", peer.String())
}

func (s *Service) clearLinkCard(id, resolution string) {
	s.linkCards.mu.Lock()
	defer s.linkCards.mu.Unlock()
	delete(s.linkCards.m, id)
	s.opts.Notifications.Resolve(LinkCardPrefix+id, resolution)
}

// HandleLinkCardAction applies the user's decision on a link request card.
func (s *Service) HandleLinkCardAction(_ context.Context, id, action string) (string, error) {
	if action != linkCardAllow && action != linkCardDeny {
		return "", fmt.Errorf("unknown action %q", action)
	}
	id = strings.TrimPrefix(id, LinkCardPrefix)
	// Read the request again: a rename of the paddler updates the stored row.
	rows, err := s.st.AgentMsgLinkRequests("in")
	if err != nil {
		return "", fmt.Errorf("read link request: %w", err)
	}
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		slug, ok := paddlerSlug(row.Session)
		if !ok {
			break
		}
		approved := action == linkCardAllow
		slog.Info("agent link request decided on its card", "link_request_id", id, "paddler", slug, "approved", approved)
		note, resolution := "", "approved"
		if !approved {
			note, resolution = "The link request was denied.", "denied"
		}
		s.resolveLinkRequest(s.paddlerAddress(slug), row, approved, note)
		s.clearLinkCard(id, resolution)
		return "", nil
	}
	s.clearLinkCard(id, "expired")
	return "", fmt.Errorf("this link request is no longer pending")
}

// expireLinkCards gives up on carded requests nobody answered in time, and
// clears the cards of requests that are gone (the paddler was archived).
func (s *Service) expireLinkCards(now time.Time) {
	s.linkCards.mu.Lock()
	ids := make([]string, 0, len(s.linkCards.m))
	for id := range s.linkCards.m {
		ids = append(ids, id)
	}
	s.linkCards.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	rows, err := s.st.AgentMsgLinkRequests("in")
	if err != nil {
		slog.Warn("agent link card expiry scan failed", "error", err)
		return
	}
	pending := make(map[string]store.AgentMsgLinkRequest, len(rows))
	for _, row := range rows {
		pending[row.ID] = row
	}
	for _, id := range ids {
		row, ok := pending[id]
		if ok && now.Sub(time.UnixMilli(row.CreatedAt)) < linkRequestMaxAge {
			continue
		}
		if slug, isPaddler := paddlerSlug(row.Session); ok && isPaddler {
			s.resolveLinkRequest(s.paddlerAddress(slug), row, false, "No decision was made on the link request.")
		}
		slog.Info("agent link card cleared without a decision", "link_request_id", id, "still_pending", ok)
		s.clearLinkCard(id, "expired")
	}
}
