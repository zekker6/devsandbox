package isolator

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeRealPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "Dir", "File")
	nativeWrite(t, file, "data")
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "Dir"), link); err != nil {
		t.Fatal(err)
	}
	if got, err := nativeRealPath(filepath.Join(link, "File")); err != nil || got != file {
		t.Fatalf("path through a link = %q, %v; want %q", got, err, file)
	}
	// The spelling is corrected, and the link at the end is not followed.
	if got, err := nativeSpelling(link); err != nil || got != link {
		t.Fatalf("spelling of a link = %q, %v; want %q", got, err, link)
	}
	if _, err := nativeRealPath(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing path: %v", err)
	}
	if _, err := nativeSpelling("Dir/File"); err == nil {
		t.Fatal("a relative path was accepted")
	}
}

// A case-insensitive volume opens "dir/file" for Dir/File. This runs on such a
// volume only, which is the usual one on macOS.
func TestNativeRealPathCorrectsLetterCase(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "Dir", "File")
	nativeWrite(t, file, "data")
	typed := filepath.Join(root, "dir", "FILE")
	if _, err := os.Lstat(typed); err != nil {
		t.Skipf("this volume is case-sensitive: %v", err)
	}
	if got, err := nativeRealPath(typed); err != nil || got != file {
		t.Fatalf("stored spelling = %q, %v; want %q", got, err, file)
	}
}

// Linux has no volume that finds a file under another spelling, so this gives
// nativeStoredName the answer such a volume gives.
func TestNativeStoredName(t *testing.T) {
	dir := t.TempDir()
	nativeWrite(t, filepath.Join(dir, "Readme"), "data")
	// The hard link sorts first. The name that differs in case only must win.
	if err := os.Link(filepath.Join(dir, "Readme"), filepath.Join(dir, "A-link")); err != nil {
		t.Fatal(err)
	}
	nativeWrite(t, filepath.Join(dir, "other"), "other")
	info, err := os.Lstat(filepath.Join(dir, "Readme"))
	if err != nil {
		t.Fatal(err)
	}
	names, err := nativeDirNames(dir, "Readme")
	if err != nil {
		t.Fatal(err)
	}
	for request, want := range map[string]string{
		"Readme": "Readme",
		"README": "Readme",
		// No name differs in case only, as with another Unicode normalization.
		"re\u0301adme": "A-link",
	} {
		if got, err := nativeStoredName(dir, request, info, names); err != nil || got != want {
			t.Errorf("stored name of %q = %q, %v; want %q", request, got, err, want)
		}
	}
	missing, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nativeStoredName(dir, "absent", missing, names); err == nil || !strings.Contains(err.Error(), "has no entry") {
		t.Fatalf("a file that is not in the directory: %v", err)
	}
}

func TestNativeDirNamesReadsAgainOnAMiss(t *testing.T) {
	dir := t.TempDir()
	nativeWrite(t, filepath.Join(dir, "first"), "data")
	if _, err := nativeDirNames(dir, "first"); err != nil {
		t.Fatal(err)
	}
	nativeWrite(t, filepath.Join(dir, "second"), "data")
	names, err := nativeDirNames(dir, "second")
	if err != nil || len(names) != 2 {
		t.Fatalf("listing after a new entry = %q, %v", names, err)
	}
}
