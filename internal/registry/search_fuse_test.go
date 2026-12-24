package registry

import (
	"slices"
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

func TestFuseHitsRanksAgreementFirstAndKeepsHighlights(t *testing.T) {
	highlighted := store.HistoryExcerpt{Text: "deploy", Highlights: []store.Highlight{{Start: 0, End: 6}}}
	text := []store.HistorySearchHit{
		{EntryID: 1, Match: store.HistoryExcerpt{Text: "word only"}},
		{EntryID: 2, Match: highlighted},
	}
	similar := []store.HistorySearchHit{
		{EntryID: 2, Semantic: true, Match: store.HistoryExcerpt{Text: "deploy"}},
		{EntryID: 3, Semantic: true, Match: store.HistoryExcerpt{Text: "meaning only"}},
	}
	fused := fuseHits(text, similar)
	if len(fused) != 3 || fused[0].EntryID != 2 {
		t.Fatalf("fused order = %+v", fused)
	}
	if fused[0].Semantic || len(fused[0].Match.Highlights) != 1 {
		t.Fatalf("entry found by both lost its full-text hit: %+v", fused[0])
	}
	last := fused[2]
	if last.EntryID != 3 || !last.Semantic || !(fused[1].Score < last.Score) {
		t.Fatalf("semantic-only hit = %+v after %+v", last, fused[1])
	}
}

func TestFuseHitsOrdersByKindOfMatchBeforeScore(t *testing.T) {
	text := []store.HistorySearchHit{
		{EntryID: 1, Phrase: store.PhraseExact},
		{EntryID: 2, Phrase: store.PhrasePassage},
		{EntryID: 3},
		{EntryID: 4},
	}
	// Agreement lifts entry 4 within its tier only; 5 leads the semantic list.
	similar := []store.HistorySearchHit{{EntryID: 5, Semantic: true}, {EntryID: 4, Semantic: true}}
	var order []int64
	for _, hit := range fuseHits(text, similar) {
		order = append(order, hit.EntryID)
	}
	if want := []int64{1, 2, 4, 3, 5}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}
