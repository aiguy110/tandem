package attention

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// Item is one lifetime of an attention source.
type Item = store.AttentionItem

// HiddenForGood hides a card until its item resolves.
const HiddenForGood = -1

const (
	feedRetention     = 7 * 24 * time.Hour
	feedSweepInterval = 15 * time.Second
)

type feedSubscriber struct {
	id uint64
	fn func()
}

type feedChange struct {
	event       Item // zero for changes without a lifecycle event
	subscribers []feedSubscriber
}

// Feed tracks the open attention sources and their recent resolved lifetimes.
type Feed struct {
	db    *store.Store
	event func(Item)
	// EndedPrompt returns the prompt whose turn ended at an event, or "". Set
	// it before serving Summaries.
	EndedPrompt func(sessionID string, seq int64) (string, error)

	// Hold mu across each write so other writers and readers only see changes
	// in commit order. Delivery is queued in that same order, but unlocked.
	mu          sync.RWMutex
	open        map[string]Item
	resolved    map[string][]Item // oldest lifetime first, per source ID
	subscribers []feedSubscriber  // immutable snapshots, copied on subscribe/unsubscribe
	nextSub     uint64
	pending     []feedChange
	delivering  bool
}

// NewFeed restores durable attention, expiring stale and transient items and
// deleting old history. Only new transitions (including expiry) emit events.
func NewFeed(db *store.Store, event func(Item)) (*Feed, error) {
	now := time.Now()
	expired, err := db.SweepAttentionItems(now.UnixMilli(), now.Add(-feedRetention).UnixMilli(), true)
	if err != nil {
		return nil, fmt.Errorf("sweep attention at startup: %w", err)
	}
	items, err := db.AttentionItems()
	if err != nil {
		return nil, fmt.Errorf("load attention items: %w", err)
	}
	f := &Feed{db: db, event: event, open: make(map[string]Item), resolved: make(map[string][]Item)}
	for _, item := range items {
		if item.ResolvedAt == 0 {
			f.open[item.ID] = item
			slog.Info("attention item restored", "kind", item.Kind, "subject", item.Subject, "id", item.ID)
		} else {
			f.resolved[item.ID] = append(f.resolved[item.ID], item)
		}
	}
	slices.Sort(expired)
	for _, id := range expired {
		f.publish(f.resolved[id][len(f.resolved[id])-1])
	}
	return f, nil
}

// Raise opens a source, or replaces the data on an already-open lifetime.
// RaisedAt is assigned when omitted, and stays fixed until the next lifetime.
func (f *Feed) Raise(item Item) error {
	if item.ID == "" {
		return errors.New("attention item id is required")
	}
	item.ResolvedAt, item.Resolution = 0, ""
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	prev, exists := f.open[item.ID]
	if exists {
		if sameSourceData(prev, item) {
			return nil
		}
		item.RaisedAt, item.Chain = prev.RaisedAt, prev.Chain
		// A hidden card comes back if its state turns into something else,
		// such as progress into a failure.
		item.HiddenUntil = 0
		if item.Severity == prev.Severity {
			item.HiddenUntil = prev.HiddenUntil
		}
	} else {
		item.HiddenUntil = 0
		if item.RaisedAt == 0 {
			item.RaisedAt = time.Now().UnixMilli()
		}
	}
	if len(item.Details) == 0 {
		item.Details = nil
	} else if !json.Valid(item.Details) {
		return errors.New("attention item details must be valid JSON")
	}
	if err := f.db.PutAttentionItem(item); err != nil {
		return fmt.Errorf("save attention item: %w", err)
	}
	item.Details = bytes.Clone(item.Details)
	if !exists {
		item.Chain = slices.Clone(item.Chain)
	}
	f.open[item.ID] = item
	if exists {
		deliver = f.queueLocked(Item{})
	} else {
		deliver = f.queueLocked(item)
	}
	return nil
}

