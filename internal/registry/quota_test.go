package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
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
	launch := config.Launch{Cmd: node, Args: []string{mock}, Env: map[string]string{"TANDEM_MOCK_QUOTA": `[{"poolId":"plan","meters":[]}]`}}
	r, _, _ := phaseSetup(t, &phaseFactory{}, launch)
	r.config.ACP.Agents["silent"] = config.Launch{Cmd: node, Args: []string{mock}}
	r.config.ACP.Agents["broken"] = config.Launch{Cmd: filepath.Join(t.TempDir(), "missing")}

	get := func(auth, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/internal/quota"+query, nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		r.QuotaHandler("tok").ServeHTTP(rec, req)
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
	var quota AgentQuota
	rec := get("Bearer tok", "")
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
