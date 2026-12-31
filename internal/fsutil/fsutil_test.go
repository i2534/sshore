package fsutil

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteBytesAtomicAndCleanupOnFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "data.txt")
	if err := WriteBytesAtomic(target, []byte("one"), 0o600); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := WriteBytesAtomic(target, []byte("two"), 0o600); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "two" {
		t.Fatalf("got %q, err=%v", got, err)
	}

	dirTarget := filepath.Join(dir, "is-dir")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteBytesAtomic(dirTarget, []byte("x"), 0o600); err == nil {
		t.Fatal("expected error renaming onto directory")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "sub" && e.Name() != "is-dir" {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestIsVolumeRoot(t *testing.T) {
	roots := []string{"/", "///", "C:", `C:\`, "D:/", `\\server\share`, `//server/share/`, `\\?\C:\`, `\\.\pipe`}
	for _, r := range roots {
		if !IsVolumeRoot(r) {
			t.Errorf("expected IsVolumeRoot(%q) = true", r)
		}
	}
	nonRoots := []string{"", "/tmp", `C:\Users`, `\\server\share\dir`, `\\?\C:\foo`}
	for _, p := range nonRoots {
		if IsVolumeRoot(p) {
			t.Errorf("expected IsVolumeRoot(%q) = false", p)
		}
	}
}

func TestBackoffDelay(t *testing.T) {
	want := []time.Duration{
		time.Second, time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for attempt, w := range want {
		if got := BackoffDelay(attempt); got != w {
			t.Errorf("BackoffDelay(%d) = %v, want %v", attempt, got, w)
		}
	}
}
