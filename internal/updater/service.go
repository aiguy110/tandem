package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/workspace"
)

const CheckInterval = 5 * time.Minute

const notificationID = "tandem-update"

type AgentSpawner interface {
	Spawn(context.Context, agentadapter.Spec) (*session.Session, error)
}

type ServiceOptions struct {
	Updater Options
	Home    string
	Center  *notifications.Center
	Agents  AgentSpawner
	// SetupAgent is the agent definition id the configuration-review
	// session runs on; empty uses the catalog's default agent.
	SetupAgent string
	// PromptSetup runs the setup agent's task as its first turn and returns
	// that turn's error; nil uses the session's own Prompt.
	PromptSetup func(context.Context, *session.Session, string) error
	// SessionOpen reports whether a session still exists and is not closed;
	// nil treats the setup agent as open until it records the configuration.
	SessionOpen func(id string) bool
	Restart     func()
	// Diverged is told when an update finds the source checkout has local
	// commits its upstream lacks, so something (e.g. a paddler woken by a
	// trigger) can merge it; nil does nothing beyond the notification.
	Diverged    func(*DivergedError)
	Log         io.Writer
	Interval    time.Duration
	Check       func(context.Context, Options) (CheckResult, error)
	Update      func(context.Context, Options) (bool, error)
	NeedsReview func() (bool, error)
}

// Service runs the daemon's periodic update check and handles actions from the
// notifications panel.
type Service struct {
	opts         ServiceOptions
	mu           sync.Mutex
	installed    bool
	configReview bool
	latest       string
	// dismissedVersion is the release whose failed install the user dismissed;
	// polls do not re-offer it.
	dismissedVersion string
	// setupSession is the setup agent currently doing the configuration review.
	setupSession string
}

func NewService(opts ServiceOptions) *Service {
	if opts.Center == nil {
		opts.Center = notifications.New()
	}
	if opts.Log == nil {
		opts.Log = os.Stderr
	}
	if opts.Interval <= 0 {
		opts.Interval = CheckInterval
	}
	if opts.Updater.Executable == "" {
		if executable, err := os.Executable(); err == nil {
			opts.Updater.Executable = executable
		}
	}
	if opts.Check == nil {
		opts.Check = Check
	}
	if opts.Update == nil {
		opts.Update = UpdateWithResult
	}
	if opts.NeedsReview == nil {
		opts.NeedsReview = func() (bool, error) { return UpdatedBinaryNeedsReview(opts.Updater.Executable) }
	}
	if opts.PromptSetup == nil {
		opts.PromptSetup = func(ctx context.Context, sess *session.Session, text string) error {
			_, err := sess.Prompt(ctx, []agentadapter.PromptBlock{{Type: "text", Text: text}})
			return err
		}
	}
	return &Service{opts: opts}
}

func (s *Service) Start(ctx context.Context) {
	go func() {
		s.poll(ctx)
		ticker := time.NewTicker(s.opts.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.poll(ctx)
			}
		}
	}()
}

func (s *Service) poll(ctx context.Context) {
	s.mu.Lock()
	installed, review, setup := s.installed, s.configReview, s.setupSession
	s.mu.Unlock()
	if installed {
		if review {
			needs, err := s.opts.NeedsReview()
			if err != nil {
				fmt.Fprintf(s.opts.Log, "tandem: check updated configuration: %v\n", err)
				return
			}
			if !needs {
				s.mu.Lock()
				s.configReview, s.setupSession = false, ""
				s.mu.Unlock()
				slog.Info("tandem update configuration review complete", "setup_session", setup)
				s.showRestart()
				return
			}
			if setup != "" && s.opts.SessionOpen != nil && !s.opts.SessionOpen(setup) {
				s.mu.Lock()
				if s.setupSession == setup {
					s.setupSession = ""
				}
				s.mu.Unlock()
				slog.Warn("tandem update setup agent closed before completing the configuration review", "setup_session", setup)
				s.showReviewNeeded("The setup agent closed before recording the new configuration version. Start another to finish the review.")
			}
		}
		return
	}
	result, err := s.opts.Check(ctx, s.opts.Updater)
	if err != nil {
		fmt.Fprintf(s.opts.Log, "tandem: update check failed: %v\n", err)
		return
	}
	if !result.Available {
		return
	}
	s.mu.Lock()
	s.latest = result.LatestVersion
	dismissed := s.dismissedVersion == result.LatestVersion
	s.mu.Unlock()
	if dismissed {
		return
	}
	s.opts.Center.Upsert(notifications.Notification{
		ID: notificationID, Severity: "attention", Title: "Tandem update available",
		Message: fmt.Sprintf("%s is available (running %s).", result.LatestVersion, result.CurrentVersion),
		Actions: []notifications.Action{{ID: "install", Label: "Update", Primary: true}},
	})
}

