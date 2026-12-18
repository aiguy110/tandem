package store

import (
	"database/sql"
	"testing"
)

// A database written before v0.47.0 keeps its paddlers, their proposals and
// the references other tables hold to them.
func TestOpenMigratesLegacyIdentityNames(t *testing.T) {
	s, path := openTestStore(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE paddlers RENAME TO identities",
		"ALTER TABLE paddler_audit RENAME TO identity_audit",
		"ALTER TABLE paddler_proposals RENAME TO identity_proposals",
		"ALTER TABLE identity_proposals RENAME COLUMN paddlerMd TO identityMd",
		"ALTER TABLE identity_proposals DROP COLUMN basePaddlerMd",
		"ALTER TABLE orchestration_paddler_inbox RENAME TO orchestration_identity_inbox",
		"INSERT INTO identities (slug, home, status, primarySession, createdAt, updatedAt) VALUES ('visa', '/h/identities/visa', 'active', 's1', 1, 2)",
		"INSERT INTO identity_proposals (id, slug, identityMd, status, createdAt) VALUES ('p1', 'visa', '# Visa', 'pending', 1)",
		`INSERT INTO orchestration_triggers (id, owner, name, spec, debounceSec, maxPerHour, status, createdAt) VALUES ('t1', 'visa', 'w', '{"match":{"kind":"timer_fired","scope":"identity:visa","fields":{"identity":"visa"}},"action":{"type":"wake_identity","slug":"visa","prompt":"say \"identity:x\""}}', 60, 6, 'active', 1)`,
		`INSERT INTO sessions (id, name, spec, status, createdAt) VALUES ('s1', 'n', '{"agent":"omp","identity":{"slug":"visa","primary":true}}', 'running', 1)`,
		"INSERT INTO agent_msg_links (id, fromHost, fromAgent, toSession, budgetPerHour, createdAt) VALUES ('l1', 'h', 's2', 'identity:visa', 1, 1)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.Paddler("visa")
	if err != nil || p == nil || p.PrimarySession != "s1" {
		t.Fatalf("paddler = %+v, err = %v", p, err)
	}
	proposal, err := s.PaddlerProposal("p1")
	if err != nil || proposal == nil || proposal.PaddlerMd != "# Visa" || proposal.BasePaddlerMd != nil {
		t.Fatalf("proposal = %+v, err = %v", proposal, err)
	}
	var spec, sessionSpec, link string
	if err := s.db.QueryRow("SELECT spec FROM orchestration_triggers WHERE id = 't1'").Scan(&spec); err != nil {
		t.Fatal(err)
	}
	if want := `{"match":{"kind":"timer_fired","scope":"paddler:visa","fields":{"paddler":"visa"}},"action":{"type":"wake_paddler","slug":"visa","prompt":"say \"identity:x\""}}`; spec != want {
		t.Fatalf("trigger spec = %s\nwant %s", spec, want)
	}
	if err := s.db.QueryRow("SELECT spec FROM sessions WHERE id = 's1'").Scan(&sessionSpec); err != nil {
		t.Fatal(err)
	}
	if want := `{"agent":"omp","paddler":{"slug":"visa","primary":true}}`; sessionSpec != want {
		t.Fatalf("session spec = %s, want %s", sessionSpec, want)
	}
	if err := s.db.QueryRow("SELECT toSession FROM agent_msg_links").Scan(&link); err != nil || link != "paddler:visa" {
		t.Fatalf("link endpoint = %q, err = %v", link, err)
	}
}
