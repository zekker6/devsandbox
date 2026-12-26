package overlay

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocateUppers_PrimaryOnly(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := filepath.Join(sandboxRoot, "overlay", "home_zekker_.claude_projects", "upper")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}

	sources, err := LocateUppers(sandboxRoot, "/home/zekker/.claude/projects", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("want 1 source, got %d: %+v", len(sources), sources)
	}
	if sources[0].Kind != UpperPrimary {
		t.Errorf("want UpperPrimary, got %v", sources[0].Kind)
	}
	if sources[0].Path != primary {
		t.Errorf("want %q, got %q", primary, sources[0].Path)
	}
}

func TestLocateUppers_PrimaryAndSessions_MtimeOrder(t *testing.T) {
	sandboxRoot := t.TempDir()
	safe := "home_zekker_.claude_projects"

	primary := filepath.Join(sandboxRoot, "overlay", safe, "upper")
	sessA := filepath.Join(sandboxRoot, "overlay", "sessions", "aaa", safe, "upper")
	sessB := filepath.Join(sandboxRoot, "overlay", "sessions", "bbb", safe, "upper")
	for _, p := range []string{primary, sessA, sessB} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Set session dir mtimes so bbb is newer than aaa.
	older := time.Now().Add(-1 * time.Hour)
	newer := time.Now()
	if err := os.Chtimes(filepath.Dir(sessA), older, older); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Dir(sessB), newer, newer); err != nil {
		t.Fatal(err)
	}

	sources, err := LocateUppers(sandboxRoot, "/home/zekker/.claude/projects", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 3 {
		t.Fatalf("want 3 sources, got %d", len(sources))
	}
	if sources[0].Kind != UpperPrimary {
		t.Errorf("first must be primary, got %v", sources[0].Kind)
	}
	if sources[1].Path != sessA || sources[2].Path != sessB {
		t.Errorf("session order wrong: got %q then %q", sources[1].Path, sources[2].Path)
	}
}

func TestLocateUppers_PrimaryOnlyFlag(t *testing.T) {
	sandboxRoot := t.TempDir()
	safe := "home_x"
	if err := os.MkdirAll(filepath.Join(sandboxRoot, "overlay", safe, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sandboxRoot, "overlay", "sessions", "s1", safe, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}

	sources, err := LocateUppers(sandboxRoot, "/home/x", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Kind != UpperPrimary {
		t.Fatalf("--primary-only should yield exactly primary, got %+v", sources)
	}
}

func TestLocateUppers_NoUppers(t *testing.T) {
	sandboxRoot := t.TempDir()
	sources, err := LocateUppers(sandboxRoot, "/home/never/created", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 0 {
		t.Fatalf("want empty, got %+v", sources)
	}
}

func TestLocateUppers_RefusesSymlink(t *testing.T) {
	const safe = "home_x"

	tests := []struct {
		name string
		link []string // path of the planted symlink, relative to the sandbox root
	}{
		{name: "primary upper", link: []string{"overlay", safe, "upper"}},
		{name: "overlay directory", link: []string{"overlay"}},
		{name: "session upper", link: []string{"overlay", "sessions", "s1", safe, "upper"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxRoot := t.TempDir()
			outside := t.TempDir()
			// The target holds the layout the locator looks for, so a followed
			// link would report an upper directory.
			if err := os.MkdirAll(filepath.Join(outside, safe, "upper"), 0o755); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(append([]string{sandboxRoot}, tt.link...)...)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}

			sources, err := LocateUppers(sandboxRoot, "/home/x", false)
			if err == nil {
				t.Fatalf("LocateUppers followed a symlink: %+v", sources)
			}
		})
	}
}

// A sandbox no launch has touched since the tree left the sandbox home is read
// where it is. Once the new tree exists, the home is never read again.
func TestLocateUppers_LegacyTree(t *testing.T) {
	const hostPath = "/home/x"
	legacyUpper := filepath.Join(LegacyTreeRel, "home_x", "upper")

	t.Run("read until a launch moves it", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		want := filepath.Join(sandboxRoot, legacyUpper)
		if err := os.MkdirAll(want, 0o755); err != nil {
			t.Fatal(err)
		}
		sources, err := LocateUppers(sandboxRoot, hostPath, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 1 || sources[0].Path != want {
			t.Errorf("sources = %+v, want %s", sources, want)
		}
	})

	t.Run("ignored once the new tree exists", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		for _, d := range []string{filepath.Join(sandboxRoot, legacyUpper), filepath.Join(sandboxRoot, treeName)} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		sources, err := LocateUppers(sandboxRoot, hostPath, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 0 {
			t.Errorf("read the sandbox home after the move: %+v", sources)
		}
	})

	t.Run("a symlink there is not followed", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "home_x", "upper"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(sandboxRoot, LegacyTreeRel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(sandboxRoot, LegacyTreeRel)); err != nil {
			t.Fatal(err)
		}
		sources, err := LocateUppers(sandboxRoot, hostPath, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 0 {
			t.Errorf("followed the symlink: %+v", sources)
		}
	})
}
