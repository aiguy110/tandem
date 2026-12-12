package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Paddler collections (docs/orchestration.md, "Collections"): small JSON
// documents a paddler keeps between sessions and queries by field. Like the
// other orchestration tables this one is created by Open's additive
// migrations rather than the schema contract.
const collectionsSchema = `
CREATE TABLE IF NOT EXISTS collection_docs (
        owner      TEXT NOT NULL,
        collection TEXT NOT NULL,
        id         TEXT NOT NULL,
        data       TEXT NOT NULL,
        revision   INTEGER NOT NULL,
        createdAt  INTEGER NOT NULL,
        updatedAt  INTEGER NOT NULL,
        PRIMARY KEY (owner, collection, id)
      );
CREATE TABLE IF NOT EXISTS collection_settings (
        owner      TEXT NOT NULL,
        collection TEXT NOT NULL,
        private    INTEGER NOT NULL DEFAULT 0,
        updatedAt  INTEGER NOT NULL,
        PRIMARY KEY (owner, collection)
      );`

var (
	// ErrCollectionRevision means an ifRevision precondition did not hold.
	ErrCollectionRevision = errors.New("collection document revision mismatch")
	// ErrCollectionLimit means a write would exceed the owner's document cap.
	ErrCollectionLimit = errors.New("collection document limit reached")
	// ErrCollectionNotFound means the document does not exist.
	ErrCollectionNotFound = errors.New("collection document not found")
)

// CollectionDoc is one stored document; Data is a JSON object.
type CollectionDoc struct {
	Owner      string          `json:"-"`
	Collection string          `json:"collection"`
	ID         string          `json:"id"`
	Data       json.RawMessage `json:"data"`
	Revision   int64           `json:"revision"`
	CreatedAt  int64           `json:"createdAt"`
	UpdatedAt  int64           `json:"updatedAt"`
}

// CollectionSummary describes one of an owner's collections.
type CollectionSummary struct {
	Name      string `json:"name"`
	Count     int    `json:"count"`
	UpdatedAt int64  `json:"updatedAt"`
	// Private hides the collection from other paddlers' reads.
	Private bool `json:"private"`
}

