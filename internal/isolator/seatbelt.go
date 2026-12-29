package isolator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/config"
	"devsandbox/internal/notice"
	"devsandbox/internal/proxyenv"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/seatbelt"
)

// SeatbeltConfig holds the settings whose enforcement must be checked before launch.
type SeatbeltConfig struct {
	Limits cgroups.Limits
}

// SeatbeltIsolator runs native macOS programs under a deny-by-default SBPL policy.
type SeatbeltIsolator struct {
	config SeatbeltConfig
}

func NewSeatbeltIsolator(cfg SeatbeltConfig) *SeatbeltIsolator {
	return &SeatbeltIsolator{config: cfg}
}

func (s *SeatbeltIsolator) Name() Backend { return BackendSeatbelt }
func (s *SeatbeltIsolator) IsolationType() sandbox.IsolationType {
	return sandbox.IsolationSeatbelt
}
func (s *SeatbeltIsolator) Available() error { return seatbelt.Available() }
func (s *SeatbeltIsolator) Cleanup() error   { return nil }

func (s *SeatbeltIsolator) Preflight(ctx context.Context, _ string) error {
	if !s.config.Limits.IsZero() {
		return errors.New("seatbelt cannot enforce sandbox.resources; remove the limits or use a container backend")
	}
	profile, err := (seatbelt.Policy{}).Profile()
	if err != nil {
		return err
	}
	return seatbelt.Check(ctx, profile)
}

func (s *SeatbeltIsolator) PrepareNetwork(context.Context, string) (*NetworkInfo, error) {
	return &NetworkInfo{BindAddress: "127.0.0.1"}, nil
}

// ValidateConfig runs before tools or the proxy start. A setting that needs a
// different filesystem view or network namespace must not become a no-op.
func (s *SeatbeltIsolator) ValidateConfig(cfg *sandbox.Config, app *config.Config) error {
	if !s.config.Limits.IsZero() {
		return errors.New("seatbelt cannot enforce sandbox.resources; use a container backend for resource limits")
	}
	for _, project := range cmdpattern.ResolvedSpellings(cfg.ProjectDir) {
		for _, protected := range append(cmdpattern.ResolvedSpellings(cfg.HomeDir), cmdpattern.ResolvedSpellings(cfg.SandboxRoot)...) {
			if nativeWithin(project, protected) {
				return errors.New("seatbelt project must not contain the host home or sandbox state directory")
			}
		}
	}
	if mode := nativeGitMode(cfg); mode != "readonly" && mode != "disabled" {
		return errors.New("seatbelt supports git mode readonly or disabled; readwrite credential sharing is not supported")
	}
	if cfg.MountsConfig != nil {
		for _, rule := range cfg.MountsConfig.Rules() {
			if rule.Mode != mounts.ModeReadOnly && rule.Mode != mounts.ModeHidden {
				return fmt.Errorf("seatbelt supports sandbox.mounts rules with mode readonly or hidden; rule %q has mode %s, "+
					"which needs a second view of the path", rule.Pattern, rule.Mode)
			}
		}
	}
	if cfg.DefaultMountMode == "readwrite" {
		return errors.New("seatbelt does not support overlay.default=readwrite; use split, overlay, tmpoverlay, or readonly")
	}
	if app != nil && (app.PortForwarding.IsEnabled() || app.PortForwarding.IsAutoDetectEnabled() || len(app.PortForwarding.Rules) != 0) {
		return errors.New("seatbelt does not support port_forwarding or auto_detect; it has no private network namespace")
	}
	for _, tool := range tools.All() {
		mode := config.ToolMountMode(cfg.ToolsConfig, tool.Name())
		if mode == "disabled" {
			continue
		}
		if mode == "readwrite" {
			return fmt.Errorf("seatbelt: tools.%s.mount_mode=readwrite is not supported; use private copies instead", tool.Name())
		}
		_, active := tool.(tools.ActiveTool)
		_, shared := tool.(tools.ToolWithSharedTmp)
		if (active || shared) && nativeIntegrationRequested(config.ToolSection(cfg.ToolsConfig, tool.Name())) {
			return fmt.Errorf("seatbelt does not support host integration %s; disable it or use another backend", tool.Name())
		}
	}
	for _, name := range cfg.EnvPassthrough {
		if nativeReservedEnv(name) {
			return fmt.Errorf("seatbelt reserves environment variable %s", name)
		}
	}
	for _, name := range append(slices.Clone(cfg.ProxyExtraEnv), cfg.ProxyExtraCAEnv...) {
		if nativeReservedEnv(name) {
			return fmt.Errorf("seatbelt reserves proxy environment variable %s", name)
		}
	}
	for name := range cfg.EnvVars {
		if nativeReservedEnv(name) {
			return fmt.Errorf("seatbelt reserves environment variable %s", name)
		}
	}
	return nil
}

