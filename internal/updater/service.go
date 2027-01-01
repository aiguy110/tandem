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
	"github.com/aiguy110/tandem/internal/lineage"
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
	// HomeBase is the repository the shipped scripts are installed in.
	HomeBase string
	// SetupAgent is the agent definition id the upgrade review session runs on;
	// empty uses the catalog's default agent.
	SetupAgent string
	// PromptSetup runs the review agent's task as its first turn and returns
	// that turn's error; nil uses the session's own Prompt.
	PromptSetup func(context.Context, *session.Session, string) error
	// SessionOpen reports whether a session still exists and is not closed;
	// nil treats the review agent as open until it records the configuration.
	SessionOpen func(id string) bool
	Restart     func()
	// Diverged is told when an update finds the source checkout has local
	// commits its upstream lacks, so something (e.g. a paddler woken by a
	// trigger) can merge it; nil does nothing beyond the notification.
	Diverged func(*DivergedError)
	Log      io.Writer
	Interval time.Duration
	Check    func(context.Context, Options) (CheckResult, error)
	Update   func(context.Context, Options) (bool, error)
	// NeedsReview reports whether the installed executable needs config.yml
	// reviewed before it runs, and Findings all it would have reviewed.
	NeedsReview func() (bool, error)
	Findings    func() (Findings, error)
	// AreaInUse and ScriptInUse report whether this host uses a part of Tandem
	// or a shipped script (by path in the home base); nil means it does.
	AreaInUse   func(Area) (bool, error)
	ScriptInUse func(path string) (bool, error)
}

