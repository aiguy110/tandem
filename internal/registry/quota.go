package registry

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/acpadapter"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/workspace"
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
	Agent   string `json:"agent"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
	// ReadAt is when the agent answered, in Unix ms.
	ReadAt int64             `json:"readAt"`
	Pools  []json.RawMessage `json:"pools"`
}

type quotaTarget struct {
	agent, harness, repo, provider string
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
	launch, ok := r.config.ACP.Agents[agent]
	if r.config.ACP.Override != nil {
		launch, ok = *r.config.ACP.Override, true
	}
	if !ok {
		return AgentQuota{}, fmt.Errorf("%w %q", errUnknownAgent, agent)
	}
	return r.readQuota(ctx, quotaTarget{agent: agent}, acp.Config{Command: launch.Cmd, Args: launch.Args, Env: envList(launch.Env)}, false)
}

// PaddlerQuota resolves the fresh session launch, including a harness default
// model when no model is saved. With refresh, probe the current default
// rather than serving cached launch options or quota.
func (r *Registry) PaddlerQuota(ctx context.Context, repo, ref string, refresh bool) (AgentQuota, error) {
	profile, err := r.paddlerLaunchProfile(repo, ref)
	if err != nil {
		return AgentQuota{}, err
	}
	var spec agentadapter.Spec
	var model string
	if profile != nil {
		spec.Agent, spec.Harness, model = profile.Agent, profile.Harness, profile.Model
	}
	spec, err = r.resolve(spec)
	if err != nil {
		return AgentQuota{}, err
	}
	if model == "" {
		// Callers may poll rarely, so a stale answer would name a default the
		// user changed long ago.
		freshness := spawnOptionsWaitStale
		if refresh {
			freshness = spawnOptionsRefresh
		}
		options, err := r.cachedSpawnOptions(ctx, spec.Agent, spec.Harness, nil, repo, freshness)
		if err != nil {
			return AgentQuota{}, err
		}
		for _, raw := range options.ConfigOptions {
			var option struct {
				Category string `json:"category"`
				Current  string `json:"currentValue"`
			}
			if json.Unmarshal(raw, &option) == nil && option.Category == "model" {
				model = option.Current
				break
			}
		}
	}
	launch := spec.ResolvedLaunch.ACP
	target := quotaTarget{agent: spec.Agent, harness: spec.Harness, repo: repo}
	if spec.Agent == "omp" {
		if provider, _, ok := strings.Cut(model, "/"); ok {
			target.provider = provider
		}
	}
	quota, err := r.readQuota(ctx, target, acp.Config{
		Command: launch.Cmd, Args: expand(launch.Args, "quota", "quota", repo, ""),
		Dir: repo, Env: envList(launch.Env),
	}, refresh)
	quota.Model = model
	return quota, err
}

// quotaCache holds the last quota answer per launch target.
type quotaCache struct {
	// mu is held while a quota is read, so concurrent callers share the one
	// read that ran.
	mu   sync.Mutex
	last map[quotaTarget]AgentQuota
}

// get returns a recent answer for target, calling read when there is none.
// read must not use the cache.
func (c *quotaCache) get(target quotaTarget, refresh bool, read func() (AgentQuota, error)) (AgentQuota, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.last[target]; !refresh && ok && time.Since(time.UnixMilli(cached.ReadAt)) < quotaTTL {
		return cached, nil
	}
	quota, err := read()
	if err != nil {
		return AgentQuota{}, err
	}
	if c.last == nil {
		c.last = map[quotaTarget]AgentQuota{}
	}
	for key, cached := range c.last {
		if quota.ReadAt-cached.ReadAt >= quotaTTL.Milliseconds() {
			delete(c.last, key)
		}
	}
	c.last[target] = quota
	return quota, nil
}

func (r *Registry) readQuota(ctx context.Context, target quotaTarget, launch acp.Config, refresh bool) (AgentQuota, error) {
	return r.quota.get(target, refresh, func() (AgentQuota, error) { return r.askQuota(ctx, target, launch, refresh) })
}

func (r *Registry) askQuota(ctx context.Context, target quotaTarget, launch acp.Config, refresh bool) (AgentQuota, error) {
	agent := target.agent
	ctx, cancel := context.WithTimeout(ctx, quotaReadTimeout)
	defer cancel()
	started := time.Now()
	var status acpadapter.QuotaStatus
	var source string
	// omp loads provider configuration in the harness process. Its running
	// sessions may predate a provider/account change even with the same model ID.
	if !refresh || agent != "omp" {
		status, source = r.liveQuota(ctx, target)
	}
	if len(status.Pools) == 0 {
		source = "process"
		var err error
		launch.Args = r.managedLaunchArgs(agent, launch.Args)
		status, err = acpadapter.ProbeQuota(ctx, launch)
		if err != nil {
			slog.Warn("agent quota read failed", "agent", agent, "harness", target.harness, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
			return AgentQuota{}, err
		}
	}
	quota := AgentQuota{Agent: agent, Harness: target.harness, ReadAt: time.Now().UnixMilli(), Pools: status.Pools}
	if quota.Pools == nil {
		quota.Pools = []json.RawMessage{}
	}
	slog.Info("agent quota read", "agent", agent, "harness", target.harness, "source", source, "pools", len(quota.Pools), "elapsed_ms", time.Since(started).Milliseconds())
	return quota, nil
}

func (r *Registry) liveQuota(ctx context.Context, target quotaTarget) (acpadapter.QuotaStatus, string) {
	agent := target.agent
	asked := 0
	for _, s := range r.List() {
		sessionAgent := s.Spec.Agent
		if sessionAgent == "" {
			sessionAgent = r.config.ACP.Default
		}
		if sessionAgent != agent || s.Spec.Subagent != nil || asked >= maxLiveQuotaReads {
			continue
		}
		if target.repo != "" && (s.Spec.Harness != target.harness || s.Spec.Workspace.Repo != target.repo ||
			s.Spec.Workspace.Kind == workspace.KindSandbox || len(s.Spec.ACPArgs) != 0) {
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
		if len(status.Pools) > 0 && quotaHasProvider(status.Pools, target.provider) {
			return status, "session"
		}
	}
	return acpadapter.QuotaStatus{}, ""
}

func quotaHasProvider(pools []json.RawMessage, provider string) bool {
	if provider == "" {
		return true
	}
	for _, raw := range pools {
		var pool struct {
			ID string `json:"poolId"`
		}
		if json.Unmarshal(raw, &pool) == nil && (pool.ID == provider || strings.HasPrefix(pool.ID, provider+":")) {
			return true
		}
	}
	return false
}

// QuotaHandler serves Quota to holders of the daemon token.
func (r *Registry) QuotaHandler(token string, paddlerQuota func(context.Context, string, bool) (AgentQuota, error)) http.Handler {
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
		query := req.URL.Query()
		agent, paddler := query.Get("agent"), query.Get("paddler")
		if agent != "" && paddler != "" {
			http.Error(w, "agent and paddler are mutually exclusive", http.StatusBadRequest)
			return
		}
		refresh := query.Get("refresh") == "true"
		if refresh && paddler == "" {
			http.Error(w, "refresh requires a paddler", http.StatusBadRequest)
			return
		}
		var quota AgentQuota
		var err error
		if paddler != "" {
			quota, err = paddlerQuota(req.Context(), paddler, refresh)
		} else {
			quota, err = r.Quota(req.Context(), agent)
		}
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
