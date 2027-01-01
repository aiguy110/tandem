package orchestration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

// Collection limits.
const (
	maxCollectionDocBytes = 64 << 10
	maxCollectionDocs     = 10000
	maxCollectionDocID    = 200
	maxCollectionFilters  = 16
	defaultCollectionPage = 50
	maxCollectionPage     = 200
)

// Collection change operations, the op field of collection_changed.
const (
	CollectionCreated = "created"
	CollectionUpdated = "updated"
	CollectionDeleted = "deleted"
)

var (
	collectionOps = map[string]bool{
		paddlermcp.ToolCollectionPut: true, paddlermcp.ToolCollectionPatch: true, paddlermcp.ToolCollectionGet: true,
		paddlermcp.ToolCollectionDelete: true, paddlermcp.ToolCollectionList: true, paddlermcp.ToolCollectionQuery: true,
		paddlermcp.ToolCollectionConfigure: true,
	}
	collectionReadOps = map[string]bool{paddlermcp.ToolCollectionGet: true, paddlermcp.ToolCollectionList: true, paddlermcp.ToolCollectionQuery: true}
	collectionNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	fieldSegmentRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	collectionMetaCol = map[string]string{"_id": "id", "_createdAt": "createdAt", "_updatedAt": "updatedAt"}
	filterOps         = map[string]bool{"eq": true, "ne": true, "lt": true, "lte": true, "gt": true, "gte": true, "in": true, "exists": true, "contains": true}
)

// collectionOwner resolves who a collection tool acts for: the caller
// session's paddler, or, for an automation run, the paddler its manifest
// wakes (wake.agentProfile: paddler:<slug>).
func (s *Service) collectionOwner(callerID string) (owner string, chain []string, err error) {
	var slug string
	if s.opts.Sessions.Get(callerID) == nil && s.opts.RunPaddler != nil {
		slug = s.opts.RunPaddler(callerID)
	}
	if s.opts.Sessions.Get(callerID) != nil {
		owner = s.callerOwner(callerID)
		chain = s.currentChain(callerID)
	} else if slug != "" {
		row, err := s.opts.Store.PaddlerByRef(slug)
		if err != nil {
			return "", nil, err
		}
		if row == nil || row.Status == "archived" {
			return "", nil, fmt.Errorf("the script's paddler %q is not registered or is archived", slug)
		}
		owner = row.Slug
		if s.opts.RunChain != nil {
			chain = s.opts.RunChain(callerID)
		}
	} else {
		return "", nil, errors.New("collections are available to a paddler's live sessions and to running scripts whose wake.agentProfile is paddler:<slug>")
	}
	if owner == OwnerUser {
		return "", nil, errors.New("collections are only available to sessions of a standing paddler")
	}
	return owner, chain, nil
}

func (s *Service) collectionTool(op string, req toolRequest) (any, error) {
	owner, chain, err := s.collectionOwner(req.SessionID)
	if err != nil {
		return nil, err
	}
	return s.collectionAs(op, req, owner, chain)
}

