package orchestration

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

func docsOf(t *testing.T, out any) []store.CollectionDoc {
	t.Helper()
	return out.(map[string]any)["docs"].([]store.CollectionDoc)
}

func ids(docs []store.CollectionDoc) string {
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = d.ID
	}
	return strings.Join(out, ",")
}

func TestCollectionDocumentsLifecycle(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("taxes", "active")
	h.session("primary", "visa")
	h.session("other", "taxes")
	h.session("plain", "")
	call := func(op, session string, req toolRequest) (any, error) {
		req.SessionID = session
		return h.svc.tool(op, req)
	}
	put := func(id, data string) {
		t.Helper()
		if _, err := call("collection_put", "primary", toolRequest{Collection: "queue", ID: id, Data: json.RawMessage(data)}); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
	}
	if _, err := call("collection_put", "plain", toolRequest{Collection: "queue", ID: "a", Data: json.RawMessage(`{}`)}); err == nil || !strings.Contains(err.Error(), "standing paddler") {
		t.Fatalf("plain session wrote a collection: %v", err)
	}
	put("a", `{"status":"open","priority":3,"done":false,"owner":{"name":"ana"}}`)
	put("b", `{"status":"open","priority":1,"done":true,"tags":"x,visa"}`)
	put("c", `{"status":"closed","priority":2}`)

	out, err := call("collection_get", "primary", toolRequest{Collection: "queue", ID: "a"})
	if err != nil || out.(map[string]any)["doc"].(store.CollectionDoc).Revision != 1 {
		t.Fatalf("get = %+v err=%v", out, err)
	}
	if out, _ := call("collection_get", "other", toolRequest{Collection: "queue", ID: "a"}); out.(map[string]any)["found"] != false {
		t.Fatalf("taxes's own collection held visa's document: %+v", out)
	}
	if out, err := call("collection_get", "other", toolRequest{Collection: "queue", ID: "a", Paddler: "visa"}); err != nil || out.(map[string]any)["found"] != true {
		t.Fatalf("taxes could not read visa's document: %+v err=%v", out, err)
	}
	if out, err := call("collection_query", "other", toolRequest{Collection: "queue", Paddler: "visa"}); err != nil || ids(docsOf(t, out)) != "a,b,c" {
		t.Fatalf("taxes query of visa's queue = %+v err=%v", out, err)
	}
	for _, op := range []string{"collection_put", "collection_patch", "collection_delete"} {
		if _, err := call(op, "other", toolRequest{Collection: "queue", ID: "a", Data: json.RawMessage(`{}`), Merge: json.RawMessage(`{"x":1}`), Paddler: "visa"}); err == nil || !strings.Contains(err.Error(), "only your own") {
			t.Fatalf("%s on another paddler's collection: %v", op, err)
		}
	}
	yes, no := true, false
	if _, err := call("collection_configure", "other", toolRequest{Collection: "queue", Private: &yes, Paddler: "visa"}); err == nil {
		t.Fatal("taxes made visa's collection private")
	}
	put2 := func(coll string) {
		if _, err := call("collection_put", "primary", toolRequest{Collection: coll, ID: "s", Data: json.RawMessage(`{"k":1}`)}); err != nil {
			t.Fatal(err)
		}
	}
	put2("secrets")
	if _, err := call("collection_configure", "primary", toolRequest{Collection: "secrets", Private: &yes}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"collection_get", "collection_query"} {
		if _, err := call(op, "other", toolRequest{Collection: "secrets", ID: "s", Paddler: "visa"}); err == nil || !strings.Contains(err.Error(), "private") {
			t.Fatalf("%s read a private collection: %v", op, err)
		}
	}
	listNames := func(session, paddler string) string {
		t.Helper()
		out, err := call("collection_list", session, toolRequest{Paddler: paddler})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, c := range out.(map[string]any)["collections"].([]store.CollectionSummary) {
			names = append(names, fmt.Sprintf("%s:%d:%t", c.Name, c.Count, c.Private))
		}
		return strings.Join(names, ",")
	}
	if got := listNames("other", "visa"); got != "queue:3:false" {
		t.Fatalf("taxes listed visa's collections as %q", got)
	}
	if got := listNames("primary", ""); got != "queue:3:false,secrets:1:true" {
		t.Fatalf("visa listed its collections as %q", got)
	}
	if out, err := call("collection_get", "primary", toolRequest{Collection: "secrets", ID: "s"}); err != nil || out.(map[string]any)["found"] != true {
		t.Fatalf("owner could not read its private collection: %+v err=%v", out, err)
	}
	if _, err := call("collection_delete", "primary", toolRequest{Collection: "secrets", ID: "s"}); err != nil {
		t.Fatal(err)
	}
	if got := listNames("primary", ""); got != "queue:3:false,secrets:0:true" {
		t.Fatalf("an emptied private collection lost its setting: %q", got)
	}
	put2("secrets")
	if _, err := call("collection_configure", "primary", toolRequest{Collection: "secrets", Private: &no}); err != nil {
		t.Fatal(err)
	}
	if out, err := call("collection_get", "other", toolRequest{Collection: "secrets", ID: "s", Paddler: "visa"}); err != nil || out.(map[string]any)["found"] != true {
		t.Fatalf("a shared-again collection stayed hidden: %+v err=%v", out, err)
	}
	if _, err := call("collection_delete", "primary", toolRequest{Collection: "secrets", ID: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("collection_list", "other", toolRequest{Paddler: "nobody"}); err == nil {
		t.Fatal("listed collections of an unknown paddler")
	}
	if _, err := call("collection_get", "plain", toolRequest{Collection: "queue", ID: "a", Paddler: "visa"}); err == nil {
		t.Fatal("a non-paddler session read a paddler's collection")
	}

	// Revision preconditions.
	stale := int64(0)
	if _, err := call("collection_put", "primary", toolRequest{Collection: "queue", ID: "a", Data: json.RawMessage(`{}`), IfRevision: &stale}); err == nil || !strings.Contains(err.Error(), "revision 1") {
		t.Fatalf("put over an existing doc with ifRevision 0: %v", err)
	}
	one := int64(1)
	out, err = call("collection_patch", "primary", toolRequest{Collection: "queue", ID: "a", Merge: json.RawMessage(`{"status":"closed","owner":null}`), IfRevision: &one})
	if err != nil {
		t.Fatal(err)
	}
	if doc := out.(map[string]any)["doc"].(store.CollectionDoc); doc.Revision != 2 || string(doc.Data) != `{"done":false,"priority":3,"status":"closed"}` {
		t.Fatalf("patched = %+v %s", doc, doc.Data)
	}
	if _, err := call("collection_patch", "primary", toolRequest{Collection: "queue", ID: "missing", Merge: json.RawMessage(`{"x":1}`)}); err == nil {
		t.Fatal("patched a missing document")
	}

	query := func(where, orderBy string) string {
		t.Helper()
		out, err := call("collection_query", "primary", toolRequest{Collection: "queue", Where: json.RawMessage(where), OrderBy: orderBy})
		if err != nil {
			t.Fatalf("query %s: %v", where, err)
		}
		return ids(docsOf(t, out))
	}
	for _, tc := range []struct{ where, orderBy, want string }{
		{`{"status":"closed"}`, "", "a,c"},
		{`{"priority":{"gte":2}}`, "-priority", "a,c"},
		{`{"done":true}`, "", "b"},
		{`{"done":false}`, "", "a"},
		{`{"status":{"in":["open","closed"]},"priority":{"lt":3}}`, "priority", "b,c"},
		{`{"tags":{"contains":"visa"}}`, "", "b"},
		{`{"tags":{"exists":false}}`, "", "a,c"},
		{`{"owner.name":"ana"}`, "", ""},
		{`{"done":{"ne":null}}`, "_id", "a,b"},
	} {
		if got := query(tc.where, tc.orderBy); got != tc.want {
			t.Errorf("query %s order %q = %q, want %q", tc.where, tc.orderBy, got, tc.want)
		}
	}
	for _, bad := range []string{`{"status":{"like":"x"}}`, `{"a b":1}`, `{"status":{"eq":[1]}}`, `[1]`} {
		if _, err := call("collection_query", "primary", toolRequest{Collection: "queue", Where: json.RawMessage(bad)}); err == nil {
			t.Errorf("query accepted %s", bad)
		}
	}

	// Paging.
	limit := 2
	out, err = call("collection_query", "primary", toolRequest{Collection: "queue", Limit: &limit})
	if err != nil || ids(docsOf(t, out)) != "a,b" {
		t.Fatalf("page 1 = %+v err=%v", out, err)
	}
	cursor, _ := out.(map[string]any)["nextCursor"].(string)
	out, err = call("collection_query", "primary", toolRequest{Collection: "queue", Limit: &limit, Cursor: cursor})
	if err != nil || ids(docsOf(t, out)) != "c" || out.(map[string]any)["nextCursor"] != nil {
		t.Fatalf("page 2 = %+v err=%v", out, err)
	}

	if _, err := call("collection_delete", "primary", toolRequest{Collection: "queue", ID: "c"}); err != nil {
		t.Fatal(err)
	}
	out, err = call("collection_list", "primary", toolRequest{})
	if list := out.(map[string]any)["collections"].([]store.CollectionSummary); err != nil || len(list) != 1 || list[0].Count != 2 {
		t.Fatalf("list = %+v err=%v", out, err)
	}

	big := `{"x":"` + strings.Repeat("a", maxCollectionDocBytes) + `"}`
	if _, err := call("collection_put", "primary", toolRequest{Collection: "queue", ID: "big", Data: json.RawMessage(big)}); err == nil || !strings.Contains(err.Error(), "64 KB") {
		t.Fatalf("oversized put: %v", err)
	}
	for _, bad := range []toolRequest{{Collection: "bad name", ID: "x", Data: json.RawMessage(`{}`)}, {Collection: "q", ID: " x", Data: json.RawMessage(`{}`)}, {Collection: "q", ID: "x", Data: json.RawMessage(`[1]`)}} {
		if _, err := call("collection_put", "primary", bad); err == nil {
			t.Errorf("put accepted %+v", bad)
		}
	}
}

func TestCollectionChangesReachIntentsAndScripts(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	runs := map[string]string{"run-1": "visa"}
	h.svc.opts.RunPaddler = func(id string) string { return runs[id] }
	id := h.intent("visa", IntentInject, Match{Kind: KindCollectionChanged, Fields: map[string]string{"collection": "queue", "op": CollectionCreated}}, 5, 0, time.Hour)

	if _, err := h.svc.tool("collection_put", toolRequest{SessionID: "run-1", Collection: "queue", ID: "PROJ-1", Data: json.RawMessage(`{"status":"new"}`)}); err != nil {
		t.Fatalf("script put: %v", err)
	}
	if _, err := h.svc.tool("collection_put", toolRequest{SessionID: "run-2", Collection: "queue", ID: "x", Data: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("a run without a paddler wrote a collection")
	}
	if _, err := h.svc.tool("collection_patch", toolRequest{SessionID: "primary", Collection: "queue", ID: "PROJ-1", Merge: json.RawMessage(`{"status":"seen"}`)}); err != nil {
		t.Fatal(err)
	}
	h.svc.drain()
	if in := h.intentRow(id); in.Fires != 1 {
		t.Fatalf("intent fires = %d, want 1 (created only)", in.Fires)
	}
	notes, err := h.db.TakeOrchestrationNotes("visa")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Text, `document "PROJ-1" created`) {
		t.Fatalf("notes = %+v err=%v", notes, err)
	}
	if err := h.db.DeletePaddler("visa"); err != nil {
		t.Fatal(err)
	}
	if list, _ := h.db.Collections("visa"); len(list) != 0 {
		t.Fatalf("deleting a paddler kept its collections: %+v", list)
	}
}
