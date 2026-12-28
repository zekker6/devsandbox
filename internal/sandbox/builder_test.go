package sandbox

import (
	"bytes"
	"devsandbox/internal/proxyenv"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"devsandbox/internal/config"
	"devsandbox/internal/notice"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
)

func TestBuilder_BasicArgs(t *testing.T) {
	cfg := &Config{
		HomeDir:     "/home/test",
		ProjectDir:  "/home/test/myproject",
		ProjectName: "myproject",
		SandboxHome: "/home/test/.local/share/devsandbox/myproject/home",
		XDGRuntime:  "/run/user/1000",
	}

	b := NewBuilder(cfg)
	b.ClearEnv().UnsharePID().DieWithParent()

	args := b.Build()
	expected := []string{"--clearenv", "--unshare-pid", "--die-with-parent"}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Builder args = %v, want %v", args, expected)
	}
}

func TestBuilder_Proc_Dev_Tmpfs(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Proc("/proc").Dev("/dev").Tmpfs("/tmp")

	args := b.Build()
	expected := []string{"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Builder args = %v, want %v", args, expected)
	}
}

func TestBuilder_Bindings(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.ROBind("/usr", "/usr").
		Bind("/home/test/project", "/home/test/project").
		Symlink("usr/lib", "/lib").
		Dir("/home/test/.config")

	args := b.Build()
	expected := []string{
		"--ro-bind", "/usr", "/usr",
		"--bind", "/home/test/project", "/home/test/project",
		"--symlink", "usr/lib", "/lib",
		"--dir", "/home/test/.config",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Builder args = %v, want %v", args, expected)
	}
}

func TestBuilder_Network_Chdir(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.ShareNet().Chdir("/home/test/project")

	args := b.Build()
	expected := []string{"--share-net", "--chdir", "/home/test/project"}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Builder args = %v, want %v", args, expected)
	}
}

func TestBuilder_SetEnv(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.SetEnv("HOME", "/home/test").
		SetEnv("USER", "testuser").
		SetEnv("PATH", "/usr/bin:/bin")

	args := b.Build()
	expected := []string{
		"--setenv", "HOME", "/home/test",
		"--setenv", "USER", "testuser",
		"--setenv", "PATH", "/usr/bin:/bin",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Builder args = %v, want %v", args, expected)
	}
}

func TestBuilder_AddBaseArgs(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.AddBaseArgs()

	args := b.Build()

	// Check that base args are present
	expectedPrefix := []string{
		"--clearenv",
		"--unshare-user",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}

	if len(args) < len(expectedPrefix) {
		t.Fatalf("AddBaseArgs() returned too few args: %v", args)
	}

	for i, expected := range expectedPrefix {
		if args[i] != expected {
			t.Errorf("AddBaseArgs()[%d] = %v, want %v", i, args[i], expected)
		}
	}

	// Check that --uid and --gid are present
	hasUID := false
	hasGID := false
	for i, arg := range args {
		if arg == "--uid" && i+1 < len(args) {
			hasUID = true
		}
		if arg == "--gid" && i+1 < len(args) {
			hasGID = true
		}
	}

	if !hasUID {
		t.Error("AddBaseArgs() missing --uid flag")
	}
	if !hasGID {
		t.Error("AddBaseArgs() missing --gid flag")
	}
}

func TestBuilder_NixOSSystemBindings(t *testing.T) {
	t.Setenv("USER", "")
	t.Setenv("XDG_STATE_HOME", "")
	const profile = "/run/current-system/sw"
	const store = "/nix/store"

	for _, tc := range []struct {
		name  string
		nixOS bool
	}{
		{name: "NixOS", nixOS: true},
		{name: "other Linux"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			b := NewBuilder(&Config{HomeDir: home, SandboxHome: home, Shell: ShellFish, ShellPath: profile + "/bin/fish"})
			b.addSystemBindings(func(path string) (os.FileInfo, error) {
				if tc.nixOS && path == profile {
					return os.Stat(home)
				}
				return nil, os.ErrNotExist
			}).AddEnvironment()
			if err := b.Err(); err != nil {
				t.Fatal(err)
			}

			for _, path := range []string{profile, store} {
				i := slices.IndexFunc(b.mounts, func(m mountInfo) bool { return m.dest == path })
				if (i >= 0) != tc.nixOS {
					t.Errorf("mount of %s present = %t, want %t", path, i >= 0, tc.nixOS)
				} else if i >= 0 && (b.mounts[i].source != path || !b.mounts[i].readOnly) {
					t.Errorf("mount of %s is not a read-only bind at the same path: %+v", path, b.mounts[i])
				}
			}
			for _, path := range []string{"/run", "/run/current-system", "/run/wrappers", "/nix"} {
				if slices.ContainsFunc(b.mounts, func(m mountInfo) bool { return m.dest == path }) {
					t.Errorf("unexpected mount of %s", path)
				}
			}

			wantPath := home + "/.local/share/mise/shims:" + home + "/.local/bin:"
			if tc.nixOS {
				wantPath += profile + "/bin:"
			}
			wantPath += "/usr/local/bin:/usr/bin:/bin"
			args := b.Build()
			i := slices.Index(args, "PATH")
			if i < 1 || i+1 >= len(args) || args[i-1] != "--setenv" || args[i+1] != wantPath {
				t.Errorf("missing expected PATH %q in %v", wantPath, args)
			}
		})
	}
}

func TestBuilder_NixOSEtcStatic(t *testing.T) {
	const storeEtc = "/nix/store/abc-etc/etc"
	for _, tc := range []struct {
		name        string
		target      string
		err         error
		wantSymlink bool
		wantErr     string
	}{
		{name: "store target", target: storeEtc, wantSymlink: true},
		{name: "missing", err: os.ErrNotExist},
		{name: "unresolvable", err: os.ErrPermission, wantErr: "resolve /etc/static"},
		{name: "outside store", target: "/var/etc", wantErr: "outside /nix/store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuilder(&Config{})
			b.addNixOSEtcStatic(func(path string) (string, error) {
				if path != nixOSEtcStatic {
					t.Fatalf("resolved %q, want %q", path, nixOSEtcStatic)
				}
				return tc.target, tc.err
			})
			err := b.Err()
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
			args := b.Build()
			i := slices.Index(args, "--symlink")
			got := i >= 0 && i+2 < len(args) && args[i+1] == storeEtc && args[i+2] == nixOSEtcStatic
			if got != tc.wantSymlink || (!tc.wantSymlink && i >= 0) {
				t.Errorf("symlink %s -> %s present = %t, want %t: %v", nixOSEtcStatic, storeEtc, got, tc.wantSymlink, args)
			}
		})
	}
}