func (s *Service) collectionAs(op string, req toolRequest, owner string, chain []string) (any, error) {
	foreign := false
	if req.Paddler != "" && req.Paddler != owner {
		row, err := s.opts.Store.PaddlerByRef(req.Paddler)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, fmt.Errorf("no paddler %q", req.Paddler)
		}
		req.Paddler = row.Slug
	}
	if req.Paddler != "" && req.Paddler != owner {
		// Any paddler may read another's collections; only the owner writes.
		if !collectionReadOps[op] {
			return nil, errors.New("only your own paddler's collections can be changed; paddler is allowed on collection_get, collection_list and collection_query")
		}
		slog.Info("collection read by another paddler", "reader", owner, "paddler", req.Paddler, "op", op, "collection", req.Collection, "caller", req.SessionID)
		owner, foreign = req.Paddler, true
		s.collectionVisibility.RLock()
		defer s.collectionVisibility.RUnlock()
	}
	if op == paddlermcp.ToolCollectionList {
		collections, err := s.opts.Store.Collections(owner)
		if err != nil || !foreign {
			return map[string]any{"collections": collections}, err
		}
		shared := collections[:0]
		for _, c := range collections {
			if !c.Private {
				shared = append(shared, c)
			}
		}
		return map[string]any{"collections": shared}, nil
	}
	if !collectionNameRE.MatchString(req.Collection) {
		return nil, errors.New("collection must be 1-64 letters, digits, '_', '.' or '-', starting with a letter or digit")
	}
	if foreign {
		private, err := s.opts.Store.CollectionPrivate(owner, req.Collection)
		if err != nil {
			return nil, err
		}
		if private {
			slog.Info("private collection read refused", "paddler", owner, "collection", req.Collection, "caller", req.SessionID)
			return nil, fmt.Errorf("paddler %q keeps collection %q private", owner, req.Collection)
		}
	}
	switch op {
	case paddlermcp.ToolCollectionConfigure:
		if req.Private == nil {
			return nil, errors.New("collection_configure needs private: true or false")
		}
		s.collectionVisibility.Lock()
		err := s.opts.Store.SetCollectionPrivate(owner, req.Collection, *req.Private, s.now().UnixMilli())
		s.collectionVisibility.Unlock()
		if err != nil {
			return nil, err
		}
		slog.Info("collection configured", "paddler", owner, "collection", req.Collection, "private", *req.Private, "caller", req.SessionID)
		s.dashboardChanged()
		return map[string]any{"collection": req.Collection, "private": *req.Private}, nil
	case paddlermcp.ToolCollectionPut:
		id := req.ID
		if id == "" {
			id = newID("doc")
		}
		data, err := collectionObject(req.Data, "data")
		if err != nil {
			return nil, err
		}
		return s.writeCollectionDoc(owner, req, id, chain, func(*store.CollectionDoc) (json.RawMessage, error) { return data, nil })
	case paddlermcp.ToolCollectionPatch:
		var merge map[string]json.RawMessage
		if len(req.Merge) == 0 || json.Unmarshal(req.Merge, &merge) != nil || merge == nil {
			return nil, errors.New("merge must be a JSON object of top-level fields to set (null removes a field)")
		}
		return s.writeCollectionDoc(owner, req, req.ID, chain, func(cur *store.CollectionDoc) (json.RawMessage, error) {
			if cur == nil {
				return nil, fmt.Errorf("no document %q in collection %q; create it with collection_put", req.ID, req.Collection)
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(cur.Data, &doc); err != nil {
				return nil, err
			}
			for k, v := range merge {
				if string(v) == "null" {
					delete(doc, k)
				} else {
					doc[k] = v
				}
			}
			return json.Marshal(doc)
		})
	case paddlermcp.ToolCollectionGet:
		if err := validDocID(req.ID); err != nil {
			return nil, err
		}
		doc, err := s.opts.Store.CollectionDocument(owner, req.Collection, req.ID)
		if errors.Is(err, store.ErrCollectionNotFound) {
			return map[string]any{"collection": req.Collection, "id": req.ID, "found": false}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"found": true, "doc": doc}, nil
	case paddlermcp.ToolCollectionDelete:
		if err := validDocID(req.ID); err != nil {
			return nil, err
		}
		doc, err := s.opts.Store.DeleteCollectionDoc(owner, req.Collection, req.ID, req.IfRevision)
		if errors.Is(err, store.ErrCollectionNotFound) {
			return nil, fmt.Errorf("no document %q in collection %q", req.ID, req.Collection)
		}
		if err != nil {
			return nil, err
		}
		slog.Info("collection document deleted", "paddler", owner, "collection", doc.Collection, "doc_id", doc.ID, "revision", doc.Revision, "caller", req.SessionID)
		s.publishCollectionChange(owner, doc, CollectionDeleted, s.now().UnixMilli(), chain)
		return map[string]any{"collection": doc.Collection, "id": doc.ID, "deleted": true, "revision": doc.Revision}, nil
	case paddlermcp.ToolCollectionQuery:
		return s.queryCollection(owner, req)
	}
	return nil, errors.New("unknown collection operation")
}

