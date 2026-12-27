package registry

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
)

const (
	// quotaTTL keeps repeated reads from starting an agent process each time.
	quotaTTL         = time.Minute
	quotaReadTimeout = 20 * time.Second
	// maxLiveQuotaReads bounds the sessions asked before starting a process.
	maxLiveQuotaReads = 3
)

var errUnknownAgent = errors.New("unknown agent")

// AgentQuota is one agent's account usage limits, from ACP's quota/status.
type AgentQuota struct {
	Agent string `json:"agent"`
	// ReadAt is when the agent answered, in Unix ms.
	ReadAt int64             `json:"readAt"`
	Pools  []json.RawMessage `json:"pools"`
}

func (r *Registry) agentLaunch(agent string) (config.Launch, bool) {
	if r.config.ACP.Override != nil {
		return *r.config.ACP.Override, true
	}
	launch, ok := r.config.ACP.Agents[agent]
	return launch, ok
}

// managedLaunchArgs points a managed launch, which names the legacy shared
// node_modules entry point, at the installed distribution that sessions run.
// It never installs.
func (r *Registry) managedLaunchArgs(agent string, args []string) []string {
	if runtimeinstall.ManagedLaunch(agent, args) {
		if entry, ok := runtimeinstall.InstalledEntryPoint(r.config, agent); ok {
			return append([]string{entry}, args[1:]...)
		}
	}
	return args
}

// Quota reads an agent's account quota: from a running session when one can
// answer, otherwise from a process started for the read. Some agents know
// their quota only while a session is live and otherwise report no pools.
func (r *Registry) Quota(ctx context.Context, agent string) (AgentQuota, error) {
	if agent == "" {
		agent = r.config.ACP.Default
	}
	launch, ok := r.agentLaunch(agent)
	if !ok {
		return AgentQuota{}, fmt.Errorf("%w %q", errUnknownAgent, agent)
	}
	// Serializing reads lets concurrent callers share the one that ran.
	r.quotaMu.Lock()
	defer r.quotaMu.Unlock()
	if cached, ok := r.quota[agent]; ok && time.Since(time.UnixMilli(cached.ReadAt)) < quotaTTL {
		return cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, quotaReadTimeout)
	defer cancel()
	started := time.Now()
	status, source := r.liveQuota(ctx, agent)
	if len(status.Pools) == 0 {
		source = "process"
		var err error
		status, err = acpadapter.ProbeQuota(ctx, acp.Config{Command: launch.Cmd, Args: r.managedLaunchArgs(agent, launch.Args), Env: envList(launch.Env)})
		if err != nil {
			slog.Warn("agent quota read failed", "agent", agent, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
			return AgentQuota{}, err
		}
	}
	quota := AgentQuota{Agent: agent, ReadAt: time.Now().UnixMilli(), Pools: status.Pools}
	if quota.Pools == nil {
		quota.Pools = []json.RawMessage{}
	}
	if r.quota == nil {
		r.quota = map[string]AgentQuota{}
	}
	r.quota[agent] = quota
	slog.Info("agent quota read", "agent", agent, "source", source, "pools", len(quota.Pools), "elapsed_ms", time.Since(started).Milliseconds())
	return quota, nil
}

func (r *Registry) liveQuota(ctx context.Context, agent string) (acpadapter.QuotaStatus, string) {
	asked := 0
	for _, s := range r.List() {
		sessionAgent := s.Spec.Agent
		if sessionAgent == "" {
			sessionAgent = r.config.ACP.Default
		}
		if sessionAgent != agent || s.Spec.Subagent != nil || asked >= maxLiveQuotaReads {
			continue
		}
		status, ok, err := s.QuotaStatus(ctx)
		if !ok {
			continue
		}
		asked++
		if err != nil {
			slog.Warn("session quota read failed", "session_id", s.ID, "agent", agent, "error", err)
			continue
		}
		if len(status.Pools) > 0 {
			return status, "session"
		}
	}
	return acpadapter.QuotaStatus{}, ""
}

// QuotaHandler serves Quota to holders of the daemon token.
func (r *Registry) QuotaHandler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		want := "Bearer " + token
		if token == "" || subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		quota, err := r.Quota(req.Context(), req.URL.Query().Get("agent"))
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errUnknownAgent) || errors.Is(err, acpadapter.ErrNoQuota) {
				status = http.StatusNotFound
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(quota)
	})
}
