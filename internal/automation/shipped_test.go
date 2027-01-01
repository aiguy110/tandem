package automation

import (
	"strings"
	"testing"
)

const shippedSource = `/**
 * @tandem
 * name: policy
 * tools:
 *   - name: tandem-control.turn_read
 *     reason: read turns
 * events:
 *   - kind: turn_ended
 *     scope: any
 */
console.log("one", process.env.TANDEM_STATE_DIR);
`

type shippedFixture struct {
	*approvalFixture
	alerts []JobAlert
}

func newShippedFixture(t *testing.T) *shippedFixture {
	f := &shippedFixture{approvalFixture: newApprovalFixture(t)}
	f.base.Alerted = func(a JobAlert) { f.alerts = append(f.alerts, a) }
	f.base.StateRoot = t.TempDir()
	return f
}

// install writes source as an update left it and returns the script's job.
func (f *shippedFixture) install(source string, shipped ...string) string {
	f.t.Helper()
	f.write(source)
	if err := f.base.InstallShipped(f.t.Context(), ShippedScript{Root: f.repo.Root, Path: ".tandem/scripts/watcher.ts", Version: "v2",
		Updated: true, IsShipped: func(source []byte) bool {
			for _, one := range shipped {
				if one == string(source) {
					return true
				}
			}
			return false
		}}); err != nil {
		f.t.Fatal(err)
	}
	job, err := f.base.jobForScript(f.repo.ID, ".tandem/scripts/watcher.ts")
	if err != nil || job == nil {
		f.t.Fatalf("job=%+v err=%v", job, err)
	}
	return job.ID
}

func (f *shippedFixture) turnOn(id string) {
	f.t.Helper()
	job, err := f.base.SyncJob(id, f.health(id).Review.Token)
	if err != nil || !job.Enabled {
		f.t.Fatalf("job=%+v err=%v", job, err)
	}
}

func TestShippedScriptRunsFromTheStart(t *testing.T) {
	f := newShippedFixture(t)
	id := f.install(shippedSource, shippedSource)
	if health := f.health(id); health.State != JobStateOK || health.Review != nil {
		t.Fatalf("health = %+v", health)
	}
	// Other scripts of the repository do not get its tools.
	if has, err := f.base.Store.RepositoryHasToolGrant(f.repo.ID, "tandem-control.turn_read"); err != nil || has {
		t.Fatalf("repository grant = %v, %v", has, err)
	}

	if err := f.base.SetAutomationJobEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	f.install(shippedSource, shippedSource)
	if health := f.health(id); health.State != JobStatePaused {
		t.Fatalf("after a pause: %+v", health)
	}

	if err := f.base.UnregisterJob(id); err != nil {
		t.Fatal(err)
	}
	id = f.install(shippedSource, shippedSource)
	if health := f.health(id); health.State != JobStateOff {
		t.Fatalf("after unregistering: %+v", health)
	}
	two := strings.Replace(shippedSource, `"one"`, `"two"`, 1)
	f.install(two, shippedSource, two)
	if health := f.health(id); health.State != JobStateOff {
		t.Fatalf("after an update: %+v", health)
	}
	if err := f.base.SetAutomationJobEnabled(id, true); err != nil {
		t.Fatal(err)
	}
	if health := f.health(id); health.State != JobStateOK {
		t.Fatalf("turned on again: %+v", health)
	}
}

func TestShippedScriptChangedBeforeItEverRanWaitsForReview(t *testing.T) {
	f := newShippedFixture(t)
	id := f.install(shippedSource)
	health := f.health(id)
	if health.State != JobStateOff || health.Review == nil || len(health.Review.Tools) != 1 || len(health.Review.Events) != 1 {
		t.Fatalf("health = %+v", health)
	}
	if err := f.base.SetAutomationJobEnabled(id, true); err == nil {
		t.Fatal("turned on without a review")
	}
	if again := f.install(shippedSource); again != id || len(f.alerts) != 0 {
		t.Fatalf("job %s, was %s; alerts=%+v", again, id, f.alerts)
	}
	f.turnOn(id)
	if health := f.health(id); health.State != JobStateOK {
		t.Fatalf("health = %+v", health)
	}
}

func TestShippedUpdateAppliesOnlyWithinWhatWasApproved(t *testing.T) {
	f := newShippedFixture(t)
	id := f.install(shippedSource, shippedSource)
	two := strings.Replace(shippedSource, `"one"`, `"two"`, 1)
	f.install(two, shippedSource, two)
	if health := f.health(id); health.State != JobStateOK || len(f.alerts) != 0 {
		t.Fatalf("health=%+v alerts=%+v", health, f.alerts)
	}
	more := strings.Replace(two, " * events:\n", " *   - name: tandem-control.turn_card_set\n *     reason: set cards\n * events:\n", 1)
	f.install(more, shippedSource, two, more)
	health := f.health(id)
	if health.State != JobStateSourceChanged || health.Review == nil || health.Review.Old != two || len(health.Review.Tools) != 1 || health.Review.Events != nil ||
		len(f.alerts) != 1 || f.alerts[0].Kind != JobAlertUpdate {
		t.Fatalf("health=%+v alerts=%+v", health, f.alerts)
	}
	f.turnOn(id)
	if health := f.health(id); health.State != JobStateOK {
		t.Fatalf("health = %+v", health)
	}
}

func TestShippedUpdateOfACustomizedScriptWaits(t *testing.T) {
	f := newShippedFixture(t)
	id := f.install(shippedSource, shippedSource)
	mine := strings.Replace(shippedSource, `"one"`, `"mine"`, 1)
	mine = strings.Replace(mine, " * tools:\n *   - name: tandem-control.turn_read\n *     reason: read turns\n", "", 1)
	f.write(mine)
	f.turnOn(id)
	merged := mine + "// new\n"
	f.install(merged, shippedSource)
	if health := f.health(id); health.State != JobStateSourceChanged || health.Review.Old != mine || len(f.alerts) != 1 {
		t.Fatalf("health=%+v alerts=%+v", health, f.alerts)
	}
	f.write(mine)

	// Its runs share a directory of their own.
	var dirs []string
	for range 2 {
		result, err := f.base.RunTriggered(t.Context(), f.repo.Root, ".tandem/scripts/watcher.ts", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, result.Stdout)
	}
	if !strings.HasPrefix(dirs[0], "mine "+f.base.StateRoot) || dirs[0] != dirs[1] {
		t.Fatalf("output = %q", dirs)
	}
}

func TestOnlyScriptsOfTheUserCountAsUsed(t *testing.T) {
	f := newShippedFixture(t)
	used := func(want bool) {
		t.Helper()
		if got, err := f.base.UserScriptsInUse(); err != nil || got != want {
			t.Fatalf("UserScriptsInUse = %v, %v; want %v", got, err, want)
		}
	}
	id := f.install(shippedSource, shippedSource)
	used(false)
	if on, err := f.base.ShippedInUse(t.Context(), f.repo.Root, ".tandem/scripts/watcher.ts"); err != nil || !on {
		t.Fatalf("ShippedInUse = %v, %v", on, err)
	}
	f.write(strings.Replace(shippedSource, `"one"`, `"mine"`, 1))
	f.turnOn(id)
	used(true)
	if err := f.base.SetAutomationJobEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	used(false)
	if on, err := f.base.ShippedInUse(t.Context(), f.repo.Root, ".tandem/scripts/watcher.ts"); err != nil || on {
		t.Fatalf("ShippedInUse while paused = %v, %v", on, err)
	}
}
