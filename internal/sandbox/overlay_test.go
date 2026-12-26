package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"devsandbox/internal/overlay"
)

func TestCreateOverlayDirs(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	upper, work, err := createOverlayDirs(sandboxRoot, "/home/user/.local/share/mise", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check directories were created
	if _, err := os.Stat(upper); err != nil {
		t.Errorf("upper dir not created: %v", err)
	}
	if _, err := os.Stat(work); err != nil {
		t.Errorf("work dir not created: %v", err)
	}

	// Check path structure
	expectedBase := filepath.Join(sandboxRoot, "overlay", "home_user_.local_share_mise")
	if upper != filepath.Join(expectedBase, "upper") {
		t.Errorf("unexpected upper path: %s", upper)
	}
	if work != filepath.Join(expectedBase, "work") {
		t.Errorf("unexpected work path: %s", work)
	}
}

func TestCreateOverlayDirs_WithSubdir(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	upper, work, err := createOverlayDirs(sandboxRoot, "/opt/tools", "custom", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedBase := filepath.Join(sandboxRoot, "overlay", "custom", "opt_tools")
	if upper != filepath.Join(expectedBase, "upper") {
		t.Errorf("unexpected upper path: %s", upper)
	}
	if work != filepath.Join(expectedBase, "work") {
		t.Errorf("unexpected work path: %s", work)
	}
}

func TestCreateOverlayDirs_InvalidPath(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	// Relative paths should be rejected
	_, _, err := createOverlayDirs(sandboxRoot, "relative/path", "", "")
	if err == nil {
		t.Error("expected error for relative path")
	}

	// Relative path with traversal should be rejected (not absolute)
	_, _, err = createOverlayDirs(sandboxRoot, "../../../etc/passwd", "", "")
	if err == nil {
		t.Error("expected error for relative path with traversal")
	}
}

func TestCreateOverlayDirs_PathTraversalRejected(t *testing.T) {
	// Absolute paths with ".." segments are now rejected — SafePath rejects them
	// before filepath.Clean can silently resolve them.
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	_, _, err := createOverlayDirs(sandboxRoot, "/path/with/../traversal", "", "")
	if err == nil {
		t.Error("expected error for path containing '..' segment")
	}
}

func TestCreateOverlayDirs_DoubleDotInFilename(t *testing.T) {
	// Filenames containing ".." as a substring (e.g., "..cache") are valid
	// and should not be rejected by path traversal checks.
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	_, _, err := createOverlayDirs(sandboxRoot, "/var/log/..cache", "", "")
	if err != nil {
		t.Errorf("path with '..' in filename should be allowed, got: %v", err)
	}

	_, _, err = createOverlayDirs(sandboxRoot, "/opt/..hidden-dir/data", "", "")
	if err != nil {
		t.Errorf("path with '..' prefix in dirname should be allowed, got: %v", err)
	}
}

func TestCreateOverlayDirs_WithSessionID(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	upper, work, err := createOverlayDirs(sandboxRoot, "/home/user/.cache/mise", "", "abc12345")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedBase := filepath.Join(sandboxRoot, "overlay", "sessions", "abc12345", "home_user_.cache_mise")
	if upper != filepath.Join(expectedBase, "upper") {
		t.Errorf("unexpected upper path: %s, expected: %s", upper, filepath.Join(expectedBase, "upper"))
	}
	if work != filepath.Join(expectedBase, "work") {
		t.Errorf("unexpected work path: %s, expected: %s", work, filepath.Join(expectedBase, "work"))
	}
}

func TestCreateOverlayDirs_EmptySessionID(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	upper, _, err := createOverlayDirs(sandboxRoot, "/home/user/.cache/mise", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedBase := filepath.Join(sandboxRoot, "overlay", "home_user_.cache_mise")
	if upper != filepath.Join(expectedBase, "upper") {
		t.Errorf("unexpected upper path: %s, expected: %s", upper, filepath.Join(expectedBase, "upper"))
	}
}

func TestCreateOverlayDirs_SessionWithSubdir(t *testing.T) {
	tmpDir := t.TempDir()
	sandboxRoot := filepath.Join(tmpDir, "sandbox")

	upper, _, err := createOverlayDirs(sandboxRoot, "/opt/tools", "custom", "abc12345")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedBase := filepath.Join(sandboxRoot, "overlay", "sessions", "abc12345", "custom", "opt_tools")
	if upper != filepath.Join(expectedBase, "upper") {
		t.Errorf("unexpected upper path: %s, expected: %s", upper, filepath.Join(expectedBase, "upper"))
	}
}

// A sandbox created before overlay state left the sandbox home could write its
// own overlay tree, so a symlink planted there must never become an upper dir.
func TestCreateOverlayDirs_RefusesSymlink(t *testing.T) {
	const dest = "/home/user/.cache/mise"
	const safe = "home_user_.cache_mise"

	tests := []struct {
		name string
		link []string // path of the planted symlink, relative to the sandbox root
	}{
		{name: "upper", link: []string{"overlay", safe, "upper"}},
		{name: "work", link: []string{"overlay", safe, "work"}},
		{name: "overlay tree for the destination", link: []string{"overlay", safe}},
		{name: "overlay directory", link: []string{"overlay"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxRoot := filepath.Join(t.TempDir(), "sandbox")
			outside := t.TempDir()
			link := filepath.Join(append([]string{sandboxRoot}, tt.link...)...)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}

			if _, _, err := createOverlayDirs(sandboxRoot, dest, "", ""); err == nil {
				t.Fatal("createOverlayDirs accepted a symlink in the overlay tree")
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Errorf("symlink target was written: %v %v", entries, err)
			}
		})
	}
}

func TestMigrateLegacyOverlayDir(t *testing.T) {
	marker := filepath.Join("home_user_.cache_mise", "upper", "marker")

	tests := []struct {
		name    string
		prepare func(t *testing.T, root string)
		want    LegacyOverlay
		check   func(t *testing.T, root string)
	}{
		{name: "nothing to move"},
		{
			name: "moves the legacy tree",
			prepare: func(t *testing.T, root string) {
				writeTestFile(t, filepath.Join(SandboxHomePath(root), "overlay", marker))
			},
			want: LegacyOverlayMoved,
			check: func(t *testing.T, root string) {
				if _, err := os.Stat(filepath.Join(OverlayDir(root), marker)); err != nil {
					t.Errorf("state was not moved: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(SandboxHomePath(root), "overlay")); !os.IsNotExist(err) {
					t.Errorf("legacy tree still exists: %v", err)
				}
			},
		},
		{
			// After the first move the sandbox can create ~/overlay again. It
			// must not replace the state the host now owns.
			name: "leaves a later directory in the sandbox home alone",
			prepare: func(t *testing.T, root string) {
				writeTestFile(t, filepath.Join(OverlayDir(root), marker))
				writeTestFile(t, filepath.Join(SandboxHomePath(root), "overlay", "planted"))
			},
			check: func(t *testing.T, root string) {
				if _, err := os.Stat(filepath.Join(OverlayDir(root), "planted")); !os.IsNotExist(err) {
					t.Errorf("sandbox-created directory was moved in: %v", err)
				}
			},
		},
		{
			// A sandbox that never had a persistent overlay has no legacy tree.
			// The first launch still has to end the look at the home, or a
			// directory the workload makes as ~/overlay is moved out of it on
			// the launch after.
			name: "a directory made after the first launch stays in the home",
			prepare: func(t *testing.T, root string) {
				if _, err := MigrateLegacyOverlayDir(root); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(SandboxHomePath(root), "overlay", "mine"))
			},
			check: func(t *testing.T, root string) {
				if _, err := os.Stat(filepath.Join(SandboxHomePath(root), "overlay", "mine")); err != nil {
					t.Errorf("the workload's directory was taken out of the home: %v", err)
				}
			},
		},
		{
			// Not followed, and not an error either: one planted link must not
			// stop every later launch.
			name: "leaves a symlink where it is",
			prepare: func(t *testing.T, root string) {
				if err := os.MkdirAll(SandboxHomePath(root), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Join(SandboxHomePath(root), "overlay")); err != nil {
					t.Fatal(err)
				}
			},
			want: LegacyOverlayNotDir,
			check: func(t *testing.T, root string) {
				if fi, err := os.Lstat(filepath.Join(SandboxHomePath(root), "overlay")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("the symlink in the home was touched: %v", err)
				}
				// Reported once: the launch after does not look again.
				if got, err := MigrateLegacyOverlayDir(root); err != nil || got != LegacyOverlayNone {
					t.Errorf("second call = %v, %v, want LegacyOverlayNone", got, err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "sandbox")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(t, root)
			}

			got, err := MigrateLegacyOverlayDir(root)
			if err != nil {
				t.Fatalf("MigrateLegacyOverlayDir: %v", err)
			}
			if got != tt.want {
				t.Errorf("result = %v, want %v", got, tt.want)
			}
			// Whatever was found, the tree is a real directory afterwards.
			if fi, err := os.Lstat(OverlayDir(root)); err != nil || !fi.IsDir() {
				t.Errorf("OverlayDir is not a directory after the call: %v", err)
			}
			if tt.check != nil {
				tt.check(t, root)
			}
		})
	}
}

// internal/overlay cannot import this package, so it spells the legacy tree
// location itself. overlay migrate reads through that spelling.
func TestLegacyOverlayTree_MatchesLocator(t *testing.T) {
	root := "/base/project-0123abcd"
	want := filepath.Join(SandboxHomePath(root), overlayDirName)
	if got := filepath.Join(root, overlay.LegacyTreeRel); got != want {
		t.Errorf("overlay.LegacyTreeRel resolves to %s, want %s", got, want)
	}
	if got := filepath.Join(root, overlayDirName); got != OverlayDir(root) {
		t.Errorf("OverlayDir = %s, want %s", OverlayDir(root), got)
	}
}

func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}