func nativeReservedEnv(name string) bool {
	return name == "HOME" || name == "PATH" || name == "TMPDIR" || name == "SHELL" ||
		strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "DEVSANDBOX") ||
		strings.HasPrefix(name, "DYLD_") || strings.HasPrefix(name, "GIT_")
}

func (s *SeatbeltIsolator) Run(ctx context.Context, cfg *RunConfig) error {
	if err := s.ValidateConfig(cfg.SandboxCfg, cfg.AppCfg); err != nil {
		return err
	}
	if err := s.Available(); err != nil {
		return err
	}
	plan, err := prepareNative(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(plan.setup); err != nil {
			notice.Alert("seatbelt: remove setup files: %v", err)
		}
	}()
	// Resolve Apple's toolchain before applying Seatbelt: its in-sandbox
	// selector lookup can fail even when Command Line Tools are installed.
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	probeErr := prepareNativeDeveloperDir(plan.env, nativeDeveloperDirCommand(probeCtx))
	if err := probeCtx.Err(); probeErr != nil && err != nil {
		probeErr = err
	}
	cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if probeErr != nil {
		// Developer tools are optional for workloads such as /bin/echo.
		notice.Info("seatbelt: developer-directory discovery unavailable; Apple tools may fail: %v", probeErr)
	}
	profile, err := plan.policy.Profile()
	if err != nil {
		return fmt.Errorf("seatbelt policy: %w", err)
	}
	cmd := nativeCommand(ctx, cfg, profile, plan.env)
	if err := nativeCommandFits(cmd, profile, plan.policy); err != nil {
		return err
	}
	if err := seatbelt.Check(ctx, profile); err != nil {
		return err
	}
	// Native processes have no namespace PID. Do not invoke the Linux
	// OnSandboxStart callback, which installs procfs-based port forwarding.
	return runNativeCommand(cmd, cfg.OnNativeStart)
}

func nativeCommand(ctx context.Context, cfg *RunConfig, profile string, env map[string]string) *exec.Cmd {
	args := append([]string{"-p", profile}, sandbox.BuildShellCommand(cfg.SandboxCfg, cfg.Command)...)
	cmd := exec.CommandContext(ctx, seatbelt.Executable, args...)
	cmd.Dir = cfg.SandboxCfg.ProjectDir
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}

// macOS refuses an exec whose arguments and environment exceed ARG_MAX (1 MiB),
// and the profile is one argument. The margin is for what the kernel adds.
const nativeArgMax = 1<<20 - 16<<10

// nativeCommandFits names the cause before exec answers "argument list too
// long": the profile grows with every protected path.
func nativeCommandFits(cmd *exec.Cmd, profile string, policy seatbelt.Policy) error {
	size := 0
	for _, list := range [][]string{cmd.Args, cmd.Env} {
		for _, s := range list {
			size += len(s) + 1 + 8 // the string, its terminator and its pointer
		}
	}
	if size <= nativeArgMax {
		return nil
	}
	return fmt.Errorf("seatbelt policy does not fit on a command line: the command needs %d bytes and macOS accepts %d. "+
		"The policy is %d bytes: %d hidden paths, %d write-protected paths and %d read-only paths. "+
		"Each hidden .env file and each sandbox.mounts match adds rules; move unused ones out of the project or narrow the patterns",
		size, nativeArgMax, len(profile), len(policy.DenyRead), len(policy.DenyWrite), len(policy.ReadOnly))
}

