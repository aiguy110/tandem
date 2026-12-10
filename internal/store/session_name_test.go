package store

import "testing"

func TestSetAutoSessionNameOnlyReplacesGeneratedOrModelNames(t *testing.T) {
	db, _ := openTestStore(t)
	for _, rec := range []Session{
		{ID: "generated", Name: "generated", Spec: []byte(`{}`), Status: "idle", CreatedAt: 1},
		{ID: "fixed", Name: "fixed", NameSource: NameFixed, Spec: []byte(`{}`), Status: "idle", CreatedAt: 1},
	} {
		if err := db.UpsertSession(rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		id, name string
		want     bool
	}{
		{"generated", "first-title", true},
		{"generated", "second-title", true}, // a model name stays replaceable
		{"fixed", "title", false},
	} {
		got, err := db.SetAutoSessionName(tt.id, tt.name)
		if err != nil || got != tt.want {
			t.Fatalf("SetAutoSessionName(%q, %q) = %v, %v; want %v", tt.id, tt.name, got, err, tt.want)
		}
	}
	if err := db.SetSessionName("generated", "mine", NameUser); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SetAutoSessionName("generated", "late-title"); err != nil || ok {
		t.Fatalf("auto title replaced a user name: %v %v", ok, err)
	}
	// Re-upserting a session (status updates) must not revert its name.
	if err := db.UpsertSession(Session{ID: "generated", Name: "generated", Spec: []byte(`{}`), Status: "working", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if rec, err := db.Session("generated"); err != nil || rec.Name != "mine" || rec.NameSource != NameUser {
		t.Fatalf("session = %+v, %v", rec, err)
	}
}
