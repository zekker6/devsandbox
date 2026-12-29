package sandbox

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/config"
	"devsandbox/internal/notice"
	"devsandbox/internal/proxyenv"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/termsafe"
)

const (
	// initialArgsCapacity is the initial capacity for bwrap arguments slice.
	initialArgsCapacity = 128
	// initialMountsCapacity is the initial capacity for mount tracking slice.
	initialMountsCapacity = 64

	nixStore = "/nix/store"
	// nixOSEtcStatic links into the store; NixOS /etc entries point through it.
	nixOSEtcStatic = "/etc/static"
)

// getCaller returns the name of the calling function (skipping n frames).
func getCaller(skip int) string {
	pc, _, _, ok := runtime.Caller(skip)
	if !ok {
		return "unknown"
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return "unknown"
	}
	// Extract just the function name
	name := fn.Name()
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}

// mountInfo tracks information about a mount for conflict detection.
type mountInfo struct {
	dest     string
	source   string
	readOnly bool
	caller   string // function that added this mount for error messages
}

type Builder struct {
	cfg            *Config
	args           []string
	overlaySrcSeen bool // tracks if OverlaySrc was called before overlay mount
	nixOS          bool
	nixUserBins    []string
	mounts         []mountInfo
	customMounts   map[string]mounts.Rule
	// skippedLinks holds the symlinks applyMountRuleSet already reported.
	skippedLinks map[string]bool
	err          error // captures errors from build steps (e.g., critical tool setup failures)
	// warnedHiddenDirs deduplicates the "hidden rule matched a directory" warning
	// across the three mount passes, keyed by absolute path.
	warnedHiddenDirs map[string]bool
	// secretEnv holds the --setenv pairs kept out of args; see SetSecretEnv.
	secretEnv []secretEnvEntry
	// Cached per-Builder discovery results so repeated passes (AddTools,
	// AddEnvironment, custom mount passes) do not re-scan PATH or re-glob disk.
	availTools           []tools.Tool
	availToolsLoaded     bool
	expandedMounts       map[string]mounts.Rule
	expandedMountsLoaded bool
}

func (b *Builder) availableTools() []tools.Tool {
	if !b.availToolsLoaded {
		b.availTools = tools.Available(b.cfg.HomeDir)
		b.availToolsLoaded = true
	}
	return b.availTools
}

func (b *Builder) expandedCustomMounts() map[string]mounts.Rule {
	if !b.expandedMountsLoaded {
		b.expandedMounts = b.cfg.MountsConfig.ExpandedPaths()
		b.expandedMountsLoaded = true
	}
	return b.expandedMounts
}

type secretEnvEntry struct {
	name, value string
}

func NewBuilder(cfg *Config) *Builder {
	return &Builder{
		cfg:          cfg,
		args:         make([]string, 0, initialArgsCapacity),
		mounts:       make([]mountInfo, 0, initialMountsCapacity),
		customMounts: make(map[string]mounts.Rule),
		skippedLinks: make(map[string]bool),
	}
}

// logWarnf logs a warning via the configured logger, if any.
func (b *Builder) logWarnf(format string, args ...any) {
	if b.cfg.Logger != nil {
		b.cfg.Logger.Warnf(format, args...)
	}
}

// trackMount records a mount and checks for conflicts.
// Panics if:
// - The exact destination was already mounted (ambiguous)
// - This mount would shadow an existing child mount (parent after child)
//
// Note: We use filepath.Clean on destination paths, not symlink resolution,
// because destinations are paths in the sandbox namespace (not host paths).
// Symlink resolution would incorrectly resolve host symlinks like /etc/localtime.
func (b *Builder) trackMount(dest, source string, readOnly bool, caller string) {
	dest = filepath.Clean(dest)

	for _, existing := range b.mounts {
		existingDest := filepath.Clean(existing.dest)

		// Check for exact same destination
		if dest == existingDest {
			panic(fmt.Sprintf(
				"builder: ambiguous mount - %s already mounted by %s, cannot mount again by %s\n"+
					"  existing: %s -> %s (ro=%v)\n"+
					"  new:      %s -> %s (ro=%v)",
				dest, existing.caller, caller,
				existing.source, existingDest, existing.readOnly,
				source, dest, readOnly,
			))
		}

		// Check if new mount is a parent of existing mount (would shadow it)
		// A parent mount after a child mount shadows the child
		if isParentPath(dest, existingDest) {
			panic(fmt.Sprintf(
				"builder: mount ordering error - mounting parent %s after child %s would shadow it\n"+
					"  child mounted by:  %s (%s -> %s, ro=%v)\n"+
					"  parent mounted by: %s (%s -> %s, ro=%v)\n"+
					"  Fix: mount parent paths before child paths",
				dest, existingDest,
				existing.caller, existing.source, existingDest, existing.readOnly,
				caller, source, dest, readOnly,
			))
		}
	}

	b.mounts = append(b.mounts, mountInfo{
		dest:     dest,
		source:   source,
		readOnly: readOnly,
		caller:   caller,
	})
}

// isParentPath checks if parent is a parent directory of child.
// Both paths should already be cleaned before calling.
func isParentPath(parent, child string) bool {
	parent = filepath.Clean(parent)
	child = filepath.Clean(child)

	if parent == child {
		return false
	}

	// Ensure parent ends with separator for proper prefix check
	if !strings.HasSuffix(parent, string(filepath.Separator)) {
		parent += string(filepath.Separator)
	}

	return strings.HasPrefix(child, parent)
}

func (b *Builder) Build() []string {
	return b.args
}

// Err returns any error that occurred during building.
// This should be checked after all Add* methods are called.
func (b *Builder) Err() error {
	return b.err
}

func (b *Builder) add(args ...string) {
	b.args = append(b.args, args...)
}

func (b *Builder) ClearEnv() *Builder {
	b.add("--clearenv")
	return b
}

func (b *Builder) UnshareUser() *Builder {
	b.add("--unshare-user")
	return b
}

func (b *Builder) UnsharePID() *Builder {
	b.add("--unshare-pid")
	return b
}

func (b *Builder) UnshareIPC() *Builder {
	b.add("--unshare-ipc")
	return b
}

func (b *Builder) UnshareUTS() *Builder {
	b.add("--unshare-uts")
	return b
}

func (b *Builder) DieWithParent() *Builder {
	b.add("--die-with-parent")
	return b
}

func (b *Builder) Proc(dest string) *Builder {
	b.add("--proc", dest)
	return b
}

func (b *Builder) Dev(dest string) *Builder {
	b.add("--dev", dest)
	return b
}

func (b *Builder) Tmpfs(dest string) *Builder {
	b.add("--tmpfs", dest)
	return b
}

