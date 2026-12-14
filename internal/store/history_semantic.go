package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// proseClasses is the SQL list of history entry classes that are searchable
// prose; it matches the FTS triggers in the schema.
const proseClasses = `('', 'user', 'assistant', 'summary')`

// nonBlank filters out entries with nothing to embed.
const nonBlank = `trim(he.text, ' ' || char(9, 10, 13)) != ''`

// EmbeddingEntry is a prose history entry awaiting embedding.
type EmbeddingEntry struct {
	ID   int64
	Text string
}

// EntryChunk is one embedded chunk of a history entry. Vec is nil when the
// vector already exists under Hash and only the mapping must be written.
type EntryChunk struct {
	Hash     string
	Provider string
	Vec      []float32
}

// EmbeddedChunk is one row of the in-memory semantic index.
type EmbeddedChunk struct {
	EntryID int64
	Chunk   int
	Vec     []float32
}

// PendingEmbeddingEntries returns up to limit non-blank prose entries that
// have no chunks for model yet, newest first, so recent sessions become
// searchable before old ones.
func (s *Store) PendingEmbeddingEntries(model string, limit int) ([]EmbeddingEntry, error) {
	rows, err := s.db.Query(`SELECT he.id, he.text FROM history_entries he
WHERE he.class IN `+proseClasses+` AND `+nonBlank+`
AND NOT EXISTS (SELECT 1 FROM history_entry_chunks c WHERE c.entryId = he.id AND c.model = ?)
ORDER BY he.id DESC LIMIT ?`, model, limit)
	if err != nil {
		return nil, fmt.Errorf("pending embedding entries: %w", err)
	}
	defer rows.Close()
	var out []EmbeddingEntry
	for rows.Next() {
		var entry EmbeddingEntry
		if err := rows.Scan(&entry.ID, &entry.Text); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// EmbeddingProgress counts the non-blank prose entries and how many of them
// have chunks for model.
func (s *Store) EmbeddingProgress(model string) (total, embedded int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*),
COALESCE(SUM(EXISTS (SELECT 1 FROM history_entry_chunks c WHERE c.entryId = he.id AND c.model = ?)), 0)
FROM history_entries he WHERE he.class IN `+proseClasses+` AND `+nonBlank, model).Scan(&total, &embedded)
	if err != nil {
		return 0, 0, fmt.Errorf("embedding progress: %w", err)
	}
	return total, embedded, nil
}

// ExistingVectors reports which of hashes already have a vector for model.
func (s *Store) ExistingVectors(model string, hashes []string) (map[string]bool, error) {
	found := make(map[string]bool, len(hashes))
	if len(hashes) == 0 {
		return found, nil
	}
	args := make([]any, 0, len(hashes)+1)
	args = append(args, model)
	for _, hash := range hashes {
		args = append(args, hash)
	}
	rows, err := s.db.Query(`SELECT hash FROM embedding_vectors WHERE model = ? AND hash IN (?`+
		strings.Repeat(",?", len(hashes)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("existing vectors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		found[hash] = true
	}
	return found, rows.Err()
}

// SaveEntryChunks records an entry's chunk vectors. It writes nothing and
// returns false when the entry is gone or its text no longer equals text,
// because the chunks would describe stale content.
func (s *Store) SaveEntryChunks(model string, entryID int64, text string, chunks []EntryChunk) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current string
	switch err := tx.QueryRow("SELECT text FROM history_entries WHERE id = ?", entryID).Scan(&current); {
	case err == sql.ErrNoRows:
		return false, nil
	case err != nil:
		return false, err
	}
	if current != text {
		return false, nil
	}
	now := s.now().UnixMilli()
	if _, err := tx.Exec("DELETE FROM history_entry_chunks WHERE entryId = ? AND model = ?", entryID, model); err != nil {
		return false, err
	}
	for i, chunk := range chunks {
		if chunk.Vec != nil {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO embedding_vectors (model, hash, provider, vec, createdAt)
VALUES (?, ?, ?, ?, ?)`, model, chunk.Hash, chunk.Provider, encodeVector(chunk.Vec), now); err != nil {
				return false, fmt.Errorf("save embedding vector: %w", err)
			}
		}
		if _, err := tx.Exec("INSERT INTO history_entry_chunks (entryId, model, chunk, hash) VALUES (?, ?, ?, ?)",
			entryID, model, i, chunk.Hash); err != nil {
			return false, fmt.Errorf("save entry chunk: %w", err)
		}
	}
	return true, tx.Commit()
}

