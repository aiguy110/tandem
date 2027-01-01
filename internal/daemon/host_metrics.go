package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/aiguy110/tandem/internal/hostmetrics"
)

// startHostMetrics starts sampling the host's load and warns about a low inotify limit.
func (d *server) startHostMetrics(ctx context.Context) error {
	metricsMaxBytes := hostmetrics.DefaultMaxBytes
	if raw := strings.TrimSpace(os.Getenv("TANDEM_HOST_METRICS_MAX_BYTES")); raw != "" {
		parsed, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("TANDEM_HOST_METRICS_MAX_BYTES must be a positive integer")
		}
		metricsMaxBytes = parsed
	}
	metricsService := hostmetrics.New(d.db, d.cfg.Home, metricsMaxBytes)
	metricsService.Start(ctx)
	warnLowInotifyLimit("/proc/sys/fs/inotify/max_user_instances")
	d.clientOptions.HostMetrics = metricsService
	return nil
}

// minInotifyInstances is the per-user inotify instance count below which a
// handful of agents (each ACP bridge opens several watchers) exhausts the
// limit and their settings watchers fail with EMFILE.
const minInotifyInstances = 512

func warnLowInotifyLimit(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return // Not Linux, or /proc unavailable.
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || limit >= minInotifyInstances {
		return
	}
	slog.Warn("inotify instance limit is low; agents may fail to watch files with EMFILE",
		"max_user_instances", limit, "recommended", minInotifyInstances,
		"fix", "echo 'fs.inotify.max_user_instances = 1024' | sudo tee /etc/sysctl.d/60-tandem-inotify.conf && sudo sysctl --system")
}
