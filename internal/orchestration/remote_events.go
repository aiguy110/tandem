package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// HostAny in a subscription selects this host and every other host that lets
// this one view it.
const HostAny = "any"

// KindEventsMissed tells a script that a host's event log no longer reaches
// back to where this host stopped reading. It goes to every script subscribed
// to that host, whatever kinds it asked for, and is not a bus event: nothing
// can match on it.
const KindEventsMissed = "events_missed"

const (
	// The event log keeps events for eventLogAge, but at most eventLogKeep.
	eventLogAge  = 7 * 24 * time.Hour
	eventLogKeep = 10_000
	// eventLogPruneEvery is how many logged events go between prunings.
	eventLogPruneEvery = 500
	// One reply holds at most this many events and about this many bytes.
	eventPageLimit = 100
	eventPageBytes = 512 << 10

	// remotePollInterval is how often a subscribed host is read without a
	// push from it, since pushes can be lost.
	remotePollInterval = 5 * time.Minute
	remoteReadTimeout  = 30 * time.Second
)

// remoteKinds are the event kinds other hosts may read: what sessions, cards
// and scripts do, which a host with view access sees anyway. The others are a
// paddler's own business (its messages, timers, collections and proposals)
// and stay on their host.
var remoteKinds = []string{
	KindSessionIdle, KindSessionRequiresAction, KindTurnEnded, KindRateLimited,
	KindAttentionRaised, KindAttentionResolved, KindTurnCardChanged, KindScriptReported,
	KindAutomationJobBroken, KindAutomationJobDrifted, KindAutomationJobSuppressed,
	KindAutomationJobWakeFailed, KindAutomationJobEventsFailed, KindAutomationJobUpdate, KindSourceUpdateDiverged,
}

// RemoteHost is a connected host whose events this one may read.
type RemoteHost struct {
	ID   string // stable node ID
	Name string
}

// EventPage is a stretch of a host's event log, as another host reads it.
type EventPage struct {
	Events []Event           `json:"events"`
	Next   store.EventCursor `json:"next"`
	More   bool              `json:"more,omitempty"`
	Missed bool              `json:"missed,omitempty"`
}

// logEvent keeps ev for subscribers on other hosts.
func (s *Service) logEvent(ev Event) {
	if !slices.Contains(remoteKinds, ev.Kind) {
		return
	}
	log := slog.With("event_kind", ev.Kind, "event_id", ev.ID)
	ev.Detail = ""
	payload, err := json.Marshal(ev)
	if err == nil {
		var added bool
		if added, err = s.opts.Store.AppendEventLog(ev.Kind, ev.ID, string(payload)); err == nil && !added {
			return
		}
	}
	if err != nil {
		log.Error("event not logged for other hosts", "error", err)
		return
	}
	if s.logged++; s.logged%eventLogPruneEvery == 0 {
		s.pruneEventLog()
	}
	if s.opts.EventLogged != nil {
		s.opts.EventLogged()
	}
}

func (s *Service) pruneEventLog() {
	n, err := s.opts.Store.PruneEventLog(s.now().Add(-eventLogAge).UnixMilli(), eventLogKeep)
	if err != nil {
		slog.Error("event log prune failed", "error", err)
	} else if n > 0 {
		slog.Info("event log pruned", "events", n)
	}
}

// ReadEvents serves this host's event log to another host. Without a position
// it returns the end of the log.
func (s *Service) ReadEvents(after *store.EventCursor, kinds []string) (EventPage, error) {
	kinds = slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool { return !slices.Contains(remoteKinds, kind) })
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	page, err := s.opts.Store.ReadEventLog(after, kinds, eventPageLimit, eventPageBytes)
	if err != nil {
		return EventPage{}, err
	}
	out := EventPage{Events: make([]Event, 0, len(page.Events)), Next: page.Next, More: page.More, Missed: page.Missed}
	for _, raw := range page.Events {
		var ev Event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return EventPage{}, fmt.Errorf("logged event unreadable: %w", err)
		}
		out.Events = append(out.Events, ev)
	}
	return out, nil
}