func (b *Builder) ROBind(src, dest string) *Builder {
	b.trackMount(dest, src, true, getCaller(2))
	b.add("--ro-bind", src, dest)
	return b
}

func (b *Builder) ROBindIfExists(src, dest string) *Builder {
	if pathExists(src) {
		b.trackMount(dest, src, true, getCaller(2))
		b.add("--ro-bind", src, dest)
	}
	return b
}

func (b *Builder) Bind(src, dest string) *Builder {
	b.trackMount(dest, src, false, getCaller(2))
	b.add("--bind", src, dest)
	return b
}

func (b *Builder) BindIfExists(src, dest string) *Builder {
	if pathExists(src) {
		b.trackMount(dest, src, false, getCaller(2))
		b.add("--bind", src, dest)
	}
	return b
}

func (b *Builder) Symlink(target, linkPath string) *Builder {
	b.add("--symlink", target, linkPath)
	return b
}

// OverlaySrc adds a source directory for the following overlay mount.
// Multiple sources are stacked (first call is bottom layer).
// Must be called before TmpOverlay, Overlay, or ROOverlay.
func (b *Builder) OverlaySrc(src string) *Builder {
	b.add("--overlay-src", src)
	b.overlaySrcSeen = true
	return b
}

// OverlaySrcIfExists adds a source directory if it exists.
func (b *Builder) OverlaySrcIfExists(src string) *Builder {
	if pathExists(src) {
		b.OverlaySrc(src)
	}
	return b
}

// requireOverlaySrc panics if OverlaySrc was not called before an overlay mount.
func (b *Builder) requireOverlaySrc(method string) {
	if !b.overlaySrcSeen {
		panic(fmt.Sprintf("builder: %s called without preceding OverlaySrc", method))
	}
}

// TmpOverlay mounts overlayfs with writes to an invisible tmpfs.
// Changes are lost when the sandbox exits.
// Panics if OverlaySrc was not called first.
func (b *Builder) TmpOverlay(dest string) *Builder {
	b.requireOverlaySrc("TmpOverlay")
	b.trackMount(dest, "overlay:tmpfs", false, getCaller(2))
	b.add("--tmp-overlay", dest)
	b.overlaySrcSeen = false // reset for next overlay
	return b
}

// Overlay mounts overlayfs with persistent writes.
// rwSrc: host directory for writes (upper layer)
// workDir: work directory (must be on same filesystem as rwSrc)
// dest: mount point inside sandbox
// Panics if OverlaySrc was not called first.
func (b *Builder) Overlay(rwSrc, workDir, dest string) *Builder {
	b.requireOverlaySrc("Overlay")
	b.trackMount(dest, "overlay:"+rwSrc, false, getCaller(2))
	b.add("--overlay", rwSrc, workDir, dest)
	b.overlaySrcSeen = false // reset for next overlay
	return b
}

// ROOverlay mounts overlayfs read-only.
// Panics if OverlaySrc was not called first.
func (b *Builder) ROOverlay(dest string) *Builder {
	b.requireOverlaySrc("ROOverlay")
	b.trackMount(dest, "overlay:ro", true, getCaller(2))
	b.add("--ro-overlay", dest)
	b.overlaySrcSeen = false // reset for next overlay
	return b
}

func (b *Builder) Dir(path string) *Builder {
	b.add("--dir", path)
	return b
}

func (b *Builder) ShareNet() *Builder {
	b.add("--share-net")
	return b
}

func (b *Builder) Chdir(path string) *Builder {
	b.add("--chdir", path)
	return b
}

func (b *Builder) SetEnv(name, value string) *Builder {
	// If a --setenv entry for this name already exists, update its value in
	// place rather than appending a duplicate. Env vars are a map by name, so
	// later callers logically replace earlier ones.
	b.dropSecretEnv(name)
	for i := 0; i < len(b.args)-2; i++ {
		if b.args[i] == "--setenv" && b.args[i+1] == name {
			b.args[i+2] = value
			return b
		}
	}
	b.add("--setenv", name, value)
	return b
}

// SetSecretEnv sets name=value like SetEnv, but keeps the pair out of the
// argument list Build returns. bwrap's argv - and pasta's, which carries it
// for the whole session - is readable by every local user through
// /proc/<pid>/cmdline, so a value that must stay private (the proxy
// credential) is handed to bwrap through `--args FD` instead; SecretArgs
// returns the entries in the form the launcher writes to that descriptor. The
// name is still one entry: a secret replaces an argv value of the same name
// and a later SetEnv replaces the secret.
func (b *Builder) SetSecretEnv(name, value string) *Builder {
	for i := 0; i < len(b.args)-2; i++ {
		if b.args[i] == "--setenv" && b.args[i+1] == name {
			b.args = slices.Delete(b.args, i, i+3)
			break
		}
	}
	for i := range b.secretEnv {
		if b.secretEnv[i].name == name {
			b.secretEnv[i].value = value
			return b
		}
	}
	b.secretEnv = append(b.secretEnv, secretEnvEntry{name: name, value: value})
	return b
}

func (b *Builder) dropSecretEnv(name string) {
	b.secretEnv = slices.DeleteFunc(b.secretEnv, func(e secretEnvEntry) bool { return e.name == name })
}

// SecretArgs returns the --setenv entries SetSecretEnv recorded, as bwrap
// arguments, in the order they were first set. They are applied after the
// arguments Build returns, so a secret wins over any argv entry of the same
// name that reached bwrap by another route. Nil when nothing is secret, which
// lets the launcher skip the descriptor entirely.
func (b *Builder) SecretArgs() []string {
	if len(b.secretEnv) == 0 {
		return nil
	}
	args := make([]string, 0, 3*len(b.secretEnv))
	for _, e := range b.secretEnv {
		args = append(args, "--setenv", e.name, e.value)
	}
	return args
}

func (b *Builder) SetEnvIfSet(name string) *Builder {
	if value := os.Getenv(name); value != "" {
		b.SetEnv(name, value)
	}
	return b
}

// SetEnvDefault sets name=value only when no --setenv entry for name exists yet,
// so a value the user already configured (e.g. via env passthrough, applied
// earlier) wins over a hardcoded default. Unlike SetEnv, which is last-write-wins
// by name, this never overwrites an existing entry.
func (b *Builder) SetEnvDefault(name, value string) *Builder {
	for i := 0; i < len(b.args)-2; i++ {
		if b.args[i] == "--setenv" && b.args[i+1] == name {
			return b
		}
	}
	if slices.ContainsFunc(b.secretEnv, func(e secretEnvEntry) bool { return e.name == name }) {
		return b
	}
	return b.SetEnv(name, value)
}

