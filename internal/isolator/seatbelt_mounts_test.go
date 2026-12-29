package isolator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"devsandbox/internal/config"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/seatbelt"
)

// nativeResolvedConfig resolves the paths as prepareNative does before it
// applies mount rules.
func nativeResolvedConfig(t *testing.T) *sandbox.Config {
	t.Helper()
	cfg := nativeTestConfig(t)
	for _, field := range []*string{&cfg.ProjectDir, &cfg.HomeDir, &cfg.SandboxRoot, &cfg.SandboxHome} {
		resolved, err := filepath.EvalSymlinks(*field)
		if err != nil {
			t.Fatal(err)
		}
		*field = resolved
	}
	return cfg
}

func TestNativeMountRules(t *testing.T) {
	cfg := nativeResolvedConfig(t)
	shared := filepath.Join(cfg.HomeDir, "shared")
	docs := filepath.Join(cfg.ProjectDir, "docs")
	key := filepath.Join(cfg.ProjectDir, "secrets", "key")
	alias := filepath.Join(cfg.ProjectDir, "secrets", "alias")
	nativeWrite(t, filepath.Join(shared, "data"), "host data")
	nativeWrite(t, filepath.Join(docs, "a.md"), "docs")
	nativeWrite(t, key, "key")
	if err := os.Symlink(filepath.Join(shared, "data"), alias); err != nil {
		t.Fatal(err)
	}
	// The workload can plant this link. A rule for it must not open the host home.
	if err := os.Symlink(cfg.HomeDir, filepath.Join(cfg.ProjectDir, "vendor")); err != nil {
		t.Fatal(err)
	}
	cfg.MountsConfig = mounts.NewEngine(config.MountsConfig{Rules: []config.MountRule{
		{Pattern: "~/shared", Mode: "readonly"},
		{Pattern: "docs", Mode: "readonly"},
		{Pattern: "vendor", Mode: "readonly"},
		{Pattern: "secrets/*", Mode: "hidden"},
	}}, cfg.HomeDir)
	p := &nativePlan{}
	if err := p.applyMountRules(cfg); err != nil {
		t.Fatal(err)
	}
	if want := []string{shared, docs}; !slices.Equal(p.policy.ReadOnly, want) {
		t.Fatalf("read-only paths = %q, want %q", p.policy.ReadOnly, want)
	}
	// A hidden rule follows its link: hiding the target exposes nothing.
	for _, hidden := range []string{key, alias, filepath.Join(shared, "data")} {
		if !slices.Contains(p.policy.DenyRead, hidden) {
			t.Errorf("not hidden: %s in %q", hidden, p.policy.DenyRead)
		}
	}
	profile, err := p.policy.Profile()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(profile, `(subpath "`+cfg.HomeDir+`")`) {
		t.Fatal("a planted link made the host home readable")
	}
	// A denial comes after every grant, so the hidden file inside the readable
	// directory stays hidden.
	grant := strings.Index(profile, `(allow file-read* (subpath "`+shared+`"))`)
	denial := strings.Index(profile, `(deny file-read* file-read-metadata file-write* (subpath "`+filepath.Join(shared, "data")+`"))`)
	if grant < 0 || denial < grant {
		t.Fatalf("hidden path is not denied after the read-only grant: grant %d, denial %d", grant, denial)
	}
}

// A rule written in another letter case than the volume stores must still
// hide its path. This runs on a case-insensitive volume only.
func TestNativeMountRulesStoredSpelling(t *testing.T) {
	cfg := nativeResolvedConfig(t)
	secret := filepath.Join(cfg.HomeDir, "Private", "Key")
	nativeWrite(t, secret, "key")
	typed := filepath.Join(cfg.HomeDir, "private", "KEY")
	if _, err := os.Lstat(typed); err != nil {
		t.Skipf("this volume is case-sensitive: %v", err)
	}
	for mode, paths := range map[string]func(*nativePlan) []string{
		"hidden":   func(p *nativePlan) []string { return p.policy.DenyRead },
		"readonly": func(p *nativePlan) []string { return p.policy.ReadOnly },
	} {
		cfg.MountsConfig = mounts.NewEngine(config.MountsConfig{Rules: []config.MountRule{{Pattern: typed, Mode: mode}}}, cfg.HomeDir)
		p := &nativePlan{}
		if err := p.applyMountRules(cfg); err != nil {
			t.Fatal(err)
		}
		if got := paths(p); !slices.Equal(got, []string{secret}) {
			t.Errorf("%s rule for %s names %q, want %q", mode, typed, got, secret)
		}
	}
}

