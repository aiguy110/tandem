// Package semantic keeps a vector index of resume-history prose and answers
// similarity queries over it. A background worker embeds entries that have no
// vectors yet through the inference router (GPU endpoints, federated hosts,
// then the builtin CPU model) and reports its progress, so a user whose CPU is
// busy with the backfill can see when it will finish.
package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// chunkBytes bounds one embedded chunk, well under the model's token
	// limit; maxChunks bounds how much of one very long entry is embedded.
	chunkBytes = 1500
	maxChunks  = 8
	// docPrefix and queryPrefix are EmbeddingGemma's retrieval prompts.
	docPrefix   = "title: none | text: "
	queryPrefix = "task: search result | query: "

	entriesPerCycle = 32
	textsPerBatch   = 16
	idlePoll        = 30 * time.Second
	reloadEvery     = 10 * time.Minute
	minBackoff      = time.Minute
	maxBackoff      = 10 * time.Minute
	batchTimeout    = 10 * time.Minute
	// QueryTimeout bounds embedding a search query; on timeout search
	// falls back to full-text results only.
	QueryTimeout = 3 * time.Second
	// queryEmbedTimeout bounds the embedding itself, which outlives a query
	// that gave up on it so an embedder being started still finishes.
	queryEmbedTimeout = time.Minute
	// warmEvery is how recently the embedder must have been used for Warm to
	// leave it alone; well under the builtin embedder's idle timeout.
	warmEvery = time.Minute
	// minSimilarity drops semantic matches too weak to be worth showing.
	minSimilarity = 0.35
	excerptRunes  = 280
)

// Embedder is the inference router's embedding call.
type Embedder interface {
	Embed(ctx context.Context, model string, texts []string) ([][]float32, string, error)
}

// Status is the indexer's progress, as shown in the UI.
type Status struct {
	// State is "idle" (caught up), "indexing", or "waiting" (backing off
	// after an error).
	State    string `json:"state"`
	Model    string `json:"model"`
	Provider string `json:"provider,omitempty"`
	Total    int    `json:"total"`
	Embedded int    `json:"embedded"`
	// EntriesPerSecond is a moving average over recent batches.
	EntriesPerSecond float64 `json:"entriesPerSecond,omitempty"`
	ETASeconds       int64   `json:"etaSeconds,omitempty"`
	Error            string  `json:"error,omitempty"`
	RetryAt          string  `json:"retryAt,omitempty"`
	UpdatedAt        string  `json:"updatedAt"`
}

// Options configures an Indexer.
type Options struct {
	Store    *store.Store
	Embedder Embedder
	Model    string
}

// Indexer embeds history prose in the background and searches it.
type Indexer struct {
	opts Options

	mu     sync.Mutex
	status Status
	// queriedAt is when a query embedding (or Warm) last began.
	queriedAt time.Time

	indexMu sync.RWMutex
	dim     int
	ids     []int64
	chunks  []int32
	vecs    []float32
}

// New returns an Indexer; Run starts its worker.
func New(opts Options) *Indexer {
	return &Indexer{opts: opts, status: Status{State: "idle", Model: opts.Model, UpdatedAt: now()}}
}

// Status returns the current progress.
func (x *Indexer) Status() Status {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.status
}

func (x *Indexer) setStatus(update func(*Status)) {
	x.mu.Lock()
	update(&x.status)
	x.status.UpdatedAt = now()
	x.mu.Unlock()
}