// toolHome is the home that tools generate into. Their generated files go
// beside it (tools.GeneratedDir), which keeps both inside the setup directory.
func (p *nativePlan) toolHome() string { return filepath.Join(p.setup, "home") }

type nativePlan struct {
	setup        string
	policy       seatbelt.Policy
	env          map[string]string
	seeds        map[string]bool
	installSeeds map[string]bool
}

func prepareNative(run *RunConfig) (_ *nativePlan, retErr error) {
	cfg := run.SandboxCfg
	defer nativeListings.Clear()
	// Resolve before granting access. /var and /tmp are aliases on macOS; an
	// allow must name the inode's path, not silently cover an unrelated alias.
	// $PWD and $HOME can also have another letter case than the volume stores.
	for _, field := range []*string{&cfg.ProjectDir, &cfg.HomeDir, &cfg.SandboxRoot, &cfg.SandboxHome} {
		resolved, err := nativeRealPath(*field)
		if err != nil {
			return nil, fmt.Errorf("seatbelt resolve %s: %w", *field, err)
		}
		*field = resolved
	}
	if nativeWithin(cfg.ProjectDir, cfg.HomeDir) || nativeWithin(cfg.ProjectDir, cfg.SandboxRoot) {
		return nil, errors.New("seatbelt project must not contain the host home or sandbox state directory")
	}
	if cfg.SandboxHome != filepath.Join(cfg.SandboxRoot, "home") {
		return nil, errors.New("seatbelt private home must not be a symlink outside its sandbox root")
	}
	setup := filepath.Join(cfg.SandboxRoot, "native-setup")
	if err := os.RemoveAll(setup); err != nil {
		return nil, fmt.Errorf("seatbelt remove stale setup: %w", err)
	}
	if err := os.Mkdir(setup, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			if err := os.RemoveAll(setup); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("seatbelt cleanup: %w", err))
			}
		}
	}()
	root, err := os.OpenRoot(cfg.SandboxHome)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	p := &nativePlan{
		setup:        setup,
		seeds:        make(map[string]bool),
		installSeeds: make(map[string]bool),
		policy: seatbelt.Policy{
			Writable: []string{cfg.ProjectDir, cfg.SandboxHome},
			Network:  true, HideEnvFiles: cfg.HideEnvFiles,
			ProtectConfig: cfg.ConfigVisibility != "readwrite", ConfigHidden: cfg.ConfigVisibility == "hidden",
			DenialTag: "devsandbox-" + cfg.ProjectName,
		},
		env: nativeBaseEnv(cfg),
	}
	if run.AppCfg != nil {
		p.policy.LocalBinding = run.AppCfg.Sandbox.Seatbelt.IsLocalBindingAllowed()
		p.policy.Trustd = run.AppCfg.Sandbox.Seatbelt.IsTrustdAllowed()
	}
	if err := os.Mkdir(p.toolHome(), 0o700); err != nil {
		return nil, err
	}
	if cfg.ProxyEnabled {
		if run.ProxyPort < 1 || run.ProxyPort > 65535 || run.ProxyAuthToken == "" {
			return nil, errors.New("seatbelt proxy mode requires a running authenticated proxy")
		}
		p.policy.ProxyPort = run.ProxyPort
		vars := proxyenv.Vars(proxyenv.URL("127.0.0.1", run.ProxyPort, run.ProxyAuthToken), cfg.ProxyExtraEnv)
		if run.ProxyCAPath != "" {
			ca, err := nativeRealPath(run.ProxyCAPath)
			if err != nil {
				return nil, fmt.Errorf("seatbelt proxy CA certificate: %w", err)
			}
			p.policy.ReadOnly = append(p.policy.ReadOnly, ca)
			vars = append(vars, proxyenv.CAVars(run.ProxyCAPath, cfg.ProxyExtraCAEnv)...)
		}
		// Applied after tools and user environment, below.
		defer func() {
			for _, v := range vars {
				if _, exists := p.env[v.Name]; !v.Default || !exists {
					p.env[v.Name] = v.Value
				}
			}
		}()
	}
	bindings, err := p.collectTools(cfg)
	if err != nil {
		return nil, err
	}
	if err := p.applyBindings(root, cfg, bindings); err != nil {
		return nil, err
	}
	if err := p.prepareGit(cfg); err != nil {
		return nil, err
	}
	if err := p.applyMountRules(cfg); err != nil {
		return nil, err
	}
	if err := p.protectProjectFiles(cfg.ProjectDir); err != nil {
		return nil, err
	}
	for _, dir := range []string{".tmp", ".config", ".cache", ".local/share", ".local/state", ".runtime", "go"} {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	for _, dir := range []string{".tmp", ".runtime"} {
		path, err := nativeRealPath(filepath.Join(cfg.SandboxHome, dir))
		if err != nil || !nativeWithin(cfg.SandboxHome, path) {
			return nil, fmt.Errorf("seatbelt private socket directory %s is not confined: %v", dir, err)
		}
		p.policy.UnixSocketRoots = append(p.policy.UnixSocketRoots, path)
	}
	for _, name := range cfg.EnvPassthrough {
		if value, ok := os.LookupEnv(name); ok {
			p.env[name] = value
		}
	}
	for name, value := range cfg.EnvVars {
		p.env[name] = value
	}
	if p.policy.ProxyPort != 0 || p.policy.LocalBinding {
		p.env["JAVA_TOOL_OPTIONS"] = nativeJavaToolOptions(p.env["JAVA_TOOL_OPTIONS"])
	}
	return p, nil
}