func TestBuilder_Localtime(t *testing.T) {
	const localtime = "/etc/localtime"
	const nixZone = "/nix/store/abc-tzdata/share/zoneinfo/Asia/Tbilisi"
	const zone = "/usr/share/zoneinfo/Europe/Berlin"
	bind := []string{"--ro-bind", localtime, localtime}

	for _, tc := range []struct {
		name    string
		nixOS   bool
		target  string
		err     error
		want    []string
		wantErr error
	}{
		{name: "system zone", target: zone, want: []string{"--symlink", zone, localtime}},
		{name: "NixOS zone", nixOS: true, target: nixZone, want: []string{"--symlink", nixZone, localtime}},
		{name: "store not mounted", target: nixZone, want: bind},
		{name: "unmounted zone", nixOS: true, target: "/opt/share/zoneinfo/Asia/Tbilisi", want: bind},
		{name: "plain file", target: localtime, want: bind},
		{name: "missing", err: os.ErrNotExist},
		{name: "unresolvable", err: os.ErrPermission, wantErr: os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuilder(&Config{})
			b.nixOS = tc.nixOS
			b.addLocaltime(func(path string) (string, error) {
				if path != localtime {
					t.Fatalf("resolved %q, want %q", path, localtime)
				}
				return tc.target, tc.err
			})
			if !errors.Is(b.Err(), tc.wantErr) {
				t.Errorf("error = %v, want %v", b.Err(), tc.wantErr)
			}
			if got := b.Build(); !slices.Equal(got, tc.want) {
				t.Errorf("args = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuilder_NixOSSystemBindings_ManualStoreRule(t *testing.T) {
	b := NewBuilder(&Config{})
	b.addSystemBindings(func(string) (os.FileInfo, error) { return os.Stat(t.TempDir()) })
	before := len(b.Build())
	if got := b.applyMountRule(nixStore, mounts.Rule{Pattern: nixStore, Mode: mounts.ModeReadOnly}); got != mountApplied {
		t.Errorf("read-only store rule outcome = %v, want applied", got)
	}
	if got := b.applyMountRule(nixStore, mounts.Rule{Pattern: nixStore, Mode: mounts.ModeReadWrite}); got != mountSkipped {
		t.Errorf("writable store rule outcome = %v, want skipped", got)
	}
	if err := b.Err(); err == nil || !strings.Contains(err.Error(), nixStore) {
		t.Errorf("expected error naming %s, got %v", nixStore, err)
	}
	if len(b.Build()) != before {
		t.Error("custom rules added a second store mount")
	}
}

// TestAddCABindings_SymlinkedPathBindsResolvedTarget pins the fix for hosts
// where a CA directory is a symlink - Fedora has /etc/ssl/certs ->
// /etc/pki/tls/certs. bubblewrap refuses to mount over a symlink destination
// ("Can't mount on symlink destination"), and the symlink is already visible in
// the sandbox through its parent bind, so the resolved target is what has to be
// mounted or the link dangles.
func TestAddCABindings_SymlinkedPathBindsResolvedTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "certs")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ssl-certs")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{}).addCABindings([]string{link})

	want := []string{"--ro-bind", target, target}
	if got := b.Build(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

// TestAddCABindings_TargetListedOnce covers the Fedora layout, where the
// symlinked path and its target are both in the list: resolving the symlink must
// not emit a second mount of the target.
func TestAddCABindings_TargetListedOnce(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "certs")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ssl-certs")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{}).addCABindings([]string{target, link})

	want := []string{"--ro-bind", target, target}
	if got := b.Build(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

// TestAddCABindings_TargetUnderBoundParent covers the Fedora layout as it is
// listed: /etc/ssl/certs resolves to /etc/pki/tls/certs, which sits inside the
// /etc/pki/tls bind. The parent already carries it, so binding it again is
// redundant, and a link listed before the parent must not mount the child first -
// trackMount panics on a parent mounted after its child.
func TestAddCABindings_TargetUnderBoundParent(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "tls")
	target := filepath.Join(parent, "certs")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ssl-certs")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	want := []string{"--ro-bind", parent, parent}
	for name, paths := range map[string][]string{
		"parent first": {parent, link},
		"link first":   {link, parent},
	} {
		t.Run(name, func(t *testing.T) {
			b := NewBuilder(&Config{}).addCABindings(paths)
			if got := b.Build(); !reflect.DeepEqual(got, want) {
				t.Errorf("args = %v, want %v", got, want)
			}
		})
	}
}

// TestAddCABindings_MissingPathIsSkipped keeps the optional-path behavior: a CA
// directory this distribution does not have must not become a mount at all.
func TestAddCABindings_MissingPathIsSkipped(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")

	b := NewBuilder(&Config{}).addCABindings([]string{missing})

	if got := b.Build(); len(got) != 0 {
		t.Errorf("args = %v, want none", got)
	}
}

// TestAddCABindings_BrokenSymlinkFailsBuild pins that a CA path which exists but
// cannot be resolved is reported instead of silently skipped. A skip would let a
// launch run without the certificate directory it was configured to bind.
func TestAddCABindings_BrokenSymlinkFailsBuild(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{}).addCABindings([]string{link})

	if err := b.Err(); err == nil {
		t.Fatal("expected an error for an unresolvable CA path, got nil")
	}
}

func TestBuilder_OverlaySrc(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.OverlaySrc("/lower1").OverlaySrc("/lower2")

	args := b.Build()
	expected := []string{
		"--overlay-src", "/lower1",
		"--overlay-src", "/lower2",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("OverlaySrc args = %v, want %v", args, expected)
	}
}

func TestBuilder_TmpOverlay(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.OverlaySrc("/lower").TmpOverlay("/dest")

	args := b.Build()
	expected := []string{
		"--overlay-src", "/lower",
		"--tmp-overlay", "/dest",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("TmpOverlay args = %v, want %v", args, expected)
	}
}

func TestBuilder_Overlay(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.OverlaySrc("/lower").Overlay("/upper", "/work", "/dest")

	args := b.Build()
	expected := []string{
		"--overlay-src", "/lower",
		"--overlay", "/upper", "/work", "/dest",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("Overlay args = %v, want %v", args, expected)
	}
}

func TestBuilder_ROOverlay(t *testing.T) {
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.OverlaySrc("/lower1").OverlaySrc("/lower2").ROOverlay("/dest")

	args := b.Build()
	expected := []string{
		"--overlay-src", "/lower1",
		"--overlay-src", "/lower2",
		"--ro-overlay", "/dest",
	}

	if !reflect.DeepEqual(args, expected) {
		t.Errorf("ROOverlay args = %v, want %v", args, expected)
	}
}

func TestBuilder_TmpOverlay_PanicWithoutSrc(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("TmpOverlay should panic without preceding OverlaySrc")
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.TmpOverlay("/dest") // should panic
}

func TestBuilder_Overlay_PanicWithoutSrc(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("Overlay should panic without preceding OverlaySrc")
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Overlay("/upper", "/work", "/dest") // should panic
}

func TestBuilder_ROOverlay_PanicWithoutSrc(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("ROOverlay should panic without preceding OverlaySrc")
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.ROOverlay("/dest") // should panic
}

func TestBuilder_Overlay_ResetsState(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("second TmpOverlay should panic after state reset")
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.OverlaySrc("/lower").TmpOverlay("/dest1")
	// State should be reset, so this should panic
	b.TmpOverlay("/dest2")
}

func TestBuilder_MountConflict_ExactPath(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Error("mounting same path twice should panic")
		}
		// Verify error message mentions "ambiguous"
		msg, ok := r.(string)
		if !ok || !contains(msg, "ambiguous") {
			t.Errorf("panic message should mention 'ambiguous', got: %v", r)
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Bind("/home/test/project", "/home/test/project")
	b.ROBind("/home/test/project", "/home/test/project") // should panic - same dest
}

func TestBuilder_MountConflict_ParentAfterChild(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Error("mounting parent after child should panic")
		}
		// Verify error message mentions "shadow"
		msg, ok := r.(string)
		if !ok || !contains(msg, "shadow") {
			t.Errorf("panic message should mention 'shadow', got: %v", r)
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.ROBind("/home/test/project/.git", "/home/test/project/.git") // child first
	b.Bind("/home/test/project", "/home/test/project")             // parent after - should panic
}

func TestBuilder_MountConflict_ChildAfterParent_OK(t *testing.T) {
	// Child after parent should NOT panic - this is valid (child overrides)
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Bind("/home/test/project", "/home/test/project")             // parent first
	b.ROBind("/home/test/project/.git", "/home/test/project/.git") // child after - OK

	// If we get here without panic, the test passes
	args := b.Build()
	if len(args) != 6 {
		t.Errorf("expected 6 args, got %d: %v", len(args), args)
	}
}

func TestBuilder_MountConflict_DifferentPaths_OK(t *testing.T) {
	// Unrelated paths should not conflict
	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Bind("/home/test/project1", "/home/test/project1")
	b.Bind("/home/test/project2", "/home/test/project2")
	b.ROBind("/usr", "/usr")

	args := b.Build()
	if len(args) != 9 {
		t.Errorf("expected 9 args, got %d: %v", len(args), args)
	}
}

func TestBuilder_MountConflict_OverlayAfterBind(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Error("overlay to same path as existing bind should panic")
		}
	}()

	cfg := &Config{}
	b := NewBuilder(cfg)
	b.Bind("/home/test/project", "/home/test/project")
	b.OverlaySrc("/lower").TmpOverlay("/home/test/project") // should panic - same dest
}

func TestIsParentPath(t *testing.T) {
	tests := []struct {
		parent   string
		child    string
		expected bool
	}{
		{"/home/test/project", "/home/test/project/.git", true},
		{"/home/test/project", "/home/test/project/src/main.go", true},
		{"/home/test", "/home/test/project", true},
		{"/home/test/project/.git", "/home/test/project", false},
		{"/home/test/project", "/home/test/project", false},
		{"/home/test/project1", "/home/test/project2", false},
		{"/home/test/project", "/home/test/project-other", false},
		{"/usr", "/usr/lib", true},
		{"/usr/lib", "/usr", false},
	}

	for _, tt := range tests {
		t.Run(tt.parent+"_"+tt.child, func(t *testing.T) {
			result := isParentPath(tt.parent, tt.child)
			if result != tt.expected {
				t.Errorf("isParentPath(%q, %q) = %v, want %v",
					tt.parent, tt.child, result, tt.expected)
			}
		})
	}
}

func TestBuilder_AddCustomMounts_SkipsHomePaths(t *testing.T) {
	// Create temp dirs for the mounts to resolve against
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	outsideDir := filepath.Join(tmpDir, "opt", "tools")
	homeChildDir := filepath.Join(homeDir, ".claude")
	projectDir := filepath.Join(homeDir, "myproject")

	for _, d := range []string{outsideDir, homeChildDir, projectDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{
			{Pattern: outsideDir, Mode: "readonly"},
			{Pattern: homeChildDir, Mode: "readwrite"},
		},
	}, homeDir)

	cfg := &Config{
		HomeDir:      homeDir,
		ProjectDir:   projectDir,
		SandboxHome:  filepath.Join(tmpDir, "sandbox", "home"),
		MountsConfig: engine,
	}

	b := NewBuilder(cfg)
	b.AddCustomMounts()
	args := b.Build()

	// outsideDir should be mounted (--ro-bind)
	foundOutside := false
	foundHomeChild := false
	for _, arg := range args {
		if arg == outsideDir {
			foundOutside = true
		}
		if arg == homeChildDir {
			foundHomeChild = true
		}
	}

	if !foundOutside {
		t.Errorf("expected %s to be mounted by AddCustomMounts, args: %v", outsideDir, args)
	}
	if foundHomeChild {
		t.Errorf("expected %s to NOT be mounted by AddCustomMounts (should be deferred to AddHomeCustomMounts), args: %v", homeChildDir, args)
	}
}

