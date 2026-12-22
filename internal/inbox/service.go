// Package inbox dispatches durable work addressed to standing paddlers.
package inbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// A failure known to precede the turn (no session yet, the paddler's harness
// not starting, a claim superseded) is retried with doubling delays from
// retryBackoff, capped at maxRetryDelay: 1s, 2s, ... 256s, then 5m steps,
// about 33 minutes over maxAttempts tries, so a network outage of that length
// does not fail the item. A retrying head holds back its lane meanwhile.
const (
	maxWorkers    = 8
	maxAttempts   = 15
	retryBackoff  = time.Second
	maxRetryDelay = 5 * time.Minute
)

// retryDelay is the wait after a failed attempt (1-based).
func retryDelay(attempt int) time.Duration {
	if attempt > 9 {
		return maxRetryDelay
	}
	return min(retryBackoff<<(attempt-1), maxRetryDelay)
}

type Options struct {
	Store    *store.Store
	Consume  func(context.Context, store.PaddlerInboxItem) (retry bool, err error)
	OnChange func()
	// OnClaimed, when set, receives each item as an attempt claims it, before
	// it is presented to a session.
	OnClaimed func(item store.PaddlerInboxItem)
	// OnSettled, when set, receives each attempt's recorded outcome: done,
	// failed, retry, paused or discarded.
	OnSettled func(item store.PaddlerInboxItem, outcome string)
}

type Service struct {
	opts Options
	wake chan struct{}

	mu      sync.Mutex
	started bool
	done    chan struct{}
}

func New(opts Options) *Service {
	return &Service{opts: opts, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

// Start recovers interrupted claims before allowing new work to be dispatched.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("paddler inbox already started")
	}
	n, err := s.opts.Store.RecoverPaddlerInbox(ctx)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("recover paddler inbox claims: %w", err)
	}
	s.started = true
	s.mu.Unlock()
	if n != 0 {
		slog.Info("paddler inbox claims recovered", "count", n)
		s.changed()
	}
	go s.serve(ctx)
	return nil
}

// Wait blocks until dispatch and all consumers have stopped. Cancel Start's
// context first. An attempt interrupted by shutdown remains recoverable.
func (s *Service) Wait() {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.done
	}
}

// Wake asks the dispatcher to check for newly actionable work.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) changed() {
	if s.opts.OnChange != nil {
		s.opts.OnChange()
	}
}

func (s *Service) serve(ctx context.Context) {
	defer close(s.done)
	var workers sync.WaitGroup
	defer workers.Wait()
	finished := make(chan struct{}, maxWorkers)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	active := 0
	for ctx.Err() == nil {
		var wake <-chan struct{}
		var due <-chan time.Time
		if active < maxWorkers {
			wake = s.wake
			claim, err := s.opts.Store.ClaimPaddlerInbox(ctx)
			if claim != nil {
				active++
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer func() { finished <- struct{}{} }()
					s.consume(ctx, claim)
				}()
				continue
			}
			var next time.Time
			if err == nil {
				next, err = s.opts.Store.NextPaddlerInboxReadyAt(ctx)
			}
			if err != nil && ctx.Err() == nil {
				slog.Error("paddler inbox dispatch failed", "error", err)
				next = time.Now().Add(time.Second)
			}
			if !next.IsZero() {
				timer.Reset(time.Until(next))
				due = timer.C
			}
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-due:
		case <-finished:
			active--
		}
		timer.Stop()
	}
}

func (s *Service) consume(ctx context.Context, claim *store.PaddlerInboxClaim) {
	if ctx.Err() != nil {
		return
	}
	item := claim.Item
	log := slog.With("event_id", item.ID, "kind", item.Kind, "paddler", item.Slug, "attempt", item.Attempts)
	log.Info("paddler inbox item claimed", "outcome", "claimed")
	if s.opts.OnClaimed != nil {
		s.opts.OnClaimed(item)
	}
	s.changed()
	retry, deliveryErr := s.opts.Consume(ctx, item)
	if ctx.Err() != nil {
		if deliveryErr != nil {
			// Interrupted by shutdown: the claim stays and is redelivered.
			return
		}
		// The turn ran even though shutdown began meanwhile (a deferred
		// restart fires as soon as the session goes idle); record it, or
		// startup recovery would present it again.
		log.Info("paddler inbox item delivered during shutdown; recording it")
		ctx = context.WithoutCancel(ctx)
	}
	var retryAt time.Time
	if retry && item.Attempts < maxAttempts {
		retryAt = time.Now().Add(retryDelay(item.Attempts))
	}
	outcome, err := s.opts.Store.FinishPaddlerInbox(ctx, claim, deliveryErr, retry, retryAt)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("paddler inbox outcome not recorded", "error", err)
		}
		return
	}
	if outcome == "" {
		return
	}
	switch outcome {
	case "retry", "failed":
		// Consumer errors can contain user-controlled content; record their
		// type, not their message, alongside the durable outcome.
		log.Warn("paddler inbox attempt failed", "outcome", outcome, "error_type", fmt.Sprintf("%T", deliveryErr))
	default:
		log.Info("paddler inbox attempt settled", "outcome", outcome)
	}
	if s.opts.OnSettled != nil {
		s.opts.OnSettled(item, outcome)
	}
	s.changed()
}
