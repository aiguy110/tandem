package store

import "testing"

func TestTelegramApprovals(t *testing.T) {
	s, path := openTestStore(t)
	approvals := func(want bool) {
		t.Helper()
		b, err := s.TelegramBot("captain")
		if err != nil || b == nil {
			t.Fatalf("bot = %+v, %v", b, err)
		}
		if b.Approvals != want {
			t.Fatalf("approvals = %t, want %t", b.Approvals, want)
		}
	}
	set := func(on, wantFound bool) {
		t.Helper()
		if found, err := s.SetTelegramApprovals("captain", on); err != nil || found != wantFound {
			t.Fatalf("set approvals = %t, %v, want %t", found, err, wantFound)
		}
	}
	connect := func(botID int64) {
		t.Helper()
		if err := s.PutTelegramBot(TelegramBot{Paddler: "captain", Token: "1:test", BotID: botID, Username: "captain_bot"}); err != nil {
			t.Fatal(err)
		}
	}

	set(false, false)
	connect(1)
	approvals(true)
	set(false, true)
	connect(1)
	approvals(false)
	connect(2)
	approvals(false)

	// A bot connected before the setting existed starts with it on.
	if _, err := s.db.Exec(`ALTER TABLE telegram_bots DROP COLUMN approvals`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	approvals(true)
}
