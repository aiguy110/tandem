package semantic

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

// topics embeds text by counting words from a few synonym groups, so texts
// on one topic are similar without sharing a word.
var topics = [][]string{
	{"cat", "kitten", "feline", "purr"},
	{"car", "vehicle", "engine", "brake"},
	{"rain", "weather", "storm", "cloud"},
}

type fakeEmbedder struct {
	mu    sync.Mutex
	texts int
	// starting, when set, holds Embed until closed, or fails it if ctx ends.
	starting chan struct{}
}

func (f *fakeEmbedder) Embed(ctx context.Context, _ string, texts []string) ([][]float32, string, error) {
	if f.starting != nil {
		select {
		case <-f.starting:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	f.mu.Lock()
	f.texts += len(texts)
	f.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, len(topics)+1)
		vec[len(topics)] = 0.1 // keeps unrelated text off the zero vector
		for _, word := range strings.Fields(strings.ToLower(text)) {
			for t, group := range topics {
				for _, synonym := range group {
					if word == synonym {
						vec[t]++
					}
				}
			}
		}
		out[i] = vec
	}
	return out, "fake", nil
}

func (f *fakeEmbedder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.texts
}

func importSession(t *testing.T, db *store.Store, texts map[string]string) {
	t.Helper()
	var entries []store.HistoryEntry
	for _, id := range []string{"e1", "e2", "e3", "e4"} {
		class := "user"
		if id == "e3" {
			class = "tool_output"
		}
		entries = append(entries, store.HistoryEntry{ExternalID: id, Ordinal: int64(len(entries)), Role: "user", Class: class, Text: texts[id]})
	}
	if err := db.ReplaceHistorySession(store.HistorySession{
		Source: "test", Agent: "claude", ExternalID: "s1", Title: "chat", IndexedAt: 1, Resumable: true, SourceKey: "s1",
	}, entries); err != nil {
		t.Fatal(err)
	}
}

func TestIndexerEmbedsProseSearchesByMeaningAndReusesVectors(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	texts := map[string]string{
		"e1": "my kitten will purr on the sofa",
		"e2": "the engine needs a new brake pad",
		"e3": "feline feline feline tool output is never indexed",
		"e4": "ok thanks",
	}
	importSession(t, db, texts)

	embedder := &fakeEmbedder{}
	x := New(Options{Store: db, Embedder: embedder, Model: "m"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { x.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for s := x.Status(); s.State != "idle" || s.Embedded != 3; s = x.Status() {
		if time.Now().After(deadline) {
			t.Fatalf("indexer did not catch up: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if s := x.Status(); s.Total != 3 || s.Provider != "fake" || s.Error != "" {
		t.Fatalf("status = %+v", s)
	}
	if got := embedder.count(); got != 3 {
		t.Fatalf("embedded %d texts, want 3 (prose only)", got)
	}

	hits, err := x.Search(context.Background(), "feline", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ExternalID != "e1" || !hits[0].Semantic || hits[0].Match.Text != texts["e1"] {
		t.Fatalf("hits = %+v", hits)
	}
	hits, err = x.Search(context.Background(), "storm cloud", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("unrelated query hits = %+v, err %v", hits, err)
	}

	before := embedder.count()
	// A re-import recreates the entries; their vectors are reused by hash.
	importSession(t, db, texts)
	pending, err := db.PendingEmbeddingEntries("m", 10)
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending after re-import = %d, err %v", len(pending), err)
	}
	if saved, _, err := x.embedEntries(context.Background(), pending); err != nil || saved != 3 {
		t.Fatalf("saved %d, err %v", saved, err)
	}
	if got := embedder.count() - before; got != 0 {
		t.Fatalf("re-import embedded %d texts, want 0", got)
	}

	// Changed text drops the entry's chunks so it is embedded again.
	texts["e2"] = "heavy storm and rain"
	importSession(t, db, texts)
	if err := x.reload(); err != nil {
		t.Fatal(err)
	}
	pending, err = db.PendingEmbeddingEntries("m", 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.embedEntries(context.Background(), pending); err != nil {
		t.Fatal(err)
	}
	hits, err = x.Search(context.Background(), "weather", 10)
	if err != nil || len(hits) != 1 || hits[0].ExternalID != "e2" {
		t.Fatalf("hits after edit = %+v, err %v", hits, err)
	}
}

func TestCanceledSearchLeavesAStartingEmbedderRunning(t *testing.T) {
	embedder := &fakeEmbedder{starting: make(chan struct{})}
	x := New(Options{Embedder: embedder, Model: "m"})
	x.dim, x.ids, x.chunks, x.vecs = 4, []int64{1}, []int32{0}, []float32{1, 0, 0, 0}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := x.Search(ctx, "cat", 10); err == nil {
		t.Fatal("canceled search succeeded")
	}
	x.Warm() // used moments ago, so this adds no request
	close(embedder.starting)
	deadline := time.Now().Add(5 * time.Second)
	for embedder.count() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("canceling the search canceled the embedding")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := embedder.count(); got != 1 {
		t.Fatalf("embedded %d texts, want 1", got)
	}
}

func TestChunksSplitLongTextAtWhitespace(t *testing.T) {
	word := strings.Repeat("x", 99) + " "
	chunks := Chunks(strings.Repeat(word, 40))
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	for _, chunk := range chunks {
		if len(chunk) > chunkBytes || strings.HasPrefix(chunk, " ") || strings.HasSuffix(chunk, " ") {
			t.Fatalf("bad chunk of %d bytes", len(chunk))
		}
	}
	if got := len(Chunks(strings.Repeat(word, 1000))); got != maxChunks {
		t.Fatalf("got %d chunks, want the %d cap", got, maxChunks)
	}
}