// Run embeds pending entries until ctx ends.
func (x *Indexer) Run(ctx context.Context) {
	log := slog.With("component", "semantic", "model", x.opts.Model)
	if err := x.reload(); err != nil {
		log.Warn("load semantic index failed", "error", err)
	}
	log.Info("semantic indexer started", "chunks", x.size())
	lastReload := time.Now()
	backoff := minBackoff
	dirty := false
	for ctx.Err() == nil {
		total, embedded, err := x.opts.Store.EmbeddingProgress(x.opts.Model)
		if err == nil {
			x.setStatus(func(s *Status) { s.Total, s.Embedded = total, embedded })
		}
		entries, err := x.opts.Store.PendingEmbeddingEntries(x.opts.Model, entriesPerCycle)
		if err == nil && len(entries) > 0 {
			if x.Status().State != "indexing" {
				x.setStatus(func(s *Status) { s.State = "indexing" })
			}
			start := time.Now()
			var provider string
			var done int
			done, provider, err = x.embedEntries(ctx, entries)
			if done > 0 {
				dirty = true
			}
			if err == nil {
				backoff = minBackoff
				rate := float64(done) / time.Since(start).Seconds()
				x.setStatus(func(s *Status) {
					s.State, s.Provider, s.Error, s.RetryAt = "indexing", provider, "", ""
					s.Embedded += done
					if s.EntriesPerSecond == 0 {
						s.EntriesPerSecond = rate
					} else {
						s.EntriesPerSecond = 0.7*s.EntriesPerSecond + 0.3*rate
					}
					s.ETASeconds = 0
					if remaining := s.Total - s.Embedded; remaining > 0 && s.EntriesPerSecond > 0 {
						s.ETASeconds = int64(float64(remaining) / s.EntriesPerSecond)
					}
				})
				if time.Since(lastReload) > reloadEvery {
					x.reloadLogged(log)
					lastReload = time.Now()
				}
				continue
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			retry := time.Now().Add(backoff)
			log.Warn("semantic indexing failed", "error", err, "retryIn", backoff)
			x.setStatus(func(s *Status) {
				s.State, s.Error, s.RetryAt = "waiting", err.Error(), retry.UTC().Format(time.RFC3339)
				s.EntriesPerSecond, s.ETASeconds = 0, 0
			})
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, maxBackoff)
			continue
		}
		if dirty {
			sweepStart := time.Now()
			removed, err := x.opts.Store.DeleteUnusedVectors(x.opts.Model)
			elapsed := time.Since(sweepStart)
			if err != nil {
				log.Warn("delete unused vectors failed", "error", err, "elapsed_ms", elapsed.Milliseconds())
			} else if removed > 0 || elapsed > time.Second {
				log.Info("deleted unused vectors", "count", removed, "elapsed_ms", elapsed.Milliseconds())
			}
			x.reloadLogged(log)
			lastReload = time.Now()
			dirty = false
			log.Info("semantic index caught up", "entries", x.Status().Embedded, "chunks", x.size())
		}
		x.setStatus(func(s *Status) {
			s.State, s.Error, s.RetryAt, s.EntriesPerSecond, s.ETASeconds = "idle", "", "", 0, 0
		})
		if !sleep(ctx, idlePoll) {
			return
		}
	}
}

func (x *Indexer) reloadLogged(log *slog.Logger) {
	if err := x.reload(); err != nil {
		log.Warn("reload semantic index failed", "error", err)
	}
}

type pendingEntry struct {
	entry  store.EmbeddingEntry
	chunks []store.EntryChunk
}

