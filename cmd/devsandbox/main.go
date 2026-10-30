package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"devsandbox/internal/agentid"
	"devsandbox/internal/config"
	"devsandbox/internal/embed"
	"devsandbox/internal/herdrstate"
	"devsandbox/internal/isolator"
	"devsandbox/internal/logging"
	"devsandbox/internal/notice"
	"devsandbox/internal/portforward"
	"devsandbox/internal/proxy"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/session"
	"devsandbox/internal/source"
	"devsandbox/internal/version"
	"devsandbox/internal/worktree"
)

// addSandboxFlags registers the flags that control a sandbox session. Both
// the root command and the scratchpad subcommand register this identical
// set, so they can share the runSandbox entry point.
func addSandboxFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("info", false, "Show sandbox configuration")
	cmd.Flags().Bool("proxy", false, "Enable proxy mode (route traffic through MITM proxy)")
	cmd.Flags().Int("proxy-port", proxy.DefaultProxyPort, "Proxy server port")
	cmd.Flags().Bool("no-mitm", false, "Disable HTTPS MITM interception (transparent CONNECT tunneling)")

	// Tool flags
	cmd.Flags().String("git-mode", "", "Override git tool mode for this session (readonly, readwrite, disabled)")

	// Filter flags
	cmd.Flags().String("filter-default", "", "Default filter action for unmatched requests: allow, block, or ask")
	cmd.Flags().StringSlice("allow-domain", nil, "Allow domain pattern (can be repeated)")
	cmd.Flags().StringSlice("block-domain", nil, "Block domain pattern (can be repeated)")

	// Isolation backend flag
	cmd.Flags().String("isolation", "", "Isolation backend: auto, bwrap, docker, krun, seatbelt")

	// Sandbox lifecycle flag
	cmd.Flags().Bool("rm", false, "Remove sandbox state after exit (ephemeral mode)")

	// Worktree mode
	cmd.Flags().String("worktree", "", "Enter the sandbox in a git worktree. Bare flag auto-generates 'devsandbox/<session-or-timestamp>'; pass =<branch> to reuse or create a named branch.")
	cmd.Flags().Lookup("worktree").NoOptDefVal = " "
	cmd.Flags().String("worktree-base", "", "Base ref when creating a new worktree branch. Defaults to HEAD. Ignored when the branch already exists.")

	// Security flags
	cmd.Flags().Bool("no-hide-env", false, "Disable .env file hiding (exposes .env files inside the sandbox)")

	cmd.Flags().String("name", "", "Session name for this sandbox (used by 'forward' and 'sessions' commands)")
	cmd.Flags().Bool("verbose", false, "Print wrapper diagnostic messages to stderr even while the child owns the terminal")
	cmd.Flags().Bool("yes", false, "Start without confirming warnings raised during setup")
}

func main() {
	rootCmd := &cobra.Command{
		Use:   "devsandbox [command...]",
		Short: "Secure sandbox for development tools",
		Long: `devsandbox - Secure sandbox for running untrusted dev tools (bwrap and Docker backends)

Security Model:
  - Current directory: read/write
  - mise-managed tools: available (node, python, bun, etc.)
  - Network: enabled (required for package managers, agents)
  - SSH: BLOCKED (no ~/.ssh access)
  - Git: read-only (can view history, cannot push)
  - .env files: BLOCKED (overlaid with /dev/null, up to 3 levels below the
    project root, skipping node_modules, .git, vendor and .venv)
  - Home directory: sandboxed per-project in ~/.local/share/devsandbox/<project>/

Proxy Mode (--proxy):
  - HTTP/HTTPS traffic routed through local proxy (enforcement varies by
    backend: bwrap and krun fail closed, docker env vars only)
  - MITM proxy with auto-generated CA certificate
  - bwrap: network isolated via pasta (embedded; system passt package only
    needed if embedded binaries are disabled or extraction fails), IPv4 only,
    with a deny-by-default egress firewall requiring nft or iptables
  - docker: proxy bound to per-session Docker network
  - Request logs: ~/.local/share/devsandbox/<project>/logs/proxy/`,
		Example: `  devsandbox                      # Interactive shell
  devsandbox npm install          # Install packages
  devsandbox --proxy npm install  # With proxy (traffic inspection)
  devsandbox --rm npm install     # Ephemeral: remove sandbox state after exit
  devsandbox claude --dangerously-skip-permissions
  devsandbox bun run dev`,
		Version:               version.Version,
		Args:                  cobra.ArbitraryArgs,
		DisableFlagsInUseLine: true,
		SilenceUsage:          true,
		SilenceErrors:         true,
		RunE:                  runSandbox,
	}

	rootCmd.Flags().SetInterspersed(false)

	addSandboxFlags(rootCmd)

	// Add subcommands
	rootCmd.AddCommand(newSandboxesCmd())
	rootCmd.AddCommand(newDoctorCmd())
	rootCmd.AddCommand(newConfigCmd())
	rootCmd.AddCommand(newLogsCmd())
	rootCmd.AddCommand(newToolsCmd())
	rootCmd.AddCommand(newProxyCmd())
	rootCmd.AddCommand(newScratchpadCmd())
	rootCmd.AddCommand(newTrustCmd())
	rootCmd.AddCommand(newImageCmd())
	rootCmd.AddCommand(newSessionsCmd())
	rootCmd.AddCommand(newOverlayCmd())
	rootCmd.AddCommand(newForwardCmd())
	rootCmd.AddCommand(newNSDialCmd())
	rootCmd.AddCommand(newRunAgentCmd())
	rootCmd.AddCommand(newRunCommandCmd())
	rootCmd.AddCommand(newShellWrappersCmd())

	versionTpl := fmt.Sprintf("devsandbox %s (built: %s)\n", version.FullVersion(), version.Date)
	if runtime.GOOS == "linux" {
		versionTpl += fmt.Sprintf("  bwrap: %s  pasta: %s\n", embed.BwrapVersion, embed.PastaVersion)
	}
	rootCmd.SetVersionTemplate(versionTpl)

	if err := rootCmd.Execute(); err != nil {
		// A non-zero exit from the sandboxed command is its result, not a
		// devsandbox failure: propagate the code and stay silent, like a shell.
		if cmdExit, ok := errors.AsType[*isolator.CommandExitError](err); ok {
			os.Exit(cmdExit.Code)
		}
		// Same reasoning for a sandbox that was terminated rather than exited.
		if cmdSignal, ok := errors.AsType[*isolator.CommandSignalError](err); ok {
			dieOf(cmdSignal.Signal)
		}
		notice.Error("%v", err)
		os.Exit(1)
	}
}

// dieOf terminates devsandbox with the signal that terminated the sandbox, so the
// calling shell sees what it saw when this process was replaced by bwrap outright:
// a Ctrl-C reported as an interrupt rather than as a devsandbox failure. It is
// called after cobra's Execute returns, so every deferred cleanup has already run.
func dieOf(sig syscall.Signal) {
	// Without this the signal is delivered to devsandbox's own handler - proxy mode
	// registers one for SIGINT and SIGTERM - and swallowed.
	signal.Reset(sig)

	// Delivery is asynchronous through the runtime's signal goroutine, so give the
	// signal time to take effect rather than racing it.
	_ = syscall.Kill(os.Getpid(), sig)
	time.Sleep(dieOfGrace)

	// Still here: the signal was ignored or blocked. SIGKILL can be neither, and
	// 128+signal is the status a shell reports for a terminated child.
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	os.Exit(128 + int(sig))
}