func (s *Service) writeCollectionDoc(owner string, req toolRequest, id string, chain []string, build func(*store.CollectionDoc) (json.RawMessage, error)) (any, error) {
	if err := validDocID(id); err != nil {
		return nil, err
	}
	now := s.now().UnixMilli()
	doc, created, err := s.opts.Store.WriteCollectionDoc(owner, req.Collection, id, req.IfRevision, maxCollectionDocs, now, func(cur *store.CollectionDoc) (json.RawMessage, error) {
		data, err := build(cur)
		if err == nil && len(data) > maxCollectionDocBytes {
			err = fmt.Errorf("a document is at most %d KB of JSON (this one is %d bytes)", maxCollectionDocBytes>>10, len(data))
		}
		return data, err
	})
	if errors.Is(err, store.ErrCollectionLimit) {
		slog.Warn("collection document limit reached", "paddler", owner, "collection", req.Collection, "limit", maxCollectionDocs, "caller", req.SessionID)
		return nil, fmt.Errorf("a paddler holds at most %d collection documents; delete some first", maxCollectionDocs)
	}
	if err != nil {
		return nil, err
	}
	op := CollectionUpdated
	if created {
		op = CollectionCreated
	}
	slog.Info("collection document written", "paddler", owner, "collection", doc.Collection, "doc_id", doc.ID, "revision", doc.Revision, "op", op, "bytes", len(doc.Data), "caller", req.SessionID)
	s.publishCollectionChange(owner, doc, op, now, chain)
	return map[string]any{"doc": doc, "created": created}, nil
}

// publishCollectionChange puts a collection_changed event on the bus.
func (s *Service) publishCollectionChange(owner string, doc store.CollectionDoc, op string, at int64, chain []string) {
	s.dashboardChanged()
	ev := Event{Kind: KindCollectionChanged, ID: fmt.Sprintf("col:%s:%s:%s:%d:%d:%s", owner, doc.Collection, doc.ID, doc.Revision, at, op),
		Fields: map[string]string{"paddler": owner, "collection": doc.Collection, "docId": doc.ID, "op": op},
		Text:   doc.Collection + " " + doc.ID, Scope: Scope{Paddler: owner}, Chain: chain}
	s.enqueue(publication{build: func() (Event, bool) {
		ev.At = s.now()
		return ev, true
	}})
}

func (s *Service) queryCollection(owner string, req toolRequest) (any, error) {
	q := store.CollectionQuery{Owner: owner, Collection: req.Collection, Limit: defaultCollectionPage}
	if req.Limit != nil {
		if *req.Limit < 1 || *req.Limit > maxCollectionPage {
			return nil, fmt.Errorf("limit must be between 1 and %d", maxCollectionPage)
		}
		q.Limit = *req.Limit
	}
	offset, err := store.ParseCollectionCursor(req.Cursor)
	if err != nil {
		return nil, err
	}
	q.Offset = offset
	if q.Filters, err = parseWhere(req.Where); err != nil {
		return nil, err
	}
	if orderBy := strings.TrimSpace(req.OrderBy); orderBy != "" {
		field, desc := strings.CutPrefix(orderBy, "-")
		q.Desc = desc
		if col, ok := collectionMetaCol[field]; ok {
			q.OrderPath = col
		} else if q.OrderPath, err = fieldPath(field); err != nil {
			return nil, fmt.Errorf("orderBy: %w", err)
		}
	}
	docs, more, err := s.opts.Store.QueryCollectionDocs(q)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"docs": docs}
	if more {
		out["nextCursor"] = store.CollectionCursor(offset + len(docs))
	}
	return out, nil
}

