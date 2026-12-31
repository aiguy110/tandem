package updater

import (
	"strings"
	"testing"
	"testing/fstest"

	tandem "github.com/aiguy110/tandem"
)

func TestShippedNotesAreValid(t *testing.T) {
	notes, err := LoadNotes(tandem.ReleaseNotes)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) == 0 {
		t.Fatal("no release notes are embedded")
	}
}

func TestNotesSinceOrdersByVersion(t *testing.T) {
	files := fstest.MapFS{}
	for _, tag := range []string{"v0.9.0", "v0.10.0", "v0.10.1", "v0.8.3"} {
		files["docs/releases/"+tag+".md"] = &fstest.MapFile{Data: []byte("---\nreview: suggested\naffects: [scripts]\n---\nText of " + tag + "\n")}
	}
	all, err := LoadNotes(files)
	if err != nil {
		t.Fatal(err)
	}
	for current, want := range map[string]string{
		"v0.8.3":          "v0.9.0 v0.10.0 v0.10.1",
		"v0.9.0.f1817c0c": "v0.10.0 v0.10.1",
		"v0.10.1":         "",
	} {
		newer, err := NotesSince(all, current)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, notes := range newer {
			got = append(got, notes.Version)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("NotesSince(%s) = %v, want %s", current, got, want)
		}
	}
	if _, err := NotesSince(all, "dev"); err == nil {
		t.Error("NotesSince accepted a version without a release")
	}
}

func TestLoadNotesRejectsMistakes(t *testing.T) {
	for name, data := range map[string]string{
		"no header":               "Text\n",
		"unclosed header":         "---\nreview: none\nText\n",
		"unknown review":          "---\nreview: maybe\n---\nText\n",
		"unknown field":           "---\nreveiw: suggested\n---\nText\n",
		"unknown area":            "---\naffects: [ui]\n---\nText\n",
		"suggested without areas": "---\nreview: suggested\n---\nText\n",
		"no text":                 "---\nreview: none\n---\n\n",
	} {
		files := fstest.MapFS{"docs/releases/v1.0.0.md": {Data: []byte(data)}}
		if _, err := LoadNotes(files); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := LoadNotes(fstest.MapFS{"docs/releases/v1.0.md": {Data: []byte("---\nreview: none\n---\nText\n")}}); err == nil {
		t.Error("accepted a file name that is not a version")
	}
}