// dieOfGrace is how long the sandbox's own signal gets to terminate devsandbox
// before it is forced. A signal that lands needs microseconds, so only one that
// never arrives waits this out.
const dieOfGrace = 2 * time.Second

func runSandbox(cmd *cobra.Command, args []string) (retErr error) {
	verbose, _ := cmd.Flags().GetBool("verbose")
	var timer *notice.Timer
	if os.Getenv("DEVSANDBOX_DEBUG") != "" {
		verbose = true
		timer = notice.NewTimer()
	}
	if err := notice.Setup(wrapperLogPath(), verbose, nil); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	defer notice.Flush()

	// Prevent recursive sandboxing — running devsandbox inside an existing
	// sandbox fails because bwrap cannot overlay-mount paths that are already
	// overlay mounts ("Resource busy").
	if os.Getenv("DEVSANDBOX") == "1" {
		return fmt.Errorf("already inside a devsandbox session (recursive sandboxing is not supported)")
	}

	// Track proxy result at function scope so the deferred signal check
	// can suppress errors from signaled child processes.
	var proxyRes *proxyResult
	defer func() {
		if proxyRes != nil && proxyRes.signaled.Load() {
			retErr = nil
		}
	}()

	showInfo, _ := cmd.Flags().GetBool("info")
	proxyEnabled, _ := cmd.Flags().GetBool("proxy")
	proxyPort, _ := cmd.Flags().GetInt("proxy-port")
	noMITM, _ := cmd.Flags().GetBool("no-mitm")
	filterDefault, _ := cmd.Flags().GetString("filter-default")
	allowDomains, _ := cmd.Flags().GetStringSlice("allow-domain")
	blockDomains, _ := cmd.Flags().GetStringSlice("block-domain")
	sandboxName, _ := cmd.Flags().GetString("name")

	// Load configuration file with project-specific overrides. The
	// scratchpad subcommand sets the "scratchpad" annotation on itself so
	// that we can skip any local .devsandbox.toml and keep a clean baseline.
	stopConfig := timer.Phase("config")
	loadOpts := &config.LoadOptions{
		SkipLocalConfig: cmd.Annotations["scratchpad"] == "true",
	}
	appCfg, _, projectDir, err := config.LoadConfigWithOptions(loadOpts)
	stopConfig()
	if err != nil {
		return err
	}

	// Apply embedded binary setting before any embed.BwrapPath/PastaPath calls
	if !appCfg.Sandbox.IsUseEmbeddedEnabled() {
		embed.Disabled = true
	}

	// Determine isolation backend
	isolationFlag, _ := cmd.Flags().GetString("isolation")
	isolation := appCfg.Sandbox.GetIsolation()
	if cmd.Flags().Changed("isolation") {
		isolation = config.IsolationBackend(isolationFlag)
	}

	// Sandbox lifecycle
	rmFlag, _ := cmd.Flags().GetBool("rm")
	keepContainer := appCfg.Sandbox.Docker.IsKeepContainerEnabled()
	if cmd.Flags().Changed("rm") && rmFlag {
		keepContainer = false
	}

	// Build isolator with functional options
	stopIsolator := timer.Phase("isolator_new")
	iso, err := isolator.MustNew(isolator.Backend(isolation),
		isolator.WithDockerConfig(
			appCfg.Sandbox.Docker.Dockerfile,
			config.ConfigDir(),
			keepContainer,
		),
		isolator.WithResources(
			appCfg.Sandbox.Resources.Limits(),
			appCfg.Sandbox.ResolvedResources().Limits(),
		),
	)
	stopIsolator()
	if err != nil {
		return err
	}

	// Create sandbox config
	cfg, err := sandbox.NewConfig(&sandbox.Options{BasePath: appCfg.Sandbox.BasePath})
	if err != nil {
		return err
	}

	// Apply config file defaults, then CLI overrides
	if appCfg.Proxy.IsEnabled() {
		cfg.ProxyEnabled = true
	}
	if appCfg.Proxy.Port != 0 {
		cfg.ProxyPort = appCfg.Proxy.Port
	}
	if cmd.Flags().Changed("proxy") {
		cfg.ProxyEnabled = proxyEnabled
	}
	if cmd.Flags().Changed("proxy-port") {
		cfg.ProxyPort = proxyPort
	}
	cfg.ProxyExtraEnv = appCfg.Proxy.ExtraEnv
	cfg.ProxyExtraCAEnv = appCfg.Proxy.ExtraCAEnv
	// MITM defaults to true; config file can set it; --no-mitm CLI flag overrides
	cfg.ProxyMITM = appCfg.Proxy.IsMITMEnabled()
	if cmd.Flags().Changed("no-mitm") && noMITM {
		cfg.ProxyMITM = false
	}
	cfg.EnvPassthrough = appCfg.Sandbox.EnvPassthrough

	// CLI override for git mode
	if cmd.Flags().Changed("git-mode") {
		gitMode, _ := cmd.Flags().GetString("git-mode")
		if !tools.ValidGitMode(gitMode) {
			return fmt.Errorf("invalid --git-mode value %q: must be readonly, readwrite, or disabled", gitMode)
		}
		if appCfg.Tools == nil {
			appCfg.Tools = make(map[string]any)
		}
		gitCfg, ok := appCfg.Tools["git"].(map[string]any)
		if !ok {
			gitCfg = make(map[string]any)
		}
		gitCfg["mode"] = gitMode
		appCfg.Tools["git"] = gitCfg
	}

	cfg.DefaultMountMode = appCfg.Overlay.GetDefault()
	cfg.ToolsConfig = appCfg.Tools
	cfg.ConfigVisibility = string(appCfg.Sandbox.GetConfigVisibility())
	cfg.MountsConfig = mounts.NewEngine(appCfg.Sandbox.Mounts, cfg.HomeDir)
	cfg.Isolation = iso.IsolationType()

	// .env file hiding: config default, then CLI override
	cfg.HideEnvFiles = appCfg.Sandbox.IsHideEnvFilesEnabled()
	if cmd.Flags().Changed("no-hide-env") {
		noHideEnv, _ := cmd.Flags().GetBool("no-hide-env")
		cfg.HideEnvFiles = !noHideEnv
	}

	if iso.Name() == isolator.BackendSeatbelt {
		// A native home contains copies, not mount targets. Keep it separate
		// from container homes and their persistent overlay state.
		cfg.ProjectName += "-seatbelt"
		cfg.SandboxRoot = filepath.Join(cfg.SandboxBase, cfg.ProjectName)
		cfg.SandboxHome = sandbox.SandboxHomePath(cfg.SandboxRoot)
		if cmd.Flags().Changed("worktree") {
			return errors.New("seatbelt does not yet support --worktree; use a regular checkout or another backend")
		}
	}
	if validator, ok := iso.(interface {
		ValidateConfig(*sandbox.Config, *config.Config) error
	}); ok {
		if err := validator.ValidateConfig(cfg, appCfg); err != nil {
			return err
		}
	}

	if showInfo {
		printInfo(cfg)
		return nil
	}

	// Every source is resolved here, after --info, which must not run commands,
	// and before the launch changes anything: once --rm registers its teardown,
	// a source that fails takes the --worktree checkout with it.
	var untrustedRoots []string
	stopSources := timer.Phase("config_sources")
	if appCfg.UsesSourceCommands() {
		untrustedRoots, err = sourceUntrustedRoots(cfg, projectDir)
	}
	if err == nil {
		cfg.EnvVars, cfg.SecretEnvVars, err = config.ResolveSandboxEnvironment(cmd.Context(), appCfg.Sandbox.Environment, untrustedRoots)
	}
	if err == nil {
		err = isolator.CheckSecretEnvNames(iso.Name(), cfg.SecretEnvVars)
	}
	if err == nil {
		appCfg.Logging.Receivers, err = config.RunHeaderCommands(cmd.Context(), appCfg.Logging.Receivers, untrustedRoots)
	}
	var credentialInjectors []proxy.CredentialInjector
	var redaction *proxy.RedactionConfig
	if err == nil && cfg.ProxyEnabled {
		credentialInjectors, err = proxy.BuildCredentialInjectors(cmd.Context(), appCfg.Proxy.Credentials, untrustedRoots)
		if err != nil {
			err = fmt.Errorf("build credential injectors: %w", err)
		} else {
			redaction, err = buildRedactionConfig(cmd.Context(), &appCfg.Proxy.Redaction, untrustedRoots)
		}
	}
	stopSources()
	if err != nil {
		return err
	}

	// Before anything below creates or touches this project's sandbox, so an
	// expired one is removed here and recreated empty by EnsureSandboxDirs.
	if maxAge := appCfg.Sandbox.GetMaxAge(); maxAge > 0 {
		expireSandboxes(cfg.SandboxBase, appCfg.Sandbox.MaxAge, maxAge)
	}

	// Resolve --worktree. Validation happens up-front; the actual
	// `git worktree add` is deferred until after validation succeeds.
	worktreeRaw, _ := cmd.Flags().GetString("worktree")
	worktreeBase, _ := cmd.Flags().GetString("worktree-base")
	wtEnabled := cmd.Flags().Changed("worktree")
	explicitBranch := strings.TrimSpace(worktreeRaw)

	resolvedGitMode := "readonly"
	if gitCfg, ok := appCfg.Tools["git"].(map[string]any); ok {
		if s, ok := gitCfg["mode"].(string); ok && s != "" {
			resolvedGitMode = s
		}
	}

	if err := worktree.Validate(worktree.Options{
		Enabled: wtEnabled,
		Branch:  explicitBranch,
		Base:    worktreeBase,
		GitMode: resolvedGitMode,
	}); err != nil {
		return err
	}

	var worktreeHandle *worktree.Handle
	var worktreeRepoRoot string
	stopWorktree := timer.Phase("worktree")
	if wtEnabled {
		repoRoot, err := worktree.RepoRoot(cfg.ProjectDir)
		if err != nil {
			return fmt.Errorf("--worktree: %w", err)
		}
		worktreeRepoRoot = repoRoot

		// Re-derive sandbox state dir from repo root so worktrees of the same
		// repo share overlays/logs/state rather than forking per-branch.
		cfg.ProjectName = sandbox.GenerateProjectName(repoRoot)
		cfg.SandboxRoot, err = sandbox.ResolveSandboxRoot(cfg.SandboxBase, repoRoot)
		if err != nil {
			return fmt.Errorf("--worktree: %w", err)
		}
		cfg.SandboxHome = sandbox.SandboxHomePath(cfg.SandboxRoot)

		if err := os.MkdirAll(cfg.SandboxRoot, 0o700); err != nil {
			return fmt.Errorf("--worktree: create sandbox root: %w", err)
		}

		branch := explicitBranch
		if branch == "" {
			branch = worktree.AutoBranchName(sandboxName)
		}

		mgr := worktree.NewManager()
		handle, err := mgr.Ensure(cmd.Context(), worktree.EnsureRequest{
			RepoRoot:    repoRoot,
			SandboxRoot: cfg.SandboxRoot,
			Branch:      branch,
			Base:        worktreeBase,
		})
		if err != nil {
			return err
		}
		worktreeHandle = handle

		cfg.ProjectDir = handle.Path
		cfg.GitRepoRoot = repoRoot
		projectDir = handle.Path

		notice.Info("worktree: %s (branch %s)", handle.Path, handle.Branch)
	} else if root, err := worktree.LinkedRepoRoot(cfg.ProjectDir); err != nil {
		// A worktree devsandbox cannot map is still a worktree: git will not
		// work inside the sandbox, and that has to be said before launch
		// rather than discovered as "not a git repository".
		notice.Warn("git: %s is a linked worktree devsandbox cannot map (%v); git commands will fail in the sandbox", cfg.ProjectDir, err)
	} else if root != "" {
		// The launch directory is already a worktree someone else created.
		// Its .git is a file whose gitdir: pointer leaves the project mount,
		// so the shared git directory has to be mounted too. Sandbox state
		// stays keyed on the worktree path - unlike --worktree, which
		// re-keys on the repo root - so existing sandboxes keep their
		// overlays and the run-agent resume guard is not engaged.
		cfg.GitRepoRoot = root
		notice.Info("worktree: %s (repo %s)", cfg.ProjectDir, root)
	}
	stopWorktree()

	stopDirs := timer.Phase("sandbox_dirs")
	if err := cfg.EnsureSandboxDirs(); err != nil {
		stopDirs()
		return err
	}
	stopDirs()

	// Derive the launched agent once, here, so the pane record, the active-tool
	// runner and the builder's tool configuration cannot disagree about it.
	cfg.LaunchedAgent = agentid.CanonicalAgent(args)

	// Record which sandbox launch owns the current herdr pane. Runs after
	// worktree resolution above has settled ProjectDir and SandboxRoot, since
	// the recorded root is what the restore-time worktree guard compares
	// against.
	if err := recordHerdrPaneMapping(cfg); err != nil {
		return err
	}

	// Fail fast on a backend-specific launch conflict (e.g. a krun microVM
	// already running for this project) before paying for proxy startup, the
	// docker socket proxy, and the image build below.
	stopPreflight := timer.Phase("preflight")
	if err := iso.Preflight(cmd.Context(), cfg.ProjectDir); err != nil {
		stopPreflight()
		return err
	}
	stopPreflight()

	// Take this launch's hold on the sandbox before anything samples whether
	// another session exists. DesignateSession locks first and reads the answer
	// off the lock, so two launches started together cannot both be primary and
	// both write the same persistent overlay dirs (bwrap only - Docker
	// containers are inherently isolated).
	stopSessionLock := timer.Phase("session_lock")
	sessionHandle, err := cfg.DesignateSession()
	stopSessionLock()
	if err != nil {
		return fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer func() { _ = sessionHandle.Release() }()

	if iso.Name() == isolator.BackendSeatbelt && !sessionHandle.IsPrimary() {
		return errors.New("seatbelt already has an active session for this project; private configuration copies cannot be refreshed while it runs")
	}

	if cfg.IsConcurrent {
		notice.Info("Another session is active. Running in concurrent mode (overlay changes will be discarded on exit).")
	}

	// Overlay state used to live in the sandbox home, where sandboxed code
	// could replace an upper dir with a symlink. Move a tree left there by an
	// earlier version before anything mounts or sweeps the new location. A
	// failure aborts the launch: continuing would create an empty tree at the
	// new location, and the old state would never be moved after that.
	switch legacy, err := sandbox.MigrateLegacyOverlayDir(cfg.SandboxRoot); {
	case err != nil:
		return fmt.Errorf("failed to move overlay state out of the sandbox home: %w", err)
	case legacy == sandbox.LegacyOverlayMoved:
		notice.Info("moved overlay state to %s", sandbox.OverlayDir(cfg.SandboxRoot))
	case legacy == sandbox.LegacyOverlayNotDir:
		notice.Warn("%s is not a directory, so no overlay state was moved out of the sandbox home. Earlier versions kept the overlay state of this sandbox there: inspect it",
			filepath.Join(cfg.SandboxHome, "overlay"))
	}

	cleanupPrimaryOverlays(cfg, sessionHandle.IsPrimary())

	// When --rm is set, remove sandbox state after exit (both backends).
	// Concurrent sessions skip this — they only clean their own session overlay dirs
	// via the defer below. Removing the entire sandbox root would destroy the
	// primary session's persistent state.
	if rmFlag && !cfg.IsConcurrent {
		// The worktree teardown is handed to removeSandboxOnExit rather than
		// registered as its own defer. LIFO ordering ran it first - which it
		// must be, since the worktree lives under the sandbox root - but that
		// left it outside the liveness check: `git worktree remove --force`
		// deletes the directory and its uncommitted work, and only then does
		// the sandbox removal decline because another session is still live.
		// IsConcurrent is not the answer either. DesignateSession only reroutes
		// bwrap launches, so a docker or krun launch that lost the designation
		// reaches here with IsConcurrent false while a bwrap session holds the
		// same project's sandbox.
		var removeWorktree func()
		if worktreeHandle != nil {
			handle := worktreeHandle
			repoRoot := worktreeRepoRoot
			removeWorktree = func() {
				// The same bound acquireSharedLock sizes its wait from: this
				// runs under the sandbox's exclusive lock, so a launch racing
				// the teardown has to be able to outwait it.
				ctx, cancel := context.WithTimeout(context.Background(), sandbox.TeardownGracePeriod)
				defer cancel()
				mgr := worktree.NewManager()
				if err := mgr.Remove(ctx, repoRoot, handle.Path); err != nil {
					notice.Warn("failed to remove worktree: %v", err)
				}
			}
		}
		defer func() { removeSandboxOnExit(sessionHandle, cfg.SandboxRoot, removeWorktree) }()
	}

	// Concurrent session: clean up session-scoped overlay dirs on exit.
	if cfg.IsConcurrent {
		defer func() {
			if err := sandbox.CleanupSessionOverlays(cfg.SandboxRoot, cfg.SessionID); err != nil {
				notice.Warn("failed to clean session overlays: %v", err)
			}
		}()
	}

	// PrepareNetwork: backend-specific network setup before proxy starts.
	// Cleanup is deferred first, because a failed setup can leave a network.
	defer func() {
		if err := iso.Cleanup(); err != nil {
			notice.Warn("%v", err)
		}
	}()
	var netInfo *isolator.NetworkInfo
	if cfg.ProxyEnabled {
		netInfo, err = iso.PrepareNetwork(cmd.Context(), cfg.ProjectDir)
		if err != nil {
			return err
		}
	}

	// Set up logging infrastructure (shared between proxy and sandbox).
	// Under SandboxRoot, not SandboxHome: the home is bound read-write into the
	// sandbox at the host home path, so a log the host appends to there sits on
	// a path sandboxed code can replace between launches - and rotation adds
	// rename and unlink on that same path. The root is not bound.
	logDir := filepath.Join(cfg.SandboxRoot, proxy.LogBaseDirName, proxy.InternalLogDirName)
	sandboxLogger, err := logging.NewErrorLogger(filepath.Join(logDir, "sandbox.log"))
	if err != nil {
		sandboxLogger = nil
	}

	var logDispatcher *logging.Dispatcher
	if len(appCfg.Logging.Receivers) > 0 {
		logDispatcher, err = logging.NewDispatcherFromConfig(
			appCfg.Logging.Receivers, appCfg.Logging.Attributes, logDir,
		)
		if err != nil {
			return fmt.Errorf("failed to create log dispatcher: %w", err)
		}
		defer func() { _ = logDispatcher.Close() }()
	}

	// Resolve the session name for the port forwarding registry. Before the
	// proxy config, because the ask socket's hello carries the name. Native
	// sessions are visible even without a proxy or network namespace.
	if cfg.ProxyEnabled || iso.Name() == isolator.BackendSeatbelt {
		if iso.Name() == isolator.BackendSeatbelt {
			if _, err := session.DefaultStore(); err != nil {
				return fmt.Errorf("create native session store: %w", err)
			}
		}
		sandboxName = resolveSessionName(sandboxName, projectDir, session.DefaultStore)
	}

	// Prepare proxy config before launching proxy + active tools in parallel.
	var pCfg *proxy.Config
	if cfg.ProxyEnabled {
		pCfg = proxy.NewConfig(cfg.SandboxRoot, proxyPort)
		pCfg.AskSession = buildAskSession(sandboxName, cfg.SandboxRoot, projectDir)
		pCfg.MITM = cfg.ProxyMITM
		pCfg.Dispatcher = logDispatcher
		pCfg.LogReceivers = appCfg.Logging.Receivers
		pCfg.LogAttributes = appCfg.Logging.Attributes
		pCfg.LogFilterDecisions = appCfg.Logging.LogFilterDecisions
		pCfg.MaxLogBodyBytes = appCfg.Proxy.MaxLogBodyBytes
		pCfg.CAKeyType = appCfg.Proxy.CAKeyType
		pCfg.CredentialInjectors = credentialInjectors
		pCfg.Filter = buildFilterConfig(appCfg, cmd, filterDefault, allowDomains, blockDomains)
		pCfg.Redaction = redaction
		pCfg.LogSkip = buildLogSkipConfig(appCfg)
		pCfg.ProjectDir = projectDir

		if netInfo != nil {
			pCfg.BindAddress = netInfo.BindAddress
		}
	}

	// Start active tools (e.g., portal xdg-dbus-proxy, docker/kitty/herdr proxies)
	// concurrently with the MITM proxy server when proxy mode is enabled: the two
	// touch disjoint state (SandboxHome/.run + host sockets vs SandboxRoot/ca + TCP).
	// Seatbelt attaches no active tools.
	startActiveTools, cleanupActiveTools := func(context.Context) (bool, error) { return false, nil }, func() {}
	if iso.Name() != isolator.BackendSeatbelt {
		startActiveTools, cleanupActiveTools = createActiveToolsRunner(cfg)
	}
	defer cleanupActiveTools()

	var (
		proxyErr       error
		hasActiveTools bool
		activeToolsErr error
	)
	launchCtx, cancelLaunch := context.WithCancel(cmd.Context())
	defer cancelLaunch()
	if cfg.ProxyEnabled {
		var wg sync.WaitGroup
		wg.Go(func() {
			stopProxy := timer.Phase("proxy_start")
			proxyRes, proxyErr = startProxyServer(pCfg, cancelLaunch)
			stopProxy()
		})
		wg.Go(func() {
			stopActiveTools := timer.Phase("active_tools")
			hasActiveTools, activeToolsErr = startActiveTools(cmd.Context())
			stopActiveTools()
		})
		wg.Wait()
	} else {
		stopActiveTools := timer.Phase("active_tools")
		hasActiveTools, activeToolsErr = startActiveTools(cmd.Context())
		stopActiveTools()
	}

	// Always register proxy cleanup before returning any active-tools error so a
	// started proxy is never leaked on partial failure.
	if proxyRes != nil {
		defer deferProxyCleanup(proxyRes)
	}
	if proxyErr != nil {
		return proxyErr
	}
	if activeToolsErr != nil {
		return activeToolsErr
	}

	var proxyServer *proxy.Server
	if cfg.ProxyEnabled {
		cfg.ProxyPort = proxyRes.port
		cfg.ProxyAuthToken = proxyRes.token
		proxyServer = proxyRes.server

		if proxyRes.port != proxyPort {
			notice.Info("Proxy server started on %s:%d (port %d was busy)", pCfg.GetBindAddress(), proxyRes.port, proxyPort)
		} else {
			notice.Info("Proxy server started on %s:%d", pCfg.GetBindAddress(), proxyRes.port)
		}

		if pCfg.Filter != nil && pCfg.Filter.IsEnabled() {
			if pCfg.Filter.DefaultAction == proxy.FilterActionAsk {
				notice.Info("Filter: ask mode (default action for unmatched requests)")
				notice.Info("%s", askModeHint(pCfg.Filter))
			} else {
				notice.Info("Filter: %d rules, default action: %s", len(pCfg.Filter.Rules), pCfg.Filter.DefaultAction)
			}
		}

		if pCfg.Redaction != nil && pCfg.Redaction.IsEnabled() {
			notice.Info("Redaction: %d rules, default action: %s",
				len(pCfg.Redaction.Rules), pCfg.Redaction.GetDefaultAction())
		}

		if pCfg.LogSkip.IsEnabled() {
			notice.Info("Log-skip: %d rules (matched requests dropped from logs)", len(pCfg.LogSkip.Rules))
		}

		if !cfg.ProxyMITM {
			notice.Info("MITM: disabled (transparent CONNECT tunneling)")
			if len(pCfg.CredentialInjectors) > 0 {
				notice.Warn("MITM disabled — HTTPS credential injection will not work. Credentials are only injected for plain HTTP requests.")
			}
			if pCfg.Redaction != nil && pCfg.Redaction.IsEnabled() {
				notice.Warn("MITM disabled — HTTPS request bodies and headers cannot be inspected for secrets. Redaction only applies to plain HTTP requests.")
			}
			// Info, not Warn: a path- or url-scoped rule refuses the launch in
			// proxy.NewServer, so every rule that reaches this point is
			// host-scoped and is enforced in full on the CONNECT path. Nothing
			// the user configured is being ignored, which is what Warn means.
			if pCfg.Filter != nil && pCfg.Filter.IsEnabled() {
				notice.Info("MITM disabled - HTTPS filter rules match the CONNECT host; path and url scopes apply to plain HTTP only.")
			}
		}
	}

	// The session lock is already held: DesignateSession took it above, before
	// the concurrent-session designation that reads it.

	// Audit logging: build session context AFTER AutoName resolves so
	// sandbox_name is populated, then attach to dispatcher and notice.
	// Non-native launches without a proxy may have no sandbox_name.
	sessionCtx, err := buildSessionContext(sandboxName, cfg.SandboxRoot, projectDir, string(isolation))
	if err != nil {
		return fmt.Errorf("build session context: %w", err)
	}
	if logDispatcher != nil {
		logDispatcher.SetSessionFields(sessionCtx.Fields())
		dropped := notice.AttachSink(noticeSinkFor(logDispatcher))
		if dropped > 0 {
			_ = logDispatcher.Event(logging.LevelWarn, "notice.overflow", map[string]any{
				"component": "wrapper",
				"dropped":   dropped,
			})
		}

		// Capture proxy config snapshot for session.start; nil if proxy disabled.
		var sessionPCfg *proxy.Config
		if proxyServer != nil {
			sessionPCfg = proxyServer.Config()
		}
		emitSessionStart(logDispatcher, appCfg, sessionPCfg, args, term.IsTerminal(int(os.Stdin.Fd())))

		// session.end fires before logDispatcher.Close (registered earlier at
		// line 450 — LIFO means our defer runs first while dispatcher is open).
		// The signal-suppression defer above (line 156) runs AFTER us, so we
		// observe the un-suppressed retErr — important for audit accuracy.
		// On signal-driven shutdown, startProxyServer's signal goroutine
		// (cmd/devsandbox/main.go:961) sets proxyRes.signaled and triggers
		// natural runSandbox return, so this defer runs.
		sessionStart := time.Now()
		defer func() { endSession(logDispatcher, sessionStart, retErr, proxyRes) }()
	}

	// Build RunConfig and delegate to the isolator
	var proxyCAPath string
	if proxyRes != nil && cfg.ProxyMITM {
		proxyCAPath = proxyRes.caPath
	}

	runCfg := &isolator.RunConfig{
		SandboxCfg:     cfg,
		AppCfg:         appCfg,
		Command:        args,
		Interactive:    term.IsTerminal(int(os.Stdin.Fd())),
		RemoveOnExit:   rmFlag,
		HasActiveTools: hasActiveTools,
		ProxyServer:    proxyServer,
		ProxyCAPath:    proxyCAPath,
		ProxyPort:      cfg.ProxyPort,
		ProxyAuthToken: cfg.ProxyAuthToken,
		SandboxLogger:  sandboxLogger,
		LogDispatcher:  logDispatcher,
		SandboxName:    sandboxName,
		StartupTimer:   timer,
	}

	var stopAutoForward func()
	var registeredStore *session.Store
	registerSession := func(pid int, nsPath string) (*session.Session, error) {
		sessionStore, err := session.DefaultStore()
		if err != nil {
			return nil, fmt.Errorf("create session store: %w", err)
		}

		sess := &session.Session{
			Name:      sandboxName,
			PID:       pid,
			Backend:   string(iso.Name()),
			NetworkNS: nsPath,
			StartedAt: time.Now(),
			WorkDir:   projectDir,
		}
		if cfg.ProxyEnabled {
			sess.ProxyPort = cfg.ProxyPort
		}
		if worktreeHandle != nil {
			sess.Worktree = &session.WorktreeInfo{
				Path:         worktreeHandle.Path,
				Branch:       worktreeHandle.Branch,
				RepoRoot:     worktreeRepoRoot,
				RemoveOnExit: rmFlag && !cfg.IsConcurrent,
			}
		}

		if err := sessionStore.Register(sess); err != nil {
			return nil, fmt.Errorf("register session: %w", err)
		}
		registeredStore = sessionStore
		return sess, nil
	}

	if iso.Name() == isolator.BackendSeatbelt {
		runCfg.OnNativeStart = func(pid int) error {
			if _, err := registerSession(pid, ""); err != nil {
				return err
			}
			notice.Info("Session: %s (seatbelt; port forwarding unavailable)", sandboxName)
			return nil
		}
	} else {
		runCfg.OnSandboxStart = func(nsPID int, nsPath string) {
			sess, err := registerSession(nsPID, nsPath)
			if err != nil {
				notice.Alert("[devsandbox] failed to register session: %v", err)
				return
			}

			notice.Info("Session: %s (use 'devsandbox forward %s <port>' to forward ports)", sandboxName, sandboxName)

			// Start port auto-detection if enabled.
			//
			// Only meaningful when the sandbox has its own network namespace (i.e.
			// proxy mode via pasta). If the sandbox shares the host netns, a tool
			// listener inside the sandbox and a forwarder bind on the host are the
			// same kernel socket - trying to "forward" produces an EADDRINUSE
			// collision against the very tool we detected. In that configuration
			// the sandbox port is already directly accessible on 127.0.0.1, so
			// skip auto-forwarding entirely rather than fail loudly on each port.
			if sess.CanForward() && appCfg.PortForwarding.IsAutoDetectEnabled() {
				shared, err := portforward.SharesHostNetNS(nsPath)
				if err != nil {
					notice.Alert("[devsandbox] cannot determine sandbox network namespace (%v); skipping port auto-detect", err)
					return
				}
				if shared {
					notice.Info("[devsandbox] port auto-detect skipped: sandbox shares host network namespace; sandbox listeners are already accessible on 127.0.0.1 (enable proxy mode for netns isolation and auto-forward)")
					return
				}

				stopAutoForward = startAutoForward(cmd.Context(), appCfg.PortForwarding, sess, registeredStore,
					portforward.NewProcNetScanner(nsPID), portforward.NewNamespaceDialer(nsPID))
			}
		}
	}

	defer func() {
		if registeredStore != nil {
			if err := registeredStore.Remove(sandboxName); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("remove session record: %w", err))
			}
		}
	}()

	defer func() {
		if stopAutoForward != nil {
			stopAutoForward()
		}
	}()

	// Last gate before the workload takes the terminal: anything that went
	// wrong during setup is still on screen here, and unread a second later.
	skipConfirm, _ := cmd.Flags().GetBool("yes")
	if err := confirmWarningsStdio(skipConfirm); err != nil {
		return err
	}

	notice.SetRunning()
	defer notice.SetTeardown()
	return iso.Run(launchCtx, runCfg)
}