func sameSourceData(a, b Item) bool {
	return a.Kind == b.Kind && a.Subject == b.Subject && a.SourceRef == b.SourceRef &&
		a.Title == b.Title && a.Message == b.Message && a.Severity == b.Severity &&
		a.HostID == b.HostID && a.HostName == b.HostName &&
		a.Blocking == b.Blocking && a.Transient == b.Transient && a.ExpiresAt == b.ExpiresAt &&
		bytes.Equal(a.Details, b.Details)
}

// Hide keeps an open item's card out of the rail until the given time (Unix
// milliseconds), or with HiddenForGood until the item resolves. The item stays
// open, and whatever waits on it keeps waiting.
func (f *Feed) Hide(id string, until int64) error {
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	item, exists := f.open[id]
	if !exists {
		return errors.New("attention item is not open")
	}
	var err error
	deliver, err = f.hideLocked(item, until)
	return err
}

func (f *Feed) hideLocked(item Item, until int64) (deliver bool, err error) {
	item.HiddenUntil = until
	if err := f.db.PutAttentionItem(item); err != nil {
		return false, fmt.Errorf("save hidden attention item: %w", err)
	}
	f.open[item.ID] = item
	return f.queueLocked(Item{}), nil
}

// Rename gives an open item a new ID and changes nothing else about it, so that
// another lifetime can be raised under the old one.
func (f *Feed) Rename(id, newID string) error {
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	item, exists := f.open[id]
	if !exists {
		return errors.New("attention item is not open")
	}
	if err := f.db.RenameAttentionItem(id, newID); err != nil {
		return fmt.Errorf("rename attention item: %w", err)
	}
	delete(f.open, id)
	item.ID = newID
	f.open[newID] = item
	deliver = f.queueLocked(Item{})
	return nil
}

// Resolve closes an open lifetime. A missing or already-resolved ID is a no-op.
func (f *Feed) Resolve(id, resolution string) error {
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	item, exists := f.open[id]
	if !exists {
		return nil
	}
	var err error
	deliver, err = f.resolveLocked(item, resolution)
	return err
}

func (f *Feed) resolveLocked(item Item, resolution string) (bool, error) {
	item.ResolvedAt, item.Resolution = time.Now().UnixMilli(), resolution
	if err := f.db.ResolveAttentionItem(item.ID, item.ResolvedAt, resolution); err != nil {
		return false, fmt.Errorf("resolve attention item: %w", err)
	}
	f.recordResolutionLocked(item)
	return f.queueLocked(item), nil
}

func (f *Feed) recordResolutionLocked(item Item) {
	delete(f.open, item.ID)
	item.Chain = nil
	f.resolved[item.ID] = append(f.resolved[item.ID], item)
}

// Get returns the open lifetime of id, or its latest retained resolution.
func (f *Feed) Get(id string) (Item, bool) {
	f.mu.RLock()
	item, ok := f.open[id]
	if !ok {
		if history := f.resolved[id]; len(history) != 0 {
			item, ok = history[len(history)-1], true
		}
	}
	f.mu.RUnlock()
	item.Chain = nil
	item.Details = bytes.Clone(item.Details)
	return item, ok
}

// Open returns the open items of one kind and subject, in no particular order.
func (f *Feed) Open(kind, subject string) []Item {
	var items []Item
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, item := range f.open {
		if item.Kind == kind && item.Subject == subject {
			item.Chain = nil
			item.Details = bytes.Clone(item.Details)
			items = append(items, item)
		}
	}
	return items
}

