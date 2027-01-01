package registry

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

type SessionSearchHit struct {
	EntryID   string                `json:"entryId"`
	Role      string                `json:"role,omitempty"`
	Kind      string                `json:"kind,omitempty"`
	Timestamp string                `json:"timestamp,omitempty"`
	Match     store.HistoryExcerpt  `json:"match"`
	Before    *store.HistoryExcerpt `json:"before,omitempty"`
	After     *store.HistoryExcerpt `json:"after,omitempty"`
	// Subagent titles the subagent whose transcript matched when the hit
	// is in a child of the listed session rather than in the session itself.
	Subagent string `json:"subagent,omitempty"`
	// Semantic marks a hit found by meaning; its excerpt has no highlights.
	Semantic bool `json:"semantic,omitempty"`
	// Phrase is "exact" when the entry contains the whole query verbatim and
	// "passage" when it contains a run of its words.
	Phrase store.PhraseMatch `json:"phrase,omitempty"`
}

// SessionSearchQuery is one search_sessions request.
type SessionSearchQuery struct {
	Query             string
	Limit             int
	MaxHitsPerSession int
	// TextOnly skips the semantic search, which waits on an embedder.
	TextOnly bool
}

type SessionSearchResponse struct {
	Results []SessionSearchResult
	// SemanticPending reports that a TextOnly search left out a semantic one;
	// repeating it without TextOnly may find more.
	SemanticPending bool
}

type SessionSearchResult struct {
	Session ResumableSession   `json:"session"`
	Score   float64            `json:"score"`
	Hits    []SessionSearchHit `json:"hits" ts:"nonnull"`
}

// SearchSessions groups normalized FTS entry hits by their preferred resumable
// catalog session. SearchHistory sanitizes ordinary user input into literal
// MATCH terms; callers never supply SQLite FTS syntax. Canceling ctx abandons
// the search.
func (r *Registry) SearchSessions(ctx context.Context, q SessionSearchQuery) (response SessionSearchResponse, err error) {
	start := time.Now()
	var textDone, semanticDone time.Time
	defer func() {
		// Stage timings only: the query itself is user content.
		args := []any{"query_bytes", len(q.Query), "text_only", q.TextOnly, "results", len(response.Results), "elapsed_ms", time.Since(start).Milliseconds()}
		if !semanticDone.IsZero() {
			args = append(args, "text_ms", textDone.Sub(start).Milliseconds(), "semantic_ms", semanticDone.Sub(textDone).Milliseconds(), "catalog_ms", time.Since(semanticDone).Milliseconds())
		}
		if err != nil {
			args = append(args, "error", err)
		}
		slog.Info("session search finished", args...)
	}()
	limit, maxHitsPerSession := q.Limit, q.MaxHitsPerSession
	if limit <= 0 {
		limit = 30
	} else if limit > 50 {
		limit = 50
	}
	if maxHitsPerSession <= 0 {
		maxHitsPerSession = 3
	} else if maxHitsPerSession > 5 {
		maxHitsPerSession = 5
	}
	rawLimit := min(limit*maxHitsPerSession*2, 100)
	raw, err := r.store.SearchHistory(ctx, q.Query, rawLimit)
	if err != nil {
		return response, err
	}
	textDone = time.Now()
	semantic := r.hooks.semanticSearcher()
	if _, quoted := store.QuotedQuery(q.Query); semantic != nil && !quoted {
		if q.TextOnly {
			response.SemanticPending = true
		} else if similar, err := semantic.Search(ctx, q.Query, rawLimit); ctx.Err() != nil {
			return response, ctx.Err()
		} else if err != nil {
			// Full-text results stand alone when the embedder is slow or down.
			slog.Warn("semantic history search failed", "error", err)
		} else {
			raw = fuseHits(raw, similar)
		}
	}
	semanticDone = time.Now()
	response.Results = []SessionSearchResult{}
	if len(raw) == 0 {
		return response, nil
	}
	catalog, err := r.catalogForHits(ctx, raw)
	if err != nil {
		return response, err
	}
	byKey, byAgentID := catalog.byKey, catalog.byAgentID

	grouped := make(map[string]*SessionSearchResult)
	seenHits := make(map[string]map[string]struct{})
	order := make([]string, 0, min(limit, len(raw)))
	var indexed []store.HistorySession // loaded on the first hit in a subagent transcript
	for _, hit := range raw {
		item, ok := byKey[catalogKey(hit.Session.Agent, hit.Session.ExternalID)]
		subagent := ""
		if sessionID := hit.Session.SessionID; sessionID != "" {
			// A subagent's transcript is found through its root session,
			// which is what the catalog lists and what resumes.
			root := r.subagents.root(sessionID)
			if preferred, found := byAgentID[root]; found {
				item, ok = preferred, true
			} else if root != sessionID {
				continue
			}
			if root != sessionID {
				subagent = hit.Session.Title
			}
		} else if hit.Session.ParentExternalID != "" {
			// Likewise for an imported subagent transcript.
			if indexed == nil {
				if indexed, err = r.store.HistorySessions(hit.Session.Source); err != nil {
					return response, err
				}
			}
			root, found := historyRoot(hit.Session, indexed)
			if !found {
				continue
			}
			if item, ok = byKey[catalogKey(root.Agent, root.ExternalID)]; !ok {
				continue
			}
			subagent = hit.Session.Title
		}
		if !ok {
			item = r.historyCatalogSession(hit.Session)
		}
		groupKey := catalogKey(item.Agent, item.ExternalSessionID)
		group := grouped[groupKey]
		if group == nil {
			if len(order) >= limit {
				continue
			}
			group = &SessionSearchResult{Session: item, Score: hit.Score, Hits: []SessionSearchHit{}}
			grouped[groupKey] = group
			seenHits[groupKey] = make(map[string]struct{})
			order = append(order, groupKey)
		}
		// Importers can expose the same logical assistant message through more
		// than one vendor event. Keep one normalized excerpt per role/kind so
		// duplicates do not consume the session's small visible hit allowance.
		hitKey := hit.Role + "\x00" + hit.Kind + "\x00" + strings.Join(strings.Fields(hit.Match.Text), " ")
		if _, duplicate := seenHits[groupKey][hitKey]; duplicate {
			continue
		}
		seenHits[groupKey][hitKey] = struct{}{}
		if len(group.Hits) >= maxHitsPerSession {
			continue
		}
		timestamp := ""
		if hit.Timestamp != nil {
			timestamp = time.UnixMilli(*hit.Timestamp).UTC().Format(time.RFC3339Nano)
		}
		group.Hits = append(group.Hits, SessionSearchHit{
			EntryID: hit.ExternalID, Role: hit.Role, Kind: hit.Kind, Timestamp: timestamp,
			Match: hit.Match, Before: hit.Before, After: hit.After, Subagent: subagent,
			Semantic: hit.Semantic, Phrase: hit.Phrase,
		})
		if hit.Score < group.Score {
			group.Score = hit.Score
		}
	}
	for _, groupKey := range order {
		response.Results = append(response.Results, *grouped[groupKey])
	}
	return response, nil
}