// nativeJavaIPv4 makes a JVM open IPv4 sockets. Its default is a dual-stack
// socket, which reaches 127.0.0.1 as ::ffff:127.0.0.1, and the "localhost" of
// the proxy and loopback rules does not match that address.
const nativeJavaIPv4 = "-Djava.net.preferIPv4Stack=true"

// nativeJavaToolOptions adds the flag after the value the user passed in.
func nativeJavaToolOptions(current string) string {
	if strings.Contains(current, nativeJavaIPv4) {
		return current
	}
	return strings.TrimSpace(current + " " + nativeJavaIPv4)
}

func nativeBaseEnv(cfg *sandbox.Config) map[string]string {
	home := cfg.SandboxHome
	env := map[string]string{
		"HOME": home, "SHELL": cfg.ShellPath, "DEVSANDBOX": "1", "DEVSANDBOX_PROJECT": cfg.ProjectName,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
		"XDG_DATA_HOME": filepath.Join(home, ".local/share"), "XDG_STATE_HOME": filepath.Join(home, ".local/state"),
		"XDG_RUNTIME_DIR": filepath.Join(home, ".runtime"), "TMPDIR": filepath.Join(home, ".tmp"),
		"GOCACHE": filepath.Join(home, ".cache/go-build"), "GOMODCACHE": filepath.Join(home, ".cache/go-mod"),
		"MISE_SHELL": string(cfg.Shell),
	}
	for _, key := range []string{"USER", "LOGNAME", "TERM", "LANG", "LC_ALL", "LC_CTYPE", "COLORTERM", "COLUMNS", "LINES"} {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	paths := []string{filepath.Join(home, ".local/share/mise/shims"), filepath.Join(home, ".local/bin")}
	for _, path := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(path) {
			continue
		}
		if nativeWithin(cfg.HomeDir, path) && !nativeWithin(cfg.ProjectDir, path) {
			paths = append(paths, home+strings.TrimPrefix(path, cfg.HomeDir))
		}
		paths = append(paths, path)
	}
	paths = append(paths, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	env["PATH"] = strings.Join(paths, string(os.PathListSeparator))
	return env
}

func nativeWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func (p *nativePlan) collectTools(cfg *sandbox.Config) ([]tools.Binding, error) {
	global := tools.GlobalConfig{DefaultMountMode: cfg.DefaultMountMode, ProjectDir: cfg.ProjectDir, GitRepoRoot: cfg.GitRepoRoot, HomeDir: cfg.HomeDir, LaunchedAgent: cfg.LaunchedAgent}
	var bindings []tools.Binding
	for _, tool := range tools.Available(cfg.HomeDir) {
		mode := config.ToolMountMode(cfg.ToolsConfig, tool.Name())
		section := config.ToolSection(cfg.ToolsConfig, tool.Name())
		if mode == "disabled" {
			continue
		}
		_, active := tool.(tools.ActiveTool)
		_, shared := tool.(tools.ToolWithSharedTmp)
		if active || shared {
			notice.Info("seatbelt: optional host integration %s is not attached", tool.Name())
			continue
		}
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			configurable.Configure(global, section)
		}
		if setup, ok := tool.(tools.ToolWithSetup); ok {
			if err := setup.Setup(cfg.HomeDir, p.toolHome()); err != nil {
				return nil, fmt.Errorf("seatbelt %s setup: %w", tool.Name(), err)
			}
		}
		for _, b := range tool.Bindings(cfg.HomeDir, p.toolHome()) {
			// Git's repository bindings require a snapshot, not a path grant.
			if tool.Name() == "git" && !b.HomeRelativeDest {
				continue
			}
			sandbox.ResolveBindingType(&b, mode, cfg.DefaultMountMode)
			bindings = append(bindings, b)
		}
		effectiveMode := mode
		if effectiveMode == "" {
			effectiveMode = cfg.DefaultMountMode
		}
		if tool.Name() == "mise" && (effectiveMode == "" || effectiveMode == "split") {
			installs, err := nativeMiseInstallBindings(cfg.HomeDir)
			if err != nil {
				return nil, fmt.Errorf("seatbelt mise installs: %w", err)
			}
			for _, binding := range installs {
				p.installSeeds[binding.Source] = true
			}
			bindings = append(bindings, installs...)
		}
		if seeded, ok := tool.(tools.ToolWithHomeSeedFiles); ok {
			for _, name := range seeded.HomeSeedFiles() {
				if !filepath.IsLocal(name) || filepath.Base(name) != name {
					return nil, fmt.Errorf("seatbelt: invalid home seed name %q", name)
				}
				p.seeds[filepath.Join(p.toolHome(), name)] = true
				bindings = append(bindings, tools.Binding{Source: filepath.Join(p.toolHome(), name), Dest: filepath.Join(cfg.HomeDir, name), HomeRelativeDest: true, Type: tools.MountOverlay, Optional: true})
			}
		}
		for _, v := range tool.Environment(cfg.HomeDir, cfg.SandboxHome) {
			value := v.Value
			if v.FromHost {
				value = os.Getenv(v.Name)
			}
			if strings.HasPrefix(v.Name, "DYLD_") {
				return nil, fmt.Errorf("seatbelt: tool %s supplies reserved variable %s", tool.Name(), v.Name)
			}
			if value != "" {
				if !strings.Contains(value, cfg.SandboxHome) {
					value = remapEnvHome(value, cfg.HomeDir, cfg.ProjectDir, cfg.SandboxHome)
				}
				p.env[v.Name] = value
			}
		}
	}
	return bindings, nil
}

func nativeIntegrationRequested(section map[string]any) bool {
	// Explicitly disabled integrations are harmless. Auto-discovered optional
	// integrations are detached; an explicit request must get an error.
	if enabled, ok := section["enabled"].(bool); ok && !enabled {
		return false
	}
	if mode, _ := section["mode"].(string); mode == "disabled" || mode == "auto" {
		return false
	}
	return len(section) != 0
}