// parseWhere turns {field: value | {op: operand, ...}} into filters. A plain
// value means eq; an object must use only operator keys.
func parseWhere(raw json.RawMessage) ([]store.CollectionFilter, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var where map[string]json.RawMessage
	if json.Unmarshal(raw, &where) != nil {
		return nil, errors.New("where must be an object {field: value | {op: operand}}")
	}
	fields := make([]string, 0, len(where))
	for f := range where {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	var filters []store.CollectionFilter
	for _, field := range fields {
		path, err := fieldPath(field)
		if err != nil {
			return nil, fmt.Errorf("where: %w", err)
		}
		cond := where[field]
		var ops map[string]json.RawMessage
		if bytes.HasPrefix(bytes.TrimSpace(cond), []byte("{")) {
			if json.Unmarshal(cond, &ops) != nil || len(ops) == 0 {
				return nil, fmt.Errorf("where.%s: an operator object needs at least one of eq, ne, lt, lte, gt, gte, in, exists, contains", field)
			}
		} else {
			ops = map[string]json.RawMessage{"eq": cond}
		}
		names := make([]string, 0, len(ops))
		for op := range ops {
			names = append(names, op)
		}
		sort.Strings(names)
		for _, op := range names {
			f, err := parseFilter(path, op, ops[op])
			if err != nil {
				return nil, fmt.Errorf("where.%s.%s: %w", field, op, err)
			}
			filters = append(filters, f)
		}
	}
	if len(filters) > maxCollectionFilters {
		return nil, fmt.Errorf("at most %d where conditions", maxCollectionFilters)
	}
	return filters, nil
}

func parseFilter(path, op string, operand json.RawMessage) (store.CollectionFilter, error) {
	f := store.CollectionFilter{Path: path, Op: op}
	if !filterOps[op] {
		return f, errors.New("unknown operator (want eq, ne, lt, lte, gt, gte, in, exists, contains)")
	}
	switch op {
	case "in":
		var list []json.RawMessage
		if json.Unmarshal(operand, &list) != nil {
			return f, errors.New("in takes an array of scalars")
		}
		for _, item := range list {
			v, err := scalar(item)
			if err != nil {
				return f, err
			}
			f.Values = append(f.Values, v)
		}
	case "exists":
		var want bool
		if json.Unmarshal(operand, &want) != nil {
			return f, errors.New("exists takes true or false")
		}
		f.Values = []any{want}
	case "contains":
		var sub string
		if json.Unmarshal(operand, &sub) != nil || sub == "" {
			return f, errors.New("contains takes a non-empty string")
		}
		f.Values = []any{sub}
	default:
		v, err := scalar(operand)
		if err != nil {
			return f, err
		}
		if v == nil && op != "eq" && op != "ne" {
			return f, errors.New("only eq and ne compare with null")
		}
		f.Values = []any{v}
	}
	return f, nil
}

// scalar decodes a JSON string, number, boolean or null into the value
// SQLite's json_extract yields for it (booleans are 1 and 0).
func scalar(raw json.RawMessage) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New("invalid JSON value")
	}
	switch t := v.(type) {
	case nil, string, float64:
		return t, nil
	case bool:
		if t {
			return int64(1), nil
		}
		return int64(0), nil
	}
	return nil, errors.New("values compare only as strings, numbers, booleans or null")
}

// fieldPath maps a dotted field name to a quoted SQLite JSON path.
func fieldPath(field string) (string, error) {
	segments := strings.Split(field, ".")
	if len(segments) > 8 {
		return "", fmt.Errorf("field %q nests deeper than 8 levels", field)
	}
	var b strings.Builder
	b.WriteString("$")
	for _, seg := range segments {
		if !fieldSegmentRE.MatchString(seg) {
			return "", fmt.Errorf("field %q: dotted names use letters, digits, '_' and '-'", field)
		}
		b.WriteString(`."` + seg + `"`)
	}
	return b.String(), nil
}

func validDocID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || !utf8.ValidString(id) || utf8.RuneCountInString(id) > maxCollectionDocID ||
		strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return fmt.Errorf("id must be 1-%d characters without control characters or surrounding spaces", maxCollectionDocID)
	}
	return nil
}

// collectionObject validates a document body: a JSON object.
func collectionObject(raw json.RawMessage, name string) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a JSON object", name)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// CollectionsPage lists a paddler's collections and, if one was asked for, a
// page of its documents.
//
//ts:export
type CollectionsPage struct {
	Slug        string                    `json:"slug"`
	Collections []store.CollectionSummary `json:"collections" ts:"nonnull"`
	Collection  string                    `json:"collection,omitempty"`
	Docs        []store.CollectionDoc     `json:"docs,omitzero"`
	// Set while more documents follow.
	NextCursor string `json:"nextCursor,omitempty"`
}

// CollectionsOf lists a paddler's collections and, when collection is set,
// one page of its documents newest first, for the UI viewer.
func (s *Service) CollectionsOf(slug, collection, cursor string) (CollectionsPage, error) {
	collections, err := s.opts.Store.Collections(slug)
	if err != nil {
		return CollectionsPage{}, err
	}
	out := CollectionsPage{Slug: slug, Collections: collections}
	if collection == "" {
		return out, nil
	}
	offset, err := store.ParseCollectionCursor(cursor)
	if err != nil {
		return CollectionsPage{}, err
	}
	docs, more, err := s.opts.Store.QueryCollectionDocs(store.CollectionQuery{Owner: slug, Collection: collection, OrderPath: "updatedAt", Desc: true, Limit: defaultCollectionPage, Offset: offset})
	if err != nil {
		return CollectionsPage{}, err
	}
	out.Collection, out.Docs = collection, docs
	if more {
		out.NextCursor = store.CollectionCursor(offset + len(docs))
	}
	return out, nil
}
