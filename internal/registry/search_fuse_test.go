package registry

import (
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
	fused := fuseHits(text, similar, 10)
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
	if got := fuseHits(text, similar, 2); len(got) != 2 {
		t.Fatalf("limit ignored: %d hits", len(got))
	}
}
