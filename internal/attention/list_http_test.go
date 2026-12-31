package attention

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestAttentionListHandler(t *testing.T) {
	feed, err := NewFeed(openStore(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []Item{
		{ID: "login", Kind: "request_attention", Subject: "s1", SourceRef: "attention:s1", Title: "SSO expired", Message: "Sign in again", RaisedAt: 1000, Blocking: true, Details: json.RawMessage(`{"private":"login-details"}`)},
		{ID: "permission", Kind: "permission", Title: "private-permission-command", Message: "private-permission-args", RaisedAt: 2000, Blocking: true},
		{ID: "secret", Kind: "secret_request", Title: "private-secret-service", Message: "private-secret-reason", RaisedAt: 3000, Blocking: true},
		{ID: "owner", Kind: "message_to_owner", Title: "private-owner-sender", Message: "private-owner-message", RaisedAt: 4000},
	} {
		if err := feed.Raise(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := feed.Resolve("secret", "denied"); err != nil {
		t.Fatal(err)
	}
	handler := feed.ListHandler("tok", nil)
	for _, tc := range []struct {
		name, query string
		wantIDs     []string
	}{
		{name: "open by default", wantIDs: []string{"login", "owner", "permission"}},
		{name: "all lifetimes", query: "?state=all", wantIDs: []string{"login", "owner", "permission", "secret"}},
		{name: "resolution cutoff", query: "?state=resolved&since=3001&blocking=true", wantIDs: []string{"secret"}},
		{name: "explicit non-blockers", query: "?blocking=false", wantIDs: []string{"owner"}},
		{name: "open cutoff inclusive", query: "?since=2000&blocking=true", wantIDs: []string{"permission"}},
		{name: "no matches", query: "?since=4001", wantIDs: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, ListPath+tc.query, nil)
			req.Header.Set("Authorization", "Bearer tok")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			body := rec.Body.String()
			for _, forbidden := range []string{`"details"`, "login-details", "private-"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("summary exposes %q: %s", forbidden, body)
				}
			}
			var got struct {
				Items []struct {
					ID, Title, Message, Subject, SourceRef, Resolution string
					RaisedAt, ResolvedAt                               int64
				} `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Items == nil {
				t.Fatalf("want a JSON list of items, got %s (error %v)", body, err)
			}
			ids := make([]string, 0, len(got.Items))
			for _, item := range got.Items {
				ids = append(ids, item.ID)
				switch item.ID {
				case "login":
					if item.Title != "SSO expired" || item.Message != "Sign in again" || item.SourceRef != "attention:s1" || item.Subject != "s1" || item.RaisedAt != 1000 {
						t.Errorf("missing ordinary card summary: %+v", item)
					}
				case "secret":
					if item.Resolution != "denied" || item.ResolvedAt == 0 {
						t.Errorf("missing secret resolution: %+v", item)
					}
				}
				if item.ID != "login" && (item.Title == "" || item.Message != "") {
					t.Errorf("expected a generic title without a message: %+v", item)
				}
			}
			slices.Sort(ids)
			if !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("item IDs %v, want %v", ids, tc.wantIDs)
			}
		})
	}
}

func TestAttentionListShowsTurnVerdicts(t *testing.T) {
	feed, err := NewFeed(openStore(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []Item{
		{ID: "judged", Kind: TurnKind, Details: json.RawMessage(`{"seq":7,"triage":{"bin":"task_done","score":0.1,"folded":true,"needsUser":false},"handled":{"by":{"kind":"script","id":"r","name":"digest"},"reason":"Seen","at":5}}`)},
		{ID: "unjudged", Kind: TurnKind, Details: json.RawMessage(`{"seq":8,"handled":{"by":{"kind":"script","id":"r","name":"digest"},"reason":"Seen","at":5,"undoneAt":6}}`)},
		{ID: "other", Kind: "request_attention", Details: json.RawMessage(`{"triage":{"bin":"blocked"}}`)},
	} {
		if err := feed.Raise(item); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, ListPath, nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	feed.ListHandler("tok", nil).ServeHTTP(rec, req)
	var got struct{ Items []map[string]json.RawMessage }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Items) != 3 {
		t.Fatalf("list %s: %v", rec.Body, err)
	}
	for _, item := range got.Items {
		want, handled := "", ""
		if string(item["id"]) == `"judged"` {
			want = `{"bin":"task_done","score":0.1,"folded":true,"needsUser":false}`
			handled = `{"by":{"kind":"script","id":"r","name":"digest"},"reason":"Seen","at":5}`
		}
		if string(item["handled"]) != handled { // an undone mark no longer counts
			t.Errorf("%s has mark %s, want %s", item["id"], item["handled"], handled)
		}
		if string(item["triage"]) != want {
			t.Errorf("%s has triage %s, want %s", item["id"], item["triage"], want)
		}
	}
}

func TestAttentionListHandlerRejectsUnauthorizedOrInvalidRequests(t *testing.T) {
	feed, err := NewFeed(openStore(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method, token, auth, query string
		status                           int
	}{
		{name: "no credentials", method: http.MethodGet, token: "tok", status: http.StatusUnauthorized},
		{name: "wrong credentials", method: http.MethodGet, token: "tok", auth: "Bearer wrong", status: http.StatusUnauthorized},
		{name: "unconfigured credentials", method: http.MethodGet, auth: "Bearer ", status: http.StatusUnauthorized},
		{name: "cannot post", method: http.MethodPost, token: "tok", auth: "Bearer tok", status: http.StatusMethodNotAllowed},
		{name: "unknown state", method: http.MethodGet, token: "tok", auth: "Bearer tok", query: "?state=closed", status: http.StatusBadRequest},
		{name: "invalid since", method: http.MethodGet, token: "tok", auth: "Bearer tok", query: "?since=1.25", status: http.StatusBadRequest},
		{name: "invalid blocking", method: http.MethodGet, token: "tok", auth: "Bearer tok", query: "?blocking=banana", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, ListPath+tc.query, nil)
			req.Header.Set("Authorization", tc.auth)
			rec := httptest.NewRecorder()
			feed.ListHandler(tc.token, nil).ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
		})
	}
}