// cleanupPrimaryOverlays requires designation, not !IsConcurrent: container
// launches can share a home with a live bwrap session without being concurrent.
// Seatbelt has no overlays, so it has nothing to clean.
func cleanupPrimaryOverlays(cfg *sandbox.Config, primary bool) {
	if !primary || cfg.Isolation == sandbox.IsolationSeatbelt {
		return
	}
	if removed, err := sandbox.CleanupStaleSessionDirs(cfg.SandboxRoot); err != nil {
		notice.Warn("failed to clean stale session dirs: %v", err)
	} else if removed > 0 {
		notice.Info("cleaned up %d stale session overlay dir(s)", removed)
	}
	// These old uppers can shadow host binaries now bound read-only.
	if removed, err := sandbox.CleanupLegacyReadonlyBindOverlays(cfg.SandboxRoot, cfg.HomeDir); err != nil {
		notice.Warn("failed to clean legacy overlay dirs: %v", err)
	} else if removed > 0 {
		notice.Info("cleaned up %d legacy overlay dir(s)", removed)
	}
}

// expireSandboxes applies sandbox.max_age. A failure is a warning rather than
// an error: the launch itself does not depend on another sandbox going away,
// and an expired sandbox that stays is used as it is.
func expireSandboxes(baseDir, spelled string, maxAge time.Duration) {
	res, err := sandbox.RemoveExpired(baseDir, maxAge, time.Now())
	if err != nil {
		notice.Warn("sandbox.max_age: %v", err)
	}
	if len(res.Removed) > 0 {
		notice.Info("sandbox.max_age: removed %d sandbox(es) older than %s: %s",
			len(res.Removed), spelled, strings.Join(res.Removed, ", "))
	}
	if len(res.Kept) > 0 {
		notice.Info("sandbox.max_age: kept %d expired sandbox(es) holding a worktree or Docker state: %s "+
			"(remove them with `devsandbox sandboxes prune`)", len(res.Kept), strings.Join(res.Kept, ", "))
	}
}

