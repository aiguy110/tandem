package registry

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/aiguy110/tandem/internal/session"
)

// roster is which sessions exist: the live ones with their working
// directories, the ones still restoring, and every name in use. It calls
// nothing outside itself while locked, so any other part may use it at any
// time.
type roster struct {
	mu   sync.RWMutex
	live map[string]liveSession
	// known holds every session ID ever given out, closed sessions included.
	known   map[string]bool
	counter int
	// restoring holds agents whose startup restore is still in flight, keyed
	// by session ID. restored is closed once the whole restore pass ends.
	restoring map[string]restoringAgent
	restored  <-chan struct{}
}

type liveSession struct {
	s   *session.Session
	cwd string
}

func newRoster(known map[string]bool, counter int) *roster {
	return &roster{live: map[string]liveSession{}, known: known, counter: counter, restoring: map[string]restoringAgent{}}
}

// get returns a live session, nil when there is none.
func (r *roster) get(id string) *session.Session {
	s, _ := r.lookup(id)
	return s
}

// lookup returns a live session and its working directory.
func (r *roster) lookup(id string) (*session.Session, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry := r.live[id]
	return entry.s, entry.cwd
}

func (r *roster) list() []*session.Session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*session.Session, 0, len(r.live))
	for _, entry := range r.live {
		out = append(out, entry.s)
	}
	return out
}

// snapshot lists the live sessions and the agents still restoring. Restore
// publishes the live session before it ends the agent's restoring entry; an
// agent in that overlap is listed as live only.
func (r *roster) snapshot() ([]liveSession, []restoringAgent) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	live := make([]liveSession, 0, len(r.live))
	for _, entry := range r.live {
		live = append(live, entry)
	}
	restoring := make([]restoringAgent, 0, len(r.restoring))
	for id, pending := range r.restoring {
		if _, ok := r.live[id]; ok {
			slog.Debug("session snapshot using live session during restore overlap", "session_id", id)
			continue
		}
		restoring = append(restoring, pending)
	}
	return live, restoring
}

// add makes s the live session id, reporting false if there already is one.
func (r *roster) add(id string, s *session.Session, cwd string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.live[id]; exists {
		return false
	}
	r.live[id] = liveSession{s, cwd}
	r.known[id] = true
	return true
}

// remove drops a live session and returns it. Its name stays known.
func (r *roster) remove(id string) *session.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.live[id].s
	delete(r.live, id)
	return s
}

// claimName reserves desired as a session ID, or a generated name when it is
// empty, suffixing it until it is unused.
func (r *roster) claimName(desired string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if desired == "" {
		r.counter++
		desired = fmt.Sprintf("%s-%d", nameWords[(r.counter-1)%len(nameWords)], r.counter)
	}
	candidate := desired
	for i := 2; r.known[candidate]; i++ {
		candidate = fmt.Sprintf("%s-%d", desired, i)
	}
	r.known[candidate] = true
	return candidate
}

// releaseName gives back a name whose session was never created.
func (r *roster) releaseName(id string) {
	r.mu.Lock()
	delete(r.known, id)
	r.mu.Unlock()
}

func (r *roster) nameKnown(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.known[name]
}

// uniqueName suffixes slug until it names no agent other than id.
func (r *roster) uniqueName(id, slug string) string {
	displayed := map[string]bool{}
	for _, s := range r.list() {
		if s.ID != id {
			displayed[s.DisplayName()] = true
		}
	}
	candidate := slug
	for i := 2; candidate != id && (displayed[candidate] || r.nameKnown(candidate)); i++ {
		candidate = fmt.Sprintf("%s-%d", slug, i)
	}
	return candidate
}

// beginRestore lists agents as restoring until endRestore. restored closes
// once the whole pass has ended.
func (r *roster) beginRestore(agents []restoringAgent, restored <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range agents {
		r.restoring[entry.rec.ID] = entry
	}
	r.restored = restored
}

// endRestore ends one agent's restore and wakes the lookups waiting for it.
func (r *roster) endRestore(entry restoringAgent) {
	r.mu.Lock()
	delete(r.restoring, entry.rec.ID)
	r.mu.Unlock()
	close(entry.done)
}

// restoreDone returns the channel closed when id's restore ends, nil when it
// is not restoring.
func (r *roster) restoreDone(id string) <-chan struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.restoring[id].done
}

// allRestored returns the channel closed when the startup restore pass ends,
// nil when none was started.
func (r *roster) allRestored() <-chan struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.restored
}
