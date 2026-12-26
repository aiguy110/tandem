package dashboardhost

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	homeToken = "100:home"
	ownerTg   = 10
	tienTg    = 11
)

// fakeDashboards records who asked for what; "" is the owner's own access.
type fakeDashboards struct {
	person string
	read   orchestration.DashboardRead
	write  orchestration.DashboardWrite
	err    error
}

func (f *fakeDashboards) ReadDashboard(ctx context.Context, req orchestration.DashboardRead) (any, error) {
	return f.ReadDashboardAs(ctx, "", req)
}

func (f *fakeDashboards) WriteDashboard(ctx context.Context, req orchestration.DashboardWrite) (any, error) {
	return f.WriteDashboardAs(ctx, "", req)
}

func (f *fakeDashboards) ReadDashboardAs(_ context.Context, person string, req orchestration.DashboardRead) (any, error) {
	f.person, f.read = person, req
	if f.err != nil {
		return nil, f.err
	}
	if req.Op == "view" {
		return artifacts.Revision{ArtifactID: "art-1", Revision: "r1", Title: "Home", SessionID: "secret-session"}, nil
	}
	return map[string]any{"found": true}, nil
}

func (f *fakeDashboards) WriteDashboardAs(_ context.Context, person string, req orchestration.DashboardWrite) (any, error) {
	f.person, f.write = person, req
	return map[string]any{"ok": true}, f.err
}

