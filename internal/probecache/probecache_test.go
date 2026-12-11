package probecache

import (
	"os"
	"path/filepath"
	"testing"
)

type testKey struct {
	BootID string `json:"boot_id"`
	Value  string `json:"value"`
}

func TestStoreThenHit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "probe.json")
	key := testKey{BootID: "boot-1", Value: "a"}

	if Hit(path, key) {
		t.Fatal("Hit on a missing file")
	}
	Store(path, key)
	if !Hit(path, key) {
		t.Fatal("no Hit after Store with the same key")
	}
	if Hit(path, testKey{BootID: "boot-1", Value: "b"}) {
		t.Fatal("Hit with a different key")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestSweepRemovesOtherBootsOnly(t *testing.T) {
	dir := t.TempDir()
	Store(filepath.Join(dir, "current.json"), testKey{BootID: "boot-now"})
	Store(filepath.Join(dir, "old.json"), testKey{BootID: "boot-old"})
	if err := os.WriteFile(filepath.Join(dir, "garbage.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := sweep(dir, "boot-now")
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 2 {
		t.Errorf("removed = %d, want 2", n)
	}
	for name, want := range map[string]bool{"current.json": true, "old.json": false, "garbage.json": false, "other.txt": true} {
		_, err := os.Stat(filepath.Join(dir, name))
		if got := err == nil; got != want {
			t.Errorf("%s exists = %v, want %v", name, got, want)
		}
	}
}

func TestSweepUnknownBootRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	Store(filepath.Join(dir, "old.json"), testKey{BootID: "boot-old"})
	if n, err := sweep(dir, ""); err != nil || n != 0 {
		t.Fatalf("sweep = (%d, %v), want (0, nil)", n, err)
	}
}

func TestSweepMissingDir(t *testing.T) {
	if n, err := sweep(filepath.Join(t.TempDir(), "absent"), "boot"); err != nil || n != 0 {
		t.Fatalf("sweep = (%d, %v), want (0, nil)", n, err)
	}
}

func TestDirHonoursXDGStateHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	if got, want := Dir("/home/u"), "/state/devsandbox/probe-cache"; got != want {
		t.Errorf("Dir = %q, want %q", got, want)
	}
	t.Setenv("XDG_STATE_HOME", "")
	if got, want := Dir("/home/u"), "/home/u/.local/state/devsandbox/probe-cache"; got != want {
		t.Errorf("Dir = %q, want %q", got, want)
	}
}
