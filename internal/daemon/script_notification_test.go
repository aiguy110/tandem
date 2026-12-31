package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wsserver"
)

func TestScriptNotificationLifecycle(t *testing.T) {
	a := newAttentionSources(t)
	if err := a.db.UpsertPaddler(store.Paddler{Slug: "ops", Home: "/ops", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	p, err := a.db.Paddler("ops")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.SetPaddlerDashboard("ops", p.CreatedAt, "art-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.db.UpsertSession(store.Session{ID: "target", Name: "Target", Spec: []byte(`{}`), Status: "idle", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	for _, run := range []store.AutomationRun{
		{ID: "first", RepositoryID: "repo", ScriptPath: ".tandem/scripts/digest.ts"},
		{ID: "next", RepositoryID: "repo", ScriptPath: ".tandem/scripts/digest.ts"},
		{ID: "other", RepositoryID: "repo", ScriptPath: ".tandem/scripts/other.ts"},
		{ID: "elsewhere", RepositoryID: "other-repo", ScriptPath: ".tandem/scripts/digest.ts"},
	} {
		if err := a.db.SaveAutomationRun(run); err != nil {
			t.Fatal(err)
		}
	}
	h := scriptNotificationHandler{feed: a.Feed, db: a.db, token: "token", runName: func(id string) string {
		switch id {
		case "first", "next", "other", "elsewhere":
			return "Digest"
		}
		return ""
	}, runChain: func(string) []string { return []string{"trigger"} }}
	score := ""
	post := func(token, run, title, link string, want int) string {
		t.Helper()
		body := `{"runId":"` + run + `","key":"digest","title":"` + title + `","link":` + link + score + `}`
		req := httptest.NewRequest(http.MethodPost, attention.ScriptNotificationPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("post %s: got %d %s, want %d", body, w.Code, w.Body.String(), want)
		}
		if want != http.StatusOK {
			return ""
		}
		var result attention.ScriptNotificationResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == "" {
			t.Fatalf("invalid response %s: %v", w.Body.String(), err)
		}
		return result.ID
	}
	get := func(id string) (attention.Item, attention.ScriptNotificationDetails) {
		t.Helper()
		item, _ := a.Get(id)
		var details attention.ScriptNotificationDetails
		if err := json.Unmarshal(item.Details, &details); err != nil {
			t.Fatal(err)
		}
		return item, details
	}
	dashboard := `{"dashboard":"ops","params":"turn=a%2Fb&tag=first&tag=second"}`
	post("wrong", "first", "Updates", dashboard, http.StatusUnauthorized)
	post("token", "finished", "Updates", dashboard, http.StatusForbidden)
	for _, link := range []string{
		`{"url":"https://example.com/"}`, `{"dashboard":"https://example.com"}`,
		`{"dashboard":"ops","sessionId":"target"}`, `{"dashboard":"ops","params":"turn=%zz"}`,
		`{"sessionId":"target","params":"turn=abc"}`, `{"sessionId":"missing"}`,
	} {
		post("token", "first", "Updates", link, http.StatusBadRequest)
	}
	for _, score = range []string{`,"score":1.1`, `,"score":-0.1`, `,"score":"high"`} {
		post("token", "first", "Updates", dashboard, http.StatusBadRequest)
	}
	score = `,"score":0`
	id := post("token", "first", "One update", dashboard, http.StatusOK)
	score = ""
	first, old := get(id)
	if first.Blocking || old.Score == nil || *old.Score != 0 || old.Link.Params != "tag=first&tag=second&turn=a%2Fb" {
		t.Fatalf("wrong dashboard card: %+v %+v", first, old)
	}
	if got := post("token", "next", "Two updates", dashboard, http.StatusOK); got != id {
		t.Fatalf("same script/key created another card: %s", got)
	}
	second, current := get(id)
	if second.Title != "Two updates" || current.Score != nil || second.RaisedAt != first.RaisedAt || current.Version == old.Version || len(a.List("open", 0, nil)) != 1 {
		t.Fatalf("not replaced in place: %+v", second)
	}
	for _, run := range []string{"other", "elsewhere"} {
		if got := post("token", run, "Session update", `{"sessionId":"target"}`, http.StatusOK); got == id {
			t.Fatalf("%s replaced a card it does not own", run)
		}
	}
	// Reconnect/restart from disk, then open the stale version and the current one.
	a.Feed, err = attention.NewFeed(a.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.updateCard(context.Background(), wsserver.AttentionUpdate{ID: id, Action: "open", Version: old.Version}, nil); err != nil {
		t.Fatal(err)
	}
	if item, _ := get(id); item.ResolvedAt != 0 || item.Title != "Two updates" {
		t.Fatalf("opening stale content cleared the newer card: %+v", item)
	}
	if err := a.updateCard(context.Background(), wsserver.AttentionUpdate{ID: id, Action: "open", Version: current.Version}, nil); err != nil {
		t.Fatal(err)
	}
	if item, _ := get(id); item.Resolution != "opened" || len(a.List("open", 0, nil)) != 2 {
		t.Fatalf("opening didn't clear just the matching card: %+v", item)
	}
	h.feed = a.Feed
	if got := post("token", "next", "New update", dashboard, http.StatusOK); got != id {
		t.Fatalf("repost changed the card ID: %s", got)
	}
	if item, _ := get(id); item.ResolvedAt != 0 || item.Title != "New update" || len(a.List("resolved", 0, nil)) != 1 {
		t.Fatalf("repost didn't open a new lifetime: %+v", item)
	}
}