// embedEntries embeds the chunks of entries not already stored by hash and
// saves each entry. It returns how many entries it saved and the provider
// of the last embedding call.
func (x *Indexer) embedEntries(ctx context.Context, entries []store.EmbeddingEntry) (int, string, error) {
	model := x.opts.Model
	pending := make([]pendingEntry, len(entries))
	var hashes []string
	texts := make(map[string]string)
	for i, entry := range entries {
		pending[i].entry = entry
		for _, chunk := range Chunks(entry.Text) {
			doc := docPrefix + chunk
			hash := hashText(model, doc)
			pending[i].chunks = append(pending[i].chunks, store.EntryChunk{Hash: hash})
			if _, seen := texts[hash]; !seen {
				texts[hash] = doc
				hashes = append(hashes, hash)
			}
		}
	}
	existing, err := x.opts.Store.ExistingVectors(model, hashes)
	if err != nil {
		return 0, "", err
	}
	missing := hashes[:0]
	for _, hash := range hashes {
		if !existing[hash] {
			missing = append(missing, hash)
		}
	}
	vectors := make(map[string][]float32, len(missing))
	var provider string
	for start := 0; start < len(missing); start += textsPerBatch {
		batch := missing[start:min(start+textsPerBatch, len(missing))]
		inputs := make([]string, len(batch))
		for i, hash := range batch {
			inputs[i] = texts[hash]
		}
		batchCtx, cancel := context.WithTimeout(modelcall.WithFeature(ctx, modelcall.FeatureSearch), batchTimeout)
		vecs, used, err := x.opts.Embedder.Embed(batchCtx, model, inputs)
		cancel()
		if err != nil {
			return 0, provider, err
		}
		if len(vecs) != len(batch) {
			return 0, used, errors.New("semantic: embedder returned the wrong number of vectors")
		}
		provider = used
		for i, hash := range batch {
			vectors[hash] = normalize(vecs[i])
		}
	}
	saved := 0
	for _, p := range pending {
		for i := range p.chunks {
			p.chunks[i].Vec = vectors[p.chunks[i].Hash]
			p.chunks[i].Provider = provider
		}
		ok, err := x.opts.Store.SaveEntryChunks(model, p.entry.ID, p.entry.Text, p.chunks)
		if err != nil {
			return saved, provider, err
		}
		if !ok {
			continue
		}
		saved++
		x.append(p.entry.ID, p.chunks, vectors)
	}
	if provider == "" {
		provider = "cache"
	}
	return saved, provider, nil
}

// append adds freshly embedded chunks to the in-memory index. Chunks whose
// vector was reused from the store are picked up by the next reload.
func (x *Indexer) append(entryID int64, chunks []store.EntryChunk, vectors map[string][]float32) {
	x.indexMu.Lock()
	defer x.indexMu.Unlock()
	for i, chunk := range chunks {
		vec := vectors[chunk.Hash]
		if vec == nil || (x.dim != 0 && len(vec) != x.dim) {
			continue
		}
		x.dim = len(vec)
		x.ids = append(x.ids, entryID)
		x.chunks = append(x.chunks, int32(i))
		x.vecs = append(x.vecs, vec...)
	}
}

func (x *Indexer) reload() error {
	rows, err := x.opts.Store.EmbeddedChunks(x.opts.Model)
	if err != nil {
		return err
	}
	dim := 0
	if len(rows) > 0 {
		dim = len(rows[0].Vec)
	}
	ids := make([]int64, 0, len(rows))
	chunks := make([]int32, 0, len(rows))
	vecs := make([]float32, 0, len(rows)*dim)
	for _, row := range rows {
		if len(row.Vec) != dim {
			continue
		}
		ids = append(ids, row.EntryID)
		chunks = append(chunks, int32(row.Chunk))
		vecs = append(vecs, row.Vec...)
	}
	x.indexMu.Lock()
	x.dim, x.ids, x.chunks, x.vecs = dim, ids, chunks, vecs
	x.indexMu.Unlock()
	return nil
}

func (x *Indexer) size() int {
	x.indexMu.RLock()
	defer x.indexMu.RUnlock()
	return len(x.ids)
}

type match struct {
	entryID int64
	chunk   int32
	score   float32
}

// Search returns up to limit history entries most similar in meaning to
// query, best first, with Semantic set and an excerpt of the matching chunk.
// Score is the negated cosine similarity, so lower is better as with FTS.
func (x *Indexer) Search(ctx context.Context, query string, limit int) ([]store.HistorySearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" || x.size() == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, QueryTimeout)
	defer cancel()
	vec, err := x.embedQuery(ctx, query)
	if err != nil {
		return nil, err
	}
	matches := x.nearest(normalize(vec), limit)
	ids := make([]int64, len(matches))
	for i, m := range matches {
		ids[i] = m.entryID
	}
	found, err := x.opts.Store.HistoryEntryHits(ids)
	if err != nil {
		return nil, err
	}
	hits := make([]store.HistorySearchHit, 0, len(matches))
	for _, m := range matches {
		hit, ok := found[m.entryID]
		if !ok {
			continue
		}
		hit.Score = -float64(m.score)
		hit.Semantic = true
		hit.Match = store.HistoryExcerpt{Text: excerpt(hit.Match.Text, int(m.chunk))}
		hits = append(hits, hit)
	}
	return hits, nil
}

