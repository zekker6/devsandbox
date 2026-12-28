package sandbox

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"devsandbox/internal/config"
	"devsandbox/internal/notice"
	"devsandbox/internal/sandbox/mounts"
)

// mountRuleFixture is a home with a project in it and a directory outside the
// project that no rule names.
type mountRuleFixture struct {
	home, project, secret string
}

func newMountRuleFixture(t *testing.T) mountRuleFixture {
	t.Helper()
	// Resolved, so a symlinked TMPDIR does not put a link above the project.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := mountRuleFixture{
		home:    filepath.Join(tmp, "home", "u"),
		project: filepath.Join(tmp, "home", "u", "proj"),
		secret:  filepath.Join(tmp, "home", "u", ".ssh"),
	}
	for _, dir := range []string{f.project, f.secret} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// build applies rules the way a launch does and returns the bwrap arguments and
// everything written to the terminal.
func (f mountRuleFixture) build(t *testing.T, projectDir string, rules ...config.MountRule) ([]string, string) {
	t.Helper()
	var stderr bytes.Buffer
	if err := notice.Setup("", false, &stderr); err != nil {
		t.Fatalf("notice.Setup: %v", err)
	}
	// The mount plan is built in the running phase; see reportUnhiddenDirs.
	notice.SetRunning()
	t.Cleanup(func() { _ = notice.Setup("", false, io.Discard) })

	b := NewBuilder(&Config{
		HomeDir:      f.home,
		ProjectDir:   projectDir,
		SandboxHome:  filepath.Join(filepath.Dir(filepath.Dir(f.home)), "sb", "home"),
		MountsConfig: mounts.NewEngine(config.MountsConfig{Rules: rules}, f.home),
	})
	b.AddCustomMounts()
	b.AddHomeCustomMounts()
	b.applyProjectCustomMounts()
	if err := b.Err(); err != nil {
		t.Fatalf("build: %v", err)
	}
	return b.Build(), stderr.String()
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// TestBuilder_MountRuleDoesNotFollowSymlinkOutOfProject is the regression test
// for a rule written for a path in the project binding whatever a symlink at
// that path names. The link is the sandbox's to plant, so `node_modules ->
// ~/.ssh` turned a rule for `**/node_modules` into a mount of the host's keys.
func TestBuilder_MountRuleDoesNotFollowSymlinkOutOfProject(t *testing.T) {
	for _, mode := range []string{"readonly", "readwrite", "overlay", "tmpoverlay"} {
		for _, form := range []string{"relative glob", "absolute path", "link in a parent directory"} {
			t.Run(mode+"/"+form, func(t *testing.T) {
				f := newMountRuleFixture(t)
				var pattern string
				switch form {
				case "relative glob":
					symlink(t, f.secret, filepath.Join(f.project, "node_modules"))
					pattern = "**/node_modules"
				case "absolute path":
					symlink(t, f.secret, filepath.Join(f.project, "node_modules"))
					pattern = filepath.Join(f.project, "node_modules")
				case "link in a parent directory":
					if err := os.Mkdir(filepath.Join(f.secret, "node_modules"), 0o700); err != nil {
						t.Fatal(err)
					}
					symlink(t, f.secret, filepath.Join(f.project, "web"))
					pattern = "web/node_modules"
				}

				args, out := f.build(t, f.project, config.MountRule{Pattern: pattern, Mode: mode})

				for _, arg := range args {
					if arg == f.secret || strings.HasPrefix(arg, f.secret+"/") {
						t.Fatalf("rule %q (%s) put %s into the mount plan: %v", pattern, mode, arg, args)
					}
				}
				if !strings.Contains(out, "was not applied") || !strings.Contains(out, f.secret) {
					t.Errorf("no warning names the skipped link target; got %q", out)
				}
			})
		}
	}
}

// TestBuilder_MountRuleFollowsSymlinkInsideProject pins what the check must
// leave alone: a link that stays in the project reaches nothing new.
func TestBuilder_MountRuleFollowsSymlinkInsideProject(t *testing.T) {
	f := newMountRuleFixture(t)
	target := filepath.Join(f.project, "shared", "node_modules")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, filepath.Join(f.project, "web", "node_modules"))

	args, out := f.build(t, f.project, config.MountRule{Pattern: "web/node_modules", Mode: "readonly"})

	if !slices.Contains(args, target) {
		t.Errorf("link inside the project was not followed to %s: %v", target, args)
	}
	if strings.Contains(out, "was not applied") {
		t.Errorf("warned about a link that stays inside the project: %q", out)
	}
}

