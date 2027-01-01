package registry

import (
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/store"
)

// railOrder is the daemon-owned sessions-rail order (lower ranks first). Every
// browser, and every federation parent viewing this host, renders Summaries in
// this order.
type railOrder struct {
	store *store.Store
	mu    sync.RWMutex
	ranks map[string]int64
}

// newRailOrder loads persisted rail positions and places live sessions
// that predate them above the ranked ones, newest first, matching where a
// freshly spawned session lands. Subagent sessions nest under their parent
// and never hold a rail position; ranks earlier versions gave them are dropped
// so the daemon's order never lists a child ahead of its parent.
func newRailOrder(st *store.Store) (*railOrder, error) {
	ranks, err := st.SessionRailRanks()
	if err != nil {
		return nil, err
	}
	live, err := st.LiveSessions()
	if err != nil {
		return nil, err
	}
	assigned := map[string]int64{}
	for _, rec := range live { // oldest first
		var spec struct {
			Subagent *agentadapter.SubagentSpec `json:"subagent"`
		}
		if json.Unmarshal(rec.Spec, &spec) == nil && spec.Subagent != nil {
			delete(ranks, rec.ID)
			continue
		}
		if _, ok := ranks[rec.ID]; ok {
			continue
		}
		ranks[rec.ID] = topRank(ranks)
		assigned[rec.ID] = ranks[rec.ID]
	}
	if len(assigned) > 0 {
		slog.Info("assigned sessions rail ranks to unranked live sessions", "count", len(assigned))
		if err := st.SetSessionRailRanks(assigned); err != nil {
			return nil, err
		}
	}
	return &railOrder{store: st, ranks: ranks}, nil
}

// topRank is a rank that sorts above every rank in ranks.
func topRank(ranks map[string]int64) int64 {
	top := int64(0)
	first := true
	for _, rank := range ranks {
		if first || rank < top {
			top, first = rank, false
		}
	}
	if first {
		return 0
	}
	return top - 1
}

// placeAtTop gives a session that has no rail position one above every
// other session. Restored sessions keep their persisted position.
func (o *railOrder) placeAtTop(id string) {
	o.mu.Lock()
	if _, ok := o.ranks[id]; ok {
		o.mu.Unlock()
		return
	}
	rank := topRank(o.ranks)
	o.ranks[id] = rank
	o.mu.Unlock()
	if err := o.store.SetSessionRailRanks(map[string]int64{id: rank}); err != nil {
		slog.Warn("persist new session rail rank failed", "session_id", id, "rank", rank, "err", err)
	}
}

func (o *railOrder) forget(id string) {
	o.mu.Lock()
	delete(o.ranks, id)
	o.mu.Unlock()
}

// sort puts summaries in rail order.
func (o *railOrder) sort(summaries []Summary) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	sort.Slice(summaries, func(i, j int) bool { return railLess(o.ranks, summaries[i].ID, summaries[j].ID) })
}

// move puts id just before (or after) targetID among ids and persists the
// whole resulting order. It leaves out ids without a position: one just
// closed, or one about to be placed at the top.
func (o *railOrder) move(ids []string, id, targetID string, after bool) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.ranks[id]; !ok {
		return errors.New("no such live agent")
	}
	if _, ok := o.ranks[targetID]; !ok {
		return errors.New("no such live reorder target")
	}
	order := make([]string, 0, len(ids))
	for _, other := range ids {
		if _, ok := o.ranks[other]; ok {
			order = append(order, other)
		}
	}
	sort.Slice(order, func(i, j int) bool { return railLess(o.ranks, order[i], order[j]) })
	ranks := make(map[string]int64, len(order))
	place := func(id string) { ranks[id] = int64(len(ranks)) }
	for _, other := range order {
		if other == id {
			continue
		}
		if other == targetID && !after {
			place(id)
		}
		place(other)
		if other == targetID && after {
			place(id)
		}
	}
	if err := o.store.SetSessionRailRanks(ranks); err != nil {
		return err
	}
	for other, rank := range ranks {
		o.ranks[other] = rank
	}
	slog.Info("reordered sessions rail", "session_id", id, "target_id", targetID, "after", after, "position", ranks[id], "count", len(ranks))
	return nil
}

func railLess(ranks map[string]int64, a, b string) bool {
	ra, aok := ranks[a]
	rb, bok := ranks[b]
	if aok != bok {
		return aok // unranked sessions are transient; keep them below ranked ones
	}
	if ra != rb {
		return ra < rb
	}
	return a < b
}

// Reorder moves a live session to just before (or after) another in the
// shared sessions rail and persists the whole resulting order.
func (r *Registry) Reorder(id, targetID string, after bool) error {
	if id == targetID {
		return nil
	}
	if s := r.roster.get(id); s == nil {
		return errors.New("no such live agent")
	} else if s.Spec.Subagent != nil {
		return errors.New("subagent sessions follow their parent")
	}
	if s := r.roster.get(targetID); s == nil {
		return errors.New("no such live reorder target")
	} else if s.Spec.Subagent != nil {
		return errors.New("subagent sessions follow their parent")
	}
	// Agents still restoring keep their place so a reorder during startup
	// does not collide with their persisted ranks. Subagent sessions have no
	// rail position of their own.
	live, restoring := r.roster.snapshot()
	ids := make([]string, 0, len(live)+len(restoring))
	for _, entry := range live {
		if entry.s.Spec.Subagent == nil {
			ids = append(ids, entry.s.ID)
		}
	}
	for _, pending := range restoring {
		if pending.spec.Subagent == nil {
			ids = append(ids, pending.rec.ID)
		}
	}
	return r.rail.move(ids, id, targetID, after)
}