func (b *Builder) AddBaseArgs() *Builder {
	b.ClearEnv().
		UnshareUser().
		UnsharePID().
		UnshareIPC().
		UnshareUTS().
		DieWithParent().
		Proc("/proc").
		Dev("/dev").
		Tmpfs("/tmp")

	// Map current user inside the sandbox (prevents running as root)
	uid := os.Getuid()
	gid := os.Getgid()
	b.add("--uid", fmt.Sprintf("%d", uid))
	b.add("--gid", fmt.Sprintf("%d", gid))

	return b
}

func (b *Builder) AddSystemBindings() *Builder {
	return b.addSystemBindings(os.Stat)
}

func (b *Builder) addSystemBindings(stat func(string) (os.FileInfo, error)) *Builder {
	nixOS, err := hasNixOSSystemProfile(stat)
	if err != nil {
		b.err = err
		return b
	}
	b.nixOS = nixOS
	if b.nixOS {
		// Profile entries and ELF interpreters point into the store. Mount
		// them at their host paths without exposing the rest of /run or /nix.
		b.ROBind(nixStore, nixStore)
		b.ROBind(nixOSSystemProfile, nixOSSystemProfile)
		b.ROBindIfExists("/usr", "/usr")
		b.addNixOSEtcStatic(filepath.EvalSymlinks)
		b.addNixOSPaths(resolveNixOSDir)
	} else {
		b.ROBind("/usr", "/usr")
	}
	b.addLibBinding("/lib", "usr/lib")
	b.addLibBinding("/lib64", "usr/lib64")
	b.addLibBinding("/bin", "usr/bin")
	b.addLibBinding("/sbin", "usr/sbin")
	// Debian/Ubuntu and Fedora route commands such as awk, nc and vi through
	// /usr/bin/<name> -> /etc/alternatives/<name>; without this bind those
	// links dangle and the commands read as "not found".
	b.ROBindIfExists("/etc/alternatives", "/etc/alternatives")

	return b
}

// addNixOSEtcStatic recreates NixOS's /etc/static link. Bound /etc entries
// point through it - /etc/ssl/certs/ca-certificates.crt is a link to
// /etc/static/ssl/certs/ca-certificates.crt - so without it every CA bundle
// dangles and TLS fails outside proxy mode. The target is in the store, which
// is already mounted, so the link exposes nothing new; a target outside the
// store would, which is why it fails the build instead of being bound.
func (b *Builder) addNixOSEtcStatic(resolve func(string) (string, error)) {
	target, err := resolve(nixOSEtcStatic)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		b.err = fmt.Errorf("resolve %s: %w", nixOSEtcStatic, err)
		return
	}
	if !isParentPath(nixStore, target) {
		b.err = fmt.Errorf("%s resolves to %s, outside %s", nixOSEtcStatic, target, nixStore)
		return
	}
	b.Symlink(target, nixOSEtcStatic)
}

func (b *Builder) addLibBinding(path, symlinkTarget string) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}

	if info.Mode()&os.ModeSymlink != 0 {
		b.Symlink(symlinkTarget, path)
	} else if info.IsDir() {
		b.ROBind(path, path)
	}
}

func (b *Builder) AddNetworkBindings() *Builder {
	networkFiles := []string{
		"/etc/resolv.conf",
		"/etc/hosts",
		"/etc/ssl",
		"/etc/passwd",
		"/etc/group",
		"/etc/nsswitch.conf",
	}

	for _, f := range networkFiles {
		b.ROBindIfExists(f, f)
	}

	return b
}

func (b *Builder) AddLocaleBindings() *Builder {
	b.ROBindIfExists("/etc/locale.gen", "/etc/locale.gen")
	b.ROBindIfExists("/usr/share/zoneinfo", "/usr/share/zoneinfo")
	b.addLocaltime(filepath.EvalSymlinks)
	return b
}

// A file bind hides the zone name that ICU reads from the /etc/localtime
// link. Recreate the link only for zone files already mounted read-only.
func (b *Builder) addLocaltime(resolve func(string) (string, error)) {
	const localtime = "/etc/localtime"
	target, err := resolve(localtime)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		b.err = fmt.Errorf("resolve %s: %w", localtime, err)
		return
	}

	if isParentPath("/usr/share/zoneinfo", target) ||
		(b.nixOS && isParentPath(nixStore, target) && strings.Contains(target, "/share/zoneinfo/")) {
		b.Symlink(target, localtime)
		return
	}
	b.ROBind(localtime, localtime)
}

func (b *Builder) AddCABindings() *Builder {
	return b.addCABindings([]string{
		"/etc/ca-certificates",
		"/etc/pki/tls",
		"/etc/pki/ca-trust",
		"/etc/ssl/certs",
	})
}

// addCABindings binds each CA directory read-only.
//
// A path whose final component is a symlink is bound at what it points to
// instead: bubblewrap refuses to mount over a symlink destination ("Can't mount
// on symlink destination"), and the symlink is already visible in the sandbox
// through its parent bind - AddNetworkBindings binds /etc/ssl whole. On Fedora,
// /etc/ssl/certs points at /etc/pki/tls/certs.
//
// Resolving the directory is not enough on its own: the certificate files
// *inside* it are symlinks too. On the Fedora/RHEL family /etc/pki/tls/certs
// holds ca-bundle.crt and the hashed *.0 names, all pointing into
// /etc/pki/ca-trust/extracted/, so the real store has to be bound as well or
// they dangle and curl fails with "error setting certificate file". /etc/pki/tls
// is bound in place of /etc/pki/tls/certs so cert.pem, a sibling of certs, comes
// along too.
//
// A path that exists but cannot be resolved is a build error, not a skip: the
// directory is one the launch is configured to bind, and silently dropping it
// would leave the sandbox without the certificates it promises.
//
// A resolved target can land inside another entry - Fedora's /etc/ssl/certs
// resolves into /etc/pki/tls - so targets are bound in sorted order and one
// already covered by a bound parent is skipped. The sort puts a parent before
// its children, which trackMount requires regardless of list order.
func (b *Builder) addCABindings(caPaths []string) *Builder {
	resolvedPaths := make([]string, 0, len(caPaths))
	for _, p := range caPaths {
		if _, err := os.Lstat(p); err != nil {
			continue // CA directory this distribution does not have
		}

		resolved, err := resolveMountRulePath(p)
		if err != nil {
			b.err = fmt.Errorf("resolve CA path %q: %w", p, err)
			return b
		}
		resolvedPaths = append(resolvedPaths, resolved)
	}
	slices.Sort(resolvedPaths)

	var applied []string
	for _, p := range resolvedPaths {
		if slices.ContainsFunc(applied, func(a string) bool { return a == p || isParentPath(a, p) }) {
			continue
		}
		applied = append(applied, p)
		b.ROBindIfExists(p, p)
	}

	return b
}