// removeSandboxOnExit implements --rm:it drops this launch's hold on the
// sandbox and removes the state, unless another session is still holding it.
// A concurrent session that started after this one is still live at exit and
// its overlay lower layers are exactly the state --rm would delete.
//
// beforeRemove, when non-nil, is the worktree removal: it has to run before the
// sandbox root goes, because the worktree sits under it, and it must not run at
// all unless the sandbox is idle - so it goes through RemoveSandboxIfIdle's own
// liveness gate rather than being ordered ahead of it by a second defer.
func removeSandboxOnExit(handle *sandbox.SessionHandle, sandboxRoot string, beforeRemove func()) {
	// Released here rather than left to the deferred release registered at
	// acquisition time: that defer runs after this one (LIFO), so the liveness
	// probe below would otherwise see this launch's own lock.
	if err := handle.Release(); err != nil {
		notice.Warn("failed to release session lock: %v", err)
	}

	removed, err := sandbox.RemoveSandboxIfIdle(sandboxRoot, beforeRemove)
	switch {
	case removed && err != nil:
		// The sandbox tree is gone and something beside it is not - the shared
		// temp directory is the one case. Reporting that as "failed to remove
		// sandbox" tells the user the opposite of what happened, and sends
		// them looking for a sandbox that no longer exists.
		notice.Warn("sandbox removed, but part of its state could not be: %v", err)
	case err != nil:
		notice.Warn("failed to remove sandbox: %v", err)
	case !removed:
		notice.Warn("another session is still using this sandbox - state kept, --rm skipped")
	}
}

