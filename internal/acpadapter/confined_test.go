//go:build unix

package acpadapter

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenConfinedStaysInside(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret")
	for file := range map[string]bool{secret: true, filepath.Join(root, "image.png"): true} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openConfined(root, filepath.Join(root, "image.png"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, path := range []string{secret, filepath.Join(root, "link"), filepath.Join(root, "fifo"), filepath.Join(root, "..", filepath.Base(outside), "secret")} {
		if f, err := openConfined(root, path); err == nil {
			f.Close()
			t.Errorf("opened %s", path)
		}
	}
}
