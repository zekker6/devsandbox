package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNixOSStorePaths(t *testing.T) {
	if ok, err := hasNixOSSystemProfile(os.Stat); err != nil {
		t.Fatal(err)
	} else if !ok {
		t.Skip("requires a NixOS system profile")
	}

	home := t.TempDir()
	bash, err := filepath.EvalSymlinks(nixOSSystemProfile + "/bin/bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(filepath.Dir(bash)), filepath.Join(home, ".nix-profile")); err != nil {
		t.Fatal(err)
	}
	b := NewBuilder(&Config{HomeDir: home}).AddSystemBindings().AddEnvironment()
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(b.nixUserBins, filepath.Dir(bash)) {
		t.Errorf("missing Bash profile: %v", b.nixUserBins)
	}
	args := b.Build()
	i := slices.Index(args, "/etc/zoneinfo")
	if i < 2 || args[i-2] != "--symlink" {
		t.Fatal("missing zoneinfo link")
	}
	if _, err := os.Stat(filepath.Join(args[i-1], "America/New_York")); err != nil {
		t.Fatal(err)
	}
}

func TestNixOSUserProfiles(t *testing.T) {
	t.Setenv("USER", "alice")
	t.Setenv("XDG_STATE_HOME", "/state")
	const home = "/home/alice"
	const userBin = "/nix/store/abc-profile/bin"
	const packages = "/nix/store/def-user-environment/bin"
	cfg := &Config{HomeDir: home, Shell: ShellFish, ShellPath: home + "/.nix-profile/bin/fish"}
	b := NewBuilder(cfg)
	b.nixOS = true
	b.addNixOSPaths(func(path string) (string, error) {
		switch path {
		case home + "/.nix-profile/bin", home + "/.local/state/nix/profile/bin":
			return userBin, nil
		case "/state/nix/profile/bin":
			return "/nix/store/xyz-xdg/bin", nil
		case "/etc/profiles/per-user/alice/bin":
			return packages, nil
		default:
			return "", os.ErrNotExist
		}
	})
	b.AddEnvironment()
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}
	want := home + "/.local/share/mise/shims:" + home + "/.local/bin:" + userBin + ":/nix/store/xyz-xdg/bin:" + packages + ":/run/current-system/sw/bin:/usr/local/bin:/usr/bin:/bin"
	args := b.Build()
	if i := slices.Index(args, "PATH"); i < 1 || args[i+1] != want {
		t.Fatalf("want PATH %s, got %v", want, args)
	}
	if got := BuildShellCommand(cfg, nil)[0]; got != userBin+"/fish" || !slices.Contains(args, got) {
		t.Errorf("shell command and SHELL must use the store path: %s, %v", got, args)
	}
	if len(b.mounts) != 0 {
		t.Errorf("user profiles must not add mounts: %v", b.mounts)
	}
}

func TestNixOSZoneinfo(t *testing.T) {
	const zone = "/nix/store/abc-tzdata/share/zoneinfo"
	b := NewBuilder(&Config{HomeDir: t.TempDir(), EnvVars: map[string]string{"TZDIR": "/custom"}})
	b.nixOS = true
	b.addNixOSPaths(func(path string) (string, error) {
		if path == "/etc/zoneinfo" {
			return zone, nil
		}
		return "", os.ErrNotExist
	})
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"--symlink", zone, "/etc/zoneinfo", "--setenv", "TZDIR", "/etc/zoneinfo", "--setenv", "PYTHONTZPATH", "/etc/zoneinfo", "--setenv", "ZONEINFO", "/etc/zoneinfo"}
	if !slices.Equal(b.Build(), want) {
		t.Fatalf("zoneinfo args = %v, want %v", b.Build(), want)
	}
	args := b.AddEnvironment().Build()
	if args[slices.Index(args, "TZDIR")+1] != "/custom" {
		t.Error("explicit TZDIR did not override the NixOS default")
	}
}

func TestNixOSPathsRejectUnusableTargets(t *testing.T) {
	for _, tc := range []struct {
		path, target string
		err          error
	}{
		{path: "/etc/zoneinfo", err: os.ErrNotExist},
		{path: "/etc/zoneinfo", err: os.ErrPermission},
		{path: "/etc/zoneinfo", target: "/opt/zones"},
		{path: "/home/alice/.nix-profile/bin", target: "/nix/store-other/bin"},
		{path: "/home/alice/.nix-profile/bin", target: "/nix/store/pkg/bin:/outside"},
		{path: "/home/alice/.nix-profile/bin", err: os.ErrPermission},
	} {
		b := NewBuilder(&Config{HomeDir: "/home/alice"})
		b.nixOS = true
		b.addNixOSPaths(func(path string) (string, error) {
			if path == tc.path {
				return tc.target, tc.err
			}
			return "", os.ErrNotExist
		})
		if errors.Is(tc.err, os.ErrPermission) {
			if !errors.Is(b.Err(), tc.err) || !strings.Contains(b.Err().Error(), tc.path) {
				t.Errorf("expected error naming %s, got %v", tc.path, b.Err())
			}
		} else if err := b.Err(); err != nil {
			t.Error(err)
		}
		if len(b.Build()) != 0 || len(b.nixUserBins) != 0 {
			t.Errorf("unexpected paths for %+v: %v %v", tc, b.Build(), b.nixUserBins)
		}
	}
}