// HandleAction applies an update notification action. A non-empty returned ID
// is the in-instance setup agent the UI should focus.
func (s *Service) HandleAction(ctx context.Context, id, action string) (string, error) {
	if id != notificationID {
		return "", fmt.Errorf("unknown notification: %s", id)
	}
	allowed := false
	for _, item := range s.opts.Center.List() {
		if item.ID != id {
			continue
		}
		for _, candidate := range item.Actions {
			if candidate.ID == action {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return "", fmt.Errorf("notification action %q is not currently available", action)
	}
	switch action {
	case "install":
		return "", s.install(ctx)
	case "restart":
		if s.opts.Restart == nil {
			return "", fmt.Errorf("restart is unavailable")
		}
		s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "success", Title: "Restart requested", Message: "Tandem will restart after active agent turns finish."})
		s.opts.Restart()
		return "", nil
	case "configure":
		return s.spawnSetupAgent(ctx)
	case "check_config":
		return "", s.finishInstall()
	case "dismiss":
		s.mu.Lock()
		if !s.installed {
			// Only a failed install leaves the service uninstalled with a
			// dismissable entry; do not re-offer that release every poll.
			s.dismissedVersion = s.latest
		}
		s.mu.Unlock()
		s.opts.Center.Remove(notificationID)
		slog.Info("tandem update notification dismissed")
		return "", nil
	default:
		return "", fmt.Errorf("unknown notification action: %s", action)
	}
}

func (s *Service) install(ctx context.Context) error {
	s.mu.Lock()
	if s.installed {
		s.mu.Unlock()
		return nil
	}
	s.installed = true // also serializes concurrent clicks and suppresses old-version polls
	s.mu.Unlock()
	progress := "Downloading and verifying the latest release…"
	if _, ok := SourceCheckout(s.opts.Updater.Executable); ok {
		progress = "Fast-forwarding the source checkout and rebuilding…"
	}
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "attention", Title: "Updating Tandem", Message: progress})
	updated, err := s.opts.Update(ctx, s.opts.Updater)
	if err != nil {
		s.mu.Lock()
		s.installed = false
		s.mu.Unlock()
		retry := []notifications.Action{{ID: "install", Label: "Retry", Primary: true}, {ID: "dismiss", Label: "Dismiss"}}
		var diverged *DivergedError
		if errors.As(err, &diverged) {
			slog.Warn("tandem update needs a merge", "checkout", diverged.Checkout, "release", diverged.Release, "detail", diverged.Detail)
			s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "attention", Title: "Tandem update needs a merge",
				Message: fmt.Sprintf("%s is upstream, but the source checkout cannot fast-forward to it: %s. Merge upstream in %s, then retry.", diverged.Release, diverged.Detail, diverged.Checkout),
				Actions: retry})
			if s.opts.Diverged != nil {
				s.opts.Diverged(diverged)
			}
			return err
		}
		slog.Error("tandem update failed", "error", err)
		s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "failure", Title: "Tandem update failed", Message: err.Error(),
			Actions: retry})
		return err
	}
	if !updated {
		s.mu.Lock()
		s.installed = false
		s.mu.Unlock()
		s.opts.Center.Remove(notificationID)
		return nil
	}
	return s.finishInstall()
}

func (s *Service) finishInstall() error {
	needsReview, err := s.opts.NeedsReview()
	if err != nil {
		slog.Error("tandem update configuration check failed", "error", err)
		s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "failure", Title: "Tandem updated, but configuration could not be checked", Message: err.Error(),
			Actions: []notifications.Action{{ID: "check_config", Label: "Retry check", Primary: true}, {ID: "dismiss", Label: "Dismiss"}}})
		return err
	}
	if needsReview {
		s.mu.Lock()
		s.configReview = true
		s.mu.Unlock()
		s.showReviewNeeded("The new Tandem release has a newer configuration version. Start a setup agent before restarting.")
		return nil
	}
	s.showRestart()
	return nil
}

