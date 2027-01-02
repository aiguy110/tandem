package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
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
	p := newPeerInference(db, map[string][]string{link.ID: {"anthropic/model"}})
	p.home = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(ended)
	})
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
	localLease, err := p.lease(link.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	go p.serveHome(httptest.NewRecorder(), req, "paired-key")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("granted request did not start")
	}
	if localLease.ctx.Err() != nil {
		t.Fatal("serving a paired link canceled that link's local client")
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

func peerInferenceTestMinion(t *testing.T, db *store.Store, role string, lifetime time.Duration) store.Minion {
	t.Helper()
	now := time.Now()
	minion := store.Minion{
		ID: "minion-link", Role: role, LocalAgent: "local-agent",
		Models: []string{"anthropic/minion-model"}, CreatedAt: now.UnixMilli(),
		RedeemBy: now.Add(time.Minute).UnixMilli(), Deadline: now.Add(lifetime).UnixMilli(),
		Verifier: []byte("test-verifier"),
	}
	peer := store.IrohPeer{EndpointID: "minion-peer-key", HostID: "minion-peer-host", Name: "Minion peer"}
	if role == store.PeerLinkImporter {
		if err := db.ImportMinion(minion, peer, "peer-agent", 10); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := db.AddMinion(minion); err != nil {
			t.Fatal(err)
		}
		if _, changed, err := db.ClaimMinion(minion.ID, minion.Verifier, peer, "peer-user", "peer-agent", 10, now.UnixMilli()); err != nil || !changed {
			t.Fatalf("claim minion: changed=%v, err=%v", changed, err)
		}
	}
	minion.EndpointID = peer.EndpointID
	return minion
}

func TestMinionInferenceDirectionScopeAndLifetime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		role   string
		revoke bool
	}{
		{"issuer expiry", store.PeerLinkIssuer, false},
		{"issuer revoke", store.PeerLinkIssuer, true},
		{"importer expiry", store.PeerLinkImporter, false},
		{"importer revoke", store.PeerLinkImporter, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ordinary := peerInferenceTestLink(t)
			lifetime := 500 * time.Millisecond
			if tc.revoke {
				lifetime = time.Minute
			}
			m := peerInferenceTestMinion(t, db, tc.role, lifetime)
			p := newPeerInference(db, map[string][]string{
				ordinary.ID: {"anthropic/static-model"},
				m.ID:        {"anthropic/*"}, // a static grant must never override minion permissions
			})
			t.Cleanup(p.close)
			if _, err := p.lease(m.ID, "wrong-endpoint", nil); err != errInferenceLink {
				t.Fatalf("wrong endpoint: %v", err)
			}
			allowed, denied := "", m.EndpointID
			if tc.role == store.PeerLinkIssuer {
				allowed, denied = denied, allowed
			}
			if _, err := p.lease(m.ID, denied, nil); err != errInferenceLink {
				t.Fatalf("wrong direction: %v", err)
			}
			lease, err := p.lease(m.ID, allowed, nil)
			if err != nil {
				t.Fatal(err)
			}
			if allowed != "" {
				grants := *p.gatewayClients()
				g := grants[m.ID]
				if g.Token == "" || g.Token == grants[ordinary.ID].Token || !slices.Equal(g.Models, m.Models) {
					t.Fatal("gateway minion grant is not independently scoped to the selected models")
				}
				if _, err := p.lease(m.ID, allowed, nil); err != nil || (*p.gatewayClients())[m.ID].Token != g.Token {
					t.Fatalf("repeated authorization changed the minion token: %v", err)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/pi/models", nil)
			started, ended := make(chan struct{}), make(chan struct{})
			go serveWithLease(httptest.NewRecorder(), req, lease, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(ended)
			}))
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("minion request did not start")
			}
			if tc.revoke {
				if changed, err := db.EndMinion(m.ID, store.PeerLinkRevoked, time.Now().UnixMilli()); err != nil || !changed {
					t.Fatalf("end minion: changed=%v, err=%v", changed, err)
				}
				p.linksChanged()
			}
			select {
			case <-ended:
				if ctx.Err() != nil {
					t.Fatal("minion request ended by timeout instead of grant cancellation")
				}
			case <-ctx.Done():
				t.Fatal("ending the grant did not cancel the minion request")
			}
			if _, err := p.lease(m.ID, allowed, nil); err != errInferenceLink {
				t.Fatalf("minion can still authorize requests: %v", err)
			}
		})
	}
}

func TestPeerInferenceBrokerCountsOnlyAcceptedPeerUsage(t *testing.T) {
	db, link := peerInferenceTestLink(t)
	minion := peerInferenceTestMinion(t, db, store.PeerLinkIssuer, time.Minute)
	p := newPeerInference(db, map[string][]string{link.ID: {"anthropic/scoped"}})
	t.Cleanup(p.close)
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
	local, stop, err := usageBroker(db, p.usageLink)(upstream)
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
	// A live minion can acquire its grant after the broker proxy starts, and
	// its completed calls can be reported after that grant has been revoked.
	if _, err := p.lease(minion.ID, minion.EndpointID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EndMinion(minion.ID, store.PeerLinkRevoked, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.linksChanged()
	post(peerinference.UsageIdentity(minion.ID), "Bearer broker-test", http.StatusOK)
	got, err := db.InferenceUsage(context.Background(), 7, "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 2 {
		t.Fatalf("peer usage = %+v", got.Rows)
	}
	labels := map[string]bool{"Work laptop": true, "Minion peer": true}
	for _, row := range got.Rows {
		if row.Calls != 3 || row.Tokens != 18 || !labels[row.SessionLabel] {
			t.Fatalf("peer usage = %+v", got.Rows)
		}
		delete(labels, row.SessionLabel)
	}
}