func TestBuilder_HomeCustomMount_NoPanic(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	homeChildDir := filepath.Join(homeDir, "Code", "victoria-metrics", ".claude")
	projectDir := filepath.Join(homeDir, "myproject")
	sandboxHome := filepath.Join(tmpDir, "sandbox", "home")

	for _, d := range []string{homeChildDir, projectDir, sandboxHome} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{
			{Pattern: homeChildDir, Mode: "readwrite"},
		},
	}, homeDir)

	cfg := &Config{
		HomeDir:      homeDir,
		ProjectDir:   projectDir,
		SandboxHome:  sandboxHome,
		MountsConfig: engine,
	}

	// This should NOT panic — the exact scenario from the bug report
	b := NewBuilder(cfg)
	b.AddCustomMounts()
	b.Bind(sandboxHome, homeDir) // simulates AddSandboxHome
	b.AddHomeCustomMounts()

	args := b.Build()

	// Verify the sandbox home bind comes before the child bind
	homeIdx := -1
	childIdx := -1
	for i, arg := range args {
		if arg == homeDir && i > 0 && args[i-1] == sandboxHome {
			homeIdx = i
		}
		if arg == homeChildDir {
			childIdx = i
		}
	}

	if homeIdx == -1 {
		t.Errorf("sandbox home bind not found in args: %v", args)
	}
	if childIdx == -1 {
		t.Errorf("home child bind not found in args: %v", args)
	}
	if homeIdx != -1 && childIdx != -1 && homeIdx >= childIdx {
		t.Errorf("sandbox home (idx %d) should come before child mount (idx %d) in args: %v", homeIdx, childIdx, args)
	}
}

func TestBuilder_AddHomeCustomMounts_MountsHomePaths(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	outsideDir := filepath.Join(tmpDir, "opt", "tools")
	homeChildDir := filepath.Join(homeDir, ".claude")
	projectDir := filepath.Join(homeDir, "myproject")
	sandboxHome := filepath.Join(tmpDir, "sandbox", "home")

	for _, d := range []string{outsideDir, homeChildDir, projectDir, sandboxHome} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{
			{Pattern: outsideDir, Mode: "readonly"},
			{Pattern: homeChildDir, Mode: "readwrite"},
		},
	}, homeDir)

	cfg := &Config{
		HomeDir:      homeDir,
		ProjectDir:   projectDir,
		SandboxHome:  sandboxHome,
		MountsConfig: engine,
	}

	b := NewBuilder(cfg)
	// Simulate the correct build order: sandbox home first, then home custom mounts
	b.Bind(sandboxHome, homeDir) // AddSandboxHome would do this
	b.AddHomeCustomMounts()
	args := b.Build()

	// homeChildDir should be mounted (--bind)
	foundHomeChild := false
	foundOutside := false
	for _, arg := range args {
		if arg == homeChildDir {
			foundHomeChild = true
		}
		if arg == outsideDir {
			foundOutside = true
		}
	}

	if !foundHomeChild {
		t.Errorf("expected %s to be mounted by AddHomeCustomMounts, args: %v", homeChildDir, args)
	}
	if foundOutside {
		t.Errorf("expected %s to NOT be mounted by AddHomeCustomMounts, args: %v", outsideDir, args)
	}
}

func TestBuilder_isInsideHome(t *testing.T) {
	cfg := &Config{
		HomeDir:    "/home/test",
		ProjectDir: "/home/test/myproject",
	}
	b := NewBuilder(cfg)

	tests := []struct {
		path     string
		expected bool
	}{
		{"/home/test", true},
		{"/home/test/.config", true},
		{"/home/test/Code/project/.claude", true},
		{"/home/testing", false},
		{"/opt/tools", false},
		{"/usr/lib", false},
		{"/home/test-other", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			result := b.isInsideHome(tt.path)
			if result != tt.expected {
				t.Errorf("isInsideHome(%q) = %v, want %v", tt.path, result, tt.expected)
			}
		})
	}
}

// contains checks if s contains substr (simple helper for tests)
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsSubstring(s, substr))
}

func containsSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestBuilder_SuppressSSHAgent_NoSSH(t *testing.T) {
	sandboxHome := t.TempDir()

	cfg := &Config{
		HomeDir:     "/home/test",
		SandboxHome: sandboxHome,
	}

	b := NewBuilder(cfg)
	// No .ssh mount — SSH is not enabled
	b.SuppressSSHAgent()

	// Check that .ssh/environment was created
	envFile := filepath.Join(sandboxHome, ".ssh", "environment")
	info, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf("expected .ssh/environment to exist, got error: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("expected empty .ssh/environment, got size %d", info.Size())
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("expected .ssh/environment permissions 0600, got %o", info.Mode().Perm())
	}

	// Check that no-op ssh-agent wrapper was created
	wrapperPath := filepath.Join(sandboxHome, ".local", "bin", "ssh-agent")
	wrapperInfo, err := os.Stat(wrapperPath)
	if err != nil {
		t.Fatalf("expected ssh-agent wrapper to exist, got error: %v", err)
	}
	if wrapperInfo.Mode().Perm()&0o111 == 0 {
		t.Error("expected ssh-agent wrapper to be executable")
	}

	content, err := os.ReadFile(wrapperPath)
	if err != nil {
		t.Fatalf("failed to read ssh-agent wrapper: %v", err)
	}
	if string(content) != "#!/bin/sh\nexit 0\n" {
		t.Errorf("unexpected ssh-agent wrapper content: %q", string(content))
	}
}

