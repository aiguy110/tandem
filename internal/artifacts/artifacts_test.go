package artifacts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/eventlog"
)

type fakeSessions struct{ events map[string][]eventlog.Event }

func (f *fakeSessions) AppendEvent(sessionID string, ev eventlog.Event) error {
	if sessionID == "gone" {
		return errors.New("invalid: no such session gone")
	}
	f.events[sessionID] = append(f.events[sessionID], ev)
	return nil
}

func newService(t *testing.T) (*Service, *fakeSessions, *int64) {
	t.Helper()
	repo, err := OpenRepo(filepath.Join(t.TempDir(), "artifacts.git"))
	if err != nil {
		t.Fatal(err)
	}
	now := int64(42_000)
	ss := &fakeSessions{events: map[string][]eventlog.Event{}}
	s := New(Options{Token: "tok", Repo: repo, Sessions: ss, SessionName: func(id string) string { return "name-" + id },
		Now: func() time.Time { now += 1000; return time.UnixMilli(now) }})
	return s, ss, &now
}

func call(t *testing.T, s *Service, token, op, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, Path+op, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func eventRevision(t *testing.T, ev eventlog.Event) Revision {
	t.Helper()
	var logged struct {
		Kind string `json:"kind"`
		Revision
	}
	if err := json.Unmarshal(ev.Payload, &logged); err != nil || logged.Kind != EventKind {
		t.Fatalf("payload=%s err=%v", ev.Payload, err)
	}
	return logged.Revision
}

func TestPublishCommitsRevisionAndAppendsTranscriptEvent(t *testing.T) {
	s, ss, _ := newService(t)
	rec, out := call(t, s, "tok", "publish", `{"sessionId":"a-1","title":"  Latency\n report ","content":"<p>hi</p>","sourcePath":"/w/out/report.html"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	id, _ := out["artifactId"].(string)
	if !strings.HasPrefix(id, "art-") || out["title"] != "Latency report" || out["filename"] != "report.html" || out["revisionNumber"] != float64(1) || !ValidRevision(out["revision"].(string)) {
		t.Fatalf("out=%v", out)
	}
	evs := ss.events["a-1"]
	if len(evs) != 1 || evs[0].Kind != EventKind {
		t.Fatalf("events=%v", evs)
	}
	rev := eventRevision(t, evs[0])
	if rev.ArtifactID != id || rev.Revision != out["revision"] || rev.SessionID != "a-1" || rev.CreatedAt != 43_000 || rev.Size != 9 || len(rev.ContentSHA256) != 64 {
		t.Fatalf("payload=%#v", rev)
	}
	data, meta, err := s.Content(context.Background(), id, rev.Revision)
	if err != nil || string(data) != "<p>hi</p>" || meta.Title != "Latency report" {
		t.Fatalf("content=%q meta=%#v err=%v", data, meta, err)
	}
}

func TestUpdateAddsRevisionAnnouncedOnlyInUpdatingSession(t *testing.T) {
	s, ss, _ := newService(t)
	ctx := context.Background()
	first, err := s.Publish(ctx, PublishRequest{SessionID: "a-1", Title: "Plan", Filename: "plan.html", Content: "<p>v1</p>"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Publish(ctx, PublishRequest{SessionID: "b-2", ArtifactID: first.ArtifactID, BaseRevision: first.Revision, Content: "<p>v2</p>"})
	if err != nil {
		t.Fatal(err)
	}
	if second.ArtifactID != first.ArtifactID || second.RevisionNumber != 2 || second.Title != "Plan" || second.Filename != "plan.html" || second.Revision == first.Revision {
		t.Fatalf("second=%#v", second)
	}
	if len(ss.events["a-1"]) != 1 || len(ss.events["b-2"]) != 1 || eventRevision(t, ss.events["a-1"][0]).Revision != first.Revision {
		t.Fatalf("events=%v", ss.events)
	}
	// A stale base is refused instead of silently overwriting the newer revision.
	if _, err := s.Publish(ctx, PublishRequest{SessionID: "a-1", ArtifactID: first.ArtifactID, BaseRevision: first.Revision, Content: "<p>v2b</p>"}); err == nil || !strings.HasPrefix(err.Error(), "conflict: ") {
		t.Fatalf("stale base err=%v", err)
	}
	if _, err := s.Publish(ctx, PublishRequest{SessionID: "a-1", ArtifactID: "art-missing", Content: "x"}); err == nil || !strings.HasPrefix(err.Error(), "invalid: unknown artifactId") {
		t.Fatalf("missing err=%v", err)
	}

	revs, err := s.Revisions(ctx, first.ArtifactID)
	if err != nil || len(revs) != 2 || revs[0].Revision != second.Revision || revs[1].Revision != first.Revision || revs[0].SessionName != "name-b-2" {
		t.Fatalf("revisions=%#v err=%v", revs, err)
	}
	old, meta, err := s.Content(ctx, first.ArtifactID, first.Revision)
	if err != nil || string(old) != "<p>v1</p>" || meta.RevisionNumber != 1 {
		t.Fatalf("old=%q meta=%#v err=%v", old, meta, err)
	}
	latest, _, err := s.Content(ctx, first.ArtifactID, "")
	if err != nil || string(latest) != "<p>v2</p>" {
		t.Fatalf("latest=%q err=%v", latest, err)
	}

	other, err := s.Publish(ctx, PublishRequest{SessionID: "a-1", Title: "Other", Content: "<p>o</p>"})
	if err != nil {
		t.Fatal(err)
	}
	// A revision of another artifact is not readable through this one.
	if _, _, err := s.Content(ctx, first.ArtifactID, other.Revision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-artifact read err=%v", err)
	}
	gallery, err := s.Gallery(ctx, "", 0)
	if err != nil || len(gallery) != 2 || gallery[0].ArtifactID != other.ArtifactID || gallery[1].Revision != second.Revision {
		t.Fatalf("gallery=%#v err=%v", gallery, err)
	}
	if found, _ := s.Gallery(ctx, "PLAN", 0); len(found) != 1 || found[0].ArtifactID != first.ArtifactID {
		t.Fatalf("query=%#v", found)
	}
}

func TestBridgeListReadRevisions(t *testing.T) {
	s, _, _ := newService(t)
	_, pub := call(t, s, "tok", "publish", `{"sessionId":"a-1","title":"Doc","content":"<p>1</p>"}`)
	id := pub["artifactId"].(string)
	call(t, s, "tok", "publish", `{"sessionId":"a-1","artifactId":"`+id+`","content":"<p>2</p>"}`)
	if rec, out := call(t, s, "tok", "list", `{}`); rec.Code != 200 || len(out["artifacts"].([]any)) != 1 {
		t.Fatalf("list=%d %v", rec.Code, out)
	}
	if rec, out := call(t, s, "tok", "read", `{"artifactId":"`+id+`","revision":"`+pub["revision"].(string)+`"}`); rec.Code != 200 || out["content"] != "<p>1</p>" {
		t.Fatalf("read=%d %v", rec.Code, out)
	}
	if rec, out := call(t, s, "tok", "revisions", `{"artifactId":"`+id+`"}`); rec.Code != 200 || len(out["revisions"].([]any)) != 2 {
		t.Fatalf("revisions=%d %v", rec.Code, out)
	}
	if rec, out := call(t, s, "tok", "read", `{"artifactId":"nope"}`); rec.Code != http.StatusNotFound || !strings.HasPrefix(out["error"].(string), "not_found") {
		t.Fatalf("missing read=%d %v", rec.Code, out)
	}
}

func TestPublishRejectsBadRequests(t *testing.T) {
	s, _, _ := newService(t)
	if rec, _ := call(t, s, "wrong", "publish", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status=%d", rec.Code)
	}
	for _, body := range []string{`{"sessionId":"a-1","content":""}`, `{"sessionId":"a-1","type":"pdf","content":"%PDF-1.7"}`, `{"sessionId":"a-1","type":"pdf","contentBase64":"PHA+"}`, `{"sessionId":"a-1","type":"docx","content":"x"}`, `{"content":"x"}`, `{"sessionId":"a-1","content":"x","baseRevision":"abc"}`, `not json`} {
		rec, out := call(t, s, "tok", "publish", body)
		if rec.Code != http.StatusBadRequest || !strings.HasPrefix(out["error"].(string), "invalid: ") {
			t.Fatalf("%s: status=%d out=%v", body, rec.Code, out)
		}
	}
}

func TestPDFRevisionsRoundTripAndKeepTheirType(t *testing.T) {
	s, ss, _ := newService(t)
	// Not valid UTF-8, like any real PDF.
	pdf := func(version string) string {
		return base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n" + version))
	}
	rec, first := call(t, s, "tok", "publish", `{"sessionId":"a-1","type":"pdf","contentBase64":"`+pdf("v1")+`","sourcePath":"/w/Report.pdf"}`)
	if rec.Code != http.StatusOK || first["type"] != "pdf" || first["mimeType"] != "application/pdf" || first["filename"] != "Report.pdf" {
		t.Fatalf("publish=%d %v", rec.Code, first)
	}
	if rev := eventRevision(t, ss.events["a-1"][0]); rev.Type != TypePDF || rev.Size != 17 {
		t.Fatalf("event=%#v", rev)
	}
	id := first["artifactId"].(string)
	rec, second := call(t, s, "tok", "publish", `{"sessionId":"a-1","type":"pdf","artifactId":"`+id+`","contentBase64":"`+pdf("v2")+`"}`)
	if rec.Code != http.StatusOK || second["revisionNumber"] != float64(2) || second["filename"] != "Report.pdf" {
		t.Fatalf("revise=%d %v", rec.Code, second)
	}
	for revision, want := range map[string]string{"": pdf("v2"), first["revision"].(string): pdf("v1")} {
		if _, out := call(t, s, "tok", "read", `{"sessionId":"a-1","artifactId":"`+id+`","revision":"`+revision+`"}`); out["contentBase64"] != want || out["content"] != nil {
			t.Fatalf("read %q=%v", revision, out)
		}
	}
	if rec, out := call(t, s, "tok", "publish", `{"sessionId":"a-1","artifactId":"`+id+`","content":"<p>html</p>"}`); rec.Code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "is pdf") {
		t.Fatalf("html revision of a pdf=%d %v", rec.Code, out)
	}
	big := base64.StdEncoding.EncodeToString(append([]byte("%PDF-"), make([]byte, MaxBytes)...))
	if rec, _ := call(t, s, "tok", "publish", `{"sessionId":"a-1","type":"pdf","contentBase64":"`+big+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized pdf=%d", rec.Code)
	}
	s.opts.ResolvePublisher = func(id string) (Publisher, error) {
		return Publisher{Owner: PaddlerOwner("support", 1), Transcript: id, Sandboxed: true}, nil
	}
	if rec, out := call(t, s, "tok", "publish", `{"sessionId":"boxed","type":"pdf","contentBase64":"`+pdf("v1")+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("pdf from a sandbox=%d %v", rec.Code, out)
	}
}

func TestPublishSucceedsWhenTranscriptDisappears(t *testing.T) {
	s, _, _ := newService(t)
	rec, out := call(t, s, "tok", "publish", `{"sessionId":"gone","content":"<p>saved once</p>"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish=%d %v", rec.Code, out)
	}
	data, _, err := s.Content(context.Background(), out["artifactId"].(string), out["revision"].(string))
	if err != nil || string(data) != "<p>saved once</p>" {
		t.Fatalf("saved content=%q err=%v", data, err)
	}
}

func TestScriptArtifactOwnership(t *testing.T) {
	s, ss, _ := newService(t)
	owner := PaddlerOwner("briefing", 1)
	s.opts.ResolvePublisher = func(id string) (Publisher, error) {
		switch id {
		case "run-first", "run-next":
			return Publisher{Owner: owner}, nil
		case "recreated-paddler":
			return Publisher{Owner: PaddlerOwner("briefing", 2), Transcript: id}, nil
		default:
			return Publisher{Transcript: id}, nil
		}
	}
	ctx := context.Background()
	first, err := s.Publish(ctx, PublishRequest{SessionID: "run-first", Content: "<p>first</p>"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"plain-session", "recreated-paddler"} {
		if _, err := s.Publish(ctx, PublishRequest{SessionID: id, ArtifactID: first.ArtifactID, Content: "overwrite"}); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s overwrite: %v", id, err)
		}
	}
	next, err := s.Publish(ctx, PublishRequest{SessionID: "run-next", ArtifactID: first.ArtifactID, Content: "<p>next</p>"})
	if err != nil {
		t.Fatal(err)
	}
	latest, err := s.Latest(ctx, first.ArtifactID)
	if err != nil || latest.Revision != next.Revision || latest.PaddlerOwner != owner || len(ss.events) != 0 {
		t.Fatalf("latest=%+v err=%v events=%v", latest, err, ss.events)
	}
}

func TestSandboxedSessionsAreHeldToTheirPaddler(t *testing.T) {
	s, _, _ := newService(t)
	s.opts.ResolvePublisher = func(id string) (Publisher, error) {
		switch id {
		case "boxed", "boxed-2":
			return Publisher{Owner: PaddlerOwner("support", 1), Transcript: id, Sandboxed: true}, nil
		case "renamed":
			return Publisher{Owner: PaddlerOwner("helpdesk", 1), FormerOwners: []string{PaddlerOwner("support", 1)}, Sandboxed: true}, nil
		case "support-script":
			return Publisher{Owner: PaddlerOwner("support", 1)}, nil
		case "boxed-orphan":
			return Publisher{Transcript: id, Sandboxed: true}, nil
		case "archived":
			return Publisher{}, errors.New("invalid: archived")
		case "other-paddler":
			return Publisher{Owner: PaddlerOwner("janus", 1), Transcript: id}, nil
		}
		return Publisher{Transcript: id}, nil
	}
	publish := func(session, extra string) (int, map[string]any) {
		rec, out := call(t, s, "tok", "publish", `{"sessionId":"`+session+`","content":"<p>case</p>"`+extra+`}`)
		return rec.Code, out
	}
	_, plain := publish("plain", "")
	_, janus := publish("other-paddler", "")
	_, boxed := publish("boxed", "")
	ids := map[string]string{"plain": plain["artifactId"].(string), "janus": janus["artifactId"].(string), "boxed": boxed["artifactId"].(string)}
	if boxed["private"] != true || plain["private"] != nil {
		t.Fatalf("boxed=%v plain=%v", boxed, plain)
	}
	// A revision by a session outside the sandbox does not make it public.
	if code, out := publish("support-script", `,"artifactId":"`+ids["boxed"]+`"`); code != 200 || out["private"] != true {
		t.Fatalf("script revision=%d %v", code, out)
	}
	for session, sees := range map[string]string{
		"boxed": "boxed", "boxed-2": "boxed", "renamed": "boxed", "support-script": "plain janus boxed",
		"plain": "plain janus", "other-paddler": "plain janus", "boxed-orphan": "", "archived": "",
	} {
		_, out := call(t, s, "tok", "list", `{"sessionId":"`+session+`"}`)
		listed, _ := json.Marshal(out)
		for name, id := range ids {
			want := strings.Contains(sees, name)
			if got := strings.Contains(string(listed), id); got != want {
				t.Errorf("%s lists %s: %v", session, name, got)
			}
			first := map[string]any{"plain": plain, "janus": janus, "boxed": boxed}[name].(map[string]any)["revision"].(string)
			for _, op := range []string{"read", "revisions"} {
				rec, body := call(t, s, "tok", op, `{"sessionId":"`+session+`","artifactId":"`+id+`","revision":"`+first+`"}`)
				if (rec.Code == 200) != want || !want && (body["content"] != nil || body["revisions"] != nil) {
					t.Errorf("%s %s %s: %d %v", session, op, name, rec.Code, body)
				}
			}
		}
	}
	for session, target := range map[string]string{"boxed": "plain", "boxed-2": "janus", "plain": "boxed", "other-paddler": "boxed"} {
		if code, out := publish(session, `,"artifactId":"`+ids[target]+`"`); code != http.StatusBadRequest {
			t.Errorf("%s revised %s: %d %v", session, target, code, out)
		}
	}
	if code, _ := publish("boxed-orphan", ""); code != http.StatusBadRequest {
		t.Errorf("a sandboxed session without a paddler published: %d", code)
	}
	if all, err := s.Gallery(context.Background(), "", 0); err != nil || len(all) != 3 {
		t.Errorf("people see %d artifacts, %v", len(all), err)
	}
}

func TestConfine(t *testing.T) {
	once, err := confine([]byte("<!doctype html><h1 style=\"color:red\">x</h1>&lt;script>"))
	if err != nil || !strings.HasPrefix(string(once), confinedHead) {
		t.Fatalf("confined=%q err=%v", once, err)
	}
	if twice, err := confine(once); err != nil || string(twice) != string(once) {
		t.Fatalf("read back and published=%q err=%v", twice, err)
	}
	for _, bad := range []string{
		"<SCRIPT>fetch('//x')</SCRIPT>", "<svg><script href=x></svg>", "<Link rel=dns-prefetch href=//secret.example>",
		`<meta name=">" HTTP-EQUIV=refresh content="0;url=https://x/?secret">`, " " + confinedHead,
	} {
		if _, err := confine([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestImportLegacyGivesOldArtifactsOneRevision(t *testing.T) {
	s, _, _ := newService(t)
	ctx := context.Background()
	sha := strings.Repeat("ab", 32)
	payload := `{"kind":"artifact","artifactId":"` + sha + `","type":"html","title":"Old","filename":"old.html","mimeType":"text/html","size":8,"createdAt":5000}`
	events := []LegacyEvent{{SessionID: "s1", Payload: []byte(payload)}, {SessionID: "s2", Payload: []byte(payload)}}
	read := func(sessionID, assetID string) ([]byte, error) { return []byte("<p>old</p>"), nil }
	s.ImportLegacy(ctx, events, read)
	s.ImportLegacy(ctx, events, read) // idempotent
	revs, err := s.Revisions(ctx, sha)
	if err != nil || len(revs) != 1 || revs[0].SessionID != "s1" || revs[0].Title != "Old" || revs[0].CreatedAt != 5000 {
		t.Fatalf("revs=%#v err=%v", revs, err)
	}
	updated, err := s.Publish(ctx, PublishRequest{SessionID: "s3", ArtifactID: sha, Content: "<p>new</p>"})
	if err != nil || updated.RevisionNumber != 2 {
		t.Fatalf("updated=%#v err=%v", updated, err)
	}
}

func TestDownloadName(t *testing.T) {
	for _, tc := range []struct{ filename, source, title, artifactType, want string }{
		{"", "", "Q3 report", TypeHTML, "Q3 report.html"},
		{"../../etc/passwd", "", "t", TypeHTML, "etc-passwd.html"},
		{"page.HTM", "", "t", TypeHTML, "page.HTM"},
		{"", "/w/a/b.html", "t", TypeHTML, "b.html"},
		{"", "", "...", TypeHTML, "artifact.html"},
		{"", "/w/a/b.PDF", "t", TypePDF, "b.PDF"},
		{"notes.html", "", "t", TypePDF, "notes.html.pdf"},
	} {
		if got := downloadName(tc.filename, tc.source, tc.title, tc.artifactType); got != tc.want {
			t.Errorf("downloadName(%q,%q,%q)=%q want %q", tc.filename, tc.source, tc.title, got, tc.want)
		}
	}
}