// Service runs the daemon's periodic update check and handles actions from the
// notifications panel.
type Service struct {
	opts      ServiceOptions
	mu        sync.Mutex
	installed bool
	// review is what the review card asks for, empty without one.
	review Findings
	// holdsRestart means the restart waits for the review's configuration.
	holdsRestart bool
	latest       string
	// dismissedVersion is the release whose failed install the user dismissed;
	// polls do not re-offer it.
	dismissedVersion string
	// setupSession is the agent currently doing the review.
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
	if opts.Findings == nil {
		opts.Findings = func() (Findings, error) { return UpdatedBinaryFindings(opts.Updater.Executable) }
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
	installed, holds, setup := s.installed, s.holdsRestart, s.setupSession
	s.mu.Unlock()
	if installed {
		if holds {
			needs, err := s.opts.NeedsReview()
			if err != nil {
				fmt.Fprintf(s.opts.Log, "tandem: check updated configuration: %v\n", err)
				return
			}
			if !needs {
				s.mu.Lock()
				s.holdsRestart = false
				s.settleReviewLocked()
				s.mu.Unlock()
				slog.Info("tandem update configuration review complete", "setup_session", setup)
				s.opts.Center.Resolve(reviewID, "resolved")
				s.showRestart()
				return
			}
			if setup != "" && s.opts.SessionOpen != nil && !s.opts.SessionOpen(setup) {
				s.mu.Lock()
				if s.setupSession == setup {
					s.setupSession = ""
				}
				s.mu.Unlock()
				slog.Warn("upgrade review agent closed before recording the configuration version", "setup_session", setup)
				s.showReview("The last agent closed before recording the new configuration version.")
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
// is the in-instance review agent the UI should focus.
func (s *Service) HandleAction(ctx context.Context, id, action string) (string, error) {
	if id != notificationID && id != reviewID {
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
	if id == reviewID {
		switch action {
		case "review":
			return s.spawnReviewAgent(ctx)
		case "dismiss":
			s.dismissReview()
			return "", nil
		}
		return "", fmt.Errorf("unknown notification action: %s", action)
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
	if !needsReview {
		s.showRestart()
		return nil
	}
	found, err := s.opts.Findings()
	if err != nil {
		// What is missing here gets its review after the restart.
		slog.Warn("upgrade review covers only the configuration", "error", err)
		found = Findings{}
	}
	found.Configuration = true
	found = s.relevant(found)
	s.mu.Lock()
	// This takes the place of a review still open from an earlier upgrade: the
	// findings cover everything since the last one settled.
	s.holdsRestart, s.review, s.setupSession = true, found, ""
	s.mu.Unlock()
	s.opts.Center.Resolve(notificationID, "resolved")
	s.showReview("")
	return nil
}

// OfferReview raises the review for what the version now running found. On a
// fresh installation there is no upgrade to review.
func (s *Service) OfferReview(found Findings, fresh bool) {
	found = s.relevant(found)
	s.mu.Lock()
	s.review = found
	if fresh || found.empty() {
		s.settleReviewLocked()
		s.mu.Unlock()
		slog.Info("upgrade needs no review", "fresh", fresh, "notes_through", found.Through)
		return
	}
	s.mu.Unlock()
	s.showReview("")
}

func (s *Service) showRestart() {
	s.opts.Center.Upsert(notifications.Notification{ID: notificationID, Severity: "success", Title: "Tandem update complete", Message: "The installed configuration is compatible. Restart to run the new version.", Actions: []notifications.Action{{ID: "restart", Label: "Restart when idle", Primary: true}}})
}

// showReview raises the review card with its reasons, after note if that is
// not empty.
func (s *Service) showReview(note string) {
	s.mu.Lock()
	found, holds := s.review, s.holdsRestart
	s.mu.Unlock()
	title := "Upgrade review suggested"
	actions := []notifications.Action{{ID: "review", Label: "Start review agent", Primary: true}}
	if holds {
		title = "Upgrade review needed"
	}
	if !holds || len(found.Scripts)+len(found.Notes) > 0 {
		actions = append(actions, notifications.Action{ID: "dismiss", Label: "Dismiss"})
	}
	lines := found.reasons(holds)
	if note != "" {
		lines = append([]string{note}, lines...)
	}
	slog.Info("upgrade review offered", "holds_restart", holds, "configuration", found.Configuration, "scripts", len(found.Scripts), "notes", len(found.Notes))
	s.opts.Center.Upsert(notifications.Notification{ID: reviewID, Severity: "attention", Title: title, Message: strings.Join(lines, "\n"), Actions: actions})
}

// settleReviewLocked ends the review: what it covered is not raised again.
// s.mu must be held.
func (s *Service) settleReviewLocked() {
	if s.opts.Home != "" {
		if err := settle(s.opts.Home, s.review); err != nil {
			slog.Error("upgrade review not recorded; it will be offered again", "error", err)
		}
	}
	s.review, s.setupSession = Findings{}, ""
}

// dismissReview settles the review, except that a restart it holds keeps
// waiting for the configuration.
func (s *Service) dismissReview() {
	s.mu.Lock()
	holds, setup := s.holdsRestart, s.setupSession
	s.review.Configuration = s.review.Configuration && !holds
	s.settleReviewLocked()
	if holds {
		s.review, s.setupSession = Findings{Configuration: true}, setup
	}
	s.mu.Unlock()
	slog.Info("upgrade review dismissed", "holds_restart", holds, "setup_session", setup)
	if holds && setup == "" {
		s.showReview("")
		return
	}
	// With an agent at work, poll offers the restart when it is done and the
	// review again if it closes first.
	s.opts.Center.Remove(reviewID)
}

func (s *Service) spawnReviewAgent(ctx context.Context) (string, error) {
	if s.opts.Agents == nil {
		return "", fmt.Errorf("agent spawning is unavailable")
	}
	s.mu.Lock()
	found, holds, version := s.review, s.holdsRestart, s.opts.Updater.CurrentVersion
	if holds && s.latest != "" {
		version = s.latest
	}
	s.mu.Unlock()
	prompt := found.prompt(s.opts.Home, s.opts.HomeBase, s.opts.Updater.Executable, version, holds)
	// The task is prompted here rather than through Spec.Task so a first turn
	// the harness refuses (an expired sign-in, say) reaches the notification
	// instead of leaving it claiming a review is in progress.
	sess, err := s.opts.Agents.Spawn(lineage.With(ctx, lineage.Source{Kind: lineage.User}), agentadapter.Spec{Adapter: "acp", Agent: s.opts.SetupAgent,
		Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: found.cwd(s.opts.Home, s.opts.HomeBase)}, Name: "upgrade-review"})
	if err != nil {
		slog.Error("upgrade review agent spawn failed", "agent", s.opts.SetupAgent, "error", err)
		s.showReviewFailed(err)
		return "", err
	}
	s.mu.Lock()
	s.setupSession = sess.ID
	s.mu.Unlock()
	slog.Info("upgrade review agent spawned", "session_id", sess.ID, "agent", sess.Spec.Agent, "holds_restart", holds)
	message := "An agent is working on it in this Tandem instance."
	if holds {
		message += " A restart will be offered after it records the new configuration version."
	}
	s.opts.Center.Upsert(notifications.Notification{ID: reviewID, Severity: "attention", Title: "Upgrade review in progress", Message: message,
		Actions: []notifications.Action{{ID: "review", Label: "Start new review agent"}, {ID: "dismiss", Label: "Dismiss"}}})
	go func() {
		s.reviewTurnEnded(sess.ID, s.opts.PromptSetup(context.Background(), sess, prompt))
	}()
	return sess.ID, nil
}

// reviewTurnEnded takes the result of a review agent's first turn, unless a
// newer agent or a finished review has superseded it. From then on the user has
// the agent's answer in its session, so only a held restart still needs a card.
func (s *Service) reviewTurnEnded(sessionID string, err error) {
	s.mu.Lock()
	current, holds := s.setupSession == sessionID, s.holdsRestart
	switch {
	case current && err != nil:
		s.setupSession = ""
	case current && !holds:
		s.settleReviewLocked()
	}
	s.mu.Unlock()
	slog.Info("upgrade review agent's first turn ended", "session_id", sessionID, "superseded", !current, "holds_restart", holds, "error", err)
	switch {
	case current && err != nil:
		s.showReviewFailed(err)
	case current && !holds:
		s.opts.Center.Resolve(reviewID, "resolved")
	}
}

func (s *Service) showReviewFailed(err error) {
	message := err.Error()
	var auth *agentadapter.AuthRequiredError
	if errors.As(err, &auth) {
		message = "The agent harness needs you to sign in again (" + message + "). Sign in, then retry."
	}
	s.opts.Center.Upsert(notifications.Notification{ID: reviewID, Severity: "failure", Title: "The agent could not run the upgrade review", Message: message,
		Actions: []notifications.Action{{ID: "review", Label: "Retry", Primary: true}, {ID: "dismiss", Label: "Dismiss"}}})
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
