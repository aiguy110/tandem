package updater

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/session"
)

const policy = ".tandem/scripts/policy.ts"

func someNotes() []Notes {
	return []Notes{
		{Version: "v1.1.0", Review: ReviewSuggested, Affects: []Area{AreaScripts}},
		{Version: "v1.2.0", Review: ReviewNone},
		{Version: "v1.3.0", Review: ReviewSuggested, Affects: []Area{AreaPaddlers, AreaConfiguration}},
	}
}

func unsettled(t *testing.T, home string, candidate Findings, notes []Notes) Findings {
	t.Helper()
	found, err := Unsettled(home, candidate, notes)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

type recordingSpawner struct{ specs []agentadapter.Spec }

func (r *recordingSpawner) Spawn(_ context.Context, spec agentadapter.Spec) (*session.Session, error) {
	r.specs = append(r.specs, spec)
	return &session.Session{ID: "review"}, nil
}

func act(t *testing.T, s *Service, id, action string) {
	t.Helper()
	if _, err := s.HandleAction(t.Context(), id, action); err != nil {
		t.Fatal(err)
	}
}

func TestReviewListsEveryReasonAndSettlesOnce(t *testing.T) {
	home, homeBase := t.TempDir(), t.TempDir()
	candidate := Findings{Configuration: true, ConfigVersion: 2, Scripts: map[string]string{policy: "a"}}
	center, spawner := notifications.New(), &recordingSpawner{}
	prompts, turn := make(chan string, 1), make(chan error)
	service := NewService(ServiceOptions{Home: home, HomeBase: homeBase, Center: center, Agents: spawner,
		Updater:     Options{CurrentVersion: "v1.3.0", Executable: "/opt/tandem"},
		PromptSetup: func(_ context.Context, _ *session.Session, text string) error { prompts <- text; return <-turn }})

	service.OfferReview(unsettled(t, home, candidate, someNotes()), false)
	card := onlyNotification(t, center)
	if card.ID != reviewID || len(strings.Split(card.Message, "\n")) != 3 || !strings.Contains(card.Message, "v1.1.0 and v1.3.0") || len(spawner.specs) != 0 {
		t.Fatalf("card = %#v, spawned = %d", card, len(spawner.specs))
	}
	act(t, service, reviewID, "review")
	if len(spawner.specs) != 1 || spawner.specs[0].Workspace.CWD != homeBase {
		t.Fatalf("specs = %+v", spawner.specs)
	}
	prompt := <-prompts
	for _, want := range []string{"/opt/tandem setup --complete", "tandem/shipped", "/opt/tandem release-notes v1.1.0", "/opt/tandem release-notes v1.3.0", "/v1.3.0/docs/setup-agent.md"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	// A daemon that restarts before the agent answered offers it again.
	if unsettled(t, home, candidate, someNotes()).empty() {
		t.Fatal("settled before the agent answered")
	}
	turn <- nil
	waitForNoCards(t, center)
	if left := unsettled(t, home, candidate, someNotes()); !left.empty() {
		t.Fatalf("left = %+v", left)
	}
	// Only what is new comes up after that.
	candidate.Scripts = map[string]string{policy: "b"}
	later := append(someNotes(), Notes{Version: "v1.4.0", Review: ReviewSuggested, Affects: []Area{AreaScripts}})
	left := unsettled(t, home, candidate, later)
	if left.Configuration || left.Scripts[policy] != "b" || len(left.Notes) != 1 || left.Notes[0].Version != "v1.4.0" {
		t.Fatalf("left = %+v", left)
	}
}

func TestReviewAsksOnlyAboutWhatTheHostUses(t *testing.T) {
	home := t.TempDir()
	center := notifications.New()
	paddlers := false
	service := NewService(ServiceOptions{Home: home, Center: center, Updater: Options{CurrentVersion: "v1.3.0"},
		AreaInUse:   func(area Area) (bool, error) { return area == AreaPaddlers && paddlers, nil },
		ScriptInUse: func(string) (bool, error) { return false, nil }})
	candidate := Findings{Scripts: map[string]string{policy: "a"}}

	paddlers = true
	found := service.relevant(unsettled(t, home, candidate, someNotes()))
	if len(found.Scripts) != 0 || !reflect.DeepEqual(found.Notes, []NotesFinding{{Version: "v1.3.0", Affects: []Area{AreaPaddlers}}}) {
		t.Fatalf("found = %+v", found)
	}
	paddlers = false
	service.OfferReview(unsettled(t, home, candidate, someNotes()), false)
	if items := center.List(); len(items) != 0 {
		t.Fatalf("cards = %#v", items)
	}
	// Notes nobody needed do not come up once the host starts using the area; a
	// conflict does when the script is turned on.
	if left := unsettled(t, home, candidate, someNotes()); len(left.Notes) != 0 || len(left.Scripts) != 1 {
		t.Fatalf("left = %+v", left)
	}
}

func TestFreshInstallationHasNothingToReview(t *testing.T) {
	home, center := t.TempDir(), notifications.New()
	service := NewService(ServiceOptions{Home: home, Center: center, Updater: Options{CurrentVersion: "v1.3.0"}})
	service.OfferReview(unsettled(t, home, Findings{}, someNotes()), true)
	if left := unsettled(t, home, Findings{}, someNotes()); len(center.List()) != 0 || !left.empty() {
		t.Fatalf("cards = %#v, left = %+v", center.List(), left)
	}
}

func TestDowngradeKeepsNotesSettled(t *testing.T) {
	home := t.TempDir()
	for _, through := range []string{"v1.3.0", "v1.1.0"} {
		if err := settle(home, Findings{Through: through}); err != nil {
			t.Fatal(err)
		}
	}
	if left := unsettled(t, home, Findings{}, someNotes()); !left.empty() {
		t.Fatalf("left = %+v", left)
	}
}

// TestHeldRestartRaisesOneReview follows an update whose configuration holds
// the restart while a review of an earlier upgrade is still open.
func TestHeldRestartRaisesOneReview(t *testing.T) {
	home, center := t.TempDir(), notifications.New()
	needs := true
	candidate := Findings{ConfigVersion: 3, Scripts: map[string]string{policy: "a"}}
	service := NewService(ServiceOptions{Home: home, Center: center, Updater: Options{CurrentVersion: "v1.0.0"},
		Check: func(context.Context, Options) (CheckResult, error) {
			return CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.3.0", Available: true}, nil
		},
		Update:      func(context.Context, Options) (bool, error) { return true, nil },
		NeedsReview: func() (bool, error) { return needs, nil },
		Findings:    func() (Findings, error) { return Unsettled(home, candidate, someNotes()) },
	})
	service.OfferReview(Findings{Scripts: map[string]string{policy: "old"}}, false)
	service.poll(t.Context())
	act(t, service, notificationID, "install")
	card := onlyNotification(t, center)
	if card.Title != "Upgrade review needed" || len(strings.Split(card.Message, "\n")) != 3 {
		t.Fatalf("card = %#v", card)
	}

	// Dismissing leaves the configuration, which cannot be dismissed.
	act(t, service, reviewID, "dismiss")
	card = onlyNotification(t, center)
	if card.ID != reviewID || strings.Contains(card.Message, "\n") || slices.ContainsFunc(card.Actions, func(a notifications.Action) bool { return a.ID == "dismiss" }) {
		t.Fatalf("after dismissing: %#v", card)
	}
	if _, err := service.HandleAction(t.Context(), notificationID, "restart"); err == nil {
		t.Fatal("restart offered before the configuration was reviewed")
	}
	needs = false
	service.poll(t.Context())
	if card := onlyNotification(t, center); card.Actions[0].ID != "restart" {
		t.Fatalf("after the review: %#v", card)
	}
	// The version that then starts has nothing left to ask.
	if left := unsettled(t, home, candidate, someNotes()); !left.empty() {
		t.Fatalf("left = %+v", left)
	}
}
