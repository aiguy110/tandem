// Package daemon owns the native Tandem server lifecycle.
package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/aiguy110/tandem/internal/config"
)

// RunOptions selects daemon runtime behavior without rewriting the user's
// configuration file. ParentURL makes this daemon a child of that parent,
// overriding settings.federation.parent.url.
type RunOptions struct {
	ParentURL string
	minion    bool
}

// Run loads runtime configuration and serves until SIGINT or SIGTERM.
func Run(stdout io.Writer) error { return RunWithOptions(stdout, RunOptions{}) }

// RunWithOptions is Run with ephemeral command-line options.
func RunWithOptions(stdout io.Writer, opts RunOptions) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dumpGoroutinesOnSignal(ctx, cfg.Home)
	if _, statErr := os.Stat(config.ConfigFilePath(cfg.Home)); os.IsNotExist(statErr) {
		fmt.Fprintf(stdout, "tandem: no configuration found at %s; using defaults. Run 'tandem setup' in a terminal to configure Tandem.\n", config.ConfigFilePath(cfg.Home))
	}
	return ServeWithOptions(ctx, cfg, stdout, opts)
}

// Serve runs the authenticated HTTP and UI surface until ctx is canceled. The
// WebSocket protocol is intentionally not installed until the network phases.
func Serve(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	return ServeWithOptions(ctx, cfg, stdout, RunOptions{})
}

// ServeWithOptions is Serve with ephemeral command-line options.
func ServeWithOptions(ctx context.Context, cfg config.Config, stdout io.Writer, runOpts RunOptions) error {
	d := &server{cfg: cfg, runOpts: runOpts, stdout: stdout, boot: newBootTimer(),
		paddlersChanged: newChange(), orchestrationChanged: newChange(), dashboardChanged: newChange()}
	defer d.stop()
	for _, phase := range startup {
		for _, step := range phase.steps {
			if err := step(d, ctx); err != nil {
				return err
			}
		}
		d.boot.phase(phase.phase)
	}
	d.boot.done()
	d.announce()
	return d.wait(ctx)
}

// onStop registers what ends a service. It also runs when a later startup step
// fails.
func (d *server) onStop(stop func()) { d.stops = append(d.stops, stop) }

func (d *server) stop() {
	for i := len(d.stops) - 1; i >= 0; i-- {
		d.stops[i]()
	}
}

// startup lists the steps that start the daemon, in order. A feature registers
// its steps here; each step opens services, stores what other features need in
// server and registers what it answers (routes, clientOptions, httpOptions,
// onNotificationAction). What a step starts, it ends with onStop: services stop
// in the reverse of this order. The log reports the time each phase took.
var startup = []struct {
	phase string
	steps []func(*server, context.Context) error
}{
	{"home_base", []func(*server, context.Context) error{
		(*server).prepareHome,
	}},
	{"store_open", []func(*server, context.Context) error{
		(*server).openStore,
		(*server).openAttentionFeed,
		(*server).openAssets,
	}},
	{"browser_broker_start", []func(*server, context.Context) error{
		(*server).startHostMetrics,
		(*server).recordModelCalls,
		(*server).openVoice,
		(*server).listen,
		(*server).startBrowserBroker,
	}},
	{"registry_init", []func(*server, context.Context) error{
		(*server).openTakeovers,
		(*server).openVault,
		(*server).openSecrets,
		(*server).wireMCPServers,
		(*server).openNotifications,
		(*server).openMCPAuth,
		(*server).openInferenceKeys,
		(*server).openSandboxes,
		(*server).openSessions,
		(*server).startTitles,
	}},
	{"automation_and_history_start", []func(*server, context.Context) error{
		(*server).openBrowserRequests,
		(*server).warmBun,
		(*server).openAutomation,
		(*server).startHistory,
	}},
	{"http_and_services_start", []func(*server, context.Context) error{
		(*server).disposeSessionsOnStop,
		(*server).openDeferredShutdown,
		(*server).openFederation,
		(*server).openInference,
		(*server).startSemanticSearch,
		(*server).openMessaging,
		(*server).openInvites,
		(*server).connectMessaging,
		(*server).openInbox,
		(*server).openPaddlers,
		(*server).openArtifacts,
		(*server).openOrchestration,
		(*server).openHeldMessages,
		(*server).restoreAttention,
		(*server).watchSessions,
		(*server).openAttention,
		(*server).startTelegram,
		(*server).openUpdater,
		(*server).openAgentUpdates,
		(*server).openTurns,
		(*server).openClients,
		(*server).adoptBrowserSessions,
		(*server).restoreSessions,
		(*server).openDashboards,
		(*server).broadcastChanges,
		(*server).startIdleReaper,
		(*server).startMessaging,
		(*server).startInvites,
		(*server).startPreapprovals,
		(*server).startInbox,
		(*server).startOrchestration,
		(*server).reconcileTakeovers,
		(*server).resumeRestored,
		(*server).reattachBrowserSessions,
		(*server).startUpdates,
		(*server).startMCPAuth,
		(*server).serve,
		(*server).offerUpgradeReview,
		(*server).startScriptEvents,
		(*server).warmDirs,
		(*server).linkFederation,
	}},
}
