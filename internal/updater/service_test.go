package updater

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/session"
)

type fakeSpawner struct{ spawned int }

func (f *fakeSpawner) Spawn(context.Context, agentadapter.Spec) (*session.Session, error) {
	f.spawned++
	return &session.Session{ID: "setup-" + string(rune('0'+f.spawned))}, nil
}

// TestSetupAgentAuthFailureOffersRetryAndDismiss covers a setup agent whose
// harness refuses its first turn: the notification must stop claiming a review
// is in progress and offer both a retry and a way to dismiss it.
func TestSetupAgentAuthFailureOffersRetryAndDismiss(t *testing.T) {
	center := notifications.New()
	spawner := &fakeSpawner{}
	turns := make(chan error, 2)
	service := NewService(ServiceOptions{
		Center:  center,
		Agents:  spawner,
		Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update:      func(context.Context, Options) (bool, error) { return true, nil },
		NeedsReview: func() (bool, error) { return true, nil },
		Findings:    func() (Findings, error) { return Findings{}, nil },
		PromptSetup: func(context.Context, *session.Session, string) error { return <-turns },
	})
	service.poll(context.Background())
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); err != nil {
		t.Fatal(err)
	}
	if id, err := service.HandleAction(context.Background(), reviewID, "review"); err != nil || id != "setup-1" {
		t.Fatalf("configure = %q, %v", id, err)
	}
	turns <- &agentadapter.AuthRequiredError{Err: errors.New("Authentication required")}
	item := waitForTitle(t, center, "The agent could not run the upgrade review")
	if len(item.Actions) != 2 || item.Actions[0].ID != "review" || item.Actions[1].ID != "dismiss" {
		t.Fatalf("failure notification = %#v", item)
	}
	if id, err := service.HandleAction(context.Background(), reviewID, "review"); err != nil || id != "setup-2" {
		t.Fatalf("retry = %q, %v", id, err)
	}
	if item := onlyNotification(t, center); item.Title != "Upgrade review in progress" || len(item.Actions) == 0 {
		t.Fatalf("in-progress notification = %#v", item)
	}
	if _, err := service.HandleAction(context.Background(), reviewID, "dismiss"); err != nil {
		t.Fatal(err)
	}
	if items := center.List(); len(items) != 0 {
		t.Fatalf("notifications after dismiss = %#v", items)
	}
	turns <- nil
}

// TestClosedSetupAgentReoffersReview covers a setup agent closed before it
// recorded the configuration: the review must be offered again.
func TestClosedSetupAgentReoffersReview(t *testing.T) {
	center := notifications.New()
	open := true
	service := NewService(ServiceOptions{
		Center:  center,
		Agents:  &fakeSpawner{},
		Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update:      func(context.Context, Options) (bool, error) { return true, nil },
		NeedsReview: func() (bool, error) { return true, nil },
		Findings:    func() (Findings, error) { return Findings{}, nil },
		PromptSetup: func(context.Context, *session.Session, string) error { return nil },
		SessionOpen: func(string) bool { return open },
	})
	service.poll(context.Background())
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.HandleAction(context.Background(), reviewID, "review"); err != nil {
		t.Fatal(err)
	}
	service.poll(context.Background())
	if got := onlyNotification(t, center).Title; got != "Upgrade review in progress" {
		t.Fatalf("title with open setup agent = %q", got)
	}
	open = false
	service.poll(context.Background())
	if item := onlyNotification(t, center); item.Title != "Upgrade review needed" || item.Actions[0].ID != "review" {
		t.Fatalf("notification after setup agent closed = %#v", item)
	}
}

// TestDismissedFailedUpdateIsNotReoffered covers dismissing a failed install.
func TestDismissedFailedUpdateIsNotReoffered(t *testing.T) {
	center := notifications.New()
	service := NewService(ServiceOptions{
		Center:  center,
		Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update: func(context.Context, Options) (bool, error) { return false, errors.New("download failed") },
	})
	service.poll(context.Background())
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); err == nil {
		t.Fatal("expected install failure")
	}
	if _, err := service.HandleAction(context.Background(), notificationID, "dismiss"); err != nil {
		t.Fatal(err)
	}
	service.poll(context.Background())
	if items := center.List(); len(items) != 0 {
		t.Fatalf("notifications after dismissed failure = %#v", items)
	}
}

