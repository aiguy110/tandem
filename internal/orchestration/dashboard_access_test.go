package orchestration

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

func TestDashboardAccessForPeople(t *testing.T) {
	h := newHarness(t)
	h.paddler("home", "active")
	h.paddler("other", "active")
	h.session("home-session", "home")
	h.session("other-session", "other")
	row, err := h.db.Paddler("home")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := artifacts.OpenRepo(filepath.Join(t.TempDir(), "artifacts.git"))
	if err != nil {
		t.Fatal(err)
	}
	arts := artifacts.New(artifacts.Options{Repo: repo, ResolvePublisher: func(string) (artifacts.Publisher, error) {
		return artifacts.Publisher{Owner: artifacts.PaddlerOwner(row.Slug, row.CreatedAt)}, nil
	}})
	h.svc.opts.Artifacts = arts
	ctx := context.Background()
	rev, err := arts.Publish(ctx, artifacts.PublishRequest{SessionID: "home-session", Content: "<p>home</p>"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetPaddlerDashboard("home", row.CreatedAt, rev.ArtifactID); err != nil {
		t.Fatal(err)
	}
	put := func(session, collection string, private bool) {
		t.Helper()
		args := toolRequest{SessionID: session, Collection: collection, ID: "item", Data: json.RawMessage(`{"n":1}`), Private: &private}
		for _, op := range []string{paddlermcp.ToolCollectionPut, paddlermcp.ToolCollectionConfigure} {
			if _, err := h.svc.tool(op, args); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("home-session", "shopping", true)
	put("home-session", "diary", true)
	put("other-session", "menu", false)
	put("other-session", "budget", false)

	access := func(req DashboardAccessRequest) DashboardAccess {
		t.Helper()
		req.Slug = "home"
		out, err := h.svc.DashboardAccess(req)
		if err != nil {
			t.Fatalf("%+v: %v", req, err)
		}
		return out
	}
	read := func(person, op, paddler, collection string) (any, error) {
		return h.svc.ReadDashboardAs(ctx, person, DashboardRead{Slug: "home", ArtifactID: rev.ArtifactID, Revision: rev.Revision, Op: op, Paddler: paddler, Collection: collection, ID: "item"})
	}
	write := func(person, collection string) error {
		_, err := h.svc.WriteDashboardAs(ctx, person, DashboardWrite{Slug: "home", ArtifactID: rev.ArtifactID, Revision: rev.Revision, Op: "put", Collection: collection, ID: "new", Data: json.RawMessage(`{}`)})
		return err
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", what, err, want)
		}
	}

	if _, err := h.svc.DashboardAccess(DashboardAccessRequest{Slug: "home", Action: "set_level", Person: "tien", Level: "view"}); err == nil {
		t.Fatal("gave access to an unknown person")
	}
	// Permission to message the paddler gives no dashboard access.
	if err := h.db.UpsertPerson("tien", "Tien", []string{"home"}); err != nil {
		t.Fatal(err)
	}
	for _, person := range []string{"tien", "", "owner"} {
		_, err := read(person, "view", "", "")
		refused("no level for "+person, err, "no access")
	}
	access(DashboardAccessRequest{Action: "set_level", Person: "tien", Level: "view"})
	if _, err := read("tien", "view", "", ""); err != nil {
		t.Fatal(err)
	}
	// Nothing is shared until the owner allows it.
	for _, c := range [][2]string{{"", "shopping"}, {"home", "shopping"}, {"other", "menu"}, {"nobody", "menu"}} {
		for _, op := range []string{"get", "query"} {
			_, err := read("tien", op, c[0], c[1])
			refused(op+" "+c[0]+"/"+c[1], err, "does not share")
		}
	}
	access(DashboardAccessRequest{Action: "set_collection", Collection: "shopping", Allowed: true})
	got := access(DashboardAccessRequest{Action: "set_collection", Paddler: "other", Collection: "menu", Allowed: true})
	want := []DashboardAccessCollection{{"home", "diary", false}, {"home", "shopping", true}, {"other", "budget", false}, {"other", "menu", true}}
	if len(got.Collections) != len(want) || got.Levels["tien"] != "view" {
		t.Fatalf("access = %+v", got)
	}
	for i := range want {
		if got.Collections[i] != want[i] {
			t.Fatalf("collections = %+v, want %+v", got.Collections, want)
		}
	}
	for _, c := range [][2]string{{"", "shopping"}, {"home", "shopping"}, {"other", "menu"}} {
		if out, err := read("tien", "get", c[0], c[1]); err != nil || out.(map[string]any)["found"] != true {
			t.Fatalf("allowed read of %v: %v, %v", c, out, err)
		}
		out, err := read("tien", "list", c[0], "")
		if err != nil {
			t.Fatal(err)
		}
		if list := out.(map[string]any)["collections"].([]store.CollectionSummary); len(list) != 1 || list[0].Name != c[1] {
			t.Fatalf("list of %q = %+v", c[0], list)
		}
	}
	_, err = read("tien", "get", "", "diary")
	refused("own collection not allowed", err, "does not share")
	_, err = read("tien", "get", "", "menu")
	refused("allowed only for the other paddler", err, "does not share")
	refused("view writes", write("tien", "shopping"), "not change")

	access(DashboardAccessRequest{Action: "set_level", Person: "tien", Level: "edit"})
	if err := write("tien", "shopping"); err != nil {
		t.Fatal(err)
	}
	refused("write to a collection not allowed", write("tien", "diary"), "does not share")
	refused("write to another paddler's name", write("tien", "menu"), "does not share")

	// A paddler that makes an allowed collection private takes it back.
	put("other-session", "menu", true)
	_, err = read("tien", "get", "other", "menu")
	refused("foreign private", err, "private")

	// Renames keep both sides of the setting.
	for from, to := range map[string]string{"home": "house", "other": "kitchen"} {
		if err := h.db.RenamePaddler(store.PaddlerRename{From: from, To: to, Home: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	if level, err := h.db.DashboardLevel("house", "tien"); err != nil || level != "edit" {
		t.Fatalf("level after rename = %q, %v", level, err)
	}
	if allowed, err := h.db.DashboardCollections("house"); err != nil || len(allowed) != 2 || !allowed[store.DashboardCollection{Owner: "kitchen", Collection: "menu"}] {
		t.Fatalf("collections after rename = %v, %v", allowed, err)
	}
	// Someone added later under a removed handle starts without access, and
	// so does a paddler registered later under a deleted slug.
	if _, err := h.db.DeletePerson("tien"); err != nil {
		t.Fatal(err)
	}
	if level, err := h.db.DashboardLevel("house", "tien"); err != nil || level != "" {
		t.Fatalf("level after removal = %q, %v", level, err)
	}
	if err := h.db.DeletePaddler("kitchen"); err != nil {
		t.Fatal(err)
	}
	if allowed, err := h.db.DashboardCollections("house"); err != nil || len(allowed) != 1 {
		t.Fatalf("collections after deleting the other paddler = %v, %v", allowed, err)
	}
	if err := h.db.DeletePaddler("house"); err != nil {
		t.Fatal(err)
	}
	if allowed, err := h.db.DashboardCollections("house"); err != nil || len(allowed) != 0 {
		t.Fatalf("collections after deletion = %v, %v", allowed, err)
	}
}
