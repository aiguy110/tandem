package store

import "testing"

// Links made before invites could be phrases must survive the upgrade.
func TestOpenAddsPhraseColumnsToPeerLinks(t *testing.T) {
	s, path := openTestStore(t)
	if err := s.AddPeerInvite(PeerLink{ID: "old", Verifier: []byte("v"), LocalAgent: "a", BudgetIn: 1, BudgetOut: 1, CreatedAt: 1, ExpiresAt: 5000}); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"redeemBy", "phraseRecord"} {
		if _, err := s.db.Exec("ALTER TABLE peer_links DROP COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	l, err := reopened.PeerLink("old")
	if err != nil || l == nil || l.Deadline() != 5000 || l.PhraseRecord != nil {
		t.Fatalf("old link = %+v, %v", l, err)
	}
	if due, err := reopened.ExpirePeerLinks(4999); err != nil || len(due) != 0 {
		t.Fatalf("expired = %+v, %v", due, err)
	}
}
