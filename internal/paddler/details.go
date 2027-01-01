package paddler

import (
	"context"
	"errors"
	"fmt"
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
//
//ts:name PaddlerInboxEntry
type InboxEntry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	State    string `json:"state" ts:"'pending' | 'done' | 'failed' | 'discarded'"`
	Claimed  bool   `json:"claimed,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	Lane     string `json:"lane"`
	Summary  string `json:"summary"`
	// SessionID is the session the item was handed to, which may have closed
	// since; empty until then.
	SessionID string `json:"sessionId,omitempty"`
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
//
//ts:name PaddlerThread
type Thread struct {
	Thread       string `json:"thread"`
	SessionID    string `json:"sessionId"`
	Live         bool   `json:"live,omitempty"`
	CreatedAt    string `json:"createdAt"`
	LastActiveAt string `json:"lastActiveAt"`
}

// FileGrant is a directory every session of the paddler may read and write
// below, though it lies outside the session's workspace.
//
//ts:name PaddlerFileGrant
type FileGrant struct {
	Path      string `json:"path"`
	CreatedAt string `json:"createdAt"`
}

// Details is what the list view leaves out: recent inbox items, threads, file
// grants and when each live session last had a message.
//
//ts:name PaddlerDetails
//ts:export
type Details struct {
	Slug    string       `json:"slug"`
	Inbox   []InboxEntry `json:"inbox" ts:"nonnull"`
	Threads []Thread     `json:"threads" ts:"nonnull"`
	// Absent from hosts older than file grants.
	FileGrants []FileGrant `json:"fileGrants" ts:"nonnull,optional"`
	// Session id to RFC3339 time; sessions without a message are absent.
	// Older hosts omit it.
	LastMessages map[string]string `json:"lastMessages" ts:"nonnull,optional"`
}

func (s *Service) Details(ctx context.Context, slug string) (Details, error) {
	row, err := s.lookup(slug)
	if err != nil {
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
	grants, err := s.opts.Store.PaddlerFileGrants(slug)
	if err != nil {
		return Details{}, err
	}
	var live []string
	for _, agent := range s.opts.Sessions.List() {
		if ident := agent.Spec.Paddler; ident != nil && ident.Slug == slug || ident == nil && agent.ID == row.PrimarySession {
			live = append(live, agent.ID)
		}
	}
	messages, err := s.opts.Store.LastMessages(live)
	if err != nil {
		return Details{}, err
	}
	d := Details{Slug: slug, LastMessages: make(map[string]string, len(messages)), Inbox: make([]InboxEntry, 0, len(items)), Threads: make([]Thread, 0, len(threads)), FileGrants: make([]FileGrant, 0, len(grants))}
	for _, g := range grants {
		d.FileGrants = append(d.FileGrants, FileGrant{Path: g.Path, CreatedAt: formatTime(g.CreatedAt)})
	}
	for id, at := range messages {
		d.LastMessages[id] = formatTime(at)
	}
	holders := make(map[string]string, len(threads))
	for _, t := range threads {
		holders[t.Thread] = t.Session
	}
	for _, item := range items {
		sessionID := item.Session
		if sessionID == "" && (item.State == "done" || item.State == "failed") {
			// Finished before sessions were recorded: its thread's session.
			sessionID = holders[item.Lane]
		}
		e := InboxEntry{
			ID: item.ID, Kind: item.Kind, State: item.State, Claimed: item.Claimed, Attempts: item.Attempts, Lane: item.Lane,
			Acknowledged: item.AcknowledgedAt > 0,
			SessionID:    sessionID,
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

// RevokeFileGrant removes the paddler's grant for dir. It takes effect on the
// next access of every session; session-only grants are not affected.
func (s *Service) RevokeFileGrant(ctx context.Context, slug, dir string) error {
	if _, err := s.lookup(slug); err != nil {
		return err
	}
	found, err := s.opts.Store.RevokePaddlerFileGrant(slug, dir, "user")
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("paddler %s has no file grant for %s", slug, dir)
	}
	slog.Info("paddler file grant revoked", "paddler", slug, "grant", dir)
	return ctx.Err()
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
