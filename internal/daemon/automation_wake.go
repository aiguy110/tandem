package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
)

// remoteScriptReportTimeout bounds one federated paddler wake; the run is
// already recorded, so a slow host only delays the wakeup row.
const remoteScriptReportTimeout = 30 * time.Second

// deliverRemoteScriptReport queues a finished script run in paddler slug's
// inbox on the federated host nodeID (wake target paddler:<host>/<slug>).
func deliverRemoteScriptReport(ctx context.Context, msgr *messaging.Service, nodeID, slug string, report orchestration.ScriptReport) error {
	ctx, cancel := context.WithTimeout(ctx, remoteScriptReportTimeout)
	defer cancel()
	log := slog.With("run_id", report.RunID, "script", report.Script, "host", nodeID, "paddler", slug, "thread", report.Thread)
	raw, err := msgr.CallHost(ctx, nodeID, map[string]any{"t": "paddler_script_report", "slug": slug, "scriptReport": report, "corrId": "script-report-" + report.EventID()})
	if err != nil {
		log.Warn("remote paddler wake failed", "error", err)
		return fmt.Errorf("wake paddler %s on host %s: %w", slug, nodeID, err)
	}
	var reply struct {
		T     string `json:"t"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("invalid reply from host %s: %w", nodeID, err)
	}
	if reply.Error != "" {
		log.Warn("remote paddler wake refused", "error", reply.Error)
		return fmt.Errorf("host %s: %s", nodeID, reply.Error)
	}
	if reply.T != "ack" {
		return fmt.Errorf("host %s does not accept remote paddler wakes (reply %q); upgrade it", nodeID, reply.T)
	}
	log.Info("remote paddler wake queued")
	return nil
}
