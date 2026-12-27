package telegram

import (
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

// buttons returns the Dashboard button changes since the last call, by chat;
// "" is a removal.
func (f telegramFixture) buttons() map[int64]string {
	f.manager.syncMenus(f.ctx)
	out := map[int64]string{}
	for _, call := range f.api.calls {
		if call.method == "setChatMenuButton" {
			out[call.ChatID] = call.Menu.WebApp.URL
		}
	}
	f.api.calls = nil
	return out
}

func (f telegramFixture) wantButtons(t *testing.T, when string, want map[int64]string) {
	t.Helper()
	got := f.buttons()
	if len(got) != len(want) {
		t.Fatalf("%s: button changes = %v, want %v", when, got, want)
	}
	for chat, url := range want {
		if have, ok := got[chat]; !ok || have != url {
			t.Fatalf("%s: button changes = %v, want %v", when, got, want)
		}
	}
}

func dashboardFixture(t *testing.T) telegramFixture {
	t.Helper()
	f := newTelegramFixture(t, true, Options{DashboardURL: "https://host.example:8455"})
	if err := f.store.UpsertPerson("alex", "Alex", []string{testPaddler}); err != nil {
		t.Fatal(err)
	}
	f.message(1, "private", 0, f.invite(t, "owner"))
	f.message(2, "private", 0, f.invite(t, "alex"))
	f.api.calls = nil
	return f
}

func (f telegramFixture) pin(t *testing.T, artifactID string) {
	t.Helper()
	p, err := f.store.Paddler(testPaddler)
	if err != nil || p == nil {
		t.Fatalf("paddler = %+v, %v", p, err)
	}
	if err := f.store.SetPaddlerDashboard(testPaddler, p.CreatedAt, artifactID); err != nil {
		t.Fatal(err)
	}
}

func TestDashboardButtonFollowsPinAccessAndLink(t *testing.T) {
	const url = "https://host.example:8455/d/research"
	f := dashboardFixture(t)
	f.wantButtons(t, "nothing pinned", nil)

	f.pin(t, "art-1")
	f.wantButtons(t, "pinned", map[int64]string{1: url})
	f.wantButtons(t, "no change", nil)

	if err := f.store.SetDashboardLevel(testPaddler, "alex", store.DashboardView); err != nil {
		t.Fatal(err)
	}
	f.wantButtons(t, "access given", map[int64]string{2: url})
	if err := f.store.SetDashboardLevel(testPaddler, "alex", ""); err != nil {
		t.Fatal(err)
	}
	f.wantButtons(t, "access removed", map[int64]string{2: ""})

	if _, err := f.store.DeleteTelegramLink(testPaddler, "owner"); err != nil {
		t.Fatal(err)
	}
	f.wantButtons(t, "unlinked", map[int64]string{1: ""})
}

func TestDashboardButtonRemovedWithPinAddressOrBot(t *testing.T) {
	f := dashboardFixture(t)
	f.pin(t, "art-1")
	f.buttons()
	f.pin(t, "")
	f.wantButtons(t, "unpinned", map[int64]string{1: ""})

	f.pin(t, "art-1")
	f.buttons()
	f.manager.opts.DashboardURL = ""
	f.wantButtons(t, "address no longer set", map[int64]string{1: ""})

	f.manager.opts.DashboardURL = "https://host.example"
	f.buttons()
	if _, err := f.manager.Admin(f.ctx, AdminRequest{Action: "disconnect", Slug: testPaddler}); err != nil {
		t.Fatal(err)
	}
	f.wantButtons(t, "disconnected", map[int64]string{1: ""})
}

// A person who blocked the bot must not cost a call on every sync, but linking
// again tries at once.
func TestDashboardButtonRefused(t *testing.T) {
	f := dashboardFixture(t)
	f.pin(t, "art-1")
	attempts := 0
	f.api.refuseChat = 1
	f.api.refused = func() { attempts++ }
	f.manager.syncMenus(f.ctx)
	f.manager.syncMenus(f.ctx)
	if attempts != 1 {
		t.Fatalf("attempts after a refusal = %d, want 1", attempts)
	}
	f.api.refuseChat = 0
	f.message(3, "private", 0, f.invite(t, "owner"))
	f.api.calls = nil
	f.wantButtons(t, "linked again", map[int64]string{3: "https://host.example:8455/d/research"})
}