// EmbeddedChunks loads every chunk vector of model with its entry.
func (s *Store) EmbeddedChunks(model string) ([]EmbeddedChunk, error) {
	rows, err := s.db.Query(`SELECT c.entryId, c.chunk, v.vec FROM history_entry_chunks c
JOIN embedding_vectors v ON v.model = c.model AND v.hash = c.hash
WHERE c.model = ?`, model)
	if err != nil {
		return nil, fmt.Errorf("load embedded chunks: %w", err)
	}
	defer rows.Close()
	var out []EmbeddedChunk
	for rows.Next() {
		var chunk EmbeddedChunk
		var blob []byte
		if err := rows.Scan(&chunk.EntryID, &chunk.Chunk, &blob); err != nil {
			return nil, err
		}
		chunk.Vec = decodeVector(blob)
		out = append(out, chunk)
	}
	return out, rows.Err()
}

// deleteUnusedVectorsSQL probes history_entry_chunks once per vector, so the
// probe must be indexed or the sweep is quadratic in history size.
const deleteUnusedVectorsSQL = `DELETE FROM embedding_vectors WHERE model = ?
AND NOT EXISTS (SELECT 1 FROM history_entry_chunks c WHERE c.model = embedding_vectors.model AND c.hash = embedding_vectors.hash)`

// DeleteUnusedVectors removes vectors no entry chunk refers to any longer.
func (s *Store) DeleteUnusedVectors(model string) (int64, error) {
	result, err := s.db.Exec(deleteUnusedVectorsSQL, model)
	if err != nil {
		return 0, fmt.Errorf("delete unused vectors: %w", err)
	}
	return result.RowsAffected()
}

// HistoryEntryHits loads search hits for entry ids, keyed by id. Match.Text
// holds the entry's full text without highlights; ids of deleted entries are
// absent from the result.
func (s *Store) HistoryEntryHits(ids []int64) (map[int64]HistorySearchHit, error) {
	hits := make(map[int64]HistorySearchHit, len(ids))
	if len(ids) == 0 {
		return hits, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.Query(`SELECT
hs.source, hs.agent, hs.externalId, hs.parentExternalId, hs.sessionId, hs.cwd, hs.title, hs.createdAt, hs.updatedAt,
hs.indexedAt, hs.resumable, hs.sourceKey, hs.sourceMeta,
he.id, he.externalId, he.ordinal, he.role, he.kind, he.ts, he.text
FROM history_entries he
JOIN history_sessions hs ON hs.id = he.historySessionId
WHERE he.id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("load history entry hits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var hit HistorySearchHit
		var created, updated, timestamp sql.NullInt64
		var sourceMeta string
		if err := rows.Scan(
			&hit.Session.Source, &hit.Session.Agent, &hit.Session.ExternalID, &hit.Session.ParentExternalID, &hit.Session.SessionID,
			&hit.Session.CWD, &hit.Session.Title, &created, &updated, &hit.Session.IndexedAt,
			&hit.Session.Resumable, &hit.Session.SourceKey, &sourceMeta,
			&hit.EntryID, &hit.ExternalID, &hit.Ordinal, &hit.Role, &hit.Kind, &timestamp, &hit.Match.Text,
		); err != nil {
			return nil, err
		}
		hit.Session.CreatedAt = nullableInt64(created)
		hit.Session.UpdatedAt = nullableInt64(updated)
		hit.Session.SourceMeta = json.RawMessage(sourceMeta)
		hit.Timestamp = nullableInt64(timestamp)
		hits[hit.EntryID] = hit
	}
	return hits, rows.Err()
}

func encodeVector(vec []float32) []byte {
	out := make([]byte, 4*len(vec))
	for i, v := range vec {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(v))
	}
	return out
}

func decodeVector(blob []byte) []float32 {
	out := make([]float32, len(blob)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[4*i:]))
	}
	return out
}
