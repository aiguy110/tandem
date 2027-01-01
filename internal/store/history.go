package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const tandemHistorySource = "tandem"

var historyTerms = regexp.MustCompile(`[\pL\pN_]+`)

// HistorySession is the vendor-neutral description of a resumable transcript.
// ExternalID is opaque to Tandem. SourceKey identifies the physical source used
// for incremental import and may differ from the resume identifier.
type HistorySession struct {
	Source     string
	Agent      string
	ExternalID string
	// ParentExternalID is set on a subagent transcript: the ExternalID (same
	// source and agent) of the session that spawned it. Children are found
	// through their root session and never resumed on their own.
	ParentExternalID string
	SessionID        string
	CWD              string
	Title            string
	CreatedAt        *int64
	UpdatedAt        *int64
	IndexedAt        int64
	Resumable        bool
	SourceKey        string
	SourceMeta       json.RawMessage
	ImporterID       string
	ImporterVersion  int
	MissingSince     *int64
}

// HistoryEntry is one normalized unit of a transcript. Role and Kind are the
// vendor's labels; Class is the importer's normalized classification (see
// HistoryEntryClass in the importer SDK), and decides whether it is searchable.
type HistoryEntry struct {
	ExternalID string
	Ordinal    int64
	Role       string
	Kind       string
	Class      string
	Timestamp  *int64
	Text       string
	Truncated  bool
}

// ValidHistoryEntryClass reports whether class is one the importer SDK
// defines, or empty for an unclassified entry. Only "", user, assistant and
// summary entries are searchable (the history_entries_fts triggers).
func ValidHistoryEntryClass(class string) bool {
	switch class {
	case "", "user", "assistant", "summary", "reasoning", "tool_call", "tool_result", "system", "meta":
		return true
	}
	return false
}

type HistoryImportCheckpoint struct {
	ImporterID      string
	ImporterVersion int
	SourceKey       string
	Checkpoint      json.RawMessage
	LastSuccessAt   *int64
	LastError       string
}

type HistoryImportRun struct {
	ID           int64  `json:"id"`
	Agent        string `json:"agent"`
	StartedAt    int64  `json:"startedAt"`
	CompletedAt  *int64 `json:"completedAt,omitempty"`
	SessionsSeen int    `json:"sessionsSeen"`
	EntriesSeen  int    `json:"entriesSeen"`
	Error        string `json:"error,omitempty"`
}

//ts:name HistoryHighlight
type Highlight struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type HistoryExcerpt struct {
	Text       string      `json:"text"`
	Highlights []Highlight `json:"highlights"` // nil if there are none
}

// PhraseMatch says how much of a query a history entry contains verbatim
// (ignoring case, accents, and punctuation).
type PhraseMatch string

const (
	// PhraseExact entries contain the whole query.
	PhraseExact PhraseMatch = "exact"
	// PhrasePassage entries contain a run of passageTerms of its words, as
	// when pasted text spans several entries.
	PhrasePassage PhraseMatch = "passage"
)

type HistorySearchHit struct {
	Session    HistorySession
	EntryID    int64
	ExternalID string
	Ordinal    int64
	Role       string
	Kind       string
	Timestamp  *int64
	Score      float64
	// Semantic marks a hit found by meaning rather than by its words.
	Semantic bool
	// Phrase says how much of the query the entry contains word for word;
	// empty for a hit that only has the same words, or a similar meaning.
	Phrase PhraseMatch
	Match  HistoryExcerpt
	Before *HistoryExcerpt
	After  *HistoryExcerpt
}

// HistorySessions returns normalized sessions for catalog integration without
// exposing transcript rows. An empty source returns sessions from every source.
func (s *Store) HistorySessions(source string) ([]HistorySession, error) {
	query := `SELECT source, agent, externalId, parentExternalId, sessionId, cwd, title, createdAt, updatedAt,
indexedAt, resumable, sourceKey, sourceMeta, importerId, importerVersion, missingSince FROM history_sessions`
	var args []any
	if source != "" {
		query += " WHERE source = ?"
		args = append(args, source)
	}
	query += " ORDER BY COALESCE(updatedAt, createdAt, indexedAt) DESC"
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HistorySession{}
	for rows.Next() {
		var value HistorySession
		var created, updated sql.NullInt64
		var missing sql.NullInt64
		var sourceMeta string
		if err := rows.Scan(&value.Source, &value.Agent, &value.ExternalID, &value.ParentExternalID, &value.SessionID,
			&value.CWD, &value.Title, &created, &updated, &value.IndexedAt,
			&value.Resumable, &value.SourceKey, &sourceMeta, &value.ImporterID,
			&value.ImporterVersion, &missing); err != nil {
			return nil, err
		}
		value.CreatedAt = nullableInt64(created)
		value.UpdatedAt = nullableInt64(updated)
		value.SourceMeta = json.RawMessage(sourceMeta)
		value.MissingSince = nullableInt64(missing)
		out = append(out, value)
	}
	return out, rows.Err()
}

