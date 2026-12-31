package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/turnread"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// testFleet connects the host "here" to hosts that answer its requests.
type testFleet map[string]hostServer

func (testFleet) SelfID() string { return "here" }

func (f testFleet) Hosts() []federation.Host {
	hosts := []federation.Host{{ID: "old-route", NodeID: "old", Name: "old", Status: "connected"}}
	for id := range f {
		hosts = append(hosts, federation.Host{ID: id + "-route", NodeID: id, Name: strings.ToUpper(id), Status: "connected"})
	}
	return hosts
}

func (f testFleet) Call(_ context.Context, routeID string, payload json.RawMessage) (json.RawMessage, error) {
	if routeID == "old-route" { // it does not know the command
		return json.RawMessage(`{"t":"pong"}`), nil
	}
	var m struct {
		T       string          `json:"t"`
		Request json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	result, err := f[strings.TrimSuffix(routeID, "-route")].serve(m.T, "here", m.Request)
	if err != nil {
		return json.Marshal(map[string]any{"t": "error", "error": err.Error()})
	}
	return json.Marshal(map[string]any{"t": wsserver.HostResult, "result": result})
}

func testHostServer(a *attentionProducers, id string) hostServer {
	a.EndedPrompt = func(sessionID string, seq int64) (string, error) { return turntriage.EndedPrompt(a.db, sessionID, seq) }
	return hostServer{
		events: func(*store.EventCursor, []string) (orchestration.EventPage, error) {
			return orchestration.EventPage{Next: store.EventCursor{Log: id, Seq: 3}}, nil
		},
		turns: a.db, cards: a.Feed, selfID: func() string { return id },
		marks: turnHandler{attentionProducers: a, readSeq: unread, paddlerName: strings.ToUpper},
	}
}

func TestRequestsToAnotherHost(t *testing.T) {
	here, work, third := newAttentionSources(t), newAttentionSources(t), newAttentionSources(t)
	for name, a := range map[string]*attentionProducers{"Here lead": here, "Work lead": work, "Third lead": third} {
		// Turns of session "one" are read and marked; "two" covers them.
		for _, id := range []string{"one", "two"} {
			if err := a.db.UpsertSession(store.Session{ID: id, Name: name, Spec: []byte(`{}`), Status: "idle", CreatedAt: 1}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.db.AppendEvent("two", "prompt_started", `{"promptId":"p"}`, 1); err != nil {
			t.Fatal(err)
		}
	}
	endTurn(t, work, "p1", "All done.", "success")
	svc, err := messaging.New(messaging.Options{Store: here.db, Sessions: struct{ messaging.Sessions }{},
		Federation: testFleet{"work": testHostServer(work, "work"), "third": testHostServer(third, "third")}})
	if err != nil {
		t.Fatal(err)
	}
	hosts := hostClient{svc}

	page, err := hosts.readEvents(t.Context(), "work", nil, nil)
	if err != nil || page.Next != (store.EventCursor{Log: "work", Seq: 3}) {
		t.Fatalf("events %+v, %v", page, err)
	}
	if _, err := hosts.readEvents(t.Context(), "old", nil, nil); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Fatalf("an older host: %v", err)
	}

	call := func(handler http.Handler, method, target, body string) (int, string) {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	list := here.ListHandler("tok", func(ctx context.Context, host string, q attention.ListQuery) (json.RawMessage, bool, error) {
		return hosts.forward(ctx, host, hostReadAttention, q)
	})
	var cards struct {
		Items []struct{ Subject, PromptID string }
	}
	if status, body := call(list, http.MethodGet, attention.ListPath+"?host=WORK", ""); status != http.StatusOK ||
		json.Unmarshal([]byte(body), &cards) != nil || len(cards.Items) != 1 || cards.Items[0].Subject != "one" || cards.Items[0].PromptID != "p1" {
		t.Fatalf("cards of work: %d %s", status, body)
	}
	for _, host := range []string{"", "?host=here"} {
		if status, body := call(list, http.MethodGet, attention.ListPath+host, ""); status != http.StatusOK || body != `{"items":[]}` {
			t.Fatalf("this host's cards: %d %s", status, body)
		}
	}
	if status, body := call(list, http.MethodGet, attention.ListPath+"?host=nowhere", ""); status != http.StatusBadGateway || !strings.Contains(body, "error") {
		t.Fatalf("an unknown host: %d %s", status, body)
	}

	read := turnread.Handler("tok", here.db, func(string) bool { return true }, func(ctx context.Context, req turnread.Request) (json.RawMessage, bool, error) {
		host := req.Host
		req.Host, req.RunID = "", ""
		return hosts.forward(ctx, host, hostReadTurn, req)
	})
	if status, body := call(read, http.MethodPost, turnread.Path, `{"runId":"r","host":"work","sessionId":"one","promptId":"p1"}`); status != http.StatusOK || !strings.Contains(body, `"finalReply":"All done."`) {
		t.Fatalf("turn of work: %d %s", status, body)
	}
	for _, body := range []string{`{"sessionId":"one","promptId":"p1"}`, `{"host":"third","sessionId":"one","promptId":"p1"}`} {
		if status, got := call(read, http.MethodPost, turnread.Path, body); status == http.StatusOK || !strings.Contains(got, "turn not found") {
			t.Fatalf("%s: %d %s", body, status, got)
		}
	}

	mark := turnHandler{attentionProducers: here, token: "tok", readSeq: unread, paddlerName: strings.ToUpper, hosts: hosts,
		caller: func(string) (attention.HandledBy, bool) { return digestMark.By, true }}
	turn := `{"callerId":"run-1","host":"work","sessionId":"one","promptId":"p1","reason":"Seen","coveredBy":`
	for _, bad := range []string{
		`{"sessionId":"gone","promptId":"p"}`,
		`{"host":"work","sessionId":"gone","promptId":"p"}`,
		`{"host":"third","sessionId":"gone","promptId":"p"}`,
		`{"host":"third","dashboard":"ops"}`,
		`{"host":"work","sessionId":"one","promptId":"p2"}`,
		`{"host":"nowhere","sessionId":"two","promptId":"p"}`,
	} {
		if status, body := call(mark, http.MethodPost, attention.HandledPath, turn+bad+`}`); status == http.StatusOK {
			t.Errorf("covered by %s: %d %s", bad, status, body)
		}
	}
	if markOn(t, work) != nil {
		t.Fatal("a refused request marked the turn")
	}
	for _, tc := range []struct{ cover, host, name string }{
		{`{"sessionId":"two","promptId":"p"}`, "here", "Here lead"},
		{`{"host":"WORK","sessionId":"two","promptId":"p"}`, "", "Work lead"},
		{`{"host":"third","sessionId":"two","promptId":"p"}`, "third", "Third lead"},
	} {
		if status, body := call(mark, http.MethodPost, attention.HandledPath, turn+tc.cover+`}`); status != http.StatusOK || body != `{"handled":true}` {
			t.Fatalf("covered by %s: %d %s", tc.cover, status, body)
		}
		if got := markOn(t, work); got.By.Host != "here" || got.By.Name != "digest" || got.CoveredBy.Host != tc.host || got.CoveredBy.Name != tc.name {
			t.Fatalf("covered by %s: mark by %+v, cover %+v", tc.cover, got.By, got.CoveredBy)
		}
	}
	// No card is an answer, not a failure.
	if status, body := call(mark, http.MethodPost, attention.HandledPath, strings.Replace(turn, "p1", "p0", 1)+`null}`); status != http.StatusOK || !strings.Contains(body, `"why"`) {
		t.Fatalf("a turn without a card: %d %s", status, body)
	}
}

func TestMarkFromAnotherHostIsAttributedToIt(t *testing.T) {
	a := newAttentionSources(t)
	endTurn(t, a, "p1", "Done.", "success")
	h := testHostServer(a, "work")
	mark := func(origin, by string) error {
		_, err := h.serve(hostMarkTurn, origin, json.RawMessage(`{"sessionId":"one","promptId":"p1","reason":"Seen","by":`+by+`}`))
		return err
	}
	for _, bad := range []error{
		mark("", `{"kind":"script","id":"r","name":"digest"}`),
		mark("here", `{"kind":"user","id":"r","name":"digest"}`),
		mark("here", `{"kind":"script","id":"r","name":" "}`),
	} {
		if bad == nil {
			t.Error("an unattributable mark was accepted")
		}
	}
	if err := mark("here", `{"host":"third","kind":"script","id":"r","name":"`+strings.Repeat("n", 500)+`"}`); err != nil {
		t.Fatal(err)
	}
	if by := markOn(t, a).By; by.Host != "here" || len(by.Name) != hostNameLimit {
		t.Fatalf("mark by %+v, want it from the host that sent it", by)
	}
	if _, err := h.serve("list_agents", "here", nil); err == nil || errors.Is(err, turnread.ErrNotFound) {
		t.Fatalf("another command: %v", err)
	}
}