func TestNativeMountRulesKeepSandboxState(t *testing.T) {
	for _, mode := range []string{"readonly", "hidden"} {
		cfg := nativeResolvedConfig(t)
		cfg.MountsConfig = mounts.NewEngine(config.MountsConfig{Rules: []config.MountRule{
			{Pattern: filepath.Dir(cfg.SandboxRoot), Mode: mode},
		}}, cfg.HomeDir)
		p := &nativePlan{}
		if err := p.applyMountRules(cfg); err == nil || !strings.Contains(err.Error(), "sandbox state directory") {
			t.Fatalf("%s rule over the sandbox state: %v", mode, err)
		}
	}
}

func TestPrepareNativeOptIns(t *testing.T) {
	cfg := nativeTestConfig(t)
	cfg.ProjectName = "app-1a2b3c4d-seatbelt"
	cfg.ToolsConfig = map[string]any{}
	for _, tool := range tools.All() {
		cfg.ToolsConfig[tool.Name()] = map[string]any{"mount_mode": "disabled"}
	}
	p, err := prepareNative(&RunConfig{SandboxCfg: cfg, AppCfg: &config.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	if p.policy.LocalBinding || p.policy.Trustd {
		t.Fatalf("policy widened without the opt-in: %+v", p.policy)
	}
	if p.policy.DenialTag != "devsandbox-app-1a2b3c4d-seatbelt" {
		t.Fatalf("denial tag = %q", p.policy.DenialTag)
	}
	if value, set := p.env["JAVA_TOOL_OPTIONS"]; set {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q without a loopback rule", value)
	}
	enabled := true
	app := &config.Config{}
	app.Sandbox.Seatbelt.AllowLocalBinding = &enabled
	app.Sandbox.Seatbelt.AllowTrustd = &enabled
	p, err = prepareNative(&RunConfig{SandboxCfg: cfg, AppCfg: app})
	if err != nil {
		t.Fatal(err)
	}
	if !p.policy.LocalBinding || !p.policy.Trustd {
		t.Fatalf("opt-ins did not reach the policy: %+v", p.policy)
	}
	// A JVM cannot reach a loopback port through its default dual-stack socket.
	if got := p.env["JAVA_TOOL_OPTIONS"]; got != nativeJavaIPv4 {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q, want %q", got, nativeJavaIPv4)
	}
	cfg.EnvVars = map[string]string{"JAVA_TOOL_OPTIONS": "-Xmx1g"}
	p, err = prepareNative(&RunConfig{SandboxCfg: cfg, AppCfg: app})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.env["JAVA_TOOL_OPTIONS"], "-Xmx1g "+nativeJavaIPv4; got != want {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q, want %q", got, want)
	}
	if got := nativeJavaToolOptions("-Xmx1g " + nativeJavaIPv4); got != "-Xmx1g "+nativeJavaIPv4 {
		t.Fatalf("the flag was added twice: %q", got)
	}
}

func TestNativeCommandFits(t *testing.T) {
	run := &RunConfig{SandboxCfg: nativeTestConfig(t), Command: []string{"true"}}
	small := nativeCommand(context.Background(), run, "profile", map[string]string{"A": "b"})
	if err := nativeCommandFits(small, "profile", seatbelt.Policy{}); err != nil {
		t.Fatal(err)
	}
	profile := strings.Repeat("x", nativeArgMax)
	large := nativeCommand(context.Background(), run, profile, nil)
	err := nativeCommandFits(large, profile, seatbelt.Policy{DenyRead: []string{"/a", "/b"}})
	if err == nil || !strings.Contains(err.Error(), "does not fit on a command line") || !strings.Contains(err.Error(), "2 hidden paths") {
		t.Fatalf("oversized policy: %v", err)
	}
}

func TestNativeCopyIsPrivate(t *testing.T) {
	cfg := nativeTestConfig(t)
	object := filepath.Join(cfg.HomeDir, "object")
	program := filepath.Join(cfg.HomeDir, "program")
	nativeWrite(t, object, "object")
	nativeWrite(t, program, "program")
	if err := os.Chmod(object, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(cfg.SandboxHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for name, want := range map[string]os.FileMode{object: 0o600, program: 0o711} {
		rel := filepath.Join("copy", filepath.Base(name))
		if err := nativeCopy(root, name, rel, nil); err != nil {
			t.Fatal(err)
		}
		info, err := root.Stat(rel)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("copy of %s: mode %v, want %v: %v", name, info.Mode().Perm(), want, err)
		}
	}
	// On macOS the copy is a clone that shares blocks with its source. A write
	// to the copy must not reach the host file.
	copied := filepath.Join(cfg.SandboxHome, "copy", "object")
	if nativeRead(t, copied) != "object" {
		t.Fatal("copy has other content than its source")
	}
	if err := os.WriteFile(copied, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if nativeRead(t, object) != "object" {
		t.Fatal("a write to the copy changed the host file")
	}
	if err := nativeCopy(root, object, filepath.Join("copy", "object"), nil); err == nil {
		t.Fatal("copy replaced an existing destination")
	}
}