func printInfo(cfg *sandbox.Config) {
	fmt.Println("Sandbox Configuration:")
	fmt.Printf("  Project:      %s\n", cfg.ProjectName)
	fmt.Printf("  Project Dir:  %s\n", cfg.ProjectDir)
	fmt.Printf("  Sandbox Home: %s\n", cfg.SandboxHome)
	fmt.Printf("  Shell:        %s (%s)\n", cfg.Shell, cfg.ShellPath)
	fmt.Println()
	fmt.Println("Mounted Paths:")
	fmt.Println("  /usr, /lib, /lib64, /bin (read-only system)")
	fmt.Printf("  %s (read-write)\n", cfg.ProjectDir)
	fmt.Println()
	printToolMounts(cfg)
	fmt.Println()
	fmt.Println("Blocked Paths:")
	fmt.Println("  ~/.ssh, ~/.aws, ~/.azure, ~/.gcloud (not mounted)")
	if cfg.HideEnvFiles {
		fmt.Println("  .env, .env.* files (hidden, project secrets)")
		fmt.Println("    scanned up to 3 levels below the project root; node_modules, .git, vendor, .venv skipped")
	} else {
		fmt.Println("  .env, .env.* files (visible, hiding disabled)")
	}

	if cfg.MountsConfig != nil && len(cfg.MountsConfig.Rules()) > 0 {
		fmt.Println()
		fmt.Println("Custom Mounts:")
		for _, rule := range cfg.MountsConfig.Rules() {
			fmt.Printf("  %s (%s)\n", rule.Pattern, rule.Mode)
		}
	}

	if cfg.ProxyEnabled {
		fmt.Println()
		fmt.Println("Proxy Mode:")
		fmt.Printf("  Port:     %d\n", cfg.ProxyPort)
		fmt.Printf("  Log Dir:  %s/logs/proxy/\n", cfg.SandboxRoot)
		if cfg.ProxyMITM {
			fmt.Printf("  CA Path:  %s\n", cfg.ProxyCAPath)
		} else {
			fmt.Println("  MITM:     disabled (transparent CONNECT tunneling)")
		}
		fmt.Printf("  Gateway:  %s\n", cfg.GatewayIP)
	}

	if cfg.DefaultMountMode != "readonly" && cfg.DefaultMountMode != "readwrite" {
		fmt.Println()
		fmt.Printf("Mount Mode: %s\n", cfg.DefaultMountMode)
		fmt.Printf("  Overlay Dir: %s/\n", sandbox.OverlayDir(cfg.SandboxRoot))
	}
}