// SetCollectionPrivate marks an owner's collection private (hidden from other
// paddlers' reads) or shared again. The setting outlives the documents.
func (s *Store) SetCollectionPrivate(owner, collection string, private bool, now int64) error {
	if !private {
		_, err := s.db.Exec(`DELETE FROM collection_settings WHERE owner = ? AND collection = ?`, owner, collection)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO collection_settings (owner, collection, private, updatedAt) VALUES (?, ?, 1, ?)
ON CONFLICT (owner, collection) DO UPDATE SET private = 1, updatedAt = excluded.updatedAt`, owner, collection, now)
	return err
}

// CollectionPrivate reports whether an owner's collection is private.
func (s *Store) CollectionPrivate(owner, collection string) (bool, error) {
	var private bool
	err := s.db.QueryRow(`SELECT private FROM collection_settings WHERE owner = ? AND collection = ?`, owner, collection).Scan(&private)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return private, err
}

// CollectionFilter is one query predicate on a document field. Path is a
// SQLite JSON path such as $.status. Op is one of eq, ne, lt, lte, gt, gte,
// in, exists, contains; Values holds the operands (several only for in).
type CollectionFilter struct {
	Path   string
	Op     string
	Values []any
}

// CollectionQuery selects documents of one collection. OrderPath is a JSON
// path or one of the columns id, createdAt, updatedAt; ties break on id.
type CollectionQuery struct {
	Owner      string
	Collection string
	Filters    []CollectionFilter
	OrderPath  string
	Desc       bool
	Limit      int
	Offset     int
}

const collectionDocColumns = `owner, collection, id, data, revision, createdAt, updatedAt`

func scanCollectionDoc(row interface{ Scan(...any) error }) (CollectionDoc, error) {
	var d CollectionDoc
	var data string
	err := row.Scan(&d.Owner, &d.Collection, &d.ID, &data, &d.Revision, &d.CreatedAt, &d.UpdatedAt)
	d.Data = json.RawMessage(data)
	return d, err
}

// WriteCollectionDoc creates or replaces a document in one transaction.
// build receives the current document (nil when absent) and returns the new
// data; it may return an error to abort. ifRevision, when set, must equal the
// current revision (0 for "must not exist"). Creating a document fails with
// ErrCollectionLimit once the owner holds maxDocs documents.
func (s *Store) WriteCollectionDoc(owner, collection, id string, ifRevision *int64, maxDocs int, now int64, build func(*CollectionDoc) (json.RawMessage, error)) (doc CollectionDoc, created bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return doc, false, err
	}
	defer tx.Rollback()
	var current *CollectionDoc
	row, err := scanCollectionDoc(tx.QueryRow(`SELECT `+collectionDocColumns+` FROM collection_docs WHERE owner = ? AND collection = ? AND id = ?`, owner, collection, id))
	switch {
	case err == nil:
		current = &row
	case !errors.Is(err, sql.ErrNoRows):
		return doc, false, err
	}
	var have int64
	if current != nil {
		have = current.Revision
	}
	if ifRevision != nil && *ifRevision != have {
		return doc, false, fmt.Errorf("%w: document is at revision %d", ErrCollectionRevision, have)
	}
	data, err := build(current)
	if err != nil {
		return doc, false, err
	}
	if current == nil {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM collection_docs WHERE owner = ?`, owner).Scan(&n); err != nil {
			return doc, false, err
		}
		if n >= maxDocs {
			return doc, false, ErrCollectionLimit
		}
		doc = CollectionDoc{Owner: owner, Collection: collection, ID: id, Data: data, Revision: 1, CreatedAt: now, UpdatedAt: now}
		if _, err := tx.Exec(`INSERT INTO collection_docs (`+collectionDocColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			owner, collection, id, string(data), doc.Revision, now, now); err != nil {
			return doc, false, err
		}
	} else {
		doc = *current
		doc.Data, doc.Revision, doc.UpdatedAt = data, current.Revision+1, now
		if _, err := tx.Exec(`UPDATE collection_docs SET data = ?, revision = ?, updatedAt = ? WHERE owner = ? AND collection = ? AND id = ?`,
			string(data), doc.Revision, now, owner, collection, id); err != nil {
			return doc, false, err
		}
	}
	return doc, current == nil, tx.Commit()
}