type fixture struct {
	t      *testing.T
	db     *store.Store
	dash   *fakeDashboards
	server *Server
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{t: t, db: db, dash: &fakeDashboards{}, now: time.Now()}
	for i, slug := range []string{"home", "other"} {
		if err := db.UpsertPaddler(store.Paddler{Slug: slug, Home: t.TempDir(), Status: "active"}); err != nil {
			t.Fatal(err)
		}
		if err := db.PutTelegramBot(store.TelegramBot{Paddler: slug, Token: fmt.Sprintf("%d:%s", 100*(i+1), slug), BotID: int64(100 * (i + 1)), Username: slug + "_bot"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpsertPerson("tien", "Tien", []string{"home"}); err != nil {
		t.Fatal(err)
	}
	for handle, id := range map[string]int64{messaging.OwnerHandle: ownerTg, "tien": tienTg} {
		if err := db.AddTelegramInvite(handle, "home", handle, f.now.Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.RedeemTelegramInvite(handle, "home", store.TelegramLink{TgUserID: id, ChatID: id}); err != nil {
			t.Fatal(err)
		}
	}
	f.server = New(Options{
		Store: db, Dashboards: f.dash, Now: func() time.Time { return f.now },
		Content: func(context.Context, string, string) ([]byte, artifacts.Revision, error) {
			return []byte("<p>home</p>"), artifacts.Revision{}, nil
		},
		Files: fstest.MapFS{"index.html": {Data: []byte("page")}, "assets/app.js": {Data: []byte("script")}},
	})
	return f
}

// signInitData signs an identity as Telegram does for the bot with that token.
func signInitData(token string, userID int64, at time.Time) string {
	user := fmt.Sprintf(`{"id":%d,"first_name":"T & N"}`, userID)
	date := fmt.Sprint(at.Unix())
	key := hmac.New(sha256.New, []byte("WebAppData"))
	key.Write([]byte(token))
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write([]byte("auth_date=" + date + "\nquery_id=q\nsignature=s\nuser=" + user))
	return url.Values{"query_id": {"q"}, "user": {user}, "auth_date": {date}, "signature": {"s"}, "hash": {hex.EncodeToString(mac.Sum(nil))}}.Encode()
}

func (f *fixture) post(session, path string, body any) (int, map[string]any) {
	f.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/"+path, strings.NewReader(string(raw)))
	if session != "" {
		r.Header.Set("Authorization", "Bearer "+session)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatalf("%s: %d %q", path, w.Code, w.Body)
	}
	return w.Code, out
}

func (f *fixture) login(slug, initData string) string {
	f.t.Helper()
	code, out := f.post("", "login", map[string]string{"slug": slug, "initData": initData})
	session, _ := out["session"].(string)
	if (code == http.StatusOK) != (session != "") {
		f.t.Fatalf("login: %d %v", code, out)
	}
	return session
}

func TestLogin(t *testing.T) {
	f := newFixture(t)
	good := signInitData(homeToken, tienTg, f.now)
	for name, tc := range map[string]struct{ slug, initData string }{
		"empty":                 {"home", ""},
		"unsigned":              {"home", "user=%7B%22id%22%3A11%7D&auth_date=" + fmt.Sprint(f.now.Unix())},
		"changed user":          {"home", strings.Replace(good, "%3A11%2C", "%3A10%2C", 1)},
		"another bot's":         {"home", signInitData("200:other", tienTg, f.now)},
		"used on another bot":   {"other", good},
		"linked elsewhere only": {"other", signInitData("200:other", tienTg, f.now)},
		"unlinked user":         {"home", signInitData(homeToken, 12, f.now)},
		"too old":               {"home", signInitData(homeToken, tienTg, f.now.Add(-loginAge-time.Minute))},
		"unknown paddler":       {"nobody", good},
	} {
		if f.login(tc.slug, tc.initData) != "" {
			t.Errorf("%s: logged in", name)
		}
	}
	if f.login("home", good) == "" {
		t.Fatal("a linked person could not log in")
	}
	if err := f.db.RenamePaddler(store.PaddlerRename{From: "home", To: "house", Home: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	session := f.login("home", good)
	if code, _ := f.post(session, "view", map[string]string{}); code != http.StatusOK || f.dash.read.Slug != "house" {
		t.Fatalf("link from before a rename: %d, slug %q", code, f.dash.read.Slug)
	}
}

func TestRequestsActForTheLinkedPerson(t *testing.T) {
	f := newFixture(t)
	tien := f.login("home", signInitData(homeToken, tienTg, f.now))
	owner := f.login("home", signInitData(homeToken, ownerTg, f.now))

	code, view := f.post(tien, "view", map[string]string{"slug": "other"})
	if code != http.StatusOK || view["html"] != "<p>home</p>" || view["title"] != "Home" || len(view) != 4 || f.dash.person != "tien" || f.dash.read.Slug != "home" {
		t.Fatalf("view = %d %v as %q of %q", code, view, f.dash.person, f.dash.read.Slug)
	}
	if _, view = f.post(tien, "view", map[string]string{"have": "art-1/r1"}); view["html"] != nil || view["revision"] != "r1" {
		t.Fatalf("view of a document the page has = %v", view)
	}
	read := map[string]any{"op": "query", "slug": "other", "artifactId": "art-1", "revision": "r1", "paddler": "chef", "collection": "menu", "where": map[string]int{"n": 1}, "orderBy": "-n", "limit": 5, "cursor": "c"}
	code, out := f.post(tien, "read", read)
	got := f.dash.read
	if code != http.StatusOK || out["result"].(map[string]any)["found"] != true || f.dash.person != "tien" || got.Slug != "home" || got.ArtifactID != "art-1" || got.Revision != "r1" ||
		got.Paddler != "chef" || got.Collection != "menu" || string(got.Where) != `{"n":1}` || got.OrderBy != "-n" || got.Limit != 5 || got.Cursor != "c" {
		t.Fatalf("read = %d %v, passed on as %q %+v", code, out, f.dash.person, got)
	}
	write := map[string]any{"op": "patch", "slug": "other", "artifactId": "art-1", "revision": "r1", "collection": "shopping", "id": "milk", "merge": map[string]bool{"done": true}, "ifRevision": 0}
	if code, out := f.post(tien, "write", write); code != http.StatusOK || f.dash.person != "tien" || f.dash.write.Slug != "home" || f.dash.write.ID != "milk" ||
		string(f.dash.write.Merge) != `{"done":true}` || f.dash.write.IfRevision == nil || *f.dash.write.IfRevision != 0 {
		t.Fatalf("write = %d %v, passed on as %q %+v", code, out, f.dash.person, f.dash.write)
	}
	for _, path := range []string{"read", "write"} {
		f.dash.person = "nobody"
		if f.post(owner, path, map[string]string{"op": "get"}); f.dash.person != "" {
			t.Fatalf("owner's %s went through as %q", path, f.dash.person)
		}
	}
	f.dash.err = errors.New("you have no access to this dashboard")
	if code, out := f.post(tien, "view", map[string]string{}); code != http.StatusBadRequest || out["error"] != f.dash.err.Error() {
		t.Fatalf("refused view = %d %v", code, out)
	}
}

func TestSessionsEnd(t *testing.T) {
	f := newFixture(t)
	login := func() string { return f.login("home", signInitData(homeToken, tienTg, f.now)) }
	for _, session := range []string{"", "made-up"} {
		for _, path := range []string{"view", "read", "write", "changes"} {
			if code, _ := f.post(session, path, map[string]string{}); code != http.StatusUnauthorized {
				t.Fatalf("%s with session %q = %d", path, session, code)
			}
		}
	}
	session := login()
	f.now = f.now.Add(sessionAge)
	if code, _ := f.post(session, "view", map[string]string{}); code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d", code)
	}
	session = login()
	if _, err := f.db.RevokePersonGrant("tien", "home"); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.post(session, "view", map[string]string{}); code != http.StatusUnauthorized {
		t.Fatalf("session of someone unlinked = %d", code)
	}
}

func TestChanges(t *testing.T) {
	f := newFixture(t)
	session := f.login("home", signInitData(homeToken, tienTg, f.now))
	f.server.Changed()
	if _, out := f.post(session, "changes", map[string]int{"version": 0}); out["version"] != float64(1) {
		t.Fatalf("missed change = %v", out)
	}
	timer := time.AfterFunc(20*time.Millisecond, f.server.Changed)
	defer timer.Stop()
	if _, out := f.post(session, "changes", map[string]int{"version": 1}); out["version"] != float64(2) {
		t.Fatalf("change while waiting = %v", out)
	}
}

func TestServesOnlyDashboards(t *testing.T) {
	f := newFixture(t)
	for path, served := range map[string]bool{
		"/d/home": true, "/d/nobody": true, "/assets/app.js": true,
		"/": false, "/index.html": false, "/version": false, "/ws": false, "/api/agents": false, "/internal/attention": false, "/assets/../index.html": false,
	} {
		w := httptest.NewRecorder()
		f.server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if (w.Code == http.StatusOK) != served {
			t.Errorf("GET %s = %d, want it served: %v", path, w.Code, served)
		}
	}
}
