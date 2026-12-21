package uploads

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveDefaultsToScratchOutsideWorkspaceAndAvoidsOverwrite(t *testing.T) {
	root := t.TempDir()
	scratch := SessionDir(t.TempDir(), "faraday-1")
	configured, err := HasConfiguredDirectory(root)
	if err != nil || configured {
		t.Fatalf("HasConfiguredDirectory = %t, %v", configured, err)
	}
	path, err := Save(root, scratch, "report.txt", []byte("first"))
	if err != nil || path != filepath.Join(scratch, "report.txt") {
		t.Fatalf("Save = %q, %v", path, err)
	}
	path, err = Save(root, scratch, "report.txt", []byte("second"))
	if err != nil || path != filepath.Join(scratch, "report (1).txt") {
		t.Fatalf("second Save = %q, %v", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "second" {
		t.Fatalf("saved data = %q, %v", data, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("workspace touched: %v, %v", entries, err)
	}
}

func TestSaveUsesConfiguredDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".tandem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, SettingsPath), []byte(`{"uploads":{"directory":".tandem/uploads"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	configured, err := HasConfiguredDirectory(root)
	if err != nil || !configured {
		t.Fatalf("HasConfiguredDirectory = %t, %v", configured, err)
	}
	path, err := Save(root, SessionDir(t.TempDir(), "s"), "photo.png", []byte("data"))
	if err != nil || path != ".tandem/uploads/photo.png" {
		t.Fatalf("Save = %q, %v", path, err)
	}
}

func TestSaveRejectsEscapingDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".tandem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, SettingsPath), []byte(`{"uploads":{"directory":"../outside"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(root, SessionDir(t.TempDir(), "s"), "file", []byte("data")); err == nil {
		t.Fatal("Save succeeded with escaping directory")
	}
}
