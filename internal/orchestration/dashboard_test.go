package orchestration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

func TestDashboardPinAndReadPermissions(t *testing.T) {
	h := newHarness(t)
	h.paddler("briefing", "active")
	h.paddler("other", "active")
	h.session("other-session", "other")
	h.session("plain-session", "")
	h.svc.opts.RunPaddler = func(id string) string {
		if id == "run-dashboard" {
			return "briefing"
		}
		return ""
	}
	owner, err := h.db.Paddler("briefing")
	if err != nil || owner == nil {
		t.Fatalf("paddler=%+v err=%v", owner, err)
	}
	repo, err := artifacts.OpenRepo(filepath.Join(t.TempDir(), "artifacts.git"))
	if err != nil {
		t.Fatal(err)
	}
	artifactService := artifacts.New(artifacts.Options{Repo: repo, ResolvePublisher: func(id string) (artifacts.Publisher, error) {
		if id == "run-dashboard" {
			return artifacts.Publisher{Owner: artifacts.PaddlerOwner(owner.Slug, owner.CreatedAt)}, nil
		}
		return artifacts.Publisher{}, nil
	}})
	h.svc.opts.Artifacts = artifactService
	ctx := context.Background()
	var changes int
	h.svc.opts.DashboardChanged = func() { changes++ }
	publish := func(caller, id string) artifacts.Revision {
		t.Helper()
		rev, err := artifactService.Publish(ctx, artifacts.PublishRequest{SessionID: caller, ArtifactID: id, Content: "<p>briefing</p>"})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	rev := publish("run-dashboard", "")
	unowned := publish("plain-session", "")
	pin := func(caller, artifactID string, status int) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"sessionId": caller, "artifactId": artifactID})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, paddlermcp.Path+paddlermcp.ToolDashboardSet, strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.svc.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("pin by %s returned %d: %s", caller, rec.Code, rec.Body.String())
		}
	}
	pin("plain-session", rev.ArtifactID, 400)
	pin("other-session", rev.ArtifactID, 400)
	pin("run-dashboard", unowned.ArtifactID, 400)
	pdf, err := artifactService.Publish(ctx, artifacts.PublishRequest{SessionID: "run-dashboard", Type: artifacts.TypePDF, Data: []byte("%PDF-1.7")})
	if err != nil {
		t.Fatal(err)
	}
	pin("run-dashboard", pdf.ArtifactID, 400)
	pin("run-dashboard", rev.ArtifactID, 200)

	// A service recreated on the same store can resolve the pin without a live session.
	restored := h.newService()
	restored.opts.Artifacts = artifactService
	out, err := restored.ReadDashboard(ctx, DashboardRead{Slug: "briefing", Op: "view"})
	if err != nil || out.(artifacts.Revision).Revision != rev.Revision {
		t.Fatalf("restored view = %+v, %v", out, err)
	}
	put := func(caller, collection string, private bool) {
		t.Helper()
		args := toolRequest{SessionID: caller, Collection: collection, ID: "item", Data: json.RawMessage(`{"status":"open"}`), Private: &private}
		for _, op := range []string{paddlermcp.ToolCollectionPut, paddlermcp.ToolCollectionConfigure} {
			if _, err := h.svc.tool(op, args); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("run-dashboard", "owner-private", true)
	put("other-session", "foreign-private", true)
	put("other-session", "foreign-shared", false)
	if changes != 7 {
		t.Fatalf("got %d dashboard invalidations, want pin and six collection changes", changes)
	}

	read := DashboardRead{Slug: "briefing", ArtifactID: rev.ArtifactID, Revision: rev.Revision, Op: "get", Collection: "owner-private", ID: "item"}
	if got, err := h.svc.ReadDashboard(ctx, read); err != nil || got.(map[string]any)["found"] != true {
		t.Fatalf("owner private read: %v %v", got, err)
	}
	read.Paddler, read.Collection = "other", "foreign-private"
	if _, err := h.svc.ReadDashboard(ctx, read); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("foreign private read: %v", err)
	}
	read.Op = "list"
	if got, err := h.svc.ReadDashboard(ctx, read); err != nil {
		t.Fatal(err)
	} else if collections := got.(map[string]any)["collections"].([]store.CollectionSummary); len(collections) != 1 || collections[0].Name != "foreign-shared" {
		t.Fatalf("foreign list = %v", collections)
	}
	read.Op, read.Collection, read.Where = "query", "foreign-shared", json.RawMessage(`{"status":"open"}`)
	if got, err := h.svc.ReadDashboard(ctx, read); err != nil || ids(docsOf(t, got)) != "item" {
		t.Fatalf("foreign shared query: %v %v", got, err)
	}
	read.Op = "put"
	if _, err := h.svc.ReadDashboard(ctx, read); err == nil {
		t.Fatal("dashboard read accepted a write")
	}
	read.Op = "query"

	// Writes go to the dashboard paddler's own collections only, publish a
	// change, and honor ifRevision.
	write := DashboardWrite{Slug: "briefing", ArtifactID: rev.ArtifactID, Revision: rev.Revision, Op: "put", Collection: "shopping", ID: "milk", Data: json.RawMessage(`{"name":"milk","status":"need"}`)}
	if got, err := h.svc.WriteDashboard(ctx, write); err != nil || got.(map[string]any)["created"] != true {
		t.Fatalf("dashboard put: %v %v", got, err)
	}
	stale := int64(5)
	write.Op, write.Data, write.Merge, write.IfRevision = "patch", nil, json.RawMessage(`{"status":"got"}`), &stale
	if _, err := h.svc.WriteDashboard(ctx, write); err == nil {
		t.Fatal("dashboard patch ignored a stale ifRevision")
	}
	current := int64(1)
	write.IfRevision = &current
	if got, err := h.svc.WriteDashboard(ctx, write); err != nil || got.(map[string]any)["doc"].(store.CollectionDoc).Revision != 2 {
		t.Fatalf("dashboard patch: %v %v", got, err)
	}
	if doc, err := h.db.CollectionDocument("briefing", "shopping", "milk"); err != nil || string(doc.Data) != `{"name":"milk","status":"got"}` {
		t.Fatalf("patched doc = %s, %v", doc.Data, err)
	}
	if changes != 9 {
		t.Fatalf("got %d dashboard invalidations, want two more for the writes", changes)
	}
	write.Op, write.Merge, write.IfRevision = "delete", nil, nil
	if got, err := h.svc.WriteDashboard(ctx, write); err != nil || got.(map[string]any)["deleted"] != true {
		t.Fatalf("dashboard delete: %v %v", got, err)
	}
	write.Op = "configure"
	if _, err := h.svc.WriteDashboard(ctx, write); err == nil {
		t.Fatal("dashboard write accepted configure")
	}
	write.Op = "put"
	write.Data = json.RawMessage(`{}`)
	write.Revision = "stale"
	if _, err := h.svc.WriteDashboard(ctx, write); err == nil || !strings.Contains(err.Error(), "revision changed") {
		t.Fatalf("stale revision write: %v", err)
	}
	if err := h.svc.CheckDashboardPin(ctx, "briefing", rev.ArtifactID, rev.Revision); err != nil {
		t.Fatalf("current pin check: %v", err)
	}
	next := publish("run-dashboard", rev.ArtifactID)
	if _, err := h.svc.ReadDashboard(ctx, read); err == nil || !strings.Contains(err.Error(), "revision changed") {
		t.Fatalf("old revision read: %v", err)
	}
	if err := h.svc.CheckDashboardPin(ctx, "briefing", rev.ArtifactID, rev.Revision); err == nil || !strings.Contains(err.Error(), "revision changed") {
		t.Fatalf("old revision pin check: %v", err)
	}
	read.Revision = next.Revision
	pin("run-dashboard", "", 200)
	if _, err := h.svc.ReadDashboard(ctx, read); err == nil || !strings.Contains(err.Error(), "no pinned dashboard") {
		t.Fatalf("read after unpin: %v", err)
	}
	if err := h.svc.CheckDashboardPin(ctx, "briefing", rev.ArtifactID, next.Revision); err == nil || !strings.Contains(err.Error(), "no pinned dashboard") {
		t.Fatalf("pin check after unpin: %v", err)
	}
}
