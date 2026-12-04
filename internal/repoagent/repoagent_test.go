package repoagent

import (
	"reflect"
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

func TestParse(t *testing.T) {
	text := "ask @repo-agent:bifrost/tandem:fast-claude/reviewer. then (@repo-agent:local/oss.tandem) and x@repo-agent:h/r, @repo-agent:h/ and `@repo-agent:<host>/<repo>`"
	got := Parse(text)
	want := []Token{
		{Raw: "@repo-agent:bifrost/tandem:fast-claude/reviewer", Host: "bifrost", Repo: "tandem", Profile: "fast-claude", Name: "reviewer"},
		{Raw: "@repo-agent:local/oss.tandem", Host: "local", Repo: "oss.tandem"},
	}
	if len(got) != len(want) {
		t.Fatalf("Parse = %+v", got)
	}
	for i := range want {
		g := got[i]
		if text[g.Start:g.End] != g.Raw {
			t.Fatalf("token %d offsets %d:%d do not cover %q", i, g.Start, g.End, g.Raw)
		}
		g.Start, g.End = 0, 0
		if g != want[i] {
			t.Fatalf("token %d = %+v, want %+v", i, g, want[i])
		}
	}
	if Contains("no reference @repo-agent: here") || !Contains("@repo-agent:h/r") {
		t.Fatal("Contains")
	}
}

func TestProfileSlugs(t *testing.T) {
	got := ProfileSlugs([]store.Profile{
		{ID: "prof-abcdef", Name: "Fast Claude"},
		{ID: "prof-1234zz", Name: "fast  claude!"},
		{ID: "prof-x", Name: "Codex · high"},
		{ID: "prof-y", Name: "***"},
	})
	want := map[string]string{"prof-abcdef": "fast-claude-abcd", "prof-1234zz": "fast-claude-1234", "prof-x": "codex-high", "prof-y": "profile"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ProfileSlugs = %v", got)
	}
}

func TestRepoSlugs(t *testing.T) {
	got := RepoSlugs([]string{"/home/u/Projects/tandem", "/home/u/Projects/oss/tandem", "/home/u/Projects/site.io", "/a/x/lib", "/b/x/lib"})
	want := map[string]string{
		"/home/u/Projects/tandem":     "Projects.tandem",
		"/home/u/Projects/oss/tandem": "oss.tandem",
		"/home/u/Projects/site.io":    "site-io",
		"/a/x/lib":                    "a.x.lib",
		"/b/x/lib":                    "b.x.lib",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RepoSlugs = %v", got)
	}
}
