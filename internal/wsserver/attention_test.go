package wsserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/gorilla/websocket"
)

func attentionOptions(t *testing.T, opts *Options) *attention.Feed {
	t.Helper()
	feed, err := attention.NewFeed(opts.PromptRequests, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts.Attention = feed
	return feed
}

func TestAttentionFeedSnapshotAndReadResolution(t *testing.T) {
	var feed *attention.Feed
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) {
		feed = attentionOptions(t, opts)
		opts.OnSessionRead = func(id string, seq int64) {
			if id == "a" && seq == 7 {
				if err := feed.Resolve("done", "read"); err != nil {
					t.Error(err)
				}
			}
		}
	})
	if err := feed.Raise(attention.Item{ID: "done", Kind: "turn_complete", Subject: "a", Title: "Complete"}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_attention", "corrId": "list"})
	got := recv(t, c)
	items, _ := got["items"].([]any)
	if got["corrId"] != "list" || got["t"] != "attention_feed" || len(items) != 1 || items[0].(map[string]any)["subject"] != "a" {
		t.Fatalf("initial feed: %#v", got)
	}
	// testBackend.MarkRead succeeds without changing the registry marker.
	send(t, c, map[string]any{"t": "mark_session_read", "sessionId": "a", "seq": 7, "corrId": "read"})
	got = recv(t, c)
	if items, ok := got["items"].([]any); got["t"] != "attention_feed" || !ok || len(items) != 0 {
		t.Fatalf("resolved feed: %#v", got)
	}
	if got = recv(t, c); got["t"] != "ack" || got["corrId"] != "read" || got["error"] != nil {
		t.Fatalf("read result: %#v", got)
	}
}

type testAttentionFederation struct {
	*testFederation
}

func (f testAttentionFederation) Call(ctx context.Context, id string, payload json.RawMessage) (json.RawMessage, error) {
	var command struct {
		T string `json:"t"`
	}
	if json.Unmarshal(payload, &command) == nil && command.T == "list_attention" {
		switch id {
		case "middle":
			return json.RawMessage(`{"t":"attention_feed","items":[{"id":"secret","kind":"secret_request","subject":"session-1","details":{"requestId":"req-1"}},{"id":"wait","kind":"browser_blocked","subject":"session-1","sourceRef":"default"},{"id":"proposal","kind":"paddler_proposal","sourceRef":"p1"},{"id":"fed~leaf~foreign","hostId":"leaf","title":"Do not double-count"}]}`), nil
		case "leaf-route":
			return json.RawMessage(`{"t":"attention_feed","items":[{"id":"system:upgrade","kind":"tandem_update","sourceRef":"upgrade"}]}`), nil
		default:
			return json.RawMessage(`{"t":"ack","error":"list_attention not implemented yet"}`), nil
		}
	}
	return f.testFederation.Call(ctx, id, payload)
}

func TestRemoteAttentionFeedFetchRelayAndDisconnect(t *testing.T) {
	f := testAttentionFederation{&testFederation{hosts: []federation.Host{
		{ID: "middle", Name: "Builder", Status: "connected", Route: []string{"middle"}},
		{ID: "leaf-route", Name: "Leaf", Status: "connected", Route: []string{"middle", "leaf"}},
		{ID: "old", Name: "Older", Status: "connected"},
		{ID: "up", Upstream: true, Status: "connected"},
	}}}
	_, _, _, _, url := setupWSOptions(t, 0, nil, func(opts *Options) {
		attentionOptions(t, opts)
		opts.Federation = f
	})
	c := dial(t, url)
	send(t, c, map[string]any{"t": "list_attention", "corrId": "initial"})
	items := receiveAttentionItems(t, c, "", 5)
	middle := items["fed~middle~secret"]
	if middle["subject"] != "fed~middle~session-1" || middle["hostId"] != "middle" || middle["hostName"] != "Builder" {
		t.Fatalf("remote session mapping: %#v", items)
	}
	if items["fed~middle~wait"]["sourceRef"] != "default" || items["fed~middle~proposal"]["sourceRef"] != "p1" {
		t.Fatalf("browser/proposal action paths must carry local source ids: %#v", items)
	}
	if items["fed~leaf-route~system:upgrade"]["sourceRef"] != "fed~leaf-route~upgrade" || items["fed~old~system:tandem-update"]["sourceRef"] != "fed~old~tandem-update" {
		t.Fatalf("remote action mapping: %#v", items)
	}

	f.subscriber("middle", json.RawMessage(`{"t":"attention_feed","items":[]}`))
	items = receiveAttentionItems(t, c, "", 2)
	if items["fed~middle~secret"] != nil {
		t.Fatalf("remote withdrawal: %#v", items)
	}

	f.mu.Lock()
	f.hosts = nil
	f.mu.Unlock()
	f.subscriber("middle", json.RawMessage(`{"t":"federation_hosts_changed"}`))
	send(t, c, map[string]any{"t": "list_attention", "corrId": "disconnected"})
	receiveAttentionItems(t, c, "disconnected", 0)
}

func receiveAttentionItems(t *testing.T, c *websocket.Conn, corrID string, count int) map[string]map[string]any {
	t.Helper()
	for {
		got := recv(t, c)
		if got["t"] != "attention_feed" || (corrID != "" && corrID != got["corrId"]) {
			continue
		}
		list, ok := got["items"].([]any)
		if !ok {
			t.Fatalf("expected array: %#v", got)
		}
		if len(list) > count || (corrID != "" && len(list) != count) {
			t.Fatalf("expected %d items: %#v", count, got)
		}
		if len(list) == count {
			items := make(map[string]map[string]any, count)
			for _, raw := range list {
				item := raw.(map[string]any)
				items[item["id"].(string)] = item
			}
			return items
		}
	}
}