func (b *Builder) AddSandboxHome() *Builder {
	home := b.cfg.HomeDir

	// Use shared network unless proxy mode is enabled.
	// Proxy mode uses pasta which creates an isolated network namespace whose
	// egress is locked to the proxy port on the gateway, deny-by-default and
	// fail-closed, before the workload starts (see bwrap.StartWithPasta).
	if !b.cfg.ProxyEnabled {
		b.ShareNet()
	}
	b.Bind(b.cfg.SandboxHome, home)

	homeDirs := []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, ".cache"),
		filepath.Join(home, ".local", "share"),
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".local", "bin"),
	}

	for _, d := range homeDirs {
		b.Dir(d)
	}

	return b
}

// AddTools applies bindings from all available tools in the registry.
// Tools are discovered automatically based on what's installed on the host.
func (b *Builder) AddTools() *Builder {
	home := b.cfg.HomeDir
	sandboxHome := b.cfg.SandboxHome
	avail := b.availableTools()

	// Configure tools that support it
	for _, tool := range avail {
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			b.configureTool(configurable, tool.Name())
		}
	}

	// Run setup for tools that need it (e.g., generate safe gitconfig, starship config)
	for _, tool := range avail {
		if setup, ok := tool.(tools.ToolWithSetup); ok {
			if err := setup.Setup(home, sandboxHome); err != nil {
				b.err = fmt.Errorf("tool setup failed for %s: %w", tool.Name(), err)
				return b
			}
		}
	}

	// The socket directories of this sandbox's sessions live outside the
	// sandbox home, where the sandbox cannot replace them, and are published
	// read-only at ~/.run.
	if err := tools.PrepareRunDirMount(sandboxHome); err != nil {
		b.err = err
		return b
	}
	runDir := tools.RunDirBinding(home, sandboxHome)
	b.ROBind(runDir.Source, runDir.Dest)

	// Apply bindings from all available tools. The shared temp directory is
	// emitted once for the first enabled tool that declares it: several tools
	// may depend on it, and mounting the same destination twice is a builder
	// panic.
	sharedTmpApplied := false
	for _, tool := range avail {
		toolMountMode := config.ToolMountMode(b.cfg.ToolsConfig, tool.Name())
		if toolMountMode == "disabled" {
			continue // Skip all bindings for this tool
		}
		if _, ok := tool.(tools.ToolWithSharedTmp); ok && !sharedTmpApplied {
			for _, binding := range tools.SharedTmpBinding(home, sandboxHome) {
				ResolveBindingType(&binding, toolMountMode, b.cfg.DefaultMountMode)
				b.applyBinding(binding)
			}
			sharedTmpApplied = true
		}
		for _, binding := range tool.Bindings(home, sandboxHome) {
			ResolveBindingType(&binding, toolMountMode, b.cfg.DefaultMountMode)
			b.applyBinding(binding)
		}
	}

	return b
}

// configureTool applies configuration to a tool based on sandbox config.
func (b *Builder) configureTool(tool tools.ToolWithConfig, toolName string) {
	// Build global config
	globalCfg := tools.GlobalConfig{
		DefaultMountMode: b.cfg.DefaultMountMode,
		ProjectDir:       b.cfg.ProjectDir,
		HomeDir:          b.cfg.HomeDir,
		GitRepoRoot:      b.cfg.GitRepoRoot,
		LaunchedAgent:    b.cfg.LaunchedAgent,
	}

	tool.Configure(globalCfg, config.ToolSection(b.cfg.ToolsConfig, toolName))
}

// applyBinding applies a single binding based on its type.
// Overlay mounts only work on directories. If the source is a file,
// overlay types fall back to read-only bind mount (safe default).
func (b *Builder) applyBinding(binding tools.Binding) {
	dest := binding.Dest
	if dest == "" {
		dest = binding.Source
	}

	// Overlay mounts require directories. For files, fall back to ro bind mount.
	if binding.Type == tools.MountTmpOverlay || binding.Type == tools.MountOverlay {
		if info, err := os.Stat(binding.Source); err != nil || !info.IsDir() {
			binding.Type = tools.MountBind
			binding.ReadOnly = true
			b.applyBindMount(binding, dest)
			return
		}
	}

	switch binding.Type {
	case tools.MountTmpOverlay:
		b.applyTmpOverlay(binding, dest)

	case tools.MountOverlay:
		b.applyPersistentOverlay(binding, dest)

	default: // MountBind or empty
		b.applyBindMount(binding, dest)
	}
}

// applyBindMount applies a regular bind mount.
func (b *Builder) applyBindMount(binding tools.Binding, dest string) {
	if binding.Optional {
		if binding.ReadOnly {
			b.ROBindIfExists(binding.Source, dest)
		} else {
			b.BindIfExists(binding.Source, dest)
		}
	} else {
		if binding.ReadOnly {
			b.ROBind(binding.Source, dest)
		} else {
			b.Bind(binding.Source, dest)
		}
	}
}

// ResolveBindingType sets the binding's Type and ReadOnly based on mount mode policy.
// If the binding already has an explicit Type set, it is preserved (tool escape hatch).
// Resolution chain: toolMode > globalMode > "split" (hardcoded fallback).
// Exported for use by the Docker isolator.
func ResolveBindingType(binding *tools.Binding, toolMode, globalMode string) {
	// Explicit Type from tool takes precedence
	if binding.Type != "" {
		return
	}

	mode := globalMode
	if toolMode != "" {
		mode = toolMode
	}
	if mode == "" {
		mode = "split"
	}

	switch mode {
	case "readwrite":
		binding.Type = tools.MountBind
		binding.ReadOnly = false
	case "readonly":
		binding.Type = tools.MountBind
		binding.ReadOnly = true
	case "overlay":
		binding.Type = tools.MountOverlay
	case "tmpoverlay":
		binding.Type = tools.MountTmpOverlay
	case "split":
		switch binding.Category {
		case tools.CategoryCache, tools.CategoryData, tools.CategoryState:
			binding.Type = tools.MountOverlay
		default: // CategoryConfig, CategoryRuntime, empty
			binding.Type = tools.MountTmpOverlay
		}
	}
}

// applyTmpOverlay applies an overlay with writes to tmpfs (discarded on exit).
func (b *Builder) applyTmpOverlay(binding tools.Binding, dest string) {
	// Check if source exists when optional
	if binding.Optional && !pathExists(binding.Source) {
		return
	}

	// Add additional overlay sources (lower layers)
	for _, src := range binding.OverlaySources {
		if binding.Optional {
			b.OverlaySrcIfExists(src)
		} else {
			b.OverlaySrc(src)
		}
	}

	// Add primary source and mount
	b.OverlaySrc(binding.Source)
	b.TmpOverlay(dest)
}

