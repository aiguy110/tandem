package acpadapter

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
)

const mockPool = `[{"poolId":"plan","meters":[{"meterId":"five_hour","usedPercent":42}]}]`

func TestQuotaStatusFromARunningAgentAndAProbe(t *testing.T) {
	a := startMock(t, func(cfg *AdapterConfig) {
		cfg.Transport.Env = append(cfg.Transport.Env, "TANDEM_MOCK_QUOTA="+mockPool)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	want := `{"poolId":"plan","meters":[{"meterId":"five_hour","usedPercent":42}]}`
	live, err := a.QuotaStatus(ctx)
	if err != nil || len(live.Pools) != 1 || string(live.Pools[0]) != want {
		t.Fatalf("live quota = %s, %v", live.Pools, err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required for the shared ACP mock")
	}
	probe := func(env ...string) (QuotaStatus, error) {
		return ProbeQuota(ctx, acp.Config{Command: node, Args: []string{mockPath(t)}, Dir: t.TempDir(), Env: env, Stderr: io.Discard})
	}
	probed, err := probe("TANDEM_MOCK_QUOTA=" + mockPool)
	if err != nil || len(probed.Pools) != 1 || string(probed.Pools[0]) != want {
		t.Fatalf("probed quota = %s, %v", probed.Pools, err)
	}
	if _, err := probe(); !errors.Is(err, ErrNoQuota) {
		t.Fatalf("probe without the capability = %v, want ErrNoQuota", err)
	}
}

func TestQuotaStatusIsNotRequestedWithoutTheCapability(t *testing.T) {
	a := startMock(t, nil)
	if _, err := a.QuotaStatus(context.Background()); !errors.Is(err, ErrNoQuota) {
		t.Fatalf("err = %v, want ErrNoQuota", err)
	}
}
