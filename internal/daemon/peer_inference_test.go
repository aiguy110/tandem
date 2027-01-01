package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/peerinference"
	"github.com/aiguy110/tandem/internal/store"
)

func peerInferenceTestLink(t *testing.T) (*store.Store, store.HostLink) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	link := store.HostLink{ID: "paired-link", Access: "none", Granted: "view", CreatedAt: time.Now().UnixMilli()}
	if err := db.ImportHostLink(link, store.IrohPeer{EndpointID: "paired-key", HostID: "paired-host", Name: "Work laptop"}); err != nil {
		t.Fatal(err)
	}
	return db, link
}

func TestPeerInferenceLeaseBindsEndpointAndEndsOpenStreams(t *testing.T) {
	db, link := peerInferenceTestLink(t)
	started, ended := make(chan struct{}), make(chan struct{})
	p := &peerInference{
		db: db, leases: make(map[string]inferenceLease),
		grants: map[string]peerinference.GatewayClient{link.ID: {Models: []string{"anthropic/model"}}},
		home: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(ended)
		}),
	}
	defer p.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/tunnel", nil)
	req.Header.Set(peerinference.LinkHeader, link.ID)
	bad := httptest.NewRecorder()
	p.serveHome(bad, req, "another-key")
	if bad.Code != http.StatusForbidden {
		t.Fatalf("foreign key got status %d", bad.Code)
	}
	go p.serveHome(httptest.NewRecorder(), req, "paired-key")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("granted request did not start")
	}
	if _, err := db.EndHostLink(link.ID, store.PeerLinkRevoked, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.linksChanged()
	select {
	case <-ended:
		if ctx.Err() != nil {
			t.Fatal("stream ended by timeout instead of revocation")
		}
	case <-ctx.Done():
		t.Fatal("revocation did not cancel the running stream")
	}
	bad = httptest.NewRecorder()
	p.serveHome(bad, req, "paired-key")
	if bad.Code != http.StatusForbidden {
		t.Fatalf("revoked link got status %d", bad.Code)
	}
}

func TestPeerInferenceBrokerCountsOnlyAcceptedPeerUsage(t *testing.T) {
	db, link := peerInferenceTestLink(t)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != brokerUsagePath || r.Header.Get("Authorization") != "Bearer broker-test" {
			http.Error(w, "not authorized", http.StatusUnauthorized)
			return
		}
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer broker.Close()
	upstream, err := url.Parse(broker.URL)
	if err != nil {
		t.Fatal(err)
	}
	id := peerinference.UsageIdentity(link.ID)
	local, stop, err := usageBroker(db, map[string]string{id: link.ID})(upstream)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	localClient := &http.Client{Timeout: 2 * time.Second}
	post := func(identity, auth string, want int) {
		t.Helper()
		payload := fmt.Sprintf(`{"installId":%q,"app":"tandem-peer-inference","entries":[{"at":%d,"provider":"anthropic","model":"scoped","requests":3,"inputTokens":12,"outputTokens":6}]}`,
			identity, time.Now().UnixMilli())
		req, err := http.NewRequest(http.MethodPost, local.String()+brokerUsagePath, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", auth)
		resp, err := localClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("report got status %d, want %d", resp.StatusCode, want)
		}
	}
	post(id, "", http.StatusUnauthorized)
	post("unknown-link", "Bearer broker-test", http.StatusOK)
	post(id, "Bearer broker-test", http.StatusOK)
	got, err := db.InferenceUsage(context.Background(), 7, "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 1 || got.Rows[0].Calls != 3 || got.Rows[0].Tokens != 18 || got.Rows[0].SessionLabel != "Work laptop" {
		t.Fatalf("peer usage = %+v", got.Rows)
	}
}