// TestDivergedCheckoutAsksForMergeAndReportsIt covers an update of a source
// checkout that cannot fast-forward: the user is asked for a merge with a
// retry, and the hook that publishes source_update_diverged is told.
func TestDivergedCheckoutAsksForMergeAndReportsIt(t *testing.T) {
	center := notifications.New()
	var reported []*DivergedError
	diverged := &DivergedError{Checkout: "/src/tandem", Release: "v1.1.0", Detail: "master has diverged from origin/master"}
	service := NewService(ServiceOptions{
		Center:  center,
		Updater: Options{CurrentVersion: "v1.0.0.0123abcd"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0.0123abcd", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update:   func(context.Context, Options) (bool, error) { return false, diverged },
		Diverged: func(d *DivergedError) { reported = append(reported, d) },
	})
	service.poll(context.Background())
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); !errors.Is(err, diverged) {
		t.Fatalf("install err = %v", err)
	}
	item := onlyNotification(t, center)
	if item.Title != "Tandem update needs a merge" || item.Actions[0].ID != "install" || !strings.Contains(item.Message, "/src/tandem") {
		t.Fatalf("merge notification = %#v", item)
	}
	if len(reported) != 1 || reported[0] != diverged {
		t.Fatalf("diverged hook calls = %#v", reported)
	}
}

func waitForTitle(t *testing.T, center *notifications.Center, title string) notifications.Notification {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if items := center.List(); len(items) == 1 && items[0].Title == title {
			return items[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("notification %q never appeared; have %#v", title, center.List())
	return notifications.Notification{}
}

func TestServiceOffersUpdateThenRestart(t *testing.T) {
	center := notifications.New()
	restarted := false
	service := NewService(ServiceOptions{
		Center:  center,
		Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update:      func(context.Context, Options) (bool, error) { return true, nil },
		NeedsReview: func() (bool, error) { return false, nil },
		Findings:    func() (Findings, error) { return Findings{}, nil },
		Restart:     func() { restarted = true },
	})
	service.poll(context.Background())
	item := onlyNotification(t, center)
	if item.Title != "Tandem update available" || len(item.Actions) != 1 || item.Actions[0].ID != "install" {
		t.Fatalf("available notification = %#v", item)
	}
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); err != nil {
		t.Fatal(err)
	}
	item = onlyNotification(t, center)
	if item.Title != "Tandem update complete" || item.Actions[0].ID != "restart" {
		t.Fatalf("complete notification = %#v", item)
	}
	if _, err := service.HandleAction(context.Background(), notificationID, "restart"); err != nil {
		t.Fatal(err)
	}
	if !restarted {
		t.Fatal("restart callback was not invoked")
	}
}

func TestServiceWaitsForConfigReview(t *testing.T) {
	center := notifications.New()
	needsReview := true
	service := NewService(ServiceOptions{
		Center:  center,
		Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", Available: true}, nil
		},
		Update:      func(context.Context, Options) (bool, error) { return true, nil },
		NeedsReview: func() (bool, error) { return needsReview, nil },
		Findings:    func() (Findings, error) { return Findings{}, nil },
	})
	service.poll(context.Background())
	if _, err := service.HandleAction(context.Background(), notificationID, "install"); err != nil {
		t.Fatal(err)
	}
	item := onlyNotification(t, center)
	if item.Title != "Upgrade review needed" || item.Actions[0].ID != "review" {
		t.Fatalf("review notification = %#v", item)
	}
	needsReview = false
	service.poll(context.Background())
	if got := onlyNotification(t, center).Title; got != "Tandem update complete" {
		t.Fatalf("title after completed review = %q", got)
	}
}

func onlyNotification(t *testing.T, center *notifications.Center) notifications.Notification {
	t.Helper()
	items := center.List()
	if len(items) != 1 {
		t.Fatalf("notifications = %#v", items)
	}
	return items[0]
}

func waitForNoCards(t *testing.T, center *notifications.Center) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); len(center.List()) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("cards = %#v", center.List())
		}
	}
}
