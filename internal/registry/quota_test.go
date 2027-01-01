package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

func TestQuotaHandler(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	mock, err := filepath.Abs(filepath.Join("..", "acpadapter", "testdata", "mock-acp-agent.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	accountFile := filepath.Join(t.TempDir(), "account.json")
	configureAccount := func(model, pool string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"model": model, "pools": []map[string]any{{"poolId": pool, "meters": []any{}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(accountFile, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	configureAccount("mock-large", "plan")
	launch := config.Launch{Cmd: node, Args: []string{mock}, Env: map[string]string{"TANDEM_MOCK_ACCOUNT_FILE": accountFile}}
	r, db, cfg := phaseSetup(t, &phaseFactory{}, launch)
	r.factory = DefaultFactory{Config: cfg}
	repo := t.TempDir()
	r.config.Harnesses["named"] = config.Harness{Agent: "fake"}
	r.config.DefaultHarness = "named"
	handler := r.QuotaHandler("tok", func(ctx context.Context, slug string, refresh bool) (AgentQuota, error) {
		return r.PaddlerQuota(ctx, repo, slug, refresh)
	})
	r.config.ACP.Agents["silent"] = config.Launch{Cmd: node, Args: []string{mock}}
	r.config.ACP.Agents["broken"] = config.Launch{Cmd: filepath.Join(t.TempDir(), "missing")}

	get := func(auth, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/internal/quota"+query, nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	for query, want := range map[string]int{"?agent=nope": 404, "?agent=silent": 404, "?agent=broken": 502} {
		if rec := get("Bearer tok", query); rec.Code != want {
			t.Errorf("%s: status %d, want %d: %s", query, rec.Code, want, rec.Body)
		}
	}
	if rec := get("Bearer wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: status %d", rec.Code)
	}
	if rec := get("Bearer tok", "?agent=fake&paddler=roadmap"); rec.Code != http.StatusBadRequest {
		t.Errorf("both targets: status %d", rec.Code)
	}
	launchQuota, err := r.PaddlerQuota(context.Background(), repo, "", false)
	if err != nil || launchQuota.Model != "mock-large" || launchQuota.Harness != "named" {
		t.Fatalf("default harness quota = %+v (%v)", launchQuota, err)
	}
	// An old cached default model is probed again before it is reported.
	r.spawnOptions.mu.Lock()
	for _, e := range r.spawnOptions.entries {
		e.options.ConfigOptions = []json.RawMessage{json.RawMessage(`{"category":"model","currentValue":"old-default"}`)}
		e.fetchedAt = e.fetchedAt.Add(-2 * spawnOptionsRevalidateAfter)
	}
	r.spawnOptions.mu.Unlock()
	if again, err := r.PaddlerQuota(context.Background(), repo, "", false); err != nil || again.Model != "mock-large" {
		t.Fatalf("quota with a stale default model = %+v (%v)", again, err)
	}
	// A refresh must not use a previous default or account reading, even if
	// both were freshly cached.
	profile := store.Profile{ID: "roadmap", Name: "Roadmap", Agent: "fake", Harness: "named"}
	if err := db.UpsertProfile(profile); err != nil {
		t.Fatal(err)
	}
	configureAccount("new-provider/model", "new-provider:plan")
	rec := get("Bearer tok", "?paddler=roadmap&refresh=true")
	var fresh AgentQuota
	if err := json.Unmarshal(rec.Body.Bytes(), &fresh); rec.Code != 200 || err != nil ||
		fresh.Model != "new-provider/model" || len(fresh.Pools) != 1 || !quotaHasProvider(fresh.Pools, "new-provider") {
		t.Fatalf("refreshed paddler quota = %s (%v)", rec.Body, err)
	}
	for _, model := range []string{"anthropic/opus", "openai-codex/gpt-6.2-sol"} {
		profile.Model = model
		if err := db.UpsertProfile(profile); err != nil {
			t.Fatal(err)
		}
		rec := get("Bearer tok", "?paddler=roadmap")
		var picked AgentQuota
		if err := json.Unmarshal(rec.Body.Bytes(), &picked); rec.Code != 200 || err != nil ||
			picked.Model != model || picked.Harness != "named" || picked.ReadAt != fresh.ReadAt || len(picked.Pools) != 1 {
			t.Fatalf("paddler quota for %s = %s (%v)", model, rec.Body, err)
		}
	}
	var quota AgentQuota
	rec = get("Bearer tok", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &quota); err != nil || quota.Agent != "fake" || quota.ReadAt == 0 || len(quota.Pools) != 1 {
		t.Fatalf("default agent quota = %s (%v)", rec.Body, err)
	}
	// A fresh answer is reused, so repeated polling does not start processes.
	r.config.ACP.Agents["fake"] = r.config.ACP.Agents["broken"]
	again, err := r.Quota(context.Background(), "fake")
	if err != nil || again.ReadAt != quota.ReadAt {
		t.Fatalf("second read = %+v, %v", again, err)
	}
}