// printToolMounts displays bindings from all available tools.
func printToolMounts(cfg *sandbox.Config) {
	homeDir := cfg.HomeDir
	sandboxHome := cfg.SandboxHome

	// Configure tools that support it (same as builder)
	globalCfg := tools.GlobalConfig{
		DefaultMountMode: cfg.DefaultMountMode,
		ProjectDir:       cfg.ProjectDir,
		HomeDir:          cfg.HomeDir,
		GitRepoRoot:      cfg.GitRepoRoot,
		LaunchedAgent:    cfg.LaunchedAgent,
	}
	for _, tool := range tools.Available(homeDir) {
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			configurable.Configure(globalCfg, config.ToolSection(cfg.ToolsConfig, tool.Name()))
		}
	}

	fmt.Println("Tool Mounts:")
	for _, tool := range tools.Available(homeDir) {
		bindings := tool.Bindings(homeDir, sandboxHome)

		// Filter to bindings that would actually be mounted
		var active []tools.Binding
		for _, b := range bindings {
			if b.Optional {
				if _, err := os.Stat(b.Source); err != nil {
					continue
				}
			}
			active = append(active, b)
		}

		if len(active) == 0 {
			continue
		}

		fmt.Printf("  %s:\n", tool.Name())
		for _, b := range active {
			dest := b.Dest
			if dest == "" {
				dest = b.Source
			}
			src := shortenPath(b.Source, homeDir)
			dst := shortenPath(dest, homeDir)

			mode := "ro"
			if !b.ReadOnly {
				mode = "rw"
			}
			switch b.Type {
			case tools.MountOverlay:
				mode = "overlay"
			case tools.MountTmpOverlay:
				mode = "tmpoverlay"
			}

			if src == dst {
				fmt.Printf("    %s (%s)\n", src, mode)
			} else {
				fmt.Printf("    %s → %s (%s)\n", src, dst, mode)
			}
		}
	}
}