// CollectionDocument returns one document, or ErrCollectionNotFound.
func (s *Store) CollectionDocument(owner, collection, id string) (CollectionDoc, error) {
	d, err := scanCollectionDoc(s.db.QueryRow(`SELECT `+collectionDocColumns+` FROM collection_docs WHERE owner = ? AND collection = ? AND id = ?`, owner, collection, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrCollectionNotFound
	}
	return d, err
}

// DeleteCollectionDoc deletes a document and returns it as it was.
// ifRevision, when set, must equal its revision.
func (s *Store) DeleteCollectionDoc(owner, collection, id string, ifRevision *int64) (CollectionDoc, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return CollectionDoc{}, err
	}
	defer tx.Rollback()
	d, err := scanCollectionDoc(tx.QueryRow(`SELECT `+collectionDocColumns+` FROM collection_docs WHERE owner = ? AND collection = ? AND id = ?`, owner, collection, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrCollectionNotFound
	}
	if err != nil {
		return d, err
	}
	if ifRevision != nil && *ifRevision != d.Revision {
		return d, fmt.Errorf("%w: document is at revision %d", ErrCollectionRevision, d.Revision)
	}
	if _, err := tx.Exec(`DELETE FROM collection_docs WHERE owner = ? AND collection = ? AND id = ?`, owner, collection, id); err != nil {
		return d, err
	}
	return d, tx.Commit()
}

// Collections summarizes an owner's collections by name.
func (s *Store) Collections(owner string) ([]CollectionSummary, error) {
	// Private collections without documents are listed too, so the owner
	// sees its setting.
	rows, err := s.db.Query(`SELECT name, SUM(n), MAX(at), MAX(private) FROM (
  SELECT collection AS name, COUNT(*) AS n, MAX(updatedAt) AS at, 0 AS private FROM collection_docs WHERE owner = ? GROUP BY collection
  UNION ALL
  SELECT collection, 0, updatedAt, private FROM collection_settings WHERE owner = ?
) GROUP BY name ORDER BY name`, owner, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollectionSummary{}
	for rows.Next() {
		var c CollectionSummary
		if err := rows.Scan(&c.Name, &c.Count, &c.UpdatedAt, &c.Private); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

var collectionColumns = map[string]string{"id": "id", "createdAt": "createdAt", "updatedAt": "updatedAt"}

// QueryCollectionDocs returns up to q.Limit documents matching every filter
// and whether more follow.
func (s *Store) QueryCollectionDocs(q CollectionQuery) ([]CollectionDoc, bool, error) {
	var where strings.Builder
	args := []any{q.Owner, q.Collection}
	where.WriteString(`owner = ? AND collection = ?`)
	for _, f := range q.Filters {
		where.WriteString(" AND ")
		switch f.Op {
		case "exists":
			if len(f.Values) != 1 {
				return nil, false, errors.New("exists takes one boolean")
			}
			if want, _ := f.Values[0].(bool); want {
				where.WriteString(`json_type(data, ?) IS NOT NULL`)
			} else {
				where.WriteString(`json_type(data, ?) IS NULL`)
			}
			args = append(args, f.Path)
		case "in":
			if len(f.Values) == 0 {
				where.WriteString("0")
				continue
			}
			where.WriteString(`json_extract(data, ?) IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(f.Values)), ", ") + `)`)
			args = append(args, f.Path)
			args = append(args, f.Values...)
		case "contains":
			where.WriteString(`instr(json_extract(data, ?), ?) > 0`)
			args = append(args, f.Path, f.Values[0])
		default:
			sqlOp, ok := map[string]string{"eq": "=", "ne": "IS NOT", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="}[f.Op]
			if !ok {
				return nil, false, fmt.Errorf("unknown filter op %q", f.Op)
			}
			if f.Op == "eq" && f.Values[0] == nil {
				sqlOp = "IS"
			}
			where.WriteString(`json_extract(data, ?) ` + sqlOp + ` ?`)
			args = append(args, f.Path, f.Values[0])
		}
	}
	order := "id"
	if col, ok := collectionColumns[q.OrderPath]; ok {
		order = col
	} else if q.OrderPath != "" {
		order = "json_extract(data, ?)"
		args = append(args, q.OrderPath)
	}
	dir := " ASC"
	if q.Desc {
		dir = " DESC"
	}
	orderBy := order + dir
	if order != "id" {
		orderBy += ", id" + dir
	}
	args = append(args, q.Limit+1, q.Offset)
	rows, err := s.db.Query(`SELECT `+collectionDocColumns+` FROM collection_docs WHERE `+where.String()+` ORDER BY `+orderBy+` LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []CollectionDoc{}
	for rows.Next() {
		d, err := scanCollectionDoc(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(out) > q.Limit
	if more {
		out = out[:q.Limit]
	}
	return out, more, nil
}

// CollectionCursor encodes a query offset as an opaque page cursor.
func CollectionCursor(offset int) string { return "o" + strconv.Itoa(offset) }

// ParseCollectionCursor decodes CollectionCursor; "" is the first page.
func ParseCollectionCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	rest, ok := strings.CutPrefix(cursor, "o")
	n, err := strconv.Atoi(rest)
	if !ok || err != nil || n < 0 {
		return 0, errors.New("invalid cursor")
	}
	return n, nil
}
