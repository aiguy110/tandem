package paddler

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/workspace"
)

func TestUpdateSettingsKeepsTheRestOfTheCharterFile(t *testing.T) {
	svc, _ := testService(t)
	createRelease(t, svc, persistent, "durable\n")
	charter := "\n# Charter\n\n---\nKeep: this\n"
	text := "---\n# who it is\nname: Release\nprofile: old # was fast\npermissionMode: plan\nwake:\n  schedules:\n    # weekdays\n    - {name: morning, cron: '0 9 * * 1-5', note: Sweep}\n---\n" + charter
	if err := svc.Update(t.Context(), "release", &text, nil); err != nil {
		t.Fatal(err)
	}
	repo := tempRepo(t, filepath.Join(t.TempDir(), "app"))
	browser := "123"
	if err := svc.UpdateSettings(t.Context(), "release", Settings{DefaultRepo: &repo, Browser: &browser,
		Launch: &LaunchSettings{Agent: "claude", Profile: agentadapter.ProfileSpec{Model: "opus"}}}); err != nil {
		t.Fatal(err)
	}
	read := func() (string, Manifest) {
		t.Helper()
		f, err := svc.Files(t.Context(), "release")
		if err != nil {
			t.Fatal(err)
		}
		if f.MemoryMd != "durable\n" {
			t.Fatalf("memory = %q", f.MemoryMd)
		}
		m, err := Parse("release", f.PaddlerMd)
		if err != nil {
			t.Fatal(err)
		}
		return f.PaddlerMd, m
	}
	got, m := read()
	if m.Profile != "prof-claude-opus" || m.PermissionMode != "" || m.DefaultRepo != repo || m.Browser != "123" ||
		m.Name != "Release" || m.Charter != charter || len(m.WakeSpec.Schedules) != 1 {
		t.Fatalf("manifest = %+v", m)
	}
	if !strings.Contains(got, "# who it is") || !strings.Contains(got, "# weekdays") || strings.Contains(got, "was fast") {
		t.Fatalf("comments in %s", got)
	}

	// Clearing goes back to the fallbacks and leaves fields not named alone.
	empty := ""
	if err := svc.UpdateSettings(t.Context(), "release", Settings{DefaultRepo: &empty, Launch: &LaunchSettings{}}); err != nil {
		t.Fatal(err)
	}
	if _, m = read(); m.DefaultRepo != "" || m.Profile != "" || m.Browser != "123" {
		t.Fatalf("cleared manifest = %+v", m)
	}

	before, _ := read()
	notRepo := t.TempDir()
	for _, bad := range []Settings{{}, {DefaultRepo: &notRepo}, {Launch: &LaunchSettings{Agent: "gone"}}} {
		if err := svc.UpdateSettings(t.Context(), "release", bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if after, _ := read(); after != before {
		t.Fatalf("a refused change was written: %s", after)
	}
}

func TestSetFrontmatterStartsFromAnEmptyHeader(t *testing.T) {
	got, err := setFrontmatter("---\n---\nCharter", []frontmatterField{{"profile", "p1"}, {"browser", ""}})
	if err != nil || got != "---\nprofile: p1\n---\nCharter" {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err = setFrontmatter(got, []frontmatterField{{"profile", ""}}); err != nil || got != "---\n---\nCharter" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestLaunchReplacesThePrimaryWithTheUsersSettings(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, persistent, "")
	old, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	spawning, release := make(chan registry.PaddlerSpawn, 2), make(chan struct{})
	fs.spawn = func(_ context.Context, req registry.PaddlerSpawn) error {
		spawning <- req
		<-release
		return nil
	}
	launch := func(cwd string) <-chan *session.Session {
		out := make(chan *session.Session, 1)
		go func() {
			s, err := svc.Launch(t.Context(), "release", agentadapter.Spec{Adapter: "acp", Agent: "codex", Workspace: workspace.Workspace{Kind: workspace.KindExisting, CWD: cwd}})
			if err != nil {
				t.Error(err)
			}
			out <- s
		}()
		return out
	}
	first := launch("/one")
	if req := take(t, spawning); req.Launch == nil || req.Launch.Workspace.CWD != "/one" || !strings.Contains(req.Paddler.Context, "Charter") {
		t.Fatalf("spawn = %+v", req)
	}
	// A second launch has its own settings, so it does not share the first.
	second := launch("/two")
	close(release)
	a := take(t, first)
	if req := take(t, spawning); req.Launch.Workspace.CWD != "/two" {
		t.Fatalf("second spawn = %+v", req.Launch)
	}
	b := take(t, second)
	row, err := svc.opts.Store.Paddler("release")
	if err != nil || a == b || row.PrimarySession != b.ID || fs.Get(old.ID) != nil || fs.Get(a.ID) != nil {
		t.Fatalf("primary = %+v, %v; sessions %v %v", row, err, a, b)
	}
	if _, err := svc.Launch(t.Context(), "release", agentadapter.Spec{Adapter: "pty"}); err == nil {
		t.Fatal("a direct terminal was accepted")
	}
}

func TestSessionWithOwnSettingsLeavesThePaddlerAlone(t *testing.T) {
	svc, fs := testService(t)
	createRelease(t, svc, persistent, "")
	saved := Settings{Launch: &LaunchSettings{Agent: "claude", Profile: agentadapter.ProfileSpec{Model: "opus"}}}
	if err := svc.UpdateSettings(t.Context(), "release", saved); err != nil {
		t.Fatal(err)
	}
	var spawns []registry.PaddlerSpawn
	fs.spawn = func(_ context.Context, req registry.PaddlerSpawn) error {
		spawns = append(spawns, req)
		return nil
	}
	primary, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	browser := "work"
	o, err := svc.SessionOverrides(Settings{Browser: &browser, Launch: &LaunchSettings{Agent: "codex", Profile: agentadapter.ProfileSpec{Model: "gpt"}}})
	if err != nil {
		t.Fatal(err)
	}
	own, err := svc.SessionWith(t.Context(), "release", "event:qs-1", *o)
	if err != nil {
		t.Fatal(err)
	}
	// A retried delivery finds the session the first attempt started.
	again, err := svc.SessionWith(t.Context(), "release", "event:qs-1", *o)
	if err != nil || again != own || own == primary {
		t.Fatalf("own = %v, again = %v, primary = %v, err = %v", own, again, primary, err)
	}
	if got, err := svc.SessionFor(t.Context(), "release", "event:qs-2"); err != nil || got != primary {
		t.Fatalf("next message went to %v, %v", got, err)
	}
	if len(spawns) != 2 || spawns[0].Profile != "prof-claude-opus" || spawns[0].OneOff ||
		spawns[1].Profile != "prof-codex-gpt" || spawns[1].Browser != "work" || !spawns[1].OneOff {
		t.Fatalf("spawns = %+v", spawns)
	}
	repo := "/elsewhere"
	for _, bad := range []Settings{{}, {DefaultRepo: &repo}, {Launch: &LaunchSettings{Agent: "gone"}}} {
		if _, err := svc.SessionOverrides(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := svc.Action(t.Context(), "release", "pause"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SessionWith(t.Context(), "release", "event:qs-3", *o); !errors.Is(err, messaging.ErrPaddlerPaused) {
		t.Fatalf("paused: %v", err)
	}
}
