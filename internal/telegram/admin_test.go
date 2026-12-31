package telegram

import "testing"

func TestTelegramApprovalsAdmin(t *testing.T) {
	f := newTelegramFixture(t, true, Options{})
	admin := func(req AdminRequest) BotStatus {
		t.Helper()
		out, err := f.manager.Admin(f.ctx, req)
		if err != nil || len(out.Bots) != 1 {
			t.Fatalf("%s = %+v, %v", req.Action, out, err)
		}
		return out.Bots[0]
	}
	if !admin(AdminRequest{Action: "status", Slug: testPaddler}).Approvals {
		t.Fatal("a new bot starts with approvals off")
	}
	if admin(AdminRequest{Action: "approvals", Slug: testPaddler}).Approvals {
		t.Fatal("approvals stayed on")
	}
	if !admin(AdminRequest{Action: "approvals", Slug: testPaddler, Approvals: true}).Approvals {
		t.Fatal("approvals stayed off")
	}
	if _, err := f.manager.Admin(f.ctx, AdminRequest{Action: "approvals", Slug: "nobody", Approvals: true}); err == nil {
		t.Fatal("set approvals for a paddler without a bot")
	}
}