// failOverlay aborts the launch when the overlay dirs for dest cannot be used.
// Skipping the mount would leave the sandbox running without the tool state
// the user expects, and a refused symlink in the overlay tree is a finding the
// user has to see, not a line in a log file.
func (b *Builder) failOverlay(dest string, err error) {
	if b.err == nil {
		b.err = fmt.Errorf("overlay for %s: %w", dest, err)
	}
}

// applyPersistentOverlay applies an overlay with persistent writes.
// For concurrent sessions, the primary session's persistent upper dir is added
// as an additional read-only lower layer, and writes go to session-scoped dirs.
func (b *Builder) applyPersistentOverlay(binding tools.Binding, dest string) {
	// Check if source exists when optional
	if binding.Optional && !pathExists(binding.Source) {
		return
	}

	upperDir, workDir, err := createOverlayDirs(b.cfg.SandboxRoot, dest, "", b.cfg.SessionID)
	if err != nil {
		b.failOverlay(dest, err)
		return
	}

	// Add additional overlay sources (lower layers)
	for _, src := range binding.OverlaySources {
		if binding.Optional {
			b.OverlaySrcIfExists(src)
		} else {
			b.OverlaySrc(src)
		}
	}

	// Add primary source and mount with persistent upper layer
	b.OverlaySrc(binding.Source)

	// For concurrent sessions, add the primary session's persistent upper dir
	// as an additional lower layer so the concurrent session sees installed tools/caches.
	if b.cfg.IsConcurrent {
		persistentUpper, err := existingPersistentUpperDir(b.cfg.SandboxRoot, dest, "")
		if err != nil {
			b.failOverlay(dest, err)
			return
		} else if persistentUpper != "" {
			b.OverlaySrc(persistentUpper)
		}
	}

	b.Overlay(upperDir, workDir, dest)
}

// AddCustomMounts applies custom mount rules from configuration.
// This handles mounting additional paths, hiding files, and setting up overlays.
// Note: Paths inside the project directory are handled by AddProjectBindings() instead.
func (b *Builder) AddCustomMounts() *Builder {
	if b.cfg.MountsConfig == nil {
		return b
	}

	engine := b.cfg.MountsConfig
	if len(engine.Rules()) == 0 {
		return b
	}

	// Get all expanded paths with their rules
	outside := make(map[string]mounts.Rule)
	for path, rule := range b.expandedCustomMounts() {
		// Skip paths inside project directory - they're handled in AddProjectBindings()
		// Skip paths inside home directory - they're handled in AddHomeCustomMounts()
		if b.isInsideProject(path) || b.isInsideHome(path) {
			continue
		}
		outside[path] = rule
	}

	b.applyMountRuleSet(engine, outside)

	return b
}

// AddHomeCustomMounts applies custom mount rules for paths inside the user's home directory.
// Called after AddSandboxHome() so these mounts punch through the synthetic home,
// exposing real host paths into the sandbox.
// Note: Paths inside the project directory are still handled by AddProjectBindings().
func (b *Builder) AddHomeCustomMounts() *Builder {
	if b.cfg.MountsConfig == nil {
		return b
	}

	engine := b.cfg.MountsConfig
	if len(engine.Rules()) == 0 {
		return b
	}

	insideHome := make(map[string]mounts.Rule)
	for path, rule := range b.expandedCustomMounts() {
		// Only include paths inside home that are NOT inside the project
		if b.isInsideHome(path) && !b.isInsideProject(path) {
			insideHome[path] = rule
		}
	}

	if len(insideHome) == 0 {
		return b
	}

	b.applyMountRuleSet(engine, insideHome)

	return b
}

// isInsideProject checks if a path is inside the project directory.
func (b *Builder) isInsideProject(path string) bool {
	projectDir := filepath.Clean(b.cfg.ProjectDir)
	cleanPath := filepath.Clean(path)

	// Check if path is the project dir itself or inside it
	if cleanPath == projectDir {
		return true
	}

	// Check if path is a child of project dir
	return strings.HasPrefix(cleanPath, projectDir+string(filepath.Separator))
}

// isInsideHome checks if a path is inside the user's home directory.
func (b *Builder) isInsideHome(path string) bool {
	home := filepath.Clean(b.cfg.HomeDir)
	cleanPath := filepath.Clean(path)

	if cleanPath == home {
		return true
	}

	return strings.HasPrefix(cleanPath, home+string(filepath.Separator))
}

// mountRuleOutcome reports what applyMountRule did with a path. Callers gate
// audit-event emission on mountApplied so we don't log mount.decision for paths
// that get rejected, and report mountSkippedHiddenDir to the user because a
// hidden rule that hides nothing is a silent security no-op.
type mountRuleOutcome int

const (
	mountApplied mountRuleOutcome = iota
	mountSkipped
	mountSkippedHiddenDir
)

// maxSymlinkHops is the number of symlinks the kernel follows in one path
// before it answers ELOOP. Both resolvers below stop where it does: one that
// stopped a link earlier failed the launch on a chain the kernel resolves,
// which sandboxed code can plant at a path a rule matches.
const maxSymlinkHops = 40

// resolveMountRulePath returns a destination whose final component is not a
// symlink, which is what bubblewrap 0.12.0 rejects. It follows the link chain
// itself instead of calling filepath.EvalSymlinks, because EvalSymlinks also
// rewrites the *prefix*: a project reached through a symlinked ancestor is bound
// into the sandbox under the spelling the rule matched, so the fully resolved
// spelling names a path the sandbox does not have.
func resolveMountRulePath(path string) (string, error) {
	current := path
	for range maxSymlinkHops + 1 {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return current, nil
		}

		dest, err := os.Readlink(current)
		if err != nil {
			return "", fmt.Errorf("resolve symlink %s: %w", current, err)
		}
		if filepath.IsAbs(dest) {
			current = filepath.Clean(dest)
		} else {
			current = filepath.Join(filepath.Dir(current), dest)
		}
	}
	return "", fmt.Errorf("resolve symlink %s: too many levels of symbolic links", path)
}

// followedSymlinks resolves every symlink in path, component by component as the
// kernel does, and returns the result together with the location of each link
// it went through.
func followedSymlinks(path string) (string, []string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	sep := string(filepath.Separator)
	resolved := sep
	rest := strings.Split(path, sep)
	var links []string
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, name)
		info, err := os.Lstat(next)
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if len(links) == maxSymlinkHops {
			return "", nil, fmt.Errorf("resolve symlink %s: too many levels of symbolic links", path)
		}
		dest, err := os.Readlink(next)
		if err != nil {
			return "", nil, fmt.Errorf("resolve symlink %s: %w", next, err)
		}
		links = append(links, next)
		if filepath.IsAbs(dest) {
			resolved = sep
		}
		rest = append(strings.Split(dest, sep), rest...)
	}
	return resolved, links, nil
}

