package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devsandbox/internal/herdrproxy"
)

func TestCollectCacheMounts(t *testing.T) {
	// CollectCacheMounts depends on host tool availability (exec.LookPath),
	// so we only assert structural invariants rather than specific counts.
	mounts := CollectCacheMounts()

	for _, m := range mounts {
		if m.Name == "" {
			t.Error("CacheMount has empty Name")
		}
		if m.EnvVar == "" {
			t.Error("CacheMount has empty EnvVar")
		}
		if m.FullPath() == "" {
			t.Error("CacheMount has empty FullPath()")
		}
	}
}

func TestAllReturnsRegisteredTools(t *testing.T) {
	tools := All()
	if len(tools) == 0 {
		t.Fatal("All() returned no tools, expected at least one registered tool")
	}

	// Verify sorted order
	for i := 1; i < len(tools); i++ {
		if tools[i].Name() < tools[i-1].Name() {
			t.Errorf("All() not sorted: %s comes after %s", tools[i].Name(), tools[i-1].Name())
		}
	}
}

// TestRegistry_NoWritableBindUnderHostHome pins that no tool hands the sandbox
// a writable bind of anything under the real home directory.
//
// A host config file the host itself reads back is the dangerous case:
// ~/.claude.json was bound read-write, so a sandboxed agent could plant an
// mcpServers entry the host's Claude Code then launched. Files like that are
// seeded into the sandbox home instead (Claude.Setup is the worked example),
// and an explicit `Type: MountBind` without ReadOnly is the only way a tool can
// force a writable host bind past the mount-mode policy - which is what this
// test scans for.
//
// The fixture mirrors production: the sandbox home is nested inside the host
// home, so a binding whose source is sandbox state is under homeDir too, and
// the project lives outside it, so git's project-tree binds stay out of the
// set. The exceptions below are the deliberate identical-path binds the host
// does not read as config; each is exercised, not merely declared, so the
// allowlist cannot drift from the bindings it excuses.
func TestRegistry_NoWritableBindUnderHostHome(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	sandboxHome := filepath.Join(homeDir, ".local", "share", "devsandbox", "project-0123abcd", "home")
	projectDir := filepath.Join(tmp, "project")
	zellijSocketDir := filepath.Join(homeDir, ".run", "zellij")
	for _, d := range []string{sandboxHome, projectDir, zellijSocketDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SOCKET_DIR", zellijSocketDir)
	t.Setenv("HERDR_ENV", "1")

	exceptions := map[string]string{
		// The whole point of the directory is that the sandbox's writes reach
		// the host, at an identical path; nothing on the host reads it as
		// configuration (sharedtmp.go).
		SharedTmpPath(homeDir, sandboxHome): "shared temp directory",
		// Unix sockets cannot be reached through an overlay, and the bind is
		// opt-in via [tools.zellij] enabled and only inside a zellij session.
		zellijSocketDir: "zellij socket directory",
		// devsandbox's own filtered proxy socket in the host run directory,
		// which connect(2) needs write permission on.
		filepath.Join(HostRunDir(sandboxHome), herdrProxySocketName): "herdr proxy socket",
	}
	// Per-tool settings that reach the widest writable set: zellij binds
	// nothing until enabled, and readwrite is git's most permissive mode.
	toolConfigs := map[string]map[string]any{
		"zellij": {"enabled": true},
		"git":    {"mode": "readwrite"},
	}
	global := GlobalConfig{HomeDir: homeDir, ProjectDir: projectDir, DefaultMountMode: "split"}

	seen := map[string]bool{}
	for _, tool := range All() {
		if configurable, ok := tool.(ToolWithConfig); ok {
			configurable.Configure(global, toolConfigs[tool.Name()])
			t.Cleanup(func() { configurable.Configure(GlobalConfig{}, nil) })
		}
		if h, ok := tool.(*Herdr); ok {
			// The socket binding is emitted only once Start has attached a
			// proxy; Bindings checks the pointer for nil and nothing else.
			saved := h.proxy
			h.proxy = &herdrproxy.Proxy{}
			t.Cleanup(func() { h.proxy = saved })
		}

		bindings := tool.Bindings(homeDir, sandboxHome)
		if _, ok := tool.(ToolWithSharedTmp); ok {
			bindings = append(bindings, SharedTmpBinding(homeDir, sandboxHome)...)
		}
		for _, b := range bindings {
			if b.Type != MountBind || b.ReadOnly {
				continue
			}
			if !underDir(homeDir, b.Source) {
				continue
			}
			if what, ok := exceptions[b.Source]; ok {
				seen[what] = true
				continue
			}
			t.Errorf("tool %s emits a writable bind of %s (dest %q) under the host home; seed a copy into the sandbox home instead", tool.Name(), b.Source, b.Dest)
		}
	}

	for _, what := range exceptions {
		if !seen[what] {
			t.Errorf("the %s exception was never exercised: the fixture no longer reaches the binding it excuses", what)
		}
	}
}

// TestRegistry_NoDuplicateBindingDest pins that no two tools claim the same
// mount destination. The builder applies every available tool's bindings in
// sequence, and a destination claimed twice is a trackMount panic on bwrap and a
// "Duplicate mount point" error on Docker - which is how oh-my-zsh and shell-zsh
// both declaring ~/.oh-my-zsh reached a launch failure.
func TestRegistry_NoDuplicateBindingDest(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	sandboxHome := filepath.Join(homeDir, ".local", "share", "devsandbox", "project-0123abcd", "home")
	if err := os.MkdirAll(sandboxHome, 0o755); err != nil {
		t.Fatal(err)
	}

	owner := map[string]string{}
	for _, tool := range All() {
		for _, b := range tool.Bindings(homeDir, sandboxHome) {
			dest := bindingDest(b)
			if prev, ok := owner[dest]; ok {
				t.Errorf("%s and %s both bind %s", prev, tool.Name(), dest)
				continue
			}
			owner[dest] = tool.Name()
		}
	}
}

// underDir reports whether path is dir or lexically inside it.
func underDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// TestRegistry_NoBindSourceInSandboxHome scans every tool for a binding whose
// source is inside the sandbox home.
//
// The home is writable from inside the sandbox, so a source there is a path
// the sandbox can replace with a symlink to a host file. A launch whose Setup
// does not rewrite the source then mounts that file into the sandbox. Files
// devsandbox generates for a binding belong in GeneratedDir, and sockets in
// HostRunDir.
func TestRegistry_NoBindSourceInSandboxHome(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	sandboxHome := filepath.Join(homeDir, ".local", "share", "devsandbox", "project-0123abcd", "home")
	projectDir := filepath.Join(tmp, "project")
	for _, d := range []string{
		sandboxHome, projectDir,
		// Host state that makes each Setup reach its write.
		filepath.Join(homeDir, ".config"),
		filepath.Join(homeDir, ".tmux", "plugins"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	isolateGitEnv(t, homeDir)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HERDR_ENV", "1")
	writeFile(t, filepath.Join(homeDir, ".gitconfig"), "[user]\n\tname = Test\n\temail = test@example.com\n")
	writeFile(t, filepath.Join(homeDir, ".config", "starship.toml"), "[character]\n")
	writeFile(t, filepath.Join(homeDir, ".p10k.zsh"), "# p10k\n")

	// What an earlier session could have left where the generated files used
	// to be. The host has no ~/.tmux.conf, so tmux's Setup writes nothing and
	// its binding must not fall back to this one.
	victim := filepath.Join(tmp, "victim")
	writeFile(t, victim, "host file the sandbox must not reach\n")
	for _, name := range []string{".tmux.conf", ".p10k.zsh", ".gitconfig.safe", ".git-config.safe", ".flatpak-info", ".oh-my-zsh-custom"} {
		if err := os.Symlink(victim, filepath.Join(sandboxHome, name)); err != nil {
			t.Fatal(err)
		}
	}

	global := GlobalConfig{HomeDir: homeDir, ProjectDir: projectDir, DefaultMountMode: "split"}
	checked := 0
	for _, tool := range All() {
		if configurable, ok := tool.(ToolWithConfig); ok {
			configurable.Configure(global, nil)
			t.Cleanup(func() { configurable.Configure(GlobalConfig{}, nil) })
		}
		if h, ok := tool.(*Herdr); ok {
			saved := h.proxy
			h.proxy = &herdrproxy.Proxy{}
			t.Cleanup(func() { h.proxy = saved })
		}
		if setup, ok := tool.(ToolWithSetup); ok {
			if err := setup.Setup(homeDir, sandboxHome); err != nil {
				t.Fatalf("tool %s setup: %v", tool.Name(), err)
			}
		}

		bindings := tool.Bindings(homeDir, sandboxHome)
		if _, ok := tool.(ToolWithSharedTmp); ok {
			bindings = append(bindings, SharedTmpBinding(homeDir, sandboxHome)...)
		}
		for _, b := range bindings {
			checked++
			if underDir(sandboxHome, b.Source) {
				t.Errorf("tool %s binds %s (dest %q) from inside the sandbox home", tool.Name(), b.Source, b.Dest)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no binding was checked: the fixture no longer reaches the registry")
	}

	// The fixture has to reach the generated files, or the scan above proves
	// nothing about them.
	for _, name := range []string{".gitconfig.safe", "starship.toml", ".p10k.zsh", ".flatpak-info"} {
		if _, err := os.Stat(generatedPath(sandboxHome, name)); err != nil {
			t.Errorf("Setup did not generate %s: %v", name, err)
		}
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "host file the sandbox must not reach\n" {
		t.Errorf("the host file was written through a symlink: content = %q, err = %v", got, err)
	}
}

// The oh-my-zsh tool used to generate a plugin at launch. It built a copy of the
// custom directory out of symlinks to the host's entries and created the plugin
// directory through the "plugins" link, which is the host's real directory. The
// indicator comes from ShellInit now, so a launch writes nothing and mounts
// nothing below ~/.oh-my-zsh.
func TestOhMyZsh_WritesAndMountsNothingOfItsOwn(t *testing.T) {
	homeDir := t.TempDir()
	sandboxHome := filepath.Join(t.TempDir(), "home")

	var tool Tool = &OhMyZsh{}
	if _, ok := tool.(ToolWithSetup); ok {
		t.Error("oh-my-zsh has a Setup again: it must not write at launch")
	}

	omzDir := filepath.Join(homeDir, ".oh-my-zsh")
	bindings := tool.Bindings(homeDir, sandboxHome)
	if len(bindings) != 1 || bindings[0].Source != omzDir || bindings[0].Dest != "" {
		t.Errorf("bindings = %+v, want only %s", bindings, omzDir)
	}
	if tool.ShellInit("zsh") == "" {
		t.Error("the sandbox indicator is gone from the zsh init")
	}
}