// embedQuery embeds query, giving up when ctx ends. The embedding continues
// regardless: ending it with the query would stop a starting embedder, and a
// burst of superseded searches would then never let it come up.
func (x *Indexer) embedQuery(ctx context.Context, query string) ([]float32, error) {
	x.mu.Lock()
	x.queriedAt = time.Now()
	x.mu.Unlock()
	type result struct {
		vec []float32
		err error
	}
	done := make(chan result, 1)
	go func() {
		embedCtx, cancel := context.WithTimeout(modelcall.WithFeature(context.WithoutCancel(ctx), modelcall.FeatureSearch), queryEmbedTimeout)
		defer cancel()
		vecs, _, err := x.opts.Embedder.Embed(embedCtx, x.opts.Model, []string{queryPrefix + query})
		if err == nil && len(vecs) != 1 {
			err = errors.New("semantic: embedder returned no query vector")
		}
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{vec: vecs[0]}
	}()
	select {
	case r := <-done:
		return r.vec, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Warm readies the embedder in the background for a search that is likely to
// follow, unless it was used moments ago.
func (x *Indexer) Warm() {
	x.mu.Lock()
	recent := time.Since(x.queriedAt) < warmEvery
	x.mu.Unlock()
	if recent || x.size() == 0 {
		return
	}
	go func() {
		start := time.Now()
		if _, err := x.embedQuery(context.Background(), "warm up"); err != nil {
			slog.Warn("warm up semantic embedder failed", "model", x.opts.Model, "error", err)
			return
		}
		slog.Info("semantic embedder warm", "model", x.opts.Model, "elapsed_ms", time.Since(start).Milliseconds())
	}()
}

// nearest scans the index for the entries whose best chunk is most similar
// to vec.
func (x *Indexer) nearest(vec []float32, limit int) []match {
	x.indexMu.RLock()
	defer x.indexMu.RUnlock()
	if len(vec) != x.dim {
		return nil
	}
	best := make(map[int64]match)
	for i, id := range x.ids {
		row := x.vecs[i*x.dim : (i+1)*x.dim]
		var dot float32
		for j, v := range row {
			dot += v * vec[j]
		}
		if dot < minSimilarity {
			continue
		}
		if prev, ok := best[id]; !ok || dot > prev.score {
			best[id] = match{entryID: id, chunk: x.chunks[i], score: dot}
		}
	}
	out := make([]match, 0, len(best))
	for _, m := range best {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].score > out[j].score })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Chunks splits text into the pieces that are embedded separately, breaking
// at whitespace where possible.
func Chunks(text string) []string {
	text = strings.TrimSpace(text)
	var out []string
	for text != "" && len(out) < maxChunks {
		if len(text) <= chunkBytes {
			out = append(out, text)
			break
		}
		cut := strings.LastIndexAny(text[:chunkBytes], " \t\r\n")
		if cut < chunkBytes/2 {
			cut = chunkBytes
			for !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		out = append(out, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	return out
}

// excerpt is the start of the chunk-th chunk of text, whitespace collapsed.
func excerpt(text string, chunk int) string {
	chunks := Chunks(text)
	if len(chunks) == 0 {
		return ""
	}
	piece := strings.Join(strings.Fields(chunks[min(chunk, len(chunks)-1)]), " ")
	if utf8.RuneCountInString(piece) <= excerptRunes {
		return piece
	}
	runes := []rune(piece)
	return strings.TrimSpace(string(runes[:excerptRunes])) + " …"
}

func hashText(model, text string) string {
	sum := sha256.Sum256([]byte(model + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

func normalize(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return vec
	}
	scale := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = v * scale
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