// buildFilterConfig builds filter configuration from config file and CLI flags.
// CLI flags override config file settings.
func buildFilterConfig(appCfg *config.Config, cmd *cobra.Command, filterDefault string, allowDomains, blockDomains []string) *proxy.FilterConfig {
	filterCfg := proxy.DefaultFilterConfig()

	// Apply config file settings
	if appCfg.Proxy.Filter.DefaultAction != "" {
		filterCfg.DefaultAction = proxy.FilterAction(appCfg.Proxy.Filter.DefaultAction)
	}
	if appCfg.Proxy.Filter.AskTimeout > 0 {
		filterCfg.AskTimeout = appCfg.Proxy.Filter.AskTimeout
	}
	filterCfg.CacheDecisions = appCfg.Proxy.Filter.CacheDecisions

	// Convert config file rules
	for _, r := range appCfg.Proxy.Filter.Rules {
		filterCfg.Rules = append(filterCfg.Rules, proxy.FilterRule{
			Pattern: r.Pattern,
			Action:  proxy.FilterAction(r.Action),
			Scope:   proxy.FilterScope(r.Scope),
			Type:    proxy.PatternType(r.Type),
			Reason:  r.Reason,
		})
	}

	// CLI override for default action
	if cmd.Flags().Changed("filter-default") && filterDefault != "" {
		filterCfg.DefaultAction = proxy.FilterAction(filterDefault)
	}

	// Add CLI allow domains as rules
	for _, domain := range allowDomains {
		filterCfg.Rules = append(filterCfg.Rules, proxy.FilterRule{
			Pattern: domain,
			Action:  proxy.FilterActionAllow,
			Scope:   proxy.FilterScopeHost,
		})
	}

	// Add CLI block domains as rules
	for _, domain := range blockDomains {
		filterCfg.Rules = append(filterCfg.Rules, proxy.FilterRule{
			Pattern: domain,
			Action:  proxy.FilterActionBlock,
			Scope:   proxy.FilterScopeHost,
		})
	}

	// Auto-enable filtering if domains provided but no default action specified
	if filterCfg.DefaultAction == "" {
		if len(allowDomains) > 0 && len(blockDomains) == 0 {
			// Whitelist behavior: block unmatched
			filterCfg.DefaultAction = proxy.FilterActionBlock
		} else if len(blockDomains) > 0 && len(allowDomains) == 0 {
			// Blacklist behavior: allow unmatched
			filterCfg.DefaultAction = proxy.FilterActionAllow
		} else if len(allowDomains) > 0 && len(blockDomains) > 0 {
			// Mixed rules, use whitelist behavior (more restrictive)
			filterCfg.DefaultAction = proxy.FilterActionBlock
		}
	}

	return filterCfg
}

// buildLogSkipConfig converts config-layer log-skip rules to proxy types.
// Returns nil when no rules are configured so that downstream nil-checks
// short-circuit cleanly.
func buildLogSkipConfig(appCfg *config.Config) *proxy.LogSkipConfig {
	if len(appCfg.Proxy.LogSkip.Rules) == 0 {
		return nil
	}
	cfg := &proxy.LogSkipConfig{Rules: make([]proxy.LogSkipRule, 0, len(appCfg.Proxy.LogSkip.Rules))}
	for _, r := range appCfg.Proxy.LogSkip.Rules {
		cfg.Rules = append(cfg.Rules, proxy.LogSkipRule{
			Pattern: r.Pattern,
			Scope:   proxy.FilterScope(r.Scope),
			Type:    proxy.PatternType(r.Type),
		})
	}
	return cfg
}

// buildRedactionConfig converts config types to proxy redaction types. A source
// command runs here, only when redaction is enabled, and becomes a static value.
func buildRedactionConfig(ctx context.Context, cfg *config.ProxyRedactionConfig, untrustedRoots []string) (*proxy.RedactionConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	redCfg := &proxy.RedactionConfig{
		Enabled:       cfg.Enabled,
		DefaultAction: proxy.RedactionAction(cfg.DefaultAction),
		MaxScanBytes:  cfg.MaxScanBytes,
	}
	for i, r := range cfg.Rules {
		rule := proxy.RedactionRule{
			Name:    r.Name,
			Action:  proxy.RedactionAction(r.Action),
			Pattern: r.Pattern,
		}
		if r.Source != nil {
			rule.Source = &proxy.RedactionSource{
				Value:      r.Source.Value,
				Env:        r.Source.Env,
				File:       r.Source.File,
				EnvFileKey: r.Source.EnvFileKey,
			}
			if r.Source.Command != nil && redCfg.IsEnabled() {
				if r.Source.EnvFileKey != "" {
					return nil, fmt.Errorf("redaction rule %q: command cannot be combined with env_file_key", rule.GetName(i))
				}
				src := source.Source{Value: r.Source.Value, Env: r.Source.Env, File: r.Source.File, Command: r.Source.Command}
				secret, err := src.ResolveOnHost(ctx, untrustedRoots)
				if err != nil {
					return nil, fmt.Errorf("redaction rule %q: %w", rule.GetName(i), err)
				}
				rule.Source = &proxy.RedactionSource{Value: secret}
			}
		}
		redCfg.Rules = append(redCfg.Rules, rule)
	}
	return redCfg, nil
}