// sandboxWritableRoots returns the host trees sandboxed code writes at the path
// the host knows them by: the project, the shared temp directory, and every
// path a readwrite mount rule matched. Each contributes both of its spellings,
// which is safe because the list only ever denies; see cmdpattern.ResolveRoots.
func (b *Builder) sandboxWritableRoots() []string {
	roots := []string{b.cfg.ProjectDir, tools.SharedTmpPath(b.cfg.HomeDir, b.cfg.SandboxHome)}
	for path, rule := range b.expandedCustomMounts() {
		if rule.Mode == mounts.ModeReadWrite {
			roots = append(roots, path)
		}
	}
	return cmdpattern.ResolveRoots(roots)
}

// SymlinkEscape reports whether path leaves one of roots through a symlink that
// lies inside that root, returning the link and where the path ends up.
//
// A mount rule authorizes the paths its pattern matches. A symlink at such a
// path is followed to its target, and inside a tree the sandbox writes that
// target is the sandbox's choice: an earlier session, or a repository, leaves
// `node_modules -> ~/.ssh` behind and the next launch binds the host's ~/.ssh
// under a rule written for `**/node_modules`. A link that stays inside its
// tree reaches nothing the sandbox did not already have. The root itself is not
// a link the sandbox can plant, so a project reached through a symlinked path
// is not an escape.
func SymlinkEscape(path string, roots []string) (link, target, root string, err error) {
	resolved, links, err := followedSymlinks(path)
	if err != nil {
		return "", "", "", err
	}
	for _, root := range roots {
		if cmdpattern.PathUnder(resolved, []string{root}) {
			continue
		}
		for _, l := range links {
			if isParentPath(root, l) {
				return l, resolved, root, nil
			}
		}
	}
	return "", "", "", nil
}

// canonicalMountPath keys the applied-mount set by identity rather than by
// spelling: two rules reaching one file through different symlinked ancestors
// must collide here, or the conflict below goes undetected and the same file is
// mounted twice. Only the key is fully resolved - the mount destination stays in
// the spelling resolveMountRulePath produced.
func canonicalMountPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return resolved
}

// applyMountRule applies a single custom mount rule to a path.
func (b *Builder) applyMountRule(path string, rule mounts.Rule) mountRuleOutcome {
	if b.nixOS && (path == nixStore || path == nixOSSystemProfile) && rule.Mode != mounts.ModeHidden {
		if rule.Mode == mounts.ModeReadOnly {
			return mountApplied
		}
		if b.err == nil {
			b.err = fmt.Errorf("custom mount rule %q conflicts with the read-only NixOS system mount at %s", rule.Pattern, path)
		}
		return mountSkipped
	}
	info, err := os.Stat(path)
	if err != nil {
		return mountSkipped // Path doesn't exist
	}

	switch rule.Mode {
	case mounts.ModeHidden:
		if info.IsDir() {
			// A directory cannot be replaced by /dev/null - skip it and let the
			// caller decide whether the user must be told (see reportUnhiddenDirs).
			return mountSkippedHiddenDir
		}
		// For files within mounted paths, overlay with /dev/null
		b.ROBind("/dev/null", path)
		return mountApplied

	case mounts.ModeReadOnly:
		b.ROBind(path, path)
		return mountApplied

	case mounts.ModeReadWrite:
		b.Bind(path, path)
		return mountApplied

	case mounts.ModeOverlay:
		return outcomeFor(b.applyCustomOverlay(path, rule, false))

	case mounts.ModeTmpOverlay:
		return outcomeFor(b.applyCustomOverlay(path, rule, true))
	}

	return mountSkipped
}

func outcomeFor(applied bool) mountRuleOutcome {
	if applied {
		return mountApplied
	}
	return mountSkipped
}

// applyMountRuleSet applies every rule in expandedPaths, parents before children,
// emitting an audit event per applied mount. Shared by the three call sites that
// each own a slice of the path space (outside home/project, inside project,
// inside home).
func (b *Builder) applyMountRuleSet(engine *mounts.Engine, expandedPaths map[string]mounts.Rule) {
	paths := make([]string, 0, len(expandedPaths))
	for path := range expandedPaths {
		paths = append(paths, path)
	}

	var hiddenFiles []string
	var skippedDirs []skippedHiddenDir
	writableRoots := b.sandboxWritableRoots()

	for _, path := range sortPaths(paths) {
		rule := expandedPaths[path]
		mountPath, err := resolveMountRulePath(path)
		if err != nil {
			if !os.IsNotExist(err) && b.err == nil {
				b.err = fmt.Errorf("apply mount rule %q: %w", rule.Pattern, err)
			}
			continue
		}

		// A hidden rule is followed wherever it leads: it only ever masks. Every
		// other mode makes the target readable or writable inside the sandbox.
		if rule.Mode != mounts.ModeHidden {
			link, target, root, err := SymlinkEscape(path, writableRoots)
			if err != nil {
				if !os.IsNotExist(err) && b.err == nil {
					b.err = fmt.Errorf("apply mount rule %q: %w", rule.Pattern, err)
				}
				continue
			}
			if link != "" {
				// Skipped, not fatal: the link is the sandbox's to plant, so an
				// error here would let it block its own next launch at will.
				// notice.Alert for the reason reportUnhiddenDirs gives. A relative
				// pattern reaches this twice, once per spelling of the path.
				if key := link + "\x00" + rule.Pattern; !b.skippedLinks[key] {
					b.skippedLinks[key] = true
					notice.Alert("mounts: pattern %q (mode %q) was not applied to %s: the symlink %s leads to %s, "+
						"outside %s, the sandbox-writable directory it is in. Sandboxed code or a repository can plant such a link. "+
						"To mount the target, add a rule that names it directly.",
						rule.Pattern, rule.Mode, termsafe.Escape(path), termsafe.Escape(link), termsafe.Escape(target), termsafe.Escape(root))
				}
				continue
			}
		}

		mountKey := canonicalMountPath(mountPath)
		if previous, exists := b.customMounts[mountKey]; exists {
			if previous.Mode != rule.Mode && b.err == nil {
				b.err = fmt.Errorf(
					"custom mount rules %q (%s) and %q (%s) resolve to the same destination %s",
					previous.Pattern, previous.Mode, rule.Pattern, rule.Mode, mountPath,
				)
			}
			continue
		}

		switch b.applyMountRule(mountPath, rule) {
		case mountApplied:
			b.customMounts[mountKey] = rule
			engine.EmitMountDecision(path, mountPath, rule)
			if rule.Mode == mounts.ModeHidden {
				hiddenFiles = append(hiddenFiles, path)
			}
		case mountSkippedHiddenDir:
			skippedDirs = append(skippedDirs, skippedHiddenDir{path: path, pattern: rule.Pattern})
		case mountSkipped:
		}
	}

	b.reportUnhiddenDirs(skippedDirs, hiddenFiles)
}