func (s *Service) showRestart() {
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "success", Title: "Tandem update complete", Message: "The installed configuration is compatible. Restart to run the new version.", Actions: []notifications.Action{{ID: "restart", Label: "Restart when idle", Primary: true}}})
}

func (s *Service) showReviewNeeded(message string) {
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "attention", Title: "Configuration review needed", Message: message,
		Actions: []notifications.Action{{ID: "configure", Label: "Start setup agent", Primary: true}}})
}

func (s *Service) spawnSetupAgent(ctx context.Context) (string, error) {
	if s.opts.Agents == nil {
		return "", fmt.Errorf("agent spawning is unavailable")
	}
	s.mu.Lock()
	latest := s.latest
	s.mu.Unlock()
	guide := "https://github.com/aiguy110/tandem/blob/master/docs/setup-agent.md"
	if latest != "" {
		guide = "https://github.com/aiguy110/tandem/blob/" + latest + "/docs/setup-agent.md"
	}
	prompt := fmt.Sprintf(`Help the user update this Tandem installation's configuration for the newly installed release. Read the release-specific guide at %s and inspect the config.yml in your current directory. Explain changes before making them and preserve unrelated agent and harness settings. When the configuration is complete, run "tandem setup --complete" so Tandem can offer the restart.`, guide)
	// The task is prompted here rather than through Spec.Task so a first turn
	// the harness refuses (an expired sign-in, say) reaches the notification
	// instead of leaving it claiming a review is in progress.
	sess, err := s.opts.Agents.Spawn(ctx, agentadapter.Spec{Adapter: "acp", Agent: s.opts.SetupAgent, Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: s.opts.Home}, Name: "setup-update"})
	if err != nil {
		slog.Error("tandem update setup agent spawn failed", "agent", s.opts.SetupAgent, "error", err)
		s.showSetupFailed(err)
		return "", err
	}
	s.mu.Lock()
	s.setupSession = sess.ID
	s.mu.Unlock()
	slog.Info("tandem update setup agent spawned", "session_id", sess.ID, "agent", sess.Spec.Agent)
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "attention", Title: "Configuration review in progress", Message: "The setup agent is working in this Tandem instance. A restart will be offered after it records the new configuration version.",
		Actions: []notifications.Action{{ID: "configure", Label: "Start new setup agent"}, {ID: "dismiss", Label: "Dismiss"}}})
	go func() {
		if err := s.opts.PromptSetup(context.Background(), sess, prompt); err != nil {
			s.setupTurnFailed(sess.ID, err)
		}
	}()
	return sess.ID, nil
}

// setupTurnFailed reports a setup agent whose first turn failed, unless a
// newer setup agent or a completed review has superseded it.
func (s *Service) setupTurnFailed(sessionID string, err error) {
	s.mu.Lock()
	current := s.configReview && s.setupSession == sessionID
	if current {
		s.setupSession = ""
	}
	s.mu.Unlock()
	slog.Warn("tandem update setup agent turn failed", "session_id", sessionID, "superseded", !current, "error", err)
	if current {
		s.showSetupFailed(err)
	}
}

func (s *Service) showSetupFailed(err error) {
	message := err.Error()
	var auth *agentadapter.AuthRequiredError
	if errors.As(err, &auth) {
		message = "The agent harness needs you to sign in again (" + message + "). Sign in, then retry."
	}
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "failure", Title: "Setup agent could not run the configuration review", Message: message,
		Actions: []notifications.Action{{ID: "configure", Label: "Retry", Primary: true}, {ID: "dismiss", Label: "Dismiss"}}})
}

// UpdatedBinaryNeedsReview asks the replacement executable, rather than the
// still-running old process, about its configuration compatibility version.
func UpdatedBinaryNeedsReview(executable string) (bool, error) {
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return false, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, executable, "setup", "--needs-review").Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(output)) == "true", nil
}