// proxyResult holds the running proxy server and its cleanup/signal handling.
type proxyResult struct {
	server  *proxy.Server
	cleanup func()
	port    int
	token   string // per-session credential the sandbox must present
	caPath  string
	// signaled is set when a signal triggered shutdown (accessed from goroutine).
	signaled atomic.Bool
}

// startProxyServer creates, starts, and returns a proxy server with signal-based cleanup.
// It mints the session's proxy credential: the server refuses to exist without
// one, and the sandbox is handed it through the proxy URL. onSignal runs when a
// signal stops the proxy, so that a launch still starting up stops with it.
func startProxyServer(pCfg *proxy.Config, onSignal func()) (*proxyResult, error) {
	pCfg.AuthToken = proxy.NewAuthToken()
	server, err := proxy.NewServer(pCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create proxy server: %w", err)
	}

	if err := server.Start(); err != nil {
		return nil, fmt.Errorf("failed to start proxy server: %w", err)
	}

	result := &proxyResult{
		server: server,
		port:   server.Port(),
		token:  pCfg.AuthToken,
		caPath: pCfg.CACertPath,
	}

	var cleanupOnce sync.Once
	result.cleanup = func() {
		cleanupOnce.Do(func() {
			_ = server.Stop()
		})
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		signal.Stop(sigChan)
		result.signaled.Store(true)
		onSignal()
		result.cleanup()
	}()

	return result, nil
}

// deferProxyCleanup stops the proxy server. If shutdown was triggered by a
// signal, it sets an exit code that the caller should check after all other
// defers have run (via proxyResult.signaled).
// Call as: defer deferProxyCleanup(result)
func deferProxyCleanup(result *proxyResult) {
	result.cleanup()
}

// resolveSessionName returns the launch's session name: name when the user
// gave one, else a free name from the session store. It stays empty when the
// store cannot be opened.
func resolveSessionName(name, projectDir string, openStore func() (*session.Store, error)) string {
	store, err := openStore()
	if err != nil {
		return name
	}
	store.CleanStale()
	if name == "" {
		name = store.AutoName(projectDir)
	}
	return name
}

// askModeHint tells the user how to answer requests, and until when.
func askModeHint(filter *proxy.FilterConfig) string {
	return fmt.Sprintf("\nRun in another terminal to approve/deny requests:\n  devsandbox proxy monitor\n\nRequests without response within %ds will be rejected.", filter.GetAskTimeout())
}

// buildAskSession describes this launch to ask-mode clients. An empty name
// (the session store could not be opened) falls back to the sandbox directory
// name, so a client always has a label to show.
func buildAskSession(name, sandboxRoot, projectDir string) proxy.AskSession {
	dirName := filepath.Base(sandboxRoot)
	if name == "" {
		name = dirName
	}
	pid := os.Getpid()
	return proxy.AskSession{
		ID:      fmt.Sprintf("%s:%d", dirName, pid),
		Name:    name,
		Project: projectDir,
		PID:     pid,
		Pane:    os.Getenv("HERDR_PANE_ID"),
	}
}

// wrapperLogPath returns the path to the current wrapper log file, creating
// parent directories on demand. Honors XDG_STATE_HOME, falls back to
// ~/.local/state/devsandbox/wrapper.log.
//
// The path is spelled by internal/notice, which owns the log, so the reclaim
// catalogue reports the file this process actually writes.
func wrapperLogPath() string {
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("XDG_STATE_HOME") == "" {
		return filepath.Join(os.TempDir(), "devsandbox-wrapper.log")
	}
	return notice.DefaultLogPath(home)
}

// herdrPaneRecord returns the pane mapping to write for this launch, and false
// when there is nothing to record.
//
// Both anchors are host-derived: the pane herdr created for this process and
// the agent devsandbox was asked to launch. Not being inside a herdr pane, or
// launching something other than a known agent, is the ordinary case rather
// than an error.
func herdrPaneRecord(cfg *sandbox.Config) (herdrstate.Record, bool) {
	paneID := os.Getenv("HERDR_PANE_ID")
	if paneID == "" || cfg.LaunchedAgent == "" {
		return herdrstate.Record{}, false
	}
	return herdrstate.Record{
		PaneID:      paneID,
		Agent:       cfg.LaunchedAgent,
		ProjectDir:  cfg.ProjectDir,
		SandboxRoot: cfg.SandboxRoot,
	}, true
}

// recordHerdrPaneMapping persists the pane mapping for this launch. A write
// failure is reported rather than swallowed: silently skipping it would leave
// a later restore unable to detect a worktree session and start a fresh one
// while appearing to resume.
func recordHerdrPaneMapping(cfg *sandbox.Config) error {
	rec, ok := herdrPaneRecord(cfg)
	if !ok {
		return nil
	}
	store, err := herdrstate.DefaultStore()
	if err != nil {
		return fmt.Errorf("record herdr pane mapping: %w", err)
	}
	if err := store.Save(rec); err != nil {
		return fmt.Errorf("record herdr pane mapping: %w", err)
	}
	return nil
}

// createActiveToolsRunner creates an active tools runner with the sandbox configuration.
// Returns a start function and a cleanup function.
// The start function returns true if any tools were started.
//
// cfg.LaunchedAgent is the only trusted source of agent identity: tools that key
// behavior on which agent is running must take it from there, never from
// anything reported by the sandbox.
func createActiveToolsRunner(cfg *sandbox.Config) (start func(ctx context.Context) (bool, error), cleanup func()) {
	// Create error logger for active tools. Under SandboxRoot for the reason
	// runSandbox spells out: SandboxHome is sandbox-writable.
	logDir := filepath.Join(cfg.SandboxRoot, proxy.LogBaseDirName, proxy.InternalLogDirName)
	errorLogger, err := logging.NewErrorLogger(filepath.Join(logDir, "tools-errors.log"))
	if err != nil {
		// If we can't create the logger, return a no-op runner
		// The start function will succeed but tools won't have logging
		errorLogger = nil
	}

	toolsCfg := tools.ActiveToolsConfig{
		HomeDir:          cfg.HomeDir,
		GuestHome:        isolator.GuestHomeFor(cfg.Isolation),
		SandboxHome:      cfg.SandboxHome,
		DefaultMountMode: cfg.DefaultMountMode,
		ProjectDir:       cfg.ProjectDir,
		GitRepoRoot:      cfg.GitRepoRoot,
		ToolsConfig:      cfg.ToolsConfig,
		LaunchedAgent:    cfg.LaunchedAgent,
	}

	return tools.NewActiveToolsRunner(toolsCfg, errorLogger)
}