// skippedHiddenDir records a directory a "hidden" rule matched but could not hide.
type skippedHiddenDir struct {
	path    string
	pattern string
}

// reportUnhiddenDirs warns - on the terminal, not just in the log file - about
// hidden rules that matched a directory and therefore hid nothing at all. No
// mount mode conceals a directory's contents (readonly, overlay, and tmpoverlay
// all keep the host path readable), so the only remedy is a pattern that matches
// the files inside it. A directory whose files this same pass hid is not
// reported: "**/secrets/**" matches the directory *and* everything under it, the
// contents are covered, and only the directory entry itself remains.
//
// notice.Alert, not notice.Warn: the mount plan is built after the process enters
// PhaseRunning, where a plain warning goes to the log file and the user sees only
// a banner at exit - which is the invisibility this warning exists to end.
func (b *Builder) reportUnhiddenDirs(dirs []skippedHiddenDir, hiddenFiles []string) {
	for _, d := range dirs {
		if slices.ContainsFunc(hiddenFiles, func(f string) bool { return isParentPath(d.path, f) }) {
			continue
		}
		// The same directory can surface twice (once via a relative pattern
		// resolved against the working directory, once via the project pass).
		abs, err := filepath.Abs(d.path)
		if err != nil {
			abs = d.path
		}
		if b.warnedHiddenDirs[abs] {
			continue
		}
		if b.warnedHiddenDirs == nil {
			b.warnedHiddenDirs = make(map[string]bool)
		}
		b.warnedHiddenDirs[abs] = true

		notice.Alert("mounts: pattern %q (mode \"hidden\") matched the directory %s, which cannot be hidden - it stays readable inside the sandbox. "+
			"No mount mode hides a directory; match the files inside it instead, e.g. pattern = %q.",
			d.pattern, abs, strings.TrimSuffix(d.pattern, "/**")+"/**/*")
	}
}

// sortPaths sorts paths so that parent directories come before children.
// This ensures deterministic mount ordering.
func sortPaths(paths []string) []string {
	sorted := make([]string, len(paths))
	copy(sorted, paths)

	// Sort by path length first (shorter paths = parents), then lexicographically
	slices.SortFunc(sorted, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	return sorted
}

// applyCustomOverlay applies an overlay mount for a custom mount rule.
// Returns true when the overlay was applied; false on rejection (non-directory)
// or setup failure.
func (b *Builder) applyCustomOverlay(path string, rule mounts.Rule, tmpfs bool) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		b.logWarnf("mounts: overlay only supported for directories: %s (pattern: %s)", path, rule.Pattern)
		return false
	}

	b.OverlaySrc(path)

	if tmpfs {
		b.TmpOverlay(path)
		return true
	}

	upperDir, workDir, err := createOverlayDirs(b.cfg.SandboxRoot, path, "custom", b.cfg.SessionID)
	if err != nil {
		b.failOverlay(path, err)
		return false
	}

	// For concurrent sessions, add primary session's persistent upper as lower layer
	if b.cfg.IsConcurrent {
		persistentUpper, err := existingPersistentUpperDir(b.cfg.SandboxRoot, path, "custom")
		if err != nil {
			b.failOverlay(path, err)
			return false
		} else if persistentUpper != "" {
			b.OverlaySrc(persistentUpper)
		}
	}

	b.Overlay(upperDir, workDir, path)
	return true
}

func (b *Builder) AddProjectBindings() *Builder {
	b.Bind(b.cfg.ProjectDir, b.cfg.ProjectDir)
	b.Chdir(b.cfg.ProjectDir)

	// Handle .devsandbox.toml visibility
	if source := config.ProjectConfigMountSource(b.cfg.ProjectDir, config.ConfigVisibility(b.cfg.ConfigVisibility)); source != "" {
		b.ROBind(source, filepath.Join(b.cfg.ProjectDir, config.LocalConfigFile))
	}

	// Apply custom mount rules for paths inside the project directory
	// This must happen AFTER the project is bound
	b.applyProjectCustomMounts()

	// Hide .env files in project directory (security default, can be disabled via config)
	if b.cfg.HideEnvFiles {
		for _, path := range FindEnvFiles(b.cfg.ProjectDir, 3) {
			b.ROBind("/dev/null", path)
		}
	}

	b.Tmpfs(b.cfg.XDGRuntime)

	return b
}

// applyProjectCustomMounts applies custom mount rules for paths inside the project directory.
// Called after the project is bound to avoid mount ordering conflicts.
func (b *Builder) applyProjectCustomMounts() {
	if b.cfg.MountsConfig == nil {
		return
	}

	engine := b.cfg.MountsConfig
	if len(engine.Rules()) == 0 {
		return
	}

	// Collect paths from two sources:
	// 1. Absolute paths from ExpandedPaths() that happen to be inside the project
	// 2. Relative patterns expanded within the project directory
	expandedPaths := make(map[string]mounts.Rule)

	// Source 1: Absolute paths inside the project
	globalPaths := b.expandedCustomMounts()
	for path, rule := range globalPaths {
		if b.isInsideProject(path) {
			expandedPaths[path] = rule
		}
	}

	// Source 2: Relative patterns expanded in project directory
	projectPaths := engine.ExpandedPathsInDir(b.cfg.ProjectDir)
	for path, rule := range projectPaths {
		if _, exists := expandedPaths[path]; !exists {
			expandedPaths[path] = rule
		}
	}

	if len(expandedPaths) == 0 {
		return
	}

	b.applyMountRuleSet(engine, expandedPaths)
}