// normalizeHost validates the host of a script subscription. Only those name
// one: triggers and intents watch their own host.
func (m Match) normalizeHost(owner string) (Match, error) {
	if m.Host = strings.TrimSpace(m.Host); m.Host == "" {
		return m, nil
	}
	if strings.EqualFold(m.Host, HostAny) {
		m.Host = HostAny
	}
	if !slices.Contains(remoteKinds, m.Kind) {
		return m, fmt.Errorf("%s events stay on their own host; host works with: %s", m.Kind, strings.Join(slices.Sorted(slices.Values(remoteKinds)), ", "))
	}
	switch scope := strings.TrimSpace(m.Scope); {
	case scope == "":
		m.Scope = ScopeAny
	case scope == ScopeOwn && owner != OwnerUser:
		return m, errors.New("scope own is this host's paddler, so it cannot be combined with host; use paddler:<slug> to name one on another host")
	}
	return m, nil
}

// onThisHost reports whether m covers this host's own events.
func (s *Service) onThisHost(m Match) bool {
	if m.Host == "" || m.Host == HostAny {
		return true
	}
	if s.opts.MatchHost == nil {
		return false
	}
	_, local, err := s.opts.MatchHost(m.Host)
	return err == nil && local
}

// remoteReader tracks the reading of other hosts' event logs.
type remoteReader struct {
	kick chan struct{}

	mu     sync.Mutex
	all    bool            // every host is to be read
	due    map[string]bool // hosts to read, by node ID
	active map[string]bool // hosts being read
	errs   map[string]string
	wg     sync.WaitGroup
}

func newRemoteReader() *remoteReader {
	return &remoteReader{kick: make(chan struct{}, 1), due: map[string]bool{}, active: map[string]bool{}, errs: map[string]string{}}
}

func (r *remoteReader) signal(mark func()) {
	r.mu.Lock()
	mark()
	r.mu.Unlock()
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// RemoteEventsLogged tells the service that the host with a node ID logged an
// event or connected. It never blocks.
func (s *Service) RemoteEventsLogged(hostID string) {
	s.remote.signal(func() { s.remote.due[hostID] = true })
}

// RemoteHostsChanged tells the service that a host may have become readable.
func (s *Service) RemoteHostsChanged() {
	s.remote.signal(func() {})
}

// SubscriptionsChanged tells the service that script jobs were registered,
// removed, paused or resumed.
func (s *Service) SubscriptionsChanged() {
	s.remote.signal(func() { s.remote.all = true })
}

func (s *Service) runRemote(ctx context.Context) {
	defer s.remote.wg.Wait()
	poll := time.NewTicker(remotePollInterval)
	defer poll.Stop()
	known := map[string]bool{}
	s.SubscriptionsChanged()
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			s.remote.mu.Lock()
			s.remote.all = true
			s.remote.mu.Unlock()
		case <-s.remote.kick:
		}
		s.remote.mu.Lock()
		all, due := s.remote.all, s.remote.due
		s.remote.all, s.remote.due = false, map[string]bool{}
		s.remote.mu.Unlock()

		subs, err := s.remoteSubscriptions()
		if err != nil {
			slog.Error("remote event subscriptions not loaded", "error", err)
			continue
		}
		s.forgetRemoteHosts(subs)
		if len(subs.jobs) == 0 {
			known = map[string]bool{}
			continue
		}
		now := map[string]bool{}
		for _, host := range s.opts.RemoteHosts() {
			now[host.ID] = true
			if subs.wants(host.ID) && (all || due[host.ID] || !known[host.ID]) {
				s.readRemote(ctx, host)
			}
		}
		known = now
	}
}

// remoteSubs are the script subscriptions that reach other hosts.
type remoteSubs struct {
	jobs []remoteJob
	any  bool
	ids  map[string]bool
	// unresolved means that a named host is not known now, so the hosts
	// wanted are not all in ids.
	unresolved bool
}

type remoteJob struct {
	id, owner string
	matches   []Match // with Host resolved to a node ID, or HostAny
}

func (r remoteSubs) wants(hostID string) bool { return r.any || r.ids[hostID] }