// hitTier orders kinds of match: the query verbatim, a passage of it, all of
// its words, then a similar meaning.
func hitTier(hit store.HistorySearchHit) int {
	switch {
	case hit.Phrase == store.PhraseExact:
		return 3
	case hit.Phrase == store.PhrasePassage:
		return 2
	case !hit.Semantic:
		return 1
	}
	return 0
}

// rrfK is the reciprocal-rank-fusion constant; 60 is the customary value.
const rrfK = 60

// fuseHits merges full-text and semantic hit lists, ordered by hitTier and
// within a tier by reciprocal rank fusion. An entry found by both keeps its
// highlighted full-text hit. Score becomes the negated fused score so lower
// stays better.
func fuseHits(text, similar []store.HistorySearchHit) []store.HistorySearchHit {
	if len(similar) == 0 {
		return text
	}
	scores := make(map[int64]float64, len(text)+len(similar))
	hits := make(map[int64]store.HistorySearchHit, len(text)+len(similar))
	for rank, hit := range text {
		scores[hit.EntryID] += 1 / float64(rrfK+rank+1)
		hits[hit.EntryID] = hit
	}
	for rank, hit := range similar {
		scores[hit.EntryID] += 1 / float64(rrfK+rank+1)
		if _, found := hits[hit.EntryID]; !found {
			hits[hit.EntryID] = hit
		}
	}
	fused := make([]store.HistorySearchHit, 0, len(hits))
	for id, hit := range hits {
		hit.Score = -scores[id]
		fused = append(fused, hit)
	}
	sort.SliceStable(fused, func(i, j int) bool {
		if a, b := hitTier(fused[i]), hitTier(fused[j]); a != b {
			return a > b
		}
		if fused[i].Score != fused[j].Score {
			return fused[i].Score < fused[j].Score
		}
		return fused[i].EntryID > fused[j].EntryID
	})
	return fused
}