// HistoryEntries returns one indexed transcript's entries in ordinal order.
func (s *Store) HistoryEntries(source, agent, externalID string) ([]HistoryEntry, error) {
	rows, err := s.db.Query(`SELECT he.externalId, he.ordinal, he.role, he.kind, he.class, he.ts, he.text, he.truncated
FROM history_entries he JOIN history_sessions hs ON hs.id = he.historySessionId
WHERE hs.source = ? AND hs.agent = ? AND hs.externalId = ?
ORDER BY he.ordinal, he.id`, source, agent, externalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEntry
	for rows.Next() {
		var value HistoryEntry
		var ts sql.NullInt64
		if err := rows.Scan(&value.ExternalID, &value.Ordinal, &value.Role, &value.Kind, &value.Class, &ts, &value.Text, &value.Truncated); err != nil {
			return nil, err
		}
		value.Timestamp = nullableInt64(ts)
		out = append(out, value)
	}
	return out, rows.Err()
}

// ReplaceHistorySession atomically replaces a transcript. A failed validation
// or insert leaves the last successfully indexed version untouched.
func (s *Store) ReplaceHistorySession(session HistorySession, entries []HistoryEntry) error {
	return s.replaceHistorySessionAndCheckpoint(session, entries, "", 0, nil)
}

// ImportHistorySession atomically replaces one importer-owned transcript and
// advances its opaque source checkpoint. A crash before end_session therefore
// preserves both the previous transcript and checkpoint.
func (s *Store) ImportHistorySession(session HistorySession, entries []HistoryEntry, importerID string, importerVersion int, checkpoint json.RawMessage) error {
	if importerID == "" || importerVersion < 1 || len(checkpoint) == 0 || !json.Valid(checkpoint) {
		return errors.New("valid importer ID, version, and checkpoint are required")
	}
	return s.replaceHistorySessionAndCheckpoint(session, entries, importerID, importerVersion, checkpoint)
}

func (s *Store) replaceHistorySessionAndCheckpoint(session HistorySession, entries []HistoryEntry, importerID string, importerVersion int, checkpoint json.RawMessage) error {
	if session.Source == "" || session.Agent == "" || session.ExternalID == "" || session.SourceKey == "" {
		return errors.New("history session source, agent, external ID, and source key are required")
	}
	if len(session.SourceMeta) == 0 {
		session.SourceMeta = json.RawMessage(`{}`)
	}
	if !json.Valid(session.SourceMeta) {
		return errors.New("history session source metadata is not valid JSON")
	}
	if session.IndexedAt == 0 {
		session.IndexedAt = s.now().UnixMilli()
	}
	if importerID != "" {
		session.ImporterID, session.ImporterVersion = importerID, importerVersion
	}
	for _, entry := range entries {
		if entry.ExternalID == "" {
			return errors.New("history entry external ID is required")
		}
		if strings.TrimSpace(entry.Text) == "" {
			return errors.New("history entry text is required")
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sessionID, err := replaceHistorySessionRow(tx, session)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM history_entries WHERE historySessionId = ?", sessionID); err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err := tx.Exec(`INSERT INTO history_entries
(historySessionId, externalId, ordinal, role, kind, class, ts, text, truncated) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sessionID, entry.ExternalID, entry.Ordinal, entry.Role, entry.Kind, entry.Class, entry.Timestamp, entry.Text, entry.Truncated); err != nil {
			return err
		}
	}
	if importerID != "" {
		if err := s.saveHistoryCheckpoint(tx, session.Agent, importerID, importerVersion, session.SourceKey, checkpoint); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveHistoryCheckpoint records that a source was imported without a session of
// its own to index.
func (s *Store) SaveHistoryCheckpoint(agent, importerID string, importerVersion int, sourceKey string, checkpoint json.RawMessage) error {
	return s.saveHistoryCheckpoint(s.db, agent, importerID, importerVersion, sourceKey, checkpoint)
}

func (s *Store) saveHistoryCheckpoint(db interface {
	Exec(string, ...any) (sql.Result, error)
}, agent, importerID string, importerVersion int, sourceKey string, checkpoint json.RawMessage) error {
	_, err := db.Exec(`INSERT INTO history_import_state
(agent, importerId, importerVersion, sourceKey, checkpoint, lastSuccessAt, lastError)
VALUES (?, ?, ?, ?, ?, ?, '')
ON CONFLICT(agent, importerId, sourceKey) DO UPDATE SET
importerVersion=excluded.importerVersion, checkpoint=excluded.checkpoint,
lastSuccessAt=excluded.lastSuccessAt, lastError=''`,
		agent, importerID, importerVersion, sourceKey, string(checkpoint), s.now().UnixMilli())
	return err
}

func (s *Store) HistoryImportCheckpoints(agent string) ([]HistoryImportCheckpoint, error) {
	rows, err := s.db.Query(`SELECT importerId, importerVersion, sourceKey, checkpoint, lastSuccessAt, lastError
FROM history_import_state WHERE agent = ? ORDER BY importerId, sourceKey`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryImportCheckpoint
	for rows.Next() {
		var value HistoryImportCheckpoint
		var checkpoint string
		var success sql.NullInt64
		if err := rows.Scan(&value.ImporterID, &value.ImporterVersion, &value.SourceKey, &checkpoint, &success, &value.LastError); err != nil {
			return nil, err
		}
		value.Checkpoint = json.RawMessage(checkpoint)
		value.LastSuccessAt = nullableInt64(success)
		out = append(out, value)
	}
	return out, rows.Err()
}

func (s *Store) StartHistoryImportRun(agent string) (int64, error) {
	result, err := s.db.Exec("INSERT INTO history_import_runs(agent, startedAt) VALUES (?, ?)", agent, s.now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) FinishHistoryImportRun(id int64, sessions, entries int, runErr error) error {
	message := ""
	if runErr != nil {
		message = runErr.Error()
	}
	_, err := s.db.Exec(`UPDATE history_import_runs
SET completedAt = ?, sessionsSeen = ?, entriesSeen = ?, error = ? WHERE id = ?`,
		s.now().UnixMilli(), sessions, entries, message, id)
	return err
}

func (s *Store) MarkHistoryImportError(agent, importerID string, importErr error) error {
	if importerID == "" || importErr == nil {
		return nil
	}
	_, err := s.db.Exec(`UPDATE history_import_state SET lastError = ?
WHERE agent = ? AND importerId = ?`, importErr.Error(), agent, importerID)
	return err
}

func (s *Store) LatestHistoryImportRun(agent string) (*HistoryImportRun, error) {
	var value HistoryImportRun
	var completed sql.NullInt64
	var message sql.NullString
	err := s.db.QueryRow(`SELECT id, agent, startedAt, completedAt, sessionsSeen, entriesSeen, error
FROM history_import_runs WHERE agent = ? ORDER BY id DESC LIMIT 1`, agent).Scan(
		&value.ID, &value.Agent, &value.StartedAt, &completed,
		&value.SessionsSeen, &value.EntriesSeen, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	value.CompletedAt = nullableInt64(completed)
	value.Error = message.String
	return &value, nil
}

// FinishHistoryImporterScan reconciles source discovery only after the
// importer has completed successfully. Missing sources are retained for a
// grace period so a transient mount/configuration issue cannot erase the last
// useful index. Importer/version changes invalidate old checkpoints and mark
// records from the superseded importer generation missing. It returns how many
// indexed sessions were purged, so callers can tell whether the catalog changed.
func (s *Store) FinishHistoryImporterScan(agent, importerID string, importerVersion int, seen []string, grace time.Duration) (int64, error) {
	if agent == "" || importerID == "" || importerVersion < 1 {
		return 0, errors.New("valid agent, importer ID, and version are required")
	}
	now := s.now().UnixMilli()
	cutoff := now - grace.Milliseconds()
	if grace < 0 {
		cutoff = now
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE history_sessions SET missingSince = COALESCE(missingSince, ?)
WHERE source = 'history' AND agent = ? AND
(importerId != ? OR importerVersion != ? OR sourceKey NOT IN (`+
		placeholders(len(seen))+`))`, append([]any{now, agent, importerID, importerVersion}, stringsToAny(seen)...)...); err != nil {
		return 0, err
	}
	if len(seen) > 0 {
		if _, err := tx.Exec(`UPDATE history_sessions SET missingSince = NULL
WHERE source = 'history' AND agent = ? AND importerId = ? AND importerVersion = ?
AND sourceKey IN (`+placeholders(len(seen))+`)`,
			append([]any{agent, importerID, importerVersion}, stringsToAny(seen)...)...); err != nil {
			return 0, err
		}
	}
	purge, err := tx.Exec(`DELETE FROM history_sessions
WHERE source = 'history' AND agent = ? AND missingSince IS NOT NULL AND missingSince <= ?`, agent, cutoff)
	if err != nil {
		return 0, err
	}
	purged, err := purge.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM history_import_state
WHERE agent = ? AND (importerId != ? OR importerVersion != ?)`, agent, importerID, importerVersion); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM history_import_state
WHERE agent = ? AND importerId = ? AND importerVersion = ? AND sourceKey NOT IN (`+
		placeholders(len(seen))+`)`, append([]any{agent, importerID, importerVersion}, stringsToAny(seen)...)...); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return purged, nil
}

func placeholders(n int) string {
	if n == 0 {
		return "SELECT NULL WHERE 0"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func stringsToAny(values []string) []any {
	out := make([]any, len(values))
	for i := range values {
		out[i] = values[i]
	}
	return out
}

func replaceHistorySessionRow(tx *sql.Tx, session HistorySession) (int64, error) {
	_, err := tx.Exec(`INSERT INTO history_sessions
(source, agent, externalId, parentExternalId, sessionId, cwd, title, createdAt, updatedAt, indexedAt, resumable, sourceKey, sourceMeta, importerId, importerVersion, missingSince)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(source, agent, externalId) DO UPDATE SET
parentExternalId=excluded.parentExternalId, sessionId=excluded.sessionId, cwd=excluded.cwd, title=excluded.title, createdAt=excluded.createdAt,
updatedAt=excluded.updatedAt, indexedAt=excluded.indexedAt, resumable=excluded.resumable,
sourceKey=excluded.sourceKey, sourceMeta=excluded.sourceMeta, importerId=excluded.importerId,
importerVersion=excluded.importerVersion, missingSince=NULL`,
		session.Source, session.Agent, session.ExternalID, session.ParentExternalID, session.SessionID, session.CWD, session.Title,
		session.CreatedAt, session.UpdatedAt, session.IndexedAt, session.Resumable, session.SourceKey,
		string(session.SourceMeta), session.ImporterID, session.ImporterVersion)
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow("SELECT id FROM history_sessions WHERE source = ? AND agent = ? AND externalId = ?",
		session.Source, session.Agent, session.ExternalID).Scan(&id)
	return id, err
}

const (
	// maxPhraseTerms bounds the query words considered at all.
	maxPhraseTerms = 1000
	// passageTerms is the length of the overlapping pieces a long query is
	// split into when no entry contains all of it.
	passageTerms = 8
	maxPassages  = 64
	// maxTypedTerms is the longest query treated as typed, with every word a
	// possible prefix; anything longer was pasted, so its words are complete.
	maxTypedTerms = 12
	maxWordTerms  = 64
	// minPrefixRunes keeps short words from matching as prefixes: "a"* has to
	// merge the posting lists of every word that starts with a.
	minPrefixRunes = 3
)

// QuotedQuery returns the text inside a query that is one quoted string,
// which asks for verbatim matches only.
func QuotedQuery(query string) (string, bool) {
	runes := []rune(strings.TrimSpace(query))
	if len(runes) < 3 {
		return "", false
	}
	isQuote := func(r rune) bool { return strings.ContainsRune(`"“”`, r) }
	inner := string(runes[1 : len(runes)-1])
	if !isQuote(runes[0]) || !isQuote(runes[len(runes)-1]) || strings.ContainsFunc(inner, isQuote) {
		return "", false
	}
	return inner, true
}

// SearchHistory performs a literal FTS search. Entries containing the query
// verbatim come first, then (for a long query none contains whole) entries
// containing passages of it, then entries containing all of its words. User
// input is tokenized and rebuilt rather than passed to SQLite as FTS syntax.
func (s *Store) SearchHistory(ctx context.Context, query string, limit int) ([]HistorySearchHit, error) {
	inner, quoted := QuotedQuery(query)
	if quoted {
		query = inner
	}
	terms := queryTerms(query)
	if len(terms) == 0 {
		return []HistorySearchHit{}, nil
	}
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}
	var hits []HistorySearchHit
	if (len(terms) > 1 || quoted) && len(terms) <= maxPhraseTerms {
		match := phraseMatch(terms)
		if !quoted && prefixable(terms[len(terms)-1]) {
			match += "*" // the last word may still be being typed
		}
		var err error
		if hits, err = s.searchHistoryMatch(ctx, match, PhraseExact, limit); err != nil || quoted {
			return hits, err
		}
	}
	if len(hits) == 0 && len(terms) > passageTerms {
		var err error
		if hits, err = s.searchHistoryMatch(ctx, passagesMatch(terms), PhrasePassage, limit); err != nil {
			return nil, err
		}
	}
	if len(hits) >= limit {
		return hits, nil
	}
	words, err := s.searchHistoryMatch(ctx, wordsMatch(terms), "", limit)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(hits))
	for _, hit := range hits {
		seen[hit.EntryID] = true
	}
	for _, hit := range words {
		if len(hits) < limit && !seen[hit.EntryID] {
			hits = append(hits, hit)
		}
	}
	return hits, nil
}

// searchHistoryMatch runs one FTS MATCH expression, best match first.
func (s *Store) searchHistoryMatch(ctx context.Context, match string, phrase PhraseMatch, limit int) ([]HistorySearchHit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
hs.source, hs.agent, hs.externalId, hs.parentExternalId, hs.sessionId, hs.cwd, hs.title, hs.createdAt, hs.updatedAt,
hs.indexedAt, hs.resumable, hs.sourceKey, hs.sourceMeta,
he.id, he.externalId, he.ordinal, he.role, he.kind, he.ts,
bm25(history_entries_fts), snippet(history_entries_fts, 0, char(1), char(2), ' … ', 32)
FROM history_entries_fts
JOIN history_entries he ON he.id = history_entries_fts.rowid
JOIN history_sessions hs ON hs.id = he.historySessionId
WHERE history_entries_fts MATCH ?
ORDER BY bm25(history_entries_fts), COALESCE(he.ts, hs.updatedAt, hs.createdAt, 0) DESC
LIMIT ?`, match, limit)
	if err != nil {
		return nil, fmt.Errorf("search history: %w", err)
	}
	defer rows.Close()
	hits := make([]HistorySearchHit, 0, limit)
	for rows.Next() {
		hit := HistorySearchHit{Phrase: phrase}
		var created, updated, timestamp sql.NullInt64
		var resumable bool
		var sourceMeta string
		var marked string
		if err := rows.Scan(
			&hit.Session.Source, &hit.Session.Agent, &hit.Session.ExternalID, &hit.Session.ParentExternalID, &hit.Session.SessionID,
			&hit.Session.CWD, &hit.Session.Title, &created, &updated, &hit.Session.IndexedAt,
			&resumable, &hit.Session.SourceKey, &sourceMeta,
			&hit.EntryID, &hit.ExternalID, &hit.Ordinal, &hit.Role, &hit.Kind, &timestamp,
			&hit.Score, &marked,
		); err != nil {
			return nil, err
		}
		hit.Session.CreatedAt = nullableInt64(created)
		hit.Session.UpdatedAt = nullableInt64(updated)
		hit.Session.Resumable = resumable
		hit.Session.SourceMeta = json.RawMessage(sourceMeta)
		hit.Timestamp = nullableInt64(timestamp)
		hit.Match = parseMarkedExcerpt(marked)
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search history: %w", err)
	}
	return hits, nil
}

// queryTerms splits a query into words, one more than maxPhraseTerms at most
// so a caller can tell it was cut. The words hold only letters, digits, and
// underscores, so they need no escaping inside an FTS string.
func queryTerms(query string) []string {
	terms := historyTerms.FindAllString(query, maxPhraseTerms+1)
	kept := terms[:0]
	for _, term := range terms {
		// The FTS tokenizer drops underscores, and an empty string matches nothing.
		if strings.Trim(term, "_") != "" {
			kept = append(kept, term)
		}
	}
	return kept
}

func phraseMatch(terms []string) string { return `"` + strings.Join(terms, " ") + `"` }

// passagesMatch matches any of the overlapping passageTerms-long pieces of
// terms, spread evenly over a query too long for all of them.
func passagesMatch(terms []string) string {
	last := len(terms) - passageTerms
	stride := max(passageTerms/2, (last+maxPassages-2)/(maxPassages-1))
	var passages []string
	for start := 0; start < last; start += stride {
		passages = append(passages, phraseMatch(terms[start:start+passageTerms]))
	}
	return strings.Join(append(passages, phraseMatch(terms[last:])), " OR ")
}

// wordsMatch matches entries containing every word. A typed word may be the
// start of a longer one, unless it is too short; the last always may.
func wordsMatch(terms []string) string {
	last := terms[len(terms)-1]
	typed := len(terms) <= maxTypedTerms
	seen := make(map[string]bool, len(terms))
	var parts []string
	add := func(term string, prefix bool) {
		if len(term) > 128 {
			term, prefix = term[:128], true
			for !utf8.ValidString(term) {
				term = term[:len(term)-1]
			}
		}
		folded := strings.ToLower(term)
		if seen[folded] {
			return
		}
		seen[folded] = true
		part := `"` + term + `"`
		if prefix {
			part += "*"
		}
		parts = append(parts, part)
	}
	for _, term := range terms[:len(terms)-1] {
		if len(parts) == maxWordTerms {
			break
		}
		add(term, typed && prefixable(term))
	}
	add(last, true)
	return strings.Join(parts, " AND ")
}

// prefixable reports whether a word is long enough to match as a prefix.
// Scripts written without spaces tokenize as whole runs, so there even one
// character is worth extending.
func prefixable(term string) bool {
	first, _ := utf8.DecodeRuneInString(term)
	return utf8.RuneCountInString(term) >= minPrefixRunes ||
		unicode.In(first, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai)
}

func parseMarkedExcerpt(marked string) HistoryExcerpt {
	var out strings.Builder
	var highlights []Highlight
	start := -1
	runePos := 0
	for _, r := range marked {
		switch r {
		case '\x01':
			start = runePos
		case '\x02':
			if start >= 0 {
				highlights = append(highlights, Highlight{Start: start, End: runePos})
				start = -1
			}
		default:
			out.WriteRune(r)
			runePos++
		}
	}
	return HistoryExcerpt{Text: out.String(), Highlights: highlights}
}

func nullableInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}

func tandemAgent(spec json.RawMessage) string {
	var parsed struct {
		Agent string `json:"agent"`
	}
	if json.Unmarshal(spec, &parsed) != nil || parsed.Agent == "" {
		return "tandem"
	}
	return parsed.Agent
}

func upsertTandemHistorySession(tx *sql.Tx, sess Session, indexedAt int64) error {
	updatedAt := sess.CreatedAt
	if sess.ClosedAt != nil {
		updatedAt = *sess.ClosedAt
	}
	sourceMeta, _ := json.Marshal(map[string]string{"sessionId": sess.ID})
	_, err := replaceHistorySessionRow(tx, HistorySession{
		Source: tandemHistorySource, Agent: tandemAgent(sess.Spec), ExternalID: sess.ID,
		SessionID: sess.ID, CWD: sess.CWD, Title: sess.Name, CreatedAt: &sess.CreatedAt,
		UpdatedAt: &updatedAt, IndexedAt: indexedAt, Resumable: true,
		SourceKey: sess.ID, SourceMeta: sourceMeta,
	})
	return err
}

func indexTandemEvent(tx *sql.Tx, sessionID string, seq int64, kind, payload string, ts, indexedAt int64) error {
	role, text := tandemEventText(kind, payload)
	if text == "" {
		return nil
	}
	var sess Session
	var spec string
	if err := tx.QueryRow(`SELECT id, name, spec, cwd, externalSessionId, status, createdAt, closedAt
FROM sessions WHERE id = ?`, sessionID).Scan(&sess.ID, &sess.Name, &spec, &sess.CWD, &sess.ExternalSessionID, &sess.Status, &sess.CreatedAt, &sess.ClosedAt); err != nil {
		// EventLog is intentionally usable without a registry-owned agent row
		// (tests and embedders rely on that). Such streams remain durable but
		// lack enough metadata to become resume-history sessions.
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	sess.Spec = json.RawMessage(spec)
	if err := upsertTandemHistorySession(tx, sess, indexedAt); err != nil {
		return err
	}
	// historyRowID is the history_sessions primary key, not a session id.
	var historyRowID int64
	if err := tx.QueryRow("SELECT id FROM history_sessions WHERE source = ? AND agent = ? AND externalId = ?",
		tandemHistorySource, tandemAgent(sess.Spec), sessionID).Scan(&historyRowID); err != nil {
		return err
	}
	if role == "assistant" {
		var previousID int64
		var previousRole string
		err := tx.QueryRow(`SELECT id, role FROM history_entries
WHERE historySessionId = ? ORDER BY ordinal DESC LIMIT 1`, historyRowID).Scan(&previousID, &previousRole)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && previousRole == "assistant" {
			// ACP emits assistant text as arbitrary chunks. Coalescing a
			// contiguous run preserves phrase search across chunk boundaries.
			_, err = tx.Exec(`UPDATE history_entries
SET ordinal = ?, ts = ?, text = text || ? WHERE id = ?`, seq, ts, text, previousID)
			return err
		}
	}
	// Only user and agent prose is indexed from Tandem's own event log, so the
	// role is also the entry's class.
	_, err := tx.Exec(`INSERT INTO history_entries
(historySessionId, externalId, ordinal, role, kind, class, ts, text, truncated) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)
ON CONFLICT(historySessionId, externalId) DO UPDATE SET ordinal=excluded.ordinal, role=excluded.role,
kind=excluded.kind, class=excluded.class, ts=excluded.ts, text=excluded.text`,
		historyRowID, strconv.FormatInt(seq, 10), seq, role, kind, role, ts, text)
	return err
}

func tandemEventText(kind, payload string) (role, text string) {
	if kind != "user_message" && kind != "message_chunk" {
		return "", ""
	}
	var value struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(payload), &value) != nil || strings.TrimSpace(value.Text) == "" {
		return "", ""
	}
	if kind == "user_message" {
		return "user", value.Text
	}
	return "assistant", value.Text
}

func (s *Store) backfillTandemHistory() error {
	started := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Runs on every boot, so it must stay cheap on large event logs: compute
	// each session's indexed high-water mark once, then range-scan the events
	// primary key past it. CROSS JOIN pins that join order; a correlated
	// per-event MAX subquery here took ~2 minutes on a 360k-message log.
	rows, err := tx.Query(`WITH indexed AS (
	SELECT hs.sessionId, MAX(he.ordinal) AS maxSeq FROM history_sessions hs
	JOIN history_entries he ON he.historySessionId = hs.id
	WHERE hs.source = 'tandem'
	GROUP BY hs.sessionId
)
SELECT a.id, a.name, a.spec, a.cwd, a.externalSessionId, a.status, a.createdAt, a.closedAt,
e.seq, e.kind, e.payload, e.ts
FROM sessions a
LEFT JOIN indexed i ON i.sessionId = a.id
CROSS JOIN events e ON e.sessionId = a.id AND e.seq > COALESCE(i.maxSeq, 0)
WHERE e.kind IN ('user_message', 'message_chunk')
ORDER BY a.id, e.seq`)
	if err != nil {
		return err
	}
	type row struct {
		sess    Session
		seq, ts int64
		kind    string
		payload string
	}
	var pending []row
	for rows.Next() {
		var item row
		var spec string
		if err := rows.Scan(&item.sess.ID, &item.sess.Name, &spec, &item.sess.CWD, &item.sess.ExternalSessionID,
			&item.sess.Status, &item.sess.CreatedAt, &item.sess.ClosedAt, &item.seq, &item.kind, &item.payload, &item.ts); err != nil {
			rows.Close()
			return err
		}
		item.sess.Spec = json.RawMessage(spec)
		pending = append(pending, item)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	indexedAt := s.now().UnixMilli()
	slog.Info("tandem history backfill scanned", "pending_events", len(pending), "elapsed_ms", time.Since(started).Milliseconds())
	for _, item := range pending {
		if err := indexTandemEvent(tx, item.sess.ID, item.seq, item.kind, item.payload, item.ts, indexedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