func (b *Builder) AddEnvironment() *Builder {
	home := b.cfg.HomeDir
	sandboxHome := b.cfg.SandboxHome

	// Core environment
	b.SetEnv("HOME", home)
	b.SetEnv("USER", os.Getenv("USER"))
	b.SetEnv("LOGNAME", os.Getenv("LOGNAME"))
	b.SetEnv("SHELL", b.cfg.ShellPath)
	b.SetEnv("TERM", os.Getenv("TERM"))
	b.SetEnv("LANG", os.Getenv("LANG"))

	path := fmt.Sprintf("%s/.local/share/mise/shims:%s/.local/bin", home, home)
	if b.nixOS {
		for _, bin := range b.nixUserBins {
			path += ":" + bin
		}
		path += ":" + nixOSSystemProfile + "/bin"
	}
	b.SetEnv("PATH", path+":/usr/local/bin:/usr/bin:/bin")

	// XDG directories
	b.SetEnv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	b.SetEnv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	b.SetEnv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	b.SetEnv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	b.SetEnv("XDG_RUNTIME_DIR", b.cfg.XDGRuntime)

	// Terminal settings
	b.SetEnvIfSet("COLORTERM")
	b.SetEnvIfSet("COLUMNS")
	b.SetEnvIfSet("LINES")

	// Mise shell integration
	b.SetEnv("MISE_SHELL", string(b.cfg.Shell))

	// Sandbox markers
	b.SetEnv("DEVSANDBOX", "1")
	b.SetEnv("DEVSANDBOX_PROJECT", b.cfg.ProjectName)

	// Add environment from all available tools, plus the $TMPDIR export owned
	// by the shared temp directory when any tool depends on it.
	avail := b.availableTools()
	if tools.AnyNeedsSharedTmp(avail) {
		for _, env := range tools.SharedTmpEnv(home, sandboxHome) {
			b.SetEnv(env.Name, env.Value)
		}
	}
	for _, tool := range avail {
		for _, env := range tool.Environment(home, sandboxHome) {
			if env.FromHost {
				b.SetEnvIfSet(env.Name)
			} else {
				b.SetEnv(env.Name, env.Value)
			}
		}
	}

	// Pass through user-configured host environment variables. They take the
	// SetSecretEnv route, because a passed-through variable is often a token.
	for _, name := range b.cfg.EnvPassthrough {
		if value := os.Getenv(name); value != "" {
			b.SetSecretEnv(name, value)
		}
	}

	// Explicit env vars from config.sandbox.environment; override everything above.
	for name, value := range b.cfg.EnvVars {
		b.SetEnv(name, value)
	}
	for _, name := range slices.Sorted(maps.Keys(b.cfg.SecretEnvVars)) {
		b.SetSecretEnv(name, b.cfg.SecretEnvVars[name])
	}

	// Add proxy environment if enabled
	if b.cfg.ProxyEnabled {
		b.AddProxyEnvironment()
	}

	return b
}

// SuppressSSHAgent prevents shell plugins (e.g. fish-ssh-agent) from producing
// warnings or starting unnecessary ssh-agent processes when SSH is not enabled.
//
// When SSH is not mounted by any tool:
//   - Creates an empty ~/.ssh/environment file so shell plugins don't error on missing file
//   - Places a no-op ssh-agent wrapper in ~/.local/bin/ which shadows /usr/bin/ssh-agent
//     (PATH includes ~/.local/bin before /usr/bin)
//
// When SSH IS mounted, any leftover wrapper from previous runs is cleaned up.
//
// Must be called after AddTools() so mount information is available.
func (b *Builder) SuppressSSHAgent() *Builder {
	sshDir := filepath.Join(b.cfg.HomeDir, ".ssh")

	// Check if .ssh is already mounted (SSH is enabled via a tool)
	sshEnabled := false
	for _, m := range b.mounts {
		if filepath.Clean(m.dest) == filepath.Clean(sshDir) {
			sshEnabled = true
			break
		}
	}

	// The sandbox home is writable from inside the sandbox, so every path
	// below it may be a symlink the last session planted. os.Root refuses one
	// that leaves the home; a plain os.WriteFile would truncate its target.
	sandboxHome, err := os.OpenRoot(b.cfg.SandboxHome)
	if err != nil {
		b.logWarnf("failed to open sandbox home: %v", err)
		return b
	}
	defer func() { _ = sandboxHome.Close() }()

	wrapperPath := filepath.Join(".local", "bin", "ssh-agent")

	if sshEnabled {
		// Remove leftover wrapper from previous runs without SSH
		_ = sandboxHome.Remove(wrapperPath)
		return b
	}

	// Create .ssh/environment in sandbox home to prevent "file not found" errors
	if err := sandboxHome.MkdirAll(".ssh", 0o700); err != nil {
		b.logWarnf("failed to create .ssh dir in sandbox home: %v", err)
		return b
	}

	if err := sandboxHome.WriteFile(filepath.Join(".ssh", "environment"), nil, 0o600); err != nil {
		b.logWarnf("failed to create .ssh/environment: %v", err)
	}

	// Create no-op ssh-agent wrapper in ~/.local/bin/ to shadow the real binary.
	// PATH includes ~/.local/bin before /usr/bin, so this takes precedence.
	if err := sandboxHome.MkdirAll(filepath.Join(".local", "bin"), 0o755); err != nil {
		b.logWarnf("failed to create .local/bin in sandbox home: %v", err)
		return b
	}

	if err := sandboxHome.WriteFile(wrapperPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		b.logWarnf("failed to create ssh-agent wrapper: %v", err)
	}

	return b
}

// bwrapCACertPath is where the bwrap backend mounts the proxy CA certificate.
// /tmp rather than /etc/ssl/certs, because /etc/ssl is bind-mounted read-only
// from the host here. AddProxyCACertificate mounts it at the same path.
const bwrapCACertPath = "/tmp/devsandbox-ca.crt"

// AddProxyEnvironment exports the shared proxy environment (proxyenv.Vars) plus,
// under MITM, the CA bundle variables pointed at this backend's certificate path.
// The variable set itself lives in internal/proxyenv so the docker/krun backend
// renders the same one.
func (b *Builder) AddProxyEnvironment() *Builder {
	proxyURL := proxyenv.URL(b.cfg.GatewayIP, b.cfg.ProxyPort, b.cfg.ProxyAuthToken)

	vars := proxyenv.Vars(proxyURL, b.cfg.ProxyExtraEnv)

	// CA certificate path for various tools (only when MITM is enabled)
	if b.cfg.ProxyMITM {
		vars = append(vars, proxyenv.CAVars(bwrapCACertPath, b.cfg.ProxyExtraCAEnv)...)
	}

	for _, v := range vars {
		// A Default must not clobber a value applied earlier (env passthrough and
		// config.sandbox.environment both run before this).
		switch {
		case v.Default:
			b.SetEnvDefault(v.Name, v.Value)
		case v.Secret:
			b.SetSecretEnv(v.Name, v.Value)
		default:
			b.SetEnv(v.Name, v.Value)
		}
	}

	return b
}

func (b *Builder) AddProxyCACertificate() *Builder {
	if !b.cfg.ProxyEnabled || b.cfg.ProxyCAPath == "" {
		return b
	}

	// Mount CA certificate to /tmp (which is a fresh tmpfs)
	// We can't mount to /etc/ssl/certs because it's bind-mounted read-only from host
	b.ROBindIfExists(b.cfg.ProxyCAPath, bwrapCACertPath)

	return b
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
