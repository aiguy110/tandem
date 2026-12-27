package acpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
)

// ErrNoQuota means the agent does not advertise ACP's quota capability.
var ErrNoQuota = errors.New("agent does not report account quota")

// QuotaStatus is the result of ACP's draft `quota/status`: the usage limits of
// the accounts an agent uses. Pools are passed on as the agent sent them.
type QuotaStatus struct {
	Pools []json.RawMessage `json:"pools"`
}

// quotaAdvertised reads the `quota` agent capability; null means unsupported.
func quotaAdvertised(capability json.RawMessage) bool {
	return len(capability) > 0 && string(capability) != "null" && string(capability) != "false"
}

func readQuota(ctx context.Context, tr *acp.Transport) (QuotaStatus, error) {
	var status QuotaStatus
	if err := tr.Call(ctx, "quota/status", map[string]any{}, &status); err != nil {
		return QuotaStatus{}, fmt.Errorf("acp quota/status: %w", err)
	}
	return status, nil
}

// QuotaStatus asks the running agent for its account quota. It belongs to the
// connection, so it neither needs nor disturbs a turn.
func (a *Adapter) QuotaStatus(ctx context.Context) (QuotaStatus, error) {
	a.mu.RLock()
	supported := a.quota
	a.mu.RUnlock()
	if !supported {
		return QuotaStatus{}, ErrNoQuota
	}
	return readQuota(ctx, a.tr)
}

// ProbeQuota starts an agent only long enough to read its account quota.
func ProbeQuota(ctx context.Context, launch acp.Config) (QuotaStatus, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	launch.Env = overlayEnvironment(launch.Env)
	tr, err := acp.Start(ctx, launch)
	if err != nil {
		return QuotaStatus{}, fmt.Errorf("start agent: %w", err)
	}
	defer tr.Close()
	var init struct {
		AgentCapabilities struct {
			Quota json.RawMessage `json:"quota"`
		} `json:"agentCapabilities"`
	}
	if err := tr.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]string{"name": "tandem", "version": "go"},
	}, &init); err != nil {
		return QuotaStatus{}, fmt.Errorf("acp initialize: %w", err)
	}
	if !quotaAdvertised(init.AgentCapabilities.Quota) {
		return QuotaStatus{}, ErrNoQuota
	}
	return readQuota(ctx, tr)
}
