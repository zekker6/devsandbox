package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAgy_Bindings(t *testing.T) {
	a := &Agy{}
	bindings := a.Bindings("/home/test", "/tmp/sandbox")

	// The CLI home is persistent: a host agy with a keyring leaves no token
	// file to inherit, so a sandbox login and conversations must survive the
	// sandbox. The IDE-shared config dir must never be persistent or writable.
	expected := map[string]BindingCategory{
		"/home/test/.gemini/antigravity-cli": CategoryData,
		"/home/test/.gemini/config":          CategoryConfig,
		"/home/test/.gemini/GEMINI.md":       CategoryConfig,
		"/home/test/.gemini/AGENTS.md":       CategoryConfig,
		"/home/test/.gemini/skills":          CategoryConfig,
	}

	seen := make(map[string]bool)
	for _, b := range bindings {
		want, ok := expected[b.Source]
		if !ok {
			t.Errorf("unexpected binding %s", b.Source)
			continue
		}
		seen[b.Source] = true
		if b.Category != want {
			t.Errorf("%s: want category %q, got %q", b.Source, want, b.Category)
		}
		if !b.Optional {
			t.Errorf("%s: binding should be optional (host path may not exist)", b.Source)
		}
	}

	for src := range expected {
		if !seen[src] {
			t.Errorf("missing binding %s", src)
		}
	}
}

func TestAgy_EnvironmentDisablesAutoUpdate(t *testing.T) {
	env := (&Agy{}).Environment("/home/test", "/tmp/sandbox")
	for _, e := range env {
		if e.Name == "AGY_CLI_DISABLE_AUTO_UPDATE" && e.Value == "true" && !e.FromHost {
			return
		}
	}
	t.Fatalf("AGY_CLI_DISABLE_AUTO_UPDATE=true not set: %+v", env)
}

func TestAgy_AvailableDetectsCLIHome(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	a := &Agy{}

	if a.Available(home) {
		t.Fatal("Available should be false with no agy binary or CLI home")
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !a.Available(home) {
		t.Error("Available should be true once ~/.gemini/antigravity-cli exists")
	}
}

func TestAgy_GeminiDirMountsProfileAtDotGemini(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "work", ".config", "gemini")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agy{}
	a.Configure(GlobalConfig{HomeDir: home}, map[string]any{"gemini_dir": "~/work/.config/gemini"})

	want := map[string]string{
		filepath.Join(profile, "antigravity-cli"): filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(profile, "config"):          filepath.Join(home, ".gemini", "config"),
		filepath.Join(profile, "GEMINI.md"):       filepath.Join(home, ".gemini", "GEMINI.md"),
		filepath.Join(profile, "AGENTS.md"):       filepath.Join(home, ".gemini", "AGENTS.md"),
		filepath.Join(profile, "skills"):          filepath.Join(home, ".gemini", "skills"),
	}
	bindings := a.Bindings(home, t.TempDir())
	if len(bindings) != len(want) {
		t.Fatalf("got %d bindings, want %d: %+v", len(bindings), len(want), bindings)
	}
	for _, b := range bindings {
		dest, ok := want[b.Source]
		if !ok {
			t.Errorf("unexpected source %s", b.Source)
			continue
		}
		if b.Dest != dest {
			t.Errorf("%s: dest %q, want %q", b.Source, b.Dest, dest)
		}
		// Docker and krun put the sandbox home at /home/sandboxuser; without
		// the flag the profile lands where agy never looks.
		if !b.HomeRelativeDest {
			t.Errorf("%s: HomeRelativeDest must be set", b.Source)
		}
	}

	// Configure runs more than once per launch; an empty section must restore
	// the default rather than keep the previous profile.
	a.Configure(GlobalConfig{HomeDir: home}, nil)
	for _, b := range a.Bindings(home, t.TempDir()) {
		if b.Dest != "" || b.HomeRelativeDest {
			t.Errorf("default profile binding %s carries dest %q", b.Source, b.Dest)
		}
	}
}

// A gemini_dir that cannot be used must mount nothing, never fall back to
// ~/.gemini: the profile exists to keep accounts apart.
func TestAgy_UnusableGeminiDirMountsNothing(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, value := range map[string]string{
		"relative":     "work/gemini",
		"missing":      "~/does-not-exist",
		"regular file": file,
	} {
		t.Run(name, func(t *testing.T) {
			a := &Agy{}
			a.Configure(GlobalConfig{HomeDir: home}, map[string]any{"gemini_dir": value})
			if b := a.Bindings(home, t.TempDir()); len(b) != 0 {
				t.Errorf("bindings = %+v, want none", b)
			}
			if issues := a.Check(home).Issues; len(issues) == 0 {
				t.Error("Check reported no issue for an unusable gemini_dir")
			}
		})
	}
}