// on returns the job's matches for events of hostID.
func (j remoteJob) on(hostID string) []Match {
	var out []Match
	for _, m := range j.matches {
		if m.Host == HostAny || m.Host == hostID {
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) remoteSubscriptions() (remoteSubs, error) {
	subs := remoteSubs{ids: map[string]bool{}}
	jobs, err := s.opts.Store.AutomationSubscriptions()
	if err != nil {
		return subs, err
	}
	for _, job := range jobs {
		var matches []Match
		if err := json.Unmarshal(job.Events, &matches); err != nil {
			slog.Error("stored script subscription unreadable", "job_id", job.ID, "error", err)
			continue
		}
		j := remoteJob{id: job.ID, owner: SubscriptionOwner(job.DefaultAgentProfile)}
		for _, m := range matches {
			switch m.Host {
			case "":
				continue
			case HostAny:
				subs.any = true
			default:
				id, local, err := s.opts.MatchHost(m.Host)
				if err != nil {
					slog.Warn("subscribed host not known", "job_id", job.ID, "script", job.ScriptPath, "host", m.Host, "error", err)
					subs.unresolved = true
					continue
				}
				if local {
					continue
				}
				m.Host = id
				subs.ids[id] = true
			}
			j.matches = append(j.matches, m)
		}
		if len(j.matches) > 0 {
			subs.jobs = append(subs.jobs, j)
		}
	}
	return subs, nil
}

// forgetRemoteHosts drops the positions in logs that no script reads now, so
// a later subscription starts at the end of the log.
func (s *Service) forgetRemoteHosts(subs remoteSubs) {
	if subs.any || subs.unresolved {
		return
	}
	cursors, err := s.opts.Store.RemoteEventCursors()
	if err != nil {
		slog.Error("remote event positions not loaded", "error", err)
		return
	}
	for host := range cursors {
		if subs.ids[host] {
			continue
		}
		if err := s.opts.Store.DeleteRemoteEventCursor(host); err != nil {
			slog.Error("remote event position not removed", "host", host, "error", err)
			continue
		}
		slog.Info("stopped reading a host's events: no script subscribes to it", "host", host)
	}
}

// readRemote reads what host logged since the last time, in the background.
// While a read is running, another request makes it look again afterwards.
func (s *Service) readRemote(ctx context.Context, host RemoteHost) {
	r := s.remote
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[host.ID] {
		r.due[host.ID] = true
		return
	}
	r.active[host.ID] = true
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		err := s.catchUp(ctx, host)
		failure := ""
		if err != nil {
			failure = err.Error()
		}
		r.mu.Lock()
		delete(r.active, host.ID)
		again := r.due[host.ID]
		before := r.errs[host.ID]
		if failure == "" {
			delete(r.errs, host.ID)
		} else {
			r.errs[host.ID] = failure
		}
		r.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		switch {
		case failure != "" && failure != before:
			slog.Warn("host's events not read; trying again later", "host", host.ID, "host_name", host.Name, "retry_in", remotePollInterval.String(), "error", err)
		case failure == "" && before != "":
			slog.Info("host's events readable again", "host", host.ID, "host_name", host.Name)
		}
		if again {
			r.signal(func() {})
		}
	}()
}

// catchUp queues host's events since the stored position for the scripts
// subscribed to them.
func (s *Service) catchUp(ctx context.Context, host RemoteHost) error {
	for ctx.Err() == nil {
		subs, err := s.remoteSubscriptions()
		if err != nil {
			return err
		}
		if !subs.wants(host.ID) {
			return nil
		}
		cursor, err := s.opts.Store.RemoteEventCursor(host.ID)
		if err != nil {
			return err
		}
		var kinds []string
		for _, job := range subs.jobs {
			for _, m := range job.on(host.ID) {
				if !slices.Contains(kinds, m.Kind) {
					kinds = append(kinds, m.Kind)
				}
			}
		}
		slices.Sort(kinds)
		readCtx, cancel := context.WithTimeout(ctx, remoteReadTimeout)
		page, err := s.opts.ReadRemoteEvents(readCtx, host.ID, cursor, kinds)
		cancel()
		if err != nil {
			return err
		}
		if page.Next.Log == "" || (page.More && len(page.Events) == 0) {
			return errors.New("the host sent an invalid event log page")
		}
		log := slog.With("host", host.ID, "host_name", host.Name)
		if cursor == nil {
			log.Info("reading a host's events from now on", "log", page.Next.Log, "seq", page.Next.Seq, "kinds", kinds)
			page.Events, page.Missed, page.More = nil, false, false
		} else if page.Next == *cursor && !page.Missed {
			return nil
		} else if page.More && page.Next.Log == cursor.Log && page.Next.Seq <= cursor.Seq {
			return errors.New("the host's event log does not advance")
		}
		var matches []store.RemoteEventMatch
		if page.Missed {
			log.Warn("events of a host were missed", "from_log", cursor.Log, "from_seq", cursor.Seq, "log", page.Next.Log, "seq", page.Next.Seq)
			if matches, err = missedEvents(subs.jobs, host, *cursor, s.now()); err != nil {
				return err
			}
		}
		for _, ev := range page.Events {
			more, err := matchRemote(subs.jobs, host, ev)
			if err != nil {
				return err
			}
			matches = append(matches, more...)
		}
		queued, err := s.opts.Store.QueueRemoteEvents(host.ID, page.Next, matches)
		if err != nil {
			return err
		}
		if queued > 0 {
			log.Info("host's events queued for scripts", "events", len(page.Events), "queued", queued, "seq", page.Next.Seq, "more", page.More)
			if s.opts.ScriptEventsQueued != nil {
				s.opts.ScriptEventsQueued()
			}
		}
		if !page.More {
			return nil
		}
	}
	return ctx.Err()
}

func matchRemote(jobs []remoteJob, host RemoteHost, ev Event) ([]store.RemoteEventMatch, error) {
	// The other host applies these limits too; it may be another version.
	if !slices.Contains(remoteKinds, ev.Kind) || len(ev.Chain) > maxChain {
		return nil, nil
	}
	var chain string
	if len(ev.Chain) > 0 {
		data, err := json.Marshal(ev.Chain)
		if err != nil {
			return nil, err
		}
		chain = string(data)
	}
	subj := newSubject(ev)
	var out []store.RemoteEventMatch
	for _, job := range jobs {
		// IDs in a chain are random, so they are unique across hosts.
		if slices.Contains(ev.Chain, job.id) ||
			!slices.ContainsFunc(job.on(host.ID), func(m Match) bool { return m.matches(subj, job.owner) }) {
			continue
		}
		payload, err := json.Marshal(scriptEvent(ev, job.owner, host))
		if err != nil {
			return nil, err
		}
		out = append(out, store.RemoteEventMatch{Kind: ev.Kind, ID: host.ID + "/" + ev.ID,
			OrchJobMatch: store.OrchJobMatch{JobID: job.id, Payload: string(payload), Chain: chain}})
	}
	return out, nil
}

func missedEvents(jobs []remoteJob, host RemoteHost, from store.EventCursor, now time.Time) ([]store.RemoteEventMatch, error) {
	id := fmt.Sprintf("%s:%d", from.Log, from.Seq)
	payload, err := json.Marshal(scriptEvent(Event{Kind: KindEventsMissed, ID: id, At: now, Fields: map[string]string{}}, OwnerUser, host))
	if err != nil {
		return nil, err
	}
	var out []store.RemoteEventMatch
	for _, job := range jobs {
		if len(job.on(host.ID)) > 0 {
			out = append(out, store.RemoteEventMatch{Kind: KindEventsMissed, ID: host.ID + "/" + id,
				OrchJobMatch: store.OrchJobMatch{JobID: job.id, Payload: string(payload)}})
		}
	}
	return out, nil
}

// scriptEvent is ev as a script of owner receives it. host is the zero value
// for this host's events.
func scriptEvent(ev Event, owner string, host RemoteHost) ScriptEvent {
	fields := ev.Fields
	if fields == nil {
		fields = map[string]string{}
	}
	return ScriptEvent{Kind: ev.Kind, ID: ev.ID, At: ev.At, Host: host.ID, HostName: host.Name,
		Fields: fields, Scope: ev.Scope, Text: ev.keywordText(owner)}
}