func TestBuilder_SuppressSSHAgent_SSHEnabled(t *testing.T) {
	sandboxHome := t.TempDir()

	cfg := &Config{
		HomeDir:     "/home/test",
		SandboxHome: sandboxHome,
	}

	// Pre-create a leftover wrapper from a previous run
	localBin := filepath.Join(sandboxHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	wrapperPath := filepath.Join(localBin, "ssh-agent")
	if err := os.WriteFile(wrapperPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(cfg)
	// Simulate SSH being enabled by mounting .ssh
	b.Bind(sandboxHome, "/home/test")
	b.ROBind("/home/test/.ssh", "/home/test/.ssh")
	b.SuppressSSHAgent()

	// Leftover wrapper should be removed
	if _, err := os.Stat(wrapperPath); !os.IsNotExist(err) {
		t.Error("expected ssh-agent wrapper to be removed when SSH is enabled")
	}
}

// The sandbox home is writable from inside the sandbox. A symlink planted
// there must not make the host write outside the home on the next launch.
func TestBuilder_SuppressSSHAgent_RefusesSymlinkOutOfSandboxHome(t *testing.T) {
	tests := []struct {
		name string
		// plant creates a symlink in the sandbox home that leads to victim.
		plant func(t *testing.T, sandboxHome, victimDir, victim string)
		// victimName is the file name below the victim directory.
		victimName string
	}{
		{
			name:       "environment file",
			victimName: "authorized_keys",
			plant: func(t *testing.T, sandboxHome, _, victim string) {
				if err := os.MkdirAll(filepath.Join(sandboxHome, ".ssh"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(victim, filepath.Join(sandboxHome, ".ssh", "environment")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "ssh directory",
			victimName: "environment",
			plant: func(t *testing.T, sandboxHome, victimDir, _ string) {
				if err := os.Symlink(victimDir, filepath.Join(sandboxHome, ".ssh")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "wrapper",
			victimName: "bashrc",
			plant: func(t *testing.T, sandboxHome, _, victim string) {
				if err := os.MkdirAll(filepath.Join(sandboxHome, ".local", "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(victim, filepath.Join(sandboxHome, ".local", "bin", "ssh-agent")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "bin directory",
			victimName: "ssh-agent",
			plant: func(t *testing.T, sandboxHome, victimDir, _ string) {
				if err := os.MkdirAll(filepath.Join(sandboxHome, ".local"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(victimDir, filepath.Join(sandboxHome, ".local", "bin")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxHome := t.TempDir()
			victimDir := t.TempDir()
			victim := filepath.Join(victimDir, tt.victimName)
			const content = "host data"
			if err := os.WriteFile(victim, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			tt.plant(t, sandboxHome, victimDir, victim)

			NewBuilder(&Config{HomeDir: "/home/test", SandboxHome: sandboxHome}).SuppressSSHAgent()

			got, err := os.ReadFile(victim)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Errorf("file outside the sandbox home was overwritten: %q", got)
			}
		})
	}
}

// A leftover wrapper is removed by name. A symlink planted in its place must
// lose the link, never the file it names.
func TestBuilder_SuppressSSHAgent_SSHEnabledKeepsSymlinkTarget(t *testing.T) {
	sandboxHome := t.TempDir()
	victimDir := t.TempDir()
	victim := filepath.Join(victimDir, "ssh-agent")
	if err := os.WriteFile(victim, []byte("host data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sandboxHome, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(sandboxHome, ".local", "bin")); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{HomeDir: "/home/test", SandboxHome: sandboxHome})
	b.Bind(sandboxHome, "/home/test")
	b.ROBind("/home/test/.ssh", "/home/test/.ssh")
	b.SuppressSSHAgent()

	if _, err := os.Stat(victim); err != nil {
		t.Errorf("file outside the sandbox home was removed: %v", err)
	}
}

func TestBuilderErr(t *testing.T) {
	cfg := &Config{
		HomeDir:     "/home/test",
		SandboxHome: "/tmp/sandbox",
	}

	b := NewBuilder(cfg)

	// Initially no error
	if err := b.Err(); err != nil {
		t.Errorf("expected no error initially, got %v", err)
	}

	// Build should still work
	args := b.Build()
	if args == nil {
		t.Error("expected non-nil args")
	}
}

// testProxyAuthToken is the per-session credential the builder tests hand the
// proxy environment; the URL it produces carries it as userinfo.
const testProxyAuthToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestBuilder_AddProxyEnvironment_BuiltinVars(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:   true,
		ProxyMITM:      true,
		ProxyPort:      8080,
		ProxyAuthToken: testProxyAuthToken,
		GatewayIP:      "10.0.2.2",
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()

	args := slices.Concat(b.Build(), b.SecretArgs())

	proxyURL := "http://devsandbox:" + testProxyAuthToken + "@10.0.2.2:8080"
	if proxyURL != proxyenv.URL("10.0.2.2", 8080, testProxyAuthToken) {
		t.Fatalf("proxyenv.URL = %q, want %q", proxyenv.URL("10.0.2.2", 8080, testProxyAuthToken), proxyURL)
	}

	// Check for YARN proxy vars
	expectedVars := map[string]string{
		"HTTP_PROXY":                         proxyURL,
		"HTTPS_PROXY":                        proxyURL,
		"http_proxy":                         proxyURL,
		"https_proxy":                        proxyURL,
		"YARN_HTTP_PROXY":                    proxyURL,
		"YARN_HTTPS_PROXY":                   proxyURL,
		"NO_PROXY":                           "localhost,127.0.0.1",
		"no_proxy":                           "localhost,127.0.0.1",
		"NODE_USE_ENV_PROXY":                 "1",
		"DEVSANDBOX_PROXY":                   "1",
		"MISE_FETCH_REMOTE_VERSIONS_TIMEOUT": "3s",
	}

	for wantName, wantValue := range expectedVars {
		found := false
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == wantName && args[i+2] == wantValue {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing env var %s=%s in args", wantName, wantValue)
		}
	}
}

// TestBuilder_SetEnvDefault asserts a default never overwrites a value already
// configured for the same name (so a user override wins), but does set the name
// when it is absent.
func TestBuilder_SetEnvDefault(t *testing.T) {
	envValue := func(args []string, name string) (string, bool) {
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == name {
				return args[i+2], true
			}
		}
		return "", false
	}

	t.Run("does not overwrite an existing value", func(t *testing.T) {
		b := NewBuilder(&Config{})
		b.SetEnv("MISE_FETCH_REMOTE_VERSIONS_TIMEOUT", "30s")
		b.SetEnvDefault("MISE_FETCH_REMOTE_VERSIONS_TIMEOUT", "3s")
		if got, _ := envValue(b.Build(), "MISE_FETCH_REMOTE_VERSIONS_TIMEOUT"); got != "30s" {
			t.Errorf("SetEnvDefault overwrote a user value: got %q, want 30s", got)
		}
	})

	t.Run("sets the value when absent", func(t *testing.T) {
		b := NewBuilder(&Config{})
		b.SetEnvDefault("MISE_FETCH_REMOTE_VERSIONS_TIMEOUT", "3s")
		if got, ok := envValue(b.Build(), "MISE_FETCH_REMOTE_VERSIONS_TIMEOUT"); !ok || got != "3s" {
			t.Errorf("SetEnvDefault did not set an absent var: got %q ok=%v, want 3s", got, ok)
		}
	})
}

func TestBuilder_AddProxyEnvironment_ExtraCAEnv(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:    true,
		ProxyMITM:       true,
		ProxyPort:       8080,
		GatewayIP:       "10.0.2.2",
		ProxyExtraCAEnv: []string{"MY_CA_BUNDLE", "CUSTOM_SSL_CERT"},
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()

	args := b.Build()
	caCertPath := "/tmp/devsandbox-ca.crt"

	for _, varName := range []string{"MY_CA_BUNDLE", "CUSTOM_SSL_CERT"} {
		found := false
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == varName && args[i+2] == caCertPath {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing extra CA env var %s=%s in args", varName, caCertPath)
		}
	}
}

func TestBuilder_AddProxyEnvironment_ExtraEnv(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:   true,
		ProxyMITM:      true,
		ProxyPort:      9090,
		ProxyAuthToken: testProxyAuthToken,
		GatewayIP:      "10.0.2.2",
		ProxyExtraEnv:  []string{"MY_CUSTOM_PROXY", "ANOTHER_PROXY"},
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()

	args := slices.Concat(b.Build(), b.SecretArgs())
	proxyURL := proxyenv.URL("10.0.2.2", 9090, testProxyAuthToken)

	for _, varName := range []string{"MY_CUSTOM_PROXY", "ANOTHER_PROXY"} {
		found := false
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == varName && args[i+2] == proxyURL {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing extra env var %s=%s in args", varName, proxyURL)
		}
	}
}

func TestBuilder_AddEnvironment_EnvPassthrough(t *testing.T) {
	t.Setenv("PASSTHROUGH_SET", "passthrough-value")
	// Deliberately do NOT set PASSTHROUGH_UNSET

	cfg := &Config{
		HomeDir:        "/home/testuser",
		SandboxHome:    "/tmp/sandbox/home",
		Shell:          ShellBash,
		ShellPath:      "/bin/bash",
		EnvPassthrough: []string{"PASSTHROUGH_SET", "PASSTHROUGH_UNSET"},
	}

	b := NewBuilder(cfg)
	b.AddEnvironment()

	// The value goes to bwrap through the private argument file: the command
	// line is readable by every local user.
	if want := []string{"--setenv", "PASSTHROUGH_SET", "passthrough-value"}; !slices.Equal(b.SecretArgs(), want) {
		t.Errorf("SecretArgs() = %v, want %v (PASSTHROUGH_UNSET is not set on the host)", b.SecretArgs(), want)
	}
	for _, arg := range b.Build() {
		if strings.Contains(arg, "PASSTHROUGH_") || strings.Contains(arg, "passthrough-value") {
			t.Errorf("Build() carries a passed-through variable in %q", arg)
		}
	}
}

func TestBuilder_AddEnvironment_KeepsSecretEnvVarsOutOfArgv(t *testing.T) {
	b := NewBuilder(&Config{HomeDir: t.TempDir(), SecretEnvVars: map[string]string{"DB_PASSWORD": "s3cret"}})
	b.AddEnvironment()
	if slices.Contains(b.Build(), "DB_PASSWORD") || slices.Contains(b.Build(), "s3cret") {
		t.Errorf("Build() carries the secret variable: %v", b.Build())
	}
	if want := []string{"--setenv", "DB_PASSWORD", "s3cret"}; !slices.Equal(b.SecretArgs(), want) {
		t.Errorf("SecretArgs() = %v, want %v", b.SecretArgs(), want)
	}
}

func TestBuilder_AddEnvironment_EnvVars(t *testing.T) {
	t.Setenv("PASSTHROUGH_CONFLICT", "from-host")

	cfg := &Config{
		HomeDir:        "/home/testuser",
		SandboxHome:    "/tmp/sandbox/home",
		Shell:          ShellBash,
		ShellPath:      "/bin/bash",
		EnvPassthrough: []string{"PASSTHROUGH_CONFLICT"},
		EnvVars: map[string]string{
			"PASSTHROUGH_CONFLICT": "from-config",
			"LITERAL_ONLY":         "hello",
		},
	}

	b := NewBuilder(cfg)
	b.AddEnvironment()

	args := b.Build()
	argsStr := strings.Join(args, " ")

	if !strings.Contains(argsStr, "--setenv LITERAL_ONLY hello") {
		t.Error("expected LITERAL_ONLY=hello to be set from EnvVars")
	}
	if !strings.Contains(argsStr, "--setenv PASSTHROUGH_CONFLICT from-config") {
		t.Error("expected PASSTHROUGH_CONFLICT=from-config (EnvVars value) to be present")
	}
	if strings.Contains(argsStr, "--setenv PASSTHROUGH_CONFLICT from-host") {
		t.Error("PASSTHROUGH_CONFLICT=from-host should not appear (EnvVars must override passthrough)")
	}
}

func TestBuilder_AddProxyEnvironment_NoMITM(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:   true,
		ProxyMITM:      false,
		ProxyPort:      8080,
		ProxyAuthToken: testProxyAuthToken,
		GatewayIP:      "10.0.2.2",
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()

	args := slices.Concat(b.Build(), b.SecretArgs())
	joined := strings.Join(args, " ")

	// Should still have proxy env vars
	if !strings.Contains(joined, "--setenv HTTP_PROXY "+proxyenv.URL("10.0.2.2", 8080, testProxyAuthToken)) {
		t.Error("expected HTTP_PROXY to be set")
	}
	if !strings.Contains(joined, "--setenv DEVSANDBOX_PROXY 1") {
		t.Error("expected DEVSANDBOX_PROXY to be set")
	}

	// Should NOT have CA cert env vars
	if strings.Contains(joined, "NODE_EXTRA_CA_CERTS") {
		t.Error("NODE_EXTRA_CA_CERTS should not be set when MITM is disabled")
	}
	if strings.Contains(joined, "SSL_CERT_FILE") {
		t.Error("SSL_CERT_FILE should not be set when MITM is disabled")
	}
	if strings.Contains(joined, "CURL_CA_BUNDLE") {
		t.Error("CURL_CA_BUNDLE should not be set when MITM is disabled")
	}
	if strings.Contains(joined, "GIT_SSL_CAINFO") {
		t.Error("GIT_SSL_CAINFO should not be set when MITM is disabled")
	}
	if strings.Contains(joined, "REQUESTS_CA_BUNDLE") {
		t.Error("REQUESTS_CA_BUNDLE should not be set when MITM is disabled")
	}
}

// TestBuilder_AddProxyEnvironment_URLCarriesSessionToken pins that every value
// pointing at the proxy is proxyenv.URL with the configured credential: a
// variable rendered any other way would send no Proxy-Authorization and be
// refused with 407.
func TestBuilder_AddProxyEnvironment_URLCarriesSessionToken(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:   true,
		ProxyMITM:      true,
		ProxyPort:      8081,
		ProxyAuthToken: "fedcba9876543210",
		GatewayIP:      "10.0.2.2",
		ProxyExtraEnv:  []string{"MY_TOOL_PROXY"},
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()
	args := slices.Concat(b.Build(), b.SecretArgs())

	want := proxyenv.URL("10.0.2.2", 8081, "fedcba9876543210")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "MY_TOOL_PROXY"} {
		got, ok := "", false
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == name {
				got, ok = args[i+2], true
			}
		}
		if !ok {
			t.Errorf("%s not set", name)
			continue
		}
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
		if !strings.Contains(got, "fedcba9876543210") {
			t.Errorf("%s = %q does not carry the session token", name, got)
		}
	}
}

func TestBuilder_AddProxyEnvironment_NoMITM_SkipsExtraCAEnv(t *testing.T) {
	cfg := &Config{
		ProxyEnabled:    true,
		ProxyMITM:       false,
		ProxyPort:       8080,
		GatewayIP:       "10.0.2.2",
		ProxyExtraCAEnv: []string{"MY_TOOL_CA_BUNDLE"},
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()

	args := b.Build()
	joined := strings.Join(args, " ")

	if strings.Contains(joined, "MY_TOOL_CA_BUNDLE") {
		t.Error("extra CA env vars should not be set when MITM is disabled")
	}
}

func TestBuilder_ApplyPersistentOverlay_ConcurrentSession(t *testing.T) {
	tmpDir := t.TempDir()

	// Create the source directory (overlay requires existing dir)
	srcDir := filepath.Join(tmpDir, "src", ".cache", "mise")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Compute the persistent upper dir path the same way persistentOverlayUpperDir does
	sandboxRoot := filepath.Join(tmpDir, "sandbox")
	sandboxHome := SandboxHomePath(sandboxRoot)
	persistentUpper, err := persistentOverlayUpperDir(sandboxRoot, srcDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(persistentUpper, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		HomeDir:      filepath.Join(tmpDir, "src"),
		SandboxRoot:  sandboxRoot,
		SandboxHome:  sandboxHome,
		IsConcurrent: true,
		SessionID:    "test1234",
	}

	builder := NewBuilder(cfg)
	builder.AddBaseArgs()

	binding := tools.Binding{
		Source:   srcDir,
		Type:     tools.MountOverlay,
		Category: tools.CategoryCache,
	}

	builder.applyPersistentOverlay(binding, srcDir)
	if err := builder.Err(); err != nil {
		t.Fatal(err)
	}

	args := builder.Build()
	joined := strings.Join(args, " ")

	// Should have the persistent upper as an overlay-src
	if !strings.Contains(joined, "--overlay-src "+persistentUpper) {
		t.Errorf("expected persistent upper as overlay-src, got:\n%s", joined)
	}

	// Should have session-scoped overlay dirs
	sessionOverlayBase := filepath.Join(sandboxRoot, "overlay", "sessions", "test1234")
	if !strings.Contains(joined, sessionOverlayBase) {
		t.Errorf("expected session-scoped overlay dir, got:\n%s", joined)
	}
}

// tools.HostRunDirRoot derives the sandbox root from the sandbox home, because
// internal/sandbox/tools cannot import this package. This pins the two.
func TestHostRunDirRoot_IsUnderSandboxRoot(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "base", "project-0123abcd")
	got := tools.HostRunDirRoot(SandboxHomePath(root))
	if want := filepath.Join(root, "run"); got != want {
		t.Errorf("HostRunDirRoot = %q, want %q", got, want)
	}
}

// The socket directories are host-only and reach the sandbox through one
// read-only bind.
func TestAddTools_MountsRunDirReadOnly(t *testing.T) {
	home := t.TempDir()
	sandboxRoot := t.TempDir()
	sandboxHome := SandboxHomePath(sandboxRoot)
	if err := os.MkdirAll(sandboxHome, 0o700); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{
		HomeDir:     home,
		SandboxRoot: sandboxRoot,
		SandboxHome: sandboxHome,
		ProjectDir:  t.TempDir(),
	}).AddTools()
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}

	want := []string{"--ro-bind", filepath.Join(sandboxRoot, "run"), filepath.Join(home, ".run")}
	args := b.Build()
	found := 0
	for i := 0; i+len(want) <= len(args); i++ {
		if slices.Equal(args[i:i+len(want)], want) {
			found++
		}
	}
	if found != 1 {
		t.Errorf("%v emitted %d times, want 1:\n%s", want, found, strings.Join(args, " "))
	}
}

// A symlink where the upper dir belongs must abort the launch: bwrap would
// mount its target read-write.
func TestBuilder_ApplyPersistentOverlay_SymlinkedUpperAbortsLaunch(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "src", ".cache", "mise")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	sandboxRoot := filepath.Join(tmpDir, "sandbox")
	upper, err := persistentOverlayUpperDir(sandboxRoot, srcDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(upper), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, upper); err != nil {
		t.Fatal(err)
	}

	builder := NewBuilder(&Config{
		HomeDir:     filepath.Join(tmpDir, "src"),
		SandboxRoot: sandboxRoot,
		SandboxHome: SandboxHomePath(sandboxRoot),
	})
	builder.AddBaseArgs()
	builder.applyPersistentOverlay(tools.Binding{
		Source:   srcDir,
		Type:     tools.MountOverlay,
		Category: tools.CategoryCache,
	}, srcDir)

	if builder.Err() == nil {
		t.Fatal("builder accepted a symlinked overlay upper dir")
	}
	if joined := strings.Join(builder.Build(), " "); strings.Contains(joined, outside) {
		t.Errorf("symlink target reached the bwrap arguments:\n%s", joined)
	}
}

func TestResolveBindingType(t *testing.T) {
	tests := []struct {
		name         string
		category     tools.BindingCategory
		toolMode     string
		globalMode   string
		explicitType tools.MountType
		wantType     tools.MountType
		wantRO       bool
	}{
		// Split mode (default)
		{"split/config", tools.CategoryConfig, "", "split", "", tools.MountTmpOverlay, false},
		{"split/cache", tools.CategoryCache, "", "split", "", tools.MountOverlay, false},
		{"split/data", tools.CategoryData, "", "split", "", tools.MountOverlay, false},
		{"split/state", tools.CategoryState, "", "split", "", tools.MountOverlay, false},
		{"split/runtime", tools.CategoryRuntime, "", "split", "", tools.MountTmpOverlay, false},
		{"split/empty category", "", "", "split", "", tools.MountTmpOverlay, false},

		// Readonly mode
		{"readonly/config", tools.CategoryConfig, "", "readonly", "", tools.MountBind, true},
		{"readonly/cache", tools.CategoryCache, "", "readonly", "", tools.MountBind, true},

		// Readwrite mode
		{"readwrite/config", tools.CategoryConfig, "", "readwrite", "", tools.MountBind, false},
		{"readwrite/cache", tools.CategoryCache, "", "readwrite", "", tools.MountBind, false},

		// Overlay mode
		{"overlay/config", tools.CategoryConfig, "", "overlay", "", tools.MountOverlay, false},
		{"overlay/cache", tools.CategoryCache, "", "overlay", "", tools.MountOverlay, false},

		// Tmpoverlay mode
		{"tmpoverlay/config", tools.CategoryConfig, "", "tmpoverlay", "", tools.MountTmpOverlay, false},
		{"tmpoverlay/cache", tools.CategoryCache, "", "tmpoverlay", "", tools.MountTmpOverlay, false},

		// Per-tool override
		{"tool override readwrite", tools.CategoryConfig, "readwrite", "split", "", tools.MountBind, false},
		{"tool override readonly", tools.CategoryCache, "readonly", "split", "", tools.MountBind, true},
		{"tool override overlay", tools.CategoryConfig, "overlay", "split", "", tools.MountOverlay, false},

		// Explicit Type from tool (escape hatch)
		{"explicit type preserved", tools.CategoryConfig, "", "split", tools.MountBind, tools.MountBind, false},

		// Default global mode when empty
		{"empty global defaults to split", tools.CategoryConfig, "", "", "", tools.MountTmpOverlay, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binding := tools.Binding{
				Source:   "/home/test/.config/foo",
				Category: tt.category,
				Type:     tt.explicitType,
			}
			ResolveBindingType(&binding, tt.toolMode, tt.globalMode)
			if binding.Type != tt.wantType {
				t.Errorf("Type = %q, want %q", binding.Type, tt.wantType)
			}
			if tt.wantType == tools.MountBind && binding.ReadOnly != tt.wantRO {
				t.Errorf("ReadOnly = %v, want %v", binding.ReadOnly, tt.wantRO)
			}
		})
	}
}

// launchedAgentRecorder captures the GlobalConfig AddTools hands to Configure.
type launchedAgentRecorder struct{ seen tools.GlobalConfig }

func (r *launchedAgentRecorder) Name() string                                     { return "launched-agent-recorder" }
func (r *launchedAgentRecorder) Description() string                              { return "test tool" }
func (r *launchedAgentRecorder) Available(string) bool                            { return true }
func (r *launchedAgentRecorder) Bindings(_, _ string) []tools.Binding             { return nil }
func (r *launchedAgentRecorder) Environment(_, _ string) []tools.EnvVar           { return nil }
func (r *launchedAgentRecorder) ShellInit(string) string                          { return "" }
func (r *launchedAgentRecorder) Configure(g tools.GlobalConfig, _ map[string]any) { r.seen = g }

// TestAddTools_PropagatesLaunchedAgent pins the second half of the agent-name
// path. AddTools re-Configures every tool, and it runs AFTER the active-tool
// runner has already started them - so a GlobalConfig built without
// LaunchedAgent here does not merely fail to set the anchor, it zeroes the one
// the running herdr proxy was built on.
func TestAddTools_PropagatesLaunchedAgent(t *testing.T) {
	rec := &launchedAgentRecorder{}
	tools.Register(rec)
	defer tools.Unregister(rec.Name())

	NewBuilder(&Config{
		HomeDir:       t.TempDir(),
		SandboxHome:   t.TempDir(),
		ProjectDir:    "/work/proj",
		LaunchedAgent: "claude",
	}).AddTools()

	if rec.seen.LaunchedAgent != "claude" {
		t.Errorf("LaunchedAgent = %q, want %q", rec.seen.LaunchedAgent, "claude")
	}
}

// TestAddTools_OhMyZshMountedOnce pins that ~/.oh-my-zsh reaches the sandbox
// exactly once. Both the oh-my-zsh tool and shell-zsh declared it, and on a host
// where both are available - ~/.oh-my-zsh plus any zsh config - AddTools applied
// each binding and trackMount panicked with "ambiguous mount" before the
// workload ever started.
func TestAddTools_OhMyZshMountedOnce(t *testing.T) {
	home := t.TempDir()
	sandboxHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".oh-my-zsh", "custom"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".zshrc"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	b := NewBuilder(&Config{
		HomeDir:     home,
		SandboxRoot: t.TempDir(),
		SandboxHome: sandboxHome,
		ProjectDir:  t.TempDir(),
	}).AddTools()
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(home, ".oh-my-zsh")
	mounted := 0
	for _, m := range b.mounts {
		if m.dest == dest {
			mounted++
		}
	}
	if mounted != 1 {
		t.Fatalf("%s mounted %d times, want 1", dest, mounted)
	}
}

// TestResolveBindingType_CodexSessionsArePersistent proves the split the Codex
// tool declares survives mount-mode resolution under the default policy: the
// session records `codex resume <id>` reads get a persistent overlay, while the
// Codex home holding config.toml and auth.json stays on tmpoverlay. Asserting
// the categories alone would not catch a policy change that maps CategoryData
// back to a discarded layer.
func TestResolveBindingType_CodexSessionsArePersistent(t *testing.T) {
	t.Setenv("CODEX_HOME", "")

	codex := &tools.Codex{}
	sessionsDir := codex.AgentSessionDir("/home/test")

	want := map[string]tools.MountType{
		"/home/test/.codex": tools.MountTmpOverlay,
		sessionsDir:         tools.MountOverlay,
	}

	seen := make(map[string]tools.MountType)
	for _, b := range codex.Bindings("/home/test", "/tmp/sandbox") {
		ResolveBindingType(&b, "", "")
		seen[b.Source] = b.Type
	}

	for source, wantType := range want {
		got, ok := seen[source]
		if !ok {
			t.Errorf("no binding for %q", source)
			continue
		}
		if got != wantType {
			t.Errorf("binding %q resolved to %q, want %q", source, got, wantType)
		}
	}
}

// TestResolveBindingType_ClaudeHomeIsNeverBoundReadWrite pins the invariant the
// herdr session work rests on: the host's ~/.claude tree is never handed to the
// sandbox as a writable bind under the shipped policy. Transcripts must land in
// an overlay whose upper lives under the per-project sandbox root, so a session
// id captured in-sandbox names a sandbox-owned transcript rather than a host one.
//
// Both directory bindings are checked under the default policy and under an
// explicit global "split", since only the latter is written out in config files.
func TestResolveBindingType_ClaudeHomeIsNeverBoundReadWrite(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	claude := &tools.Claude{}
	sessionsDir := claude.AgentSessionDir("/home/test")

	dirs := map[string]bool{
		"/home/test/.claude": true,
		sessionsDir:          true,
	}

	for _, globalMode := range []string{"", "split"} {
		seen := 0
		for _, b := range claude.Bindings("/home/test", "/tmp/sandbox") {
			if !dirs[b.Source] {
				continue
			}
			seen++
			ResolveBindingType(&b, "", globalMode)
			if b.Type == tools.MountBind && !b.ReadOnly {
				t.Errorf("global mode %q: %q resolved to a writable bind of the host directory", globalMode, b.Source)
			}
			if b.Type != tools.MountTmpOverlay && b.Type != tools.MountOverlay {
				t.Errorf("global mode %q: %q resolved to %q, want an overlay", globalMode, b.Source, b.Type)
			}
		}
		if seen != len(dirs) {
			t.Errorf("global mode %q: checked %d of %d Claude directory bindings", globalMode, seen, len(dirs))
		}
	}
}

// TestResolveBindingType_WorktreeGitDirHonorsMountMode composes the git tool's
// worktree binding with the resolver the launch actually runs it through, which
// is the only place the two halves of this decision meet: the tool decides
// whether to pin a Type, and ResolveBindingType returns untouched whenever one
// is set.
//
// The defect that motivates it is the readonly row. An unconditional pin beat
// not just the overlay policy it was written to escape but an explicit
// mount_mode = "readonly", so the launch succeeded, nothing was reported, and
// the sandbox held host-write access to the main repository's objects, refs,
// index and hooks - which the host executes on its next commit. A tools-package
// test can only assert that Type is left unset; that it then resolves read-only
// has to be asserted here.
func TestResolveBindingType_WorktreeGitDirHonorsMountMode(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(repo, ".git")
	worktree := t.TempDir()

	// Every accepted mount mode, set at both layers, plus the precedence
	// between them. "disabled" is absent because builder.go drops the tool
	// before any binding of it is resolved.
	tests := []struct {
		name         string
		toolMode     string
		globalMode   string
		wantType     tools.MountType
		wantReadOnly bool
	}{
		{name: "unset", wantType: tools.MountBind},
		{name: "split", toolMode: "split", wantType: tools.MountBind},
		{name: "overlay", toolMode: "overlay", wantType: tools.MountBind},
		{name: "tmpoverlay", toolMode: "tmpoverlay", wantType: tools.MountBind},
		{name: "explicit readwrite", toolMode: "readwrite", wantType: tools.MountBind},
		{name: "explicit readonly", toolMode: "readonly", wantType: tools.MountBind, wantReadOnly: true},
		{name: "global readonly", globalMode: "readonly", wantType: tools.MountBind, wantReadOnly: true},
		{name: "global overlay", globalMode: "overlay", wantType: tools.MountBind},
		{name: "tool readonly over global overlay", toolMode: "readonly", globalMode: "overlay", wantType: tools.MountBind, wantReadOnly: true},
		{name: "tool overlay over global readonly", toolMode: "overlay", globalMode: "readonly", wantType: tools.MountBind},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolCfg := map[string]any{"mode": "readwrite"}
			if tt.toolMode != "" {
				toolCfg["mount_mode"] = tt.toolMode
			}

			g := &tools.Git{}
			g.Configure(tools.GlobalConfig{
				ProjectDir:       worktree,
				GitRepoRoot:      repo,
				DefaultMountMode: tt.globalMode,
			}, toolCfg)

			found := false
			for _, b := range g.Bindings(t.TempDir(), t.TempDir()) {
				if b.Source != gitDir {
					continue
				}
				found = true
				ResolveBindingType(&b, tt.toolMode, tt.globalMode)
				if b.Type != tt.wantType {
					t.Errorf("Type = %q, want %q", b.Type, tt.wantType)
				}
				if b.ReadOnly != tt.wantReadOnly {
					t.Errorf("ReadOnly = %v, want %v", b.ReadOnly, tt.wantReadOnly)
				}
			}
			if !found {
				t.Fatalf("no binding for the main repository's .git at %s", gitDir)
			}
		})
	}
}

// TestBuilder_AddProjectBindings_WorktreeLeavesMainRepoAlone verifies that
// when ProjectDir is a worktree path (GitRepoRoot set and distinct), the
// project bindings mount only the worktree — the main repo tree must not
// appear in the mount plan. The git tool handles the .git mount separately.
func TestBuilder_AddProjectBindings_WorktreeLeavesMainRepoAlone(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()

	cfg := &Config{
		HomeDir:     t.TempDir(),
		ProjectDir:  wt,
		GitRepoRoot: repo,
		SandboxHome: t.TempDir(),
		XDGRuntime:  filepath.Join(t.TempDir(), "runtime"),
	}
	b := NewBuilder(cfg)
	b.AddProjectBindings()
	args := b.Build()
	joined := strings.Join(args, " ")

	// Worktree path is bound rw at its host path.
	wantBind := "--bind " + wt + " " + wt
	if !strings.Contains(joined, wantBind) {
		t.Errorf("expected %q in args; got:\n%s", wantBind, joined)
	}
	// Chdir targets the worktree, not the repo.
	wantChdir := "--chdir " + wt
	if !strings.Contains(joined, wantChdir) {
		t.Errorf("expected %q in args; got:\n%s", wantChdir, joined)
	}
	// Main repo path must not appear as a bind source. Since the repo path
	// is a tempdir, a simple substring check is safe — it won't collide with
	// unrelated builder args.
	if strings.Contains(joined, repo) {
		t.Errorf("main repo %q leaked into project bindings:\n%s", repo, joined)
	}
}

// TestBuilder_HiddenDirectoryWarnsOnTerminal covers the security-relevant case of
// a "hidden" rule that resolves to a directory: nothing is hidden, so the user has
// to hear about it at launch. The warning goes through notice, not the sandbox log
// file, because a log file nobody reads is the same as no warning at all.
func TestBuilder_HiddenDirectoryWarnsOnTerminal(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	projectDir := filepath.Join(homeDir, "myproject")
	secretsDir := filepath.Join(projectDir, "secrets")

	if err := os.MkdirAll(filepath.Join(secretsDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"secrets/token", "secrets/nested/key"} {
		if err := os.WriteFile(filepath.Join(projectDir, f), []byte("s3cret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name     string
		pattern  string
		wantWarn bool
	}{
		// Resolves to the directory alone - hides nothing, must be reported.
		{name: "directory only", pattern: "secrets/**", wantWarn: true},
		// Matches the directory *and* every file under it - contents are hidden,
		// so the skipped directory entries are not worth a warning.
		{name: "files inside", pattern: "**/secrets/**", wantWarn: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if err := notice.Setup("", false, &stderr); err != nil {
				t.Fatalf("notice.Setup: %v", err)
			}
			// The mount plan is built after the process enters the running
			// phase, where an ordinary notice write is diverted to the log
			// file. Reproduce that here so the test fails if the warning
			// regresses to a log-only message.
			notice.SetRunning()
			t.Cleanup(func() { _ = notice.Setup("", false, io.Discard) })

			engine := mounts.NewEngine(config.MountsConfig{
				Rules: []config.MountRule{{Pattern: tt.pattern, Mode: "hidden"}},
			}, homeDir)

			b := NewBuilder(&Config{
				HomeDir:      homeDir,
				ProjectDir:   projectDir,
				SandboxHome:  filepath.Join(tmpDir, "sandbox", "home"),
				MountsConfig: engine,
			})
			b.AddProjectBindings()

			out := stderr.String()
			gotWarn := strings.Contains(out, "cannot be hidden")
			if gotWarn != tt.wantWarn {
				t.Errorf("warning on stderr = %v, want %v (output: %q)", gotWarn, tt.wantWarn, out)
			}
			if tt.wantWarn {
				if !strings.Contains(out, secretsDir) {
					t.Errorf("warning does not name the directory: %q", out)
				}
				if !strings.Contains(out, `"secrets/**/*"`) {
					t.Errorf("warning does not suggest a working pattern: %q", out)
				}
				for _, bad := range []string{"readonly", "tmpoverlay", "overlay"} {
					if strings.Contains(out, bad) {
						t.Errorf("warning recommends %q, which does not hide anything: %q", bad, out)
					}
				}
			}
		})
	}
}

func TestBuilder_HiddenSymlinkUsesResolvedDestination(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	projectDir := filepath.Join(homeDir, "myproject")
	target := filepath.Join(projectDir, "secrets", "originals", "argocd-oidc.yaml")
	link := filepath.Join(projectDir, "manifests", "argocd-oidc.yaml")

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{{Pattern: "**/argocd-oidc.yaml", Mode: "hidden"}},
	}, homeDir)
	b := NewBuilder(&Config{
		HomeDir:      homeDir,
		ProjectDir:   projectDir,
		SandboxHome:  filepath.Join(tmpDir, "sandbox", "home"),
		MountsConfig: engine,
	})
	b.AddProjectBindings()
	args := b.Build()

	masks := 0
	for i, arg := range args {
		if i >= 2 && args[i-2] == "--ro-bind" && args[i-1] == "/dev/null" {
			if arg == target {
				masks++
			}
			if arg == link {
				t.Fatalf("hidden rule kept symlink mount destination %q: %v", link, args)
			}
		}
	}
	if masks != 1 {
		t.Fatalf("resolved symlink target %q masked %d times, want 1: %v", target, masks, args)
	}
}

func TestBuilder_ConflictingSymlinkRulesReturnError(t *testing.T) {
	projectDir := t.TempDir()
	target := filepath.Join(projectDir, "secrets", "argocd-oidc.yaml")
	link := filepath.Join(projectDir, "manifests", "argocd-oidc.yaml")

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{
			{Pattern: target, Mode: "hidden"},
			{Pattern: link, Mode: "readonly"},
		},
	}, t.TempDir())
	b := NewBuilder(&Config{
		HomeDir:      t.TempDir(),
		ProjectDir:   projectDir,
		SandboxHome:  t.TempDir(),
		MountsConfig: engine,
	})
	b.AddProjectBindings()

	if err := b.Err(); err == nil {
		t.Fatal("conflicting rules resolving to one target returned no error")
	} else if !strings.Contains(err.Error(), "resolve to the same destination") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuilder_HiddenFilesInsideDirectoryAreDevNulled asserts the remedy the
// warning points at actually works: every file under the directory is replaced
// with /dev/null.
func TestBuilder_HiddenFilesInsideDirectoryAreDevNulled(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "test")
	projectDir := filepath.Join(homeDir, "myproject")

	if err := os.MkdirAll(filepath.Join(projectDir, "secrets", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{
		filepath.Join(projectDir, "secrets", "token"),
		filepath.Join(projectDir, "secrets", "nested", "key"),
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("s3cret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	engine := mounts.NewEngine(config.MountsConfig{
		Rules: []config.MountRule{{Pattern: "**/secrets/**", Mode: "hidden"}},
	}, homeDir)

	b := NewBuilder(&Config{
		HomeDir:      homeDir,
		ProjectDir:   projectDir,
		SandboxHome:  filepath.Join(tmpDir, "sandbox", "home"),
		MountsConfig: engine,
	})
	b.AddProjectBindings()
	args := b.Build()

	for _, f := range files {
		found := false
		for i, arg := range args {
			if arg == f && i >= 2 && args[i-1] == "/dev/null" && args[i-2] == "--ro-bind" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s is not overlaid with /dev/null, args: %v", f, args)
		}
	}
}

// TestBuilder_AddProxyEnvironment_KeepsCredentialOutOfArgv pins the split
// SetSecretEnv exists for: every variable carrying the session credential
// leaves Build() and is handed over through SecretArgs, so the token never
// reaches bwrap's (or pasta's) world-readable command line, while the
// variables that merely say where the proxy is stay in argv.
func TestBuilder_AddProxyEnvironment_KeepsCredentialOutOfArgv(t *testing.T) {
	const token = "fedcba9876543210fedcba9876543210"
	cfg := &Config{
		ProxyEnabled:   true,
		ProxyMITM:      true,
		ProxyPort:      8081,
		ProxyAuthToken: token,
		GatewayIP:      "10.0.2.2",
		ProxyExtraEnv:  []string{"MY_TOOL_PROXY"},
	}

	b := NewBuilder(cfg)
	b.AddProxyEnvironment()
	argv := b.Build()
	secret := b.SecretArgs()

	for _, arg := range argv {
		if strings.Contains(arg, token) {
			t.Errorf("Build() carries the session token in %q", arg)
		}
	}
	if len(secret)%3 != 0 {
		t.Fatalf("SecretArgs() = %v, want --setenv triples", secret)
	}
	got := make(map[string]string)
	for i := 0; i < len(secret); i += 3 {
		if secret[i] != "--setenv" {
			t.Fatalf("SecretArgs()[%d] = %q, want --setenv", i, secret[i])
		}
		got[secret[i+1]] = secret[i+2]
	}
	want := proxyenv.URL("10.0.2.2", 8081, token)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "MY_TOOL_PROXY"} {
		if got[name] != want {
			t.Errorf("SecretArgs %s = %q, want %q", name, got[name], want)
		}
		delete(got, name)
	}
	for name, value := range got {
		t.Errorf("SecretArgs carries %s=%q, which is not a credential", name, value)
	}
	for _, name := range []string{"NO_PROXY", "DEVSANDBOX_PROXY", "NODE_EXTRA_CA_CERTS"} {
		if !slices.Contains(argv, name) {
			t.Errorf("%s missing from Build(); only credential-bearing variables move to SecretArgs", name)
		}
	}
}

// TestBuilder_SetSecretEnv_IsOneNamespaceWithSetEnv pins that a name is one
// entry whichever way it was set: a secret replaces an argv value, a later
// SetEnv replaces the secret, and SetEnvDefault yields to either.
func TestBuilder_SetSecretEnv_IsOneNamespaceWithSetEnv(t *testing.T) {
	setenvValue := func(args []string, name string) (string, bool) {
		for i := 0; i < len(args)-2; i++ {
			if args[i] == "--setenv" && args[i+1] == name {
				return args[i+2], true
			}
		}
		return "", false
	}

	b := NewBuilder(&Config{})
	b.SetEnv("HTTP_PROXY", "from-argv")
	b.SetSecretEnv("HTTP_PROXY", "secret-1")
	if v, ok := setenvValue(b.Build(), "HTTP_PROXY"); ok {
		t.Errorf("Build() still carries HTTP_PROXY=%q after SetSecretEnv", v)
	}
	if v, ok := setenvValue(b.SecretArgs(), "HTTP_PROXY"); !ok || v != "secret-1" {
		t.Errorf("SecretArgs HTTP_PROXY = %q, %v; want secret-1", v, ok)
	}

	b.SetSecretEnv("HTTP_PROXY", "secret-2")
	if got := b.SecretArgs(); len(got) != 3 || got[2] != "secret-2" {
		t.Errorf("second SetSecretEnv: SecretArgs() = %v, want one entry with secret-2", got)
	}

	b.SetEnvDefault("HTTP_PROXY", "default")
	if _, ok := setenvValue(b.Build(), "HTTP_PROXY"); ok {
		t.Error("SetEnvDefault overrode a secret of the same name")
	}

	b.SetEnv("HTTP_PROXY", "from-argv-again")
	if b.SecretArgs() != nil {
		t.Errorf("SetEnv left the secret in place: SecretArgs() = %v", b.SecretArgs())
	}
	if v, ok := setenvValue(b.Build(), "HTTP_PROXY"); !ok || v != "from-argv-again" {
		t.Errorf("Build() HTTP_PROXY = %q, %v; want from-argv-again", v, ok)
	}
}