// List returns matching lifetimes newest first. Empty state defaults to open.
// Since, when nonzero, includes items raised or resolved at or after that time
// according to the item's state. A nil blocking filter matches both values.
func (f *Feed) List(state string, since int64, blocking *bool) []Item {
	items := []Item{}
	matches := func(item Item) bool {
		return (since == 0 || effectiveTime(item) >= since) && (blocking == nil || item.Blocking == *blocking)
	}
	f.mu.RLock()
	if state == "" || state == "open" || state == "all" {
		for _, item := range f.open {
			if matches(item) {
				items = append(items, item)
			}
		}
	}
	if state == "resolved" || state == "all" {
		for _, history := range f.resolved {
			// A stable sort puts the newest lifetime first even if two
			// resolutions of the same source fall in the same millisecond.
			for i := len(history) - 1; i >= 0; i-- {
				if item := history[i]; matches(item) {
					items = append(items, item)
				}
			}
		}
	}
	f.mu.RUnlock()
	slices.SortStableFunc(items, func(a, b Item) int {
		if order := cmp.Compare(effectiveTime(b), effectiveTime(a)); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for i := range items {
		items[i].Chain = nil
		items[i].Details = bytes.Clone(items[i].Details)
	}
	return items
}

func effectiveTime(item Item) int64 {
	if item.ResolvedAt != 0 {
		return item.ResolvedAt
	}
	return item.RaisedAt
}

// Subscribe observes changes, including open-item edits and history pruning.
// The returned function stops future changes from being queued for fn.
func (f *Feed) Subscribe(fn func()) func() {
	f.mu.Lock()
	f.nextSub++
	id := f.nextSub
	f.subscribers = append(f.subscribers[:len(f.subscribers):len(f.subscribers)], feedSubscriber{id: id, fn: fn})
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, sub := range f.subscribers {
			if sub.id == id {
				f.subscribers = slices.Delete(slices.Clone(f.subscribers), i, i+1)
				return
			}
		}
	}
}

func (f *Feed) queueLocked(event Item) bool {
	if event.ID == "" && len(f.subscribers) == 0 {
		return false
	}
	f.pending = append(f.pending, feedChange{event: event, subscribers: f.subscribers})
	if f.delivering {
		return false
	}
	f.delivering = true
	return true
}

func (f *Feed) unlockAndDeliver(deliver *bool) {
	f.mu.Unlock()
	if !*deliver {
		return
	}
	for {
		f.mu.Lock()
		if len(f.pending) == 0 {
			f.delivering = false
			f.mu.Unlock()
			return
		}
		batch := f.pending
		f.pending = nil
		f.mu.Unlock()
		for _, change := range batch {
			if change.event.ID != "" {
				f.publish(change.event)
			}
			for _, sub := range change.subscribers {
				sub.fn()
			}
		}
	}
}

func (f *Feed) publish(item Item) {
	message := "attention item raised"
	if item.ResolvedAt != 0 {
		message = "attention item resolved"
	}
	slog.Info(message, "kind", item.Kind, "subject", item.Subject, "id", item.ID, "resolution", item.Resolution)
	if f.event != nil {
		item.Details = bytes.Clone(item.Details)
		item.Chain = slices.Clone(item.Chain)
		f.event(item)
	}
}

// Run sweeps timed expirations and resolved history until ctx is canceled.
func (f *Feed) Run(ctx context.Context) {
	ticker := time.NewTicker(feedSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := f.sweep(time.Now()); err != nil {
				slog.Warn("attention feed sweep failed", "error", err)
			}
		}
	}
}

func (f *Feed) sweep(now time.Time) error {
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	cutoff := now.Add(-feedRetention).UnixMilli()
	expired, err := f.db.SweepAttentionItems(now.UnixMilli(), cutoff, false)
	if err != nil {
		return err
	}
	pruned := false
	for id, history := range f.resolved {
		retained := slices.DeleteFunc(history, func(item Item) bool { return item.ResolvedAt < cutoff })
		if len(retained) == 0 {
			delete(f.resolved, id)
		} else {
			f.resolved[id] = retained
		}
		pruned = pruned || len(retained) != len(history)
	}
	slices.Sort(expired)
	for _, id := range expired {
		item := f.open[id]
		item.ResolvedAt, item.Resolution = now.UnixMilli(), "expired"
		f.recordResolutionLocked(item)
		deliver = f.queueLocked(item) || deliver
	}
	if pruned && len(expired) == 0 {
		deliver = f.queueLocked(Item{})
	}
	for _, item := range f.open {
		if item.HiddenUntil > 0 && item.HiddenUntil <= now.UnixMilli() {
			slog.Info("attention reminder due", "kind", item.Kind, "subject", item.Subject, "id", item.ID)
			queued, err := f.hideLocked(item, 0)
			if err != nil {
				return err
			}
			deliver = queued || deliver
		}
	}
	return nil
}