// TestBuilder_MountRuleFollowsHostOwnedSymlink covers the configuration the
// link-following exists for: a path in the host home that a dotfile manager
// made a link. The sandbox cannot write there, so the link is the user's.
func TestBuilder_MountRuleFollowsHostOwnedSymlink(t *testing.T) {
	f := newMountRuleFixture(t)
	target := filepath.Join(f.home, "dotfiles", "nvim")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.home, ".config", "nvim")
	symlink(t, target, link)

	args, out := f.build(t, f.project, config.MountRule{Pattern: link, Mode: "readonly"})

	if !slices.Contains(args, target) {
		t.Errorf("host-owned link was not followed to %s: %v", target, args)
	}
	if strings.Contains(out, "was not applied") {
		t.Errorf("warned about a link the sandbox cannot write: %q", out)
	}
}

// TestBuilder_MountRuleInSymlinkedProject covers a project reached through a
// symlinked path. That link is above the project, not in it.
func TestBuilder_MountRuleInSymlinkedProject(t *testing.T) {
	f := newMountRuleFixture(t)
	target := filepath.Join(f.project, "node_modules")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(f.home, "link-to-proj")
	symlink(t, f.project, spelled)

	args, out := f.build(t, spelled, config.MountRule{Pattern: "**/node_modules", Mode: "readonly"})

	if !slices.Contains(args, filepath.Join(spelled, "node_modules")) {
		t.Errorf("rule not applied in a project reached through a symlink: %v", args)
	}
	if strings.Contains(out, "was not applied") {
		t.Errorf("warned about the link the project is reached through: %q", out)
	}
}

// TestBuilder_HiddenRuleFollowsSymlinkOutOfProject pins that a hidden rule is
// never skipped: masking the target exposes nothing, and skipping it would
// leave a file the user asked to hide readable.
func TestBuilder_HiddenRuleFollowsSymlinkOutOfProject(t *testing.T) {
	f := newMountRuleFixture(t)
	target := filepath.Join(f.secret, "token")
	if err := os.WriteFile(target, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, filepath.Join(f.project, ".env"))

	args, out := f.build(t, f.project, config.MountRule{Pattern: "**/.env", Mode: "hidden"})

	masked := false
	for i := 2; i < len(args); i++ {
		if args[i-2] == "--ro-bind" && args[i-1] == "/dev/null" && args[i] == target {
			masked = true
		}
	}
	if !masked {
		t.Errorf("hidden rule did not mask the link target %s: %v", target, args)
	}
	if strings.Contains(out, "was not applied") {
		t.Errorf("hidden rule reported as skipped: %q", out)
	}
}

// TestBuilder_MountRuleDoesNotFollowSymlinkOutOfReadWriteMount covers the other
// tree a sandbox writes at a host path: one a readwrite rule opened.
func TestBuilder_MountRuleDoesNotFollowSymlinkOutOfReadWriteMount(t *testing.T) {
	f := newMountRuleFixture(t)
	work := filepath.Join(f.home, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, f.secret, filepath.Join(work, "cache"))

	args, out := f.build(t, f.project,
		config.MountRule{Pattern: work, Mode: "readwrite"},
		config.MountRule{Pattern: filepath.Join(work, "cache"), Mode: "readonly"},
	)

	if slices.Contains(args, f.secret) {
		t.Fatalf("link inside a readwrite mount put %s into the mount plan: %v", f.secret, args)
	}
	if !strings.Contains(out, "was not applied") {
		t.Errorf("no warning for the skipped link; got %q", out)
	}
}

func TestFollowedSymlinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join(root, "real"), filepath.Join(root, "abs"))
	symlink(t, "real/sub", filepath.Join(root, "rel"))
	// `..` after a link is physical: it leaves real/sub, not the link's directory.
	symlink(t, "rel/..", filepath.Join(root, "up"))
	symlink(t, "loop", filepath.Join(root, "loop"))

	tests := []struct {
		path      string
		want      string
		wantLinks []string
	}{
		{filepath.Join(root, "real", "sub"), filepath.Join(root, "real", "sub"), nil},
		{filepath.Join(root, "abs", "sub"), filepath.Join(root, "real", "sub"), []string{filepath.Join(root, "abs")}},
		{filepath.Join(root, "rel"), filepath.Join(root, "real", "sub"), []string{filepath.Join(root, "rel")}},
		{filepath.Join(root, "up"), filepath.Join(root, "real"), []string{filepath.Join(root, "up"), filepath.Join(root, "rel")}},
	}
	for _, tt := range tests {
		got, links, err := followedSymlinks(tt.path)
		if err != nil {
			t.Errorf("followedSymlinks(%s): %v", tt.path, err)
			continue
		}
		if got != tt.want || !slices.Equal(links, tt.wantLinks) {
			t.Errorf("followedSymlinks(%s) = %s via %v, want %s via %v", tt.path, got, links, tt.want, tt.wantLinks)
		}
	}

	if _, _, err := followedSymlinks(filepath.Join(root, "loop")); err == nil {
		t.Error("a symlink loop resolved")
	}
	if _, _, err := followedSymlinks(filepath.Join(root, "absent")); !os.IsNotExist(err) {
		t.Errorf("missing path: err = %v, want not-exist", err)
	}
}

// TestResolveMountRulePath_FollowsAsManyLinksAsTheKernel: a chain of 40 links
// is one the kernel resolves, so the pattern expansion reports it. The resolver
// stopped at 39 and failed the launch on a chain sandboxed code can plant.
func TestResolveMountRulePath_FollowsAsManyLinksAsTheKernel(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chain := func(name string, links int) string {
		target := filepath.Join(dir, name+"-target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for i := range links {
			link := filepath.Join(dir, name+"-"+strconv.Itoa(i))
			symlink(t, target, link)
			target = link
		}
		return target
	}

	head := chain("ok", maxSymlinkHops)
	if _, err := os.Stat(head); err != nil {
		t.Skipf("this kernel does not resolve %d links: %v", maxSymlinkHops, err)
	}
	got, err := resolveMountRulePath(head)
	if err != nil || got != filepath.Join(dir, "ok-target") {
		t.Errorf("resolveMountRulePath over %d links = %q, %v", maxSymlinkHops, got, err)
	}
	if _, _, err := followedSymlinks(head); err != nil {
		t.Errorf("followedSymlinks over %d links: %v", maxSymlinkHops, err)
	}

	if _, err := resolveMountRulePath(chain("long", maxSymlinkHops+1)); err == nil {
		t.Errorf("resolveMountRulePath resolved %d links", maxSymlinkHops+1)
	}
}

// TestBuilder_MountRuleSymlinkSkipIsReportedOnce: a relative pattern reaches the
// same link once as the path relative to the working directory and once as the
// path in the project.
func TestBuilder_MountRuleSymlinkSkipIsReportedOnce(t *testing.T) {
	f := newMountRuleFixture(t)
	symlink(t, f.secret, filepath.Join(f.project, "node_modules"))
	t.Chdir(f.project)

	args, stderr := f.build(t, f.project, config.MountRule{Pattern: "node_modules", Mode: "readonly"})
	if slices.Contains(args, f.secret) {
		t.Errorf("the link target was mounted: %v", args)
	}
	if n := strings.Count(stderr, "was not applied"); n != 1 {
		t.Errorf("%d alerts for one link, want 1:\n%s", n, stderr)
	}
	if !strings.Contains(stderr, "outside "+f.project+",") {
		t.Errorf("the alert does not name the directory the link is in:\n%s", stderr)
	}
}
