package telegram

import (
	"strings"
	"testing"
)

// dashboardReplies sends text to the group and returns the bots' answers. No
// message may reach a paddler.
func (f groupFixture) dashboardReplies(t *testing.T, userID, topic int64, text string) []botCall {
	t.Helper()
	f.api.calls = nil
	f.say(userID, topic, text, func(m *Message) {
		cmd, _, _ := strings.Cut(text, " ")
		m.Entities = []Entity{{Type: "bot_command", Length: len(cmd)}}
	})
	if got := f.take(); len(got) != 0 {
		t.Fatalf("%q reached paddlers: %+v", text, got)
	}
	var out []botCall
	for _, c := range f.api.calls {
		if c.method == "sendMessage" {
			out = append(out, c)
		}
	}
	return out
}

func TestGroupDashboardLink(t *testing.T) {
	const link = "https://t.me/research_bot?startapp"
	f := newGroupFixture(t)
	f.authorize(t)
	f.manager.opts.DashboardURL = "https://host.example"
	one := func(when string, topic int64, text string) botCall {
		t.Helper()
		got := f.dashboardReplies(t, tienTg, topic, text)
		if len(got) != 1 || got[0].ChatID != groupID || got[0].Topic != topic {
			t.Fatalf("%s: replies = %+v, want one in topic %d", when, got, topic)
		}
		return got[0]
	}
	if got := one("nothing pinned", 0, "/dashboard@research_bot"); got.Keyboard != nil {
		t.Fatalf("link without a dashboard: %+v", got)
	}
	f.pin(t, "art-1")
	if got := one("no Mini App", 0, "/dashboard@research_bot"); got.Keyboard != nil {
		t.Fatalf("link before the BotFather setup: %+v", got)
	}
	f.api.mainApp = true
	got := one("ready", 7, "/dashboard@research_bot")
	if got.Keyboard == nil || got.Keyboard.InlineKeyboard[0][0].URL != link {
		t.Fatalf("reply = %+v, want a button to %s", got, link)
	}

	if got := f.dashboardReplies(t, guestTg, 0, "/dashboard@research_bot"); len(got) != 0 {
		t.Fatalf("answered someone who is not linked: %+v", got)
	}
	if got := f.dashboardReplies(t, tienTg, 0, "/dashboard"); len(got) != 0 {
		t.Fatalf("answered a command that names no bot: %+v", got)
	}
	if _, err := f.store.SetTelegramGroupDefault(testPaddler, groupID, true); err != nil {
		t.Fatal(err)
	}
	if got := one("default paddler", 0, "/dashboard"); got.Keyboard == nil {
		t.Fatalf("default paddler gave no link: %+v", got)
	}
}

func TestGroupDashboardStatus(t *testing.T) {
	f := newGroupFixture(t)
	f.manager.opts.DashboardURL = "https://host.example"
	f.pin(t, "art-1")
	status := func() *GroupDashboard {
		t.Helper()
		out, err := f.manager.Admin(f.ctx, AdminRequest{Action: "status", Slug: testPaddler})
		if err != nil || len(out.Bots) != 1 {
			t.Fatalf("status = %+v, %v", out, err)
		}
		return out.Bots[0].GroupDashboard
	}
	if d := status(); d != nil {
		t.Fatalf("not in a group: %+v", d)
	}
	f.authorize(t)
	if d := status(); d == nil || d.State != groupDashboardSetup || d.AppURL != "https://host.example/d/research" {
		t.Fatalf("before the BotFather setup: %+v", d)
	}
	f.api.mainApp = true
	if d := status(); d == nil || d.State != groupDashboardReady {
		t.Fatalf("after the BotFather setup: %+v", d)
	}
}
