package store

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestPaddlerFileGrantsFollowSessionRenameAndDelete(t *testing.T) {
	s, _ := openTestStore(t)
	registerInboxPaddler(t, s, "alpha", "active")
	for id, spec := range map[string]string{"s-pad": `{"adapter":"acp","paddler":{"slug":"alpha","primary":false,"context":""}}`, "s-plain": `{"adapter":"acp"}`} {
		if err := s.UpsertSession(Session{ID: id, Name: id, Spec: json.RawMessage(spec), CWD: "/w", Status: "idle", CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"/data/notes", "/data/notes", "/srv"} {
		if err := s.AddPaddlerFileGrant("alpha", dir, "user"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(session, wantSlug string, wantDirs []string) {
		t.Helper()
		slug, dirs, err := s.SessionPaddlerFileGrants(session)
		if err != nil || slug != wantSlug || !reflect.DeepEqual(dirs, wantDirs) {
			t.Fatalf("SessionPaddlerFileGrants(%s) = %q %v %v, want %q %v", session, slug, dirs, err, wantSlug, wantDirs)
		}
	}
	check("s-pad", "alpha", []string{"/data/notes", "/srv"})
	check("s-plain", "", nil)
	check("missing", "", nil)

	// A rename moves the grants with the session's paddler.
	if err := s.RenamePaddler(PaddlerRename{From: "alpha", To: "beta", Home: "/beta"}); err != nil {
		t.Fatal(err)
	}
	check("s-pad", "beta", []string{"/data/notes", "/srv"})
	if found, err := s.RevokePaddlerFileGrant("beta", "/srv", "user"); err != nil || !found {
		t.Fatalf("revoke = %v, %v", found, err)
	}
	if found, err := s.RevokePaddlerFileGrant("beta", "/srv", "user"); err != nil || found {
		t.Fatalf("second revoke = %v, %v", found, err)
	}
	if grants, err := s.PaddlerFileGrants("beta"); err != nil || len(grants) != 1 || grants[0].Path != "/data/notes" {
		t.Fatalf("grants = %+v, %v", grants, err)
	}
	audit, err := s.PaddlerAuditLog("beta", 50)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, a := range audit {
		if a.Action == "file_grant" || a.Action == "file_grant_revoke" {
			actions = append(actions, a.Action+" "+a.Detail)
		}
	}
	if len(actions) != 3 {
		t.Fatalf("file grant audit = %v, want two grants and one revoke", actions)
	}

	// A later paddler registered under the slug does not inherit them.
	if err := s.DeletePaddler("beta"); err != nil {
		t.Fatal(err)
	}
	if grants, err := s.PaddlerFileGrants("beta"); err != nil || len(grants) != 0 {
		t.Fatalf("grants after delete = %+v, %v", grants, err)
	}
}
