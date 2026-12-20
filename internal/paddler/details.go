package paddler

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/orchestration"
)

const (
	// detailsInboxLimit and detailsThreadLimit bound the lists in a
	// paddler's details view.
	detailsInboxLimit  = 50
	detailsThreadLimit = 50
)

// InboxEntry is one inbox item in a paddler's details view.
type InboxEntry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	State    string `json:"state"` // pending | done | failed | discarded
	Claimed  bool   `json:"claimed,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	Lane     string `json:"lane"`
	Summary  string `json:"summary"`
	// Acknowledged marks a failed item the user dismissed or a later run of
	// its schedule superseded; it no longer counts as a failure.
	Acknowledged bool `json:"acknowledged,omitempty"`
	// RFC3339. RetryAt is set for a pending item waiting out a retry delay.
	CreatedAt  string `json:"createdAt"`
	RetryAt    string `json:"retryAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// Thread is a conversation a paddler's session holds; replies on it come
// back to that session (or a revival of it).
type Thread struct {
	Thread       string `json:"thread"`
	SessionID    string `json:"sessionId"`
	Live         bool   `json:"live,omitempty"`
	CreatedAt    string `json:"createdAt"`
	LastActiveAt string `json:"lastActiveAt"`
}

// Details is what the list view leaves out: recent inbox items and threads.
type Details struct {
	Slug    string       `json:"slug"`
	Inbox   []InboxEntry `json:"inbox"`
	Threads []Thread     `json:"threads"`
}

func (s *Service) Details(ctx context.Context, slug string) (Details, error) {
	if _, err := s.lookup(slug); err != nil {
		return Details{}, err
	}
	items, err := s.opts.Store.PaddlerInboxEntries(ctx, slug, detailsInboxLimit)
	if err != nil {
		return Details{}, err
	}
	threads, err := s.opts.Store.PaddlerThreads(slug, detailsThreadLimit)
	if err != nil {
		return Details{}, err
	}
	d := Details{Slug: slug, Inbox: make([]InboxEntry, 0, len(items)), Threads: make([]Thread, 0, len(threads))}
	for _, item := range items {
		e := InboxEntry{
			ID: item.ID, Kind: item.Kind, State: item.State, Claimed: item.Claimed, Attempts: item.Attempts, Lane: item.Lane,
			Acknowledged: item.AcknowledgedAt > 0,
			Summary:      orchestration.InboxItemSummary(slug, item.Kind, item.Payload),
			CreatedAt:    formatTime(item.CreatedAt),
		}
		if item.State == "pending" && !item.Claimed && item.ReadyAt > item.CreatedAt {
			e.RetryAt = formatTime(item.ReadyAt)
		}
		if item.FinishedAt > 0 {
			e.FinishedAt = formatTime(item.FinishedAt)
		}
		d.Inbox = append(d.Inbox, e)
	}
	for _, t := range threads {
		d.Threads = append(d.Threads, Thread{
			Thread: t.Thread, SessionID: t.Session, Live: s.opts.Sessions.Get(t.Session) != nil,
			CreatedAt: formatTime(t.CreatedAt), LastActiveAt: formatTime(t.LastActiveAt),
		})
	}
	return d, ctx.Err()
}

// DismissInbox acknowledges a paddler's failed inbox items so they stop
// counting as failures: the item (kind, id) names, or all of them when id is
// empty. Dismissed items stay listed in the details until pruned.
func (s *Service) DismissInbox(ctx context.Context, slug, kind, id string) error {
	if _, err := s.lookup(slug); err != nil {
		return err
	}
	if id != "" && kind == "" {
		return errors.New("dismissing one inbox item needs its kind")
	}
	n, err := s.opts.Store.AcknowledgePaddlerInboxFailures(ctx, slug, kind, id)
	if err != nil {
		return err
	}
	slog.Info("paddler inbox failures dismissed", "paddler", slug, "kind", kind, "event_id", id, "acknowledged", n)
	if n > 0 {
		s.changed()
	}
	return nil
}
