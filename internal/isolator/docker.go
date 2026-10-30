package isolator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/config"
	"devsandbox/internal/egress"
	"devsandbox/internal/fsutil"
	"devsandbox/internal/logging"
	"devsandbox/internal/notice"
	"devsandbox/internal/proxy"
	"devsandbox/internal/proxyenv"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/termsafe"
)

const (
	// DefaultImage is the default devsandbox Docker image.
	DefaultImage = "ghcr.io/zekker6/devsandbox:latest"
)

const (
	// CacheMountPath is where the cache volume is mounted
	CacheMountPath = "/cache"
)

// CacheVolumeName returns a per-project cache volume name.
// Each project gets its own cache volume to prevent cross-project cache poisoning.
func CacheVolumeName(projectDir string) string {
	hash := sha256.Sum256([]byte(projectDir))
	return fmt.Sprintf("devsandbox-cache-%x", hash[:4])
}

// Docker labels for devsandbox containers and volumes
const (
	LabelDevsandbox  = "devsandbox"
	LabelProjectDir  = "devsandbox.project_dir"
	LabelProjectName = "devsandbox.project_name"
	LabelCreatedAt   = "devsandbox.created_at"
	LabelNetworkName = "devsandbox.network_name"
	LabelConfigHash  = "devsandbox.config_hash"
)

// DockerAction represents what docker command to run.
type DockerAction int

const (
	DockerActionRun    DockerAction = iota // Run with --rm (old behavior)
	DockerActionCreate                     // Create new container then start
	_                                      // reserved (formerly DockerActionStart)
	DockerActionExec                       // Exec into running container
)

// DockerBuildResult contains the command to execute.
type DockerBuildResult struct {
	Action     DockerAction
	BinaryPath string
	Args       []string
	// Env is the environment the engine CLI runs with, or nil to inherit. It
	// carries the values Args names without spelling out; see commandEnv.
	Env                  []string
	ContainerName        string // For create->start flow
	ContainerJustStarted bool   // True when a stopped container was just started (needs readiness wait)
}

// DockerConfig contains Docker-specific settings.
type DockerConfig struct {
	// Dockerfile is the path to the Dockerfile to build.
	Dockerfile string
	// ConfigDir is the devsandbox config directory (for default Dockerfile).
	ConfigDir string
	// MemoryLimit is the memory limit (e.g., "4g").
	MemoryLimit string
	// CPULimit is the CPU limit (e.g., "2").
	CPULimit string
	// PIDsLimit is the max number of processes/threads. Zero means unlimited.
	// Not enforceable on the krun engine - see buildCommonArgs.
	PIDsLimit int
	// CPUWeight is carried only so buildCommonArgs can report that it was not
	// applied: neither container engine enforces it - see buildCommonArgs.
	CPUWeight cgroups.CPUWeight
	// KeepContainer keeps the container after exit for fast restarts.
	KeepContainer bool
}

// DockerIsolator implements Isolator using an OCI container engine. The same
// implementation drives both the Docker backend and the krun microVM backend
// (podman + libkrun); the engine field selects which CLI and runtime to use.
type DockerIsolator struct {
	config      DockerConfig
	engine      containerEngine  // container CLI/runtime descriptor (docker or krun)
	imageTag    string           // set after buildImage
	networkName string           // project network
	networkLock *fsutil.FileLock // held from PrepareNetwork to Cleanup
	// networkContainer is the kept container that can be attached to the network.
	networkContainer string
	gatewayIP        string // project network gateway IP (proxy bind address)
	logger           *logging.ComponentLogger
	// relaySockets is set when the engine cannot bind-mount a unix socket into
	// the guest, so tool proxy sockets go through the socket relay instead;
	// see needsSocketRelay.
	relaySockets bool
}

// SetLogger configures the logger for the Docker isolator.
func (d *DockerIsolator) SetLogger(l *logging.ComponentLogger) {
	d.logger = l
}

// logInfo logs an informational message through notice and the logger.
func (d *DockerIsolator) logInfo(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	notice.Info("%s", msg)
	if d.logger != nil {
		d.logger.Infof("%s", msg)
	}
}

// logWarn logs a warning message through notice and the logger.
func (d *DockerIsolator) logWarn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	notice.Warn("%s", msg)
	if d.logger != nil {
		d.logger.Warnf("%s", msg)
	}
}

// logAlert logs a warning that must reach the terminal even though the argv is
// assembled after the process has entered the running phase, where an ordinary
// notice write is diverted to the log file. Reserved for a configured limit that
// did not apply: the user has to see it or they are left believing they are
// protected.
func (d *DockerIsolator) logAlert(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	notice.Alert("%s", msg)
	if d.logger != nil {
		d.logger.Warnf("%s", msg)
	}
}

// NewDockerIsolator creates a new Docker isolator.
func NewDockerIsolator(cfg DockerConfig) *DockerIsolator {
	return newEngineIsolator(cfg, dockerEngine)
}

// newEngineIsolator is the constructor both backends share, so a decision
// derived from the engine is made in one place.
func newEngineIsolator(cfg DockerConfig, engine containerEngine) *DockerIsolator {
	return &DockerIsolator{
		config:       cfg,
		engine:       engine,
		relaySockets: needsSocketRelay(runtime.GOOS, engine.microVM),
	}
}

// resolveDockerfile determines the Dockerfile path to use.
// Priority: config.Dockerfile (absolute or relative to projectDir) -> default in configDir.
// If the default doesn't exist, it auto-creates it with the default FROM line.
func (d *DockerIsolator) resolveDockerfile(projectDir, configDir string) (string, error) {
	if d.config.Dockerfile != "" {
		path := d.config.Dockerfile
		if !filepath.IsAbs(path) {
			path = filepath.Join(projectDir, path)
		}
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("dockerfile not found: %s", path)
		}
		return path, nil
	}

	// Default: configDir/Dockerfile
	defaultPath := filepath.Join(configDir, "Dockerfile")
	if _, err := os.Stat(defaultPath); os.IsNotExist(err) {
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			return "", fmt.Errorf("failed to create config dir: %w", err)
		}
		content := fmt.Sprintf("FROM %s\n", DefaultImage)
		if err := os.WriteFile(defaultPath, []byte(content), 0o600); err != nil {
			return "", fmt.Errorf("failed to create default Dockerfile: %w", err)
		}
	} else if err != nil {
		return "", fmt.Errorf("failed to check Dockerfile: %w", err)
	}

	return defaultPath, nil
}

// determineImageTag returns the Docker image tag for the build.
func (d *DockerIsolator) determineImageTag(dockerfilePath, configDir, projectDir string) string {
	if strings.HasPrefix(dockerfilePath, configDir) {
		return "devsandbox:local"
	}
	projectName := filepath.Base(projectDir)
	hash := sha256.Sum256([]byte(projectDir))
	return fmt.Sprintf("devsandbox:%s-%x", projectName, hash[:4])
}

// shouldWarnHostBuild reports whether a krun (microVM) launch is about to build a
// project-provided Dockerfile. Such a build runs via host `podman build` before
// the microVM boots, so its RUN steps execute on the host - outside the krun
// guest isolation and outside the proxy egress lockdown. The auto-generated
// config-dir Dockerfile (projectDockerfile == "") is trusted devsandbox content
// and stays silent; only a user-supplied Dockerfile (relative or absolute)
// warrants the trust-boundary disclosure. Pure so tests exercise the decision
// without engine/runtime state.
func shouldWarnHostBuild(microVM bool, projectDockerfile string) bool {
	return microVM && projectDockerfile != ""
}

// buildImage builds a Docker image from the resolved Dockerfile.
func (d *DockerIsolator) buildImage(ctx context.Context, dockerfilePath, imageTag string) error {
	if shouldWarnHostBuild(d.engine.microVM, d.config.Dockerfile) {
		d.logWarn("krun: building project Dockerfile %s on the host via %s build; its RUN steps run outside the microVM guest and the proxy egress lockdown. Only build Dockerfiles you trust.",
			dockerfilePath, d.engine.binary)
	}
	buildContext := filepath.Dir(dockerfilePath)
	cmd := exec.CommandContext(ctx, d.engine.binary, "build",
		"-t", imageTag,
		"-f", dockerfilePath,
		buildContext,
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to build Docker image: %w", err)
	}
	return nil
}

// ResolveAndBuild resolves the Dockerfile and builds the image. Returns the image tag.
func (d *DockerIsolator) ResolveAndBuild(ctx context.Context, projectDir string) (string, error) {
	dockerfilePath, err := d.resolveDockerfile(projectDir, d.config.ConfigDir)
	if err != nil {
		return "", err
	}
	imageTag := d.determineImageTag(dockerfilePath, d.config.ConfigDir, projectDir)
	d.logInfo("Building image %s...", imageTag)
	if err := d.buildImage(ctx, dockerfilePath, imageTag); err != nil {
		return "", err
	}
	return imageTag, nil
}

// Name returns the backend name.
func (d *DockerIsolator) Name() Backend {
	return d.engine.backend
}

// Available checks if the configured container engine is usable.
func (d *DockerIsolator) Available() error {
	if d.engine.microVM {
		return d.availableMicroVM()
	}

	_, err := exec.LookPath(d.engine.binary)
	if err != nil {
		return errors.New("docker CLI is not installed\n" +
			"Install Docker Desktop: https://docs.docker.com/get-docker/")
	}

	// Check if daemon is running
	cmd := exec.Command(d.engine.binary, "info")
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return errors.New("docker daemon is not running\n" +
			"Start Docker Desktop or run: sudo systemctl start docker")
	}

	return nil
}

// IsolationType returns the sandbox isolation type for metadata.
func (d *DockerIsolator) IsolationType() sandbox.IsolationType {
	return d.engine.isolationType
}

// PrepareNetwork creates the project's Docker network for proxy isolation
// and returns the network gateway IP for the proxy to bind to. The network stays
// reserved for this launch until Cleanup, also when an error is returned.
func (d *DockerIsolator) PrepareNetwork(ctx context.Context, projectDir string) (*NetworkInfo, error) {
	if d.engine.microVM {
		// Rootless podman + krun: the per-session bridge-gateway model does not
		// apply - rootless, the bridge gateway lives inside the container's network
		// namespace and the proxy (a host process) cannot bind to it. Instead we
		// bind the proxy to host loopback and the guest reaches it through the pasta
		// gateway (--map-host-loopback; see krunEngine.hostAlias). podman's own
		// host.containers.internal is deliberately not used - it resolves to a
		// link-local, LAN-exposed host IP. No network to create, hence none to clean up.
		return &NetworkInfo{BindAddress: "127.0.0.1"}, nil
	}

	hash := sha256.Sum256([]byte(projectDir))
	networkName := fmt.Sprintf("devsandbox-net-%x", hash[:4])
	lock, err := sandbox.HoldDockerNetwork(ctx, networkName)
	if err != nil {
		return nil, err
	}
	d.networkLock = lock
	d.networkContainer = d.containerName(projectDir)
	createNet := exec.CommandContext(ctx, d.engine.binary, "network", "create", networkName)
	if output, err := createNet.CombinedOutput(); err != nil {
		// Ignore "already exists" errors — network may persist from a previous session
		if !strings.Contains(string(output), "already exists") {
			d.logWarn("failed to create network %s: %v", networkName, err)
		}
	}
	d.networkName = networkName

	// Get the gateway IP from the network for proxy binding.
	// Never fall back to the Docker bridge IP — that's accessible to all containers.
	gatewayCmd := exec.CommandContext(ctx, d.engine.binary, "network", "inspect", networkName, "--format", "{{(index .IPAM.Config 0).Gateway}}")
	gatewayOut, err := gatewayCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to determine proxy bind address for network %s: %w\nEnsure Docker networking is functioning correctly", networkName, err)
	}
	bindAddress := strings.TrimSpace(string(gatewayOut))
	if bindAddress == "" {
		return nil, fmt.Errorf("docker network %s has no gateway IP; cannot bind proxy securely", networkName)
	}
	d.gatewayIP = bindAddress

	return &NetworkInfo{BindAddress: bindAddress}, nil
}

// Run executes the full Docker sandbox lifecycle.
func (d *DockerIsolator) Run(ctx context.Context, cfg *RunConfig) error {
	sandboxCfg := cfg.SandboxCfg

	// Fail closed before any launch: krun proxy mode has no egress lockdown off
	// Linux, so it would run untrusted code with open egress. Reject that here
	// rather than silently degrade to weaker isolation.
	if err := microVMProxyUnsupported(runtime.GOOS, d.engine.microVM, sandboxCfg.ProxyEnabled); err != nil {
		return err
	}

	// Set up logger for Docker isolator. Under SandboxRoot: SandboxHome is
	// mounted into the guest, so a host-written log there is guest-writable.
	logDir := filepath.Join(sandboxCfg.SandboxRoot, proxy.LogBaseDirName, proxy.InternalLogDirName)
	engineName := string(d.engine.backend)
	dockerLogger, _ := logging.NewErrorLogger(filepath.Join(logDir, engineName+".log"))
	d.SetLogger(logging.NewComponentLogger(engineName, dockerLogger, cfg.LogDispatcher))

	// Build isolator config from RunConfig
	isoCfg := &Config{
		ProjectDir:       sandboxCfg.ProjectDir,
		GitRepoRoot:      sandboxCfg.GitRepoRoot,
		LaunchedAgent:    sandboxCfg.LaunchedAgent,
		SandboxHome:      sandboxCfg.SandboxHome,
		SandboxRoot:      sandboxCfg.SandboxRoot,
		HomeDir:          sandboxCfg.HomeDir,
		Shell:            string(sandboxCfg.Shell),
		ShellPath:        sandboxCfg.ShellPath,
		Command:          cfg.Command,
		Interactive:      cfg.Interactive,
		ProxyEnabled:     sandboxCfg.ProxyEnabled,
		ProxyPort:        cfg.ProxyPort,
		ProxyAuthToken:   cfg.ProxyAuthToken,
		ProxyExtraEnv:    sandboxCfg.ProxyExtraEnv,
		ProxyExtraCAEnv:  sandboxCfg.ProxyExtraCAEnv,
		EnvPassthrough:   sandboxCfg.EnvPassthrough,
		EnvVars:          sandboxCfg.EnvVars,
		SecretEnvVars:    sandboxCfg.SecretEnvVars,
		Environment:      make(map[string]string),
		ToolsConfig:      sandboxCfg.ToolsConfig,
		DefaultMountMode: sandboxCfg.DefaultMountMode,
		HideEnvFiles:     sandboxCfg.HideEnvFiles,
		ConfigVisibility: sandboxCfg.ConfigVisibility,
	}

	// Add CA path if proxy is enabled and MITM generated a CA
	if sandboxCfg.ProxyEnabled && cfg.ProxyServer != nil && cfg.ProxyServer.CA() != nil {
		isoCfg.ProxyCAPath = cfg.ProxyServer.Config().CACertPath
	}

	// krun runs one ephemeral microVM per project at a time. The deterministic
	// --name + --replace (buildRunArgs) means two simultaneous same-project
	// launches could otherwise both pass BuildDocker's running-container guard
	// (a TOCTOU check) and have the second --replace clobber the first live
	// microVM. Hold an exclusive, cross-process per-project lock across both the
	// guard and the run so only one wins; the loser fails fast below. Docker is
	// unaffected (anonymous --rm, no name collision).
	if d.engine.microVM {
		stopLock := cfg.StartupTimer.Phase("microvm_lock")
		lock, lockErr := acquireMicroVMSessionLock(d.containerName(sandboxCfg.ProjectDir))
		stopLock()
		if lockErr != nil {
			return lockErr
		}
		defer func() { _ = lock.Release() }()
	}

	containerReady := func() {}
	var locks sandbox.ContainerLocks
	if d.config.KeepContainer {
		var err error
		if locks, err = sandbox.ContainerLocksFor(sandboxCfg.HomeDir, d.containerName(sandboxCfg.ProjectDir)); err != nil {
			return err
		}
		stopGate := cfg.StartupTimer.Phase("container_lock")
		gate, err := locks.AcquireGate(ctx)
		stopGate()
		if err != nil {
			return err
		}
		containerReady = func() { _ = gate.Release() }
		defer containerReady()
	}

	// Build command
	stopBuild := cfg.StartupTimer.Phase("engine_build")
	result, err := d.BuildDocker(ctx, isoCfg)
	stopBuild()
	if err != nil {
		return err
	}
	if d.config.KeepContainer {
		session, err := locks.RegisterSession()
		if err != nil {
			return err
		}
		defer func() { _ = session.Release() }()
	}
	// The proxy of an interrupted launch is already stopped.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("launch interrupted: %w", err)
	}
	// Flushed before the action: from here the engine starts the container and
	// the workload in one call, so there is no later point that is still startup.
	cfg.StartupTimer.FlushToInfo()

	// Watch the container's cgroup for OOM kills for as long as the session runs.
	// It is started before the action rather than inside each branch: all three end
	// with a running container, and the attach waits for one in the background.
	monitor := d.startOOMMonitor(cfg, result)
	err = d.runAction(ctx, cfg, isoCfg, result, containerReady)
	monitor.finish(err)
	return err
}

// startOOMMonitor attaches OOM monitoring to the container this launch produced.
//
// The engine is the only thing that knows the container's PID and ID, and it can
// only answer once the container is running, so both are resolved on the monitor's
// attach goroutine rather than here.
func (d *DockerIsolator) startOOMMonitor(cfg *RunConfig, result *DockerBuildResult) *oomMonitor {
	name := result.ContainerName
	if name == "" {
		// An anonymous `docker run` - keep_container disabled - cannot be inspected,
		// so there is no PID to resolve a cgroup from and no ID to verify it against.
		m := newOOMMonitor(cfg, d.config.MemoryLimit, true)
		m.skipAttach(errNoContainerName)
		return m
	}

	return startContainerOOMMonitor(cfg, d.config.MemoryLimit, func(ctx context.Context) (int, string, error) {
		pid, err := d.waitForContainerPID(ctx, name, oomContainerTimeout)
		if err != nil {
			return 0, "", err
		}
		id, err := d.inspectContainerID(ctx, name)
		if err != nil {
			return 0, "", err
		}
		return pid, id, nil
	})
}

// engineCommandTimeout limits one engine command that runs while a launch holds
// the container gate. It is generous because `create` can copy image content into
// a volume. An image build has no limit.
var engineCommandTimeout = 5 * time.Minute

// runEngine runs an engine command that must not hold up other launches of the
// project forever. run is the exec.Cmd method that collects the output. An error
// that endedEarly accepts says nothing about the container: the engine did not
// answer.
func (d *DockerIsolator) runEngine(ctx context.Context, run func(*exec.Cmd) ([]byte, error), args ...string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, engineCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, d.engine.binary, args...)
	// A wrapper script can leave a child that keeps the output pipe open.
	cmd.WaitDelay = 5 * time.Second
	out, err := run(cmd)
	if err == nil {
		return out, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return out, fmt.Errorf("launch interrupted: %w", ctxErr)
	}
	if ctxErr := cmdCtx.Err(); ctxErr != nil {
		return out, fmt.Errorf("`%s %s` did not finish within %s, check that %s responds: %w",
			d.engine.binary, args[0], engineCommandTimeout, d.engine.binary, ctxErr)
	}
	return out, err
}

// endedEarly reports whether runEngine stopped the command before it finished.
func endedEarly(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// runAction runs the workload through the action BuildDocker selected. It is split
// out of Run so the OOM monitor has one place to observe how the session ended,
// rather than one per branch. containerReady lets other launches of the project
// join the kept container. ctx covers the startup of a kept container only: an
// interrupt must not cut off a workload that already runs.
func (d *DockerIsolator) runAction(ctx context.Context, cfg *RunConfig, isoCfg *Config, result *DockerBuildResult, containerReady func()) error {
	sandboxCfg := cfg.SandboxCfg

	readinessTimeout := 90 * time.Second
	// Handle different actions
	switch result.Action {
	case DockerActionRun:
		cmd := exec.Command(result.BinaryPath, result.Args...)
		cmd.Env = result.Env
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		// krun + proxy: start non-blocking so the booted guest's PID can be
		// resolved and the session registered for port forwarding (modeled on the
		// bwrap StartWithPasta -> OnSandboxStart -> Wait flow). Docker and
		// krun-without-proxy keep the simple blocking run.
		if err := d.checkRunPathRelay(isoCfg); err != nil {
			return err
		}
		if d.usesMicroVMSession(sandboxCfg.ProxyEnabled) {
			return d.runMicroVMSession(context.WithoutCancel(ctx), cmd, result.ContainerName, cfg.OnSandboxStart, egressGateDir(isoCfg.SandboxRoot), isoCfg.ProxyPort)
		}
		return asEngineOrCommandExit(cmd.Run())

	case DockerActionCreate:
		create := func(cmd *exec.Cmd) ([]byte, error) {
			cmd.Env = result.Env
			return cmd.CombinedOutput()
		}
		if out, err := d.runEngine(ctx, create, result.Args...); endedEarly(err) {
			return fmt.Errorf("failed to create container: %w", err)
		} else if err != nil {
			return fmt.Errorf("failed to create container: %s", strings.TrimSpace(string(out)))
		}
		notice.Info("Created container")

		if out, err := d.runEngine(ctx, (*exec.Cmd).CombinedOutput, "start", result.ContainerName); endedEarly(err) {
			return fmt.Errorf("failed to start container: %w", err)
		} else if err != nil {
			return fmt.Errorf("failed to start container: %s", strings.TrimSpace(string(out)))
		}
		notice.Info("Started container")

		if err := d.waitForContainerReady(ctx, result.BinaryPath, result.ContainerName, readinessTimeout); err != nil {
			notice.Warn("Container setup failed")
			return d.withStartupDiagnostics(fmt.Errorf("container setup failed: %w", err), result.ContainerName)
		}
		notice.Info("Container setup ready")
		containerReady()
		return d.runInKeptContainer(ctx, isoCfg, result)

	case DockerActionExec:
		// A running container is checked too: the launch that started it may have
		// been killed before its setup was done.
		if err := d.waitForContainerReady(ctx, result.BinaryPath, result.ContainerName, readinessTimeout); err != nil {
			notice.Warn("Container setup failed")
			return d.withStartupDiagnostics(fmt.Errorf("container startup failed: %w", err), result.ContainerName)
		}
		if result.ContainerJustStarted {
			notice.Info("Container setup ready")
		}
		containerReady()
		return d.runInKeptContainer(ctx, isoCfg, result)

	default:
		return fmt.Errorf("unexpected docker action: %d", result.Action)
	}
}

// runInKeptContainer runs the workload in a container that is ready.
func (d *DockerIsolator) runInKeptContainer(ctx context.Context, cfg *Config, result *DockerBuildResult) error {
	if err := d.installMiseTools(result.BinaryPath, result.ContainerName, cfg); err != nil {
		notice.Warn("failed to install tools: %v", err)
	}

	stopRelay, err := d.startSocketRelayIfNeeded(context.WithoutCancel(ctx), result.BinaryPath, cfg, result.ContainerName)
	if err != nil {
		return err
	}
	defer stopRelay()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("launch interrupted: %w", err)
	}
	return execIntoContainer(d.execCommand(result.BinaryPath, cfg, result.ContainerName))
}

// usesMicroVMSession reports whether the krun non-blocking session path should
// run for this launch: a microVM engine in proxy mode. The non-blocking path
// resolves the booted guest's PID, which is needed for BOTH the host-side egress
// lockdown (always, on Linux) and session registration for port forwarding (only
// when a callback is wired). Gating it on proxy alone - not on a callback - keeps
// it aligned with the DEVSANDBOX_EGRESS_LOCKDOWN env set in buildCommonArgs: if
// this path were skipped while that env was set, the guest would wait forever for
// a sentinel the host never writes. The proxy gate mirrors bwrap (it only calls
// OnSandboxStart under ProxyEnabled) and the proxy-gated session naming/cleanup
// in cmd/devsandbox/main.go; runMicroVMSession skips the callback when it is nil,
// so no nameless session file is written. Docker and krun-without-proxy keep the
// simple blocking run.
func (d *DockerIsolator) usesMicroVMSession(proxyEnabled bool) bool {
	return d.engine.microVM && proxyEnabled
}

// runMicroVMSession starts an already-built ephemeral krun run non-blocking,
// resolves the booted guest's PID in the background, and invokes onStart so the
// session registers for port forwarding - then waits for the session to exit.
//
// PID resolution runs concurrently rather than before Wait (unlike the bwrap
// path, whose child PID is known synchronously): a short-lived `devsandbox run
// <cmd>` would otherwise stall waiting for a PID on a container that has already
// `--rm`'d itself. When the container exits, Wait returns and the poll is
// cancelled, so a fast run is never delayed.
//
// Reachability caveat (validated on a KVM host in Post-Completion, not here):
// the resolved PID is the host-side VMM process, whose network namespace is the
// pasta/container netns - one layer outside the guest. Forwarding therefore
// reaches that netns; whether a guest listener is visible there depends on pasta,
// so krun forward is best-effort in v2. Session registration itself is correct
// regardless (it powers `devsandbox forward`/liveness).
func (d *DockerIsolator) runMicroVMSession(ctx context.Context, cmd *exec.Cmd, containerName string, onStart func(nsPID int, nsPath string), gateDir string, proxyPort int) error {
	// Egress lockdown is applied here, host-side, in the VMM's pasta netns (see
	// egress.go for why it cannot run in-guest under libkrun TSI). It is gated to
	// the same condition that sets DEVSANDBOX_EGRESS_LOCKDOWN in buildCommonArgs:
	// a krun microVM session always runs in proxy mode, so on Linux the guest is
	// waiting on the sentinel and we MUST produce it (or fail closed).
	// Clear any stale sentinel BEFORE the guest boots so it waits for THIS run's
	// lockdown rather than honoring a file left by a previous run of the same
	// project. Fail-closed: if the path cannot be verified clean, abort the launch
	// here - before cmd.Start() below - rather than boot the guest against a
	// sentinel path that could spoof the gate.
	lockdown, prepErr := prepareEgressLockdown(d.engine.microVM, runtime.GOOS, gateDir)
	if prepErr != nil {
		return prepErr
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start %s microVM: %w", d.engine.binary, err)
	}

	resolveCtx, cancelResolve := context.WithCancel(ctx)
	defer cancelResolve()

	var (
		lockdownMu  sync.Mutex
		lockdownErr error
	)
	var wg sync.WaitGroup
	wg.Go(func() {
		pid, err := d.waitForContainerPID(resolveCtx, containerName, 30*time.Second)
		if err != nil {
			// The container exited before we could resolve its PID: the normal
			// short-run case (resolveCtx cancelled), nothing to lock down or forward.
			if resolveCtx.Err() != nil {
				return
			}
			// PID resolution failed while the container is still up. When egress
			// lockdown is required we cannot lock the netns without the PID, so this
			// is fail-closed territory: tear down the microVM and record the error
			// rather than let the sentinel-gated guest sit until it times out with a
			// misleading "port forwarding unavailable" reason while the lockdown
			// never runs.
			diag := d.startupDiagnostics(containerName)
			if lockdown {
				wrapped := fmt.Errorf("resolve guest PID to lock egress: %w", err)
				if diag != "" {
					wrapped = fmt.Errorf("%w\nlast %d lines of %s output from %q:\n%s",
						wrapped, startupLogTailLines, d.engine.binary, containerName, diag)
				}
				d.recordLockdownFailure(&lockdownMu, &lockdownErr, wrapped, containerName, cancelResolve)
				return
			}
			// No lockdown required (non-proxy krun): only port forwarding is affected.
			if diag != "" {
				d.logWarn("port forwarding unavailable for this krun session: %v\nlast %d lines of %s output from %q:\n%s",
					err, startupLogTailLines, d.engine.binary, containerName, diag)
			} else {
				d.logWarn("port forwarding unavailable for this krun session: %v", err)
			}
			return
		}
		// Skip the rest if the container exited while we were resolving.
		if resolveCtx.Err() != nil {
			return
		}

		// Lock egress before releasing the guest workload. The guest shim blocks
		// on the sentinel until writeEgressSentinel below, so the workload never
		// runs while direct egress is still open. Fail-closed: on any error, tear
		// down the microVM and record the error so Run aborts.
		if lockdown {
			if err := lockdownGuestEgress(pid, d.engine.hostAlias, proxyPort); err != nil {
				d.recordLockdownFailure(&lockdownMu, &lockdownErr, err, containerName, cancelResolve)
				return
			}
			if err := writeEgressSentinel(gateDir); err != nil {
				d.recordLockdownFailure(&lockdownMu, &lockdownErr, fmt.Errorf("write egress sentinel: %w", err), containerName, cancelResolve)
				return
			}
		}

		// Register the port-forward session when a callback is wired. krun+proxy
		// runs may reach this path without one (the lockdown above still applies);
		// skip rather than write a nameless session file.
		if onStart != nil {
			onStart(pid, containerNetnsPath(pid))
		}
	})

	err := cmd.Wait()
	// Cancel and join the resolver before returning. The caller registers the
	// session inside onStart and tears it down in a deferred cleanup once Run
	// returns; without the join the resolver could call onStart after that
	// teardown, leaving a stale session/forward target. The cancel also unblocks
	// a resolver still polling for a PID on the now-exited container.
	cancelResolve()
	wg.Wait()

	lockdownMu.Lock()
	le := lockdownErr
	lockdownMu.Unlock()
	if le != nil {
		return fmt.Errorf("krun egress lockdown failed (fail-closed): %w", le)
	}
	return asEngineOrCommandExit(err)
}

// recordLockdownFailure stores the first egress-lockdown error and fails closed
// by killing the microVM (so the sentinel-gated guest never runs the workload)
// and cancelling the resolver.
func (d *DockerIsolator) recordLockdownFailure(mu *sync.Mutex, dst *error, err error, containerName string, cancelResolve context.CancelFunc) {
	mu.Lock()
	if *dst == nil {
		*dst = err
	}
	mu.Unlock()
	d.logWarn("egress lockdown failed, tearing down microVM: %v", err)
	_ = exec.Command(d.engine.binary, "kill", containerName).Run()
	cancelResolve()
}

// waitForContainerPID polls the engine for the container's main-process PID until
// it reports a running value, the timeout elapses, or ctx is cancelled.
func (d *DockerIsolator) waitForContainerPID(ctx context.Context, containerName string, timeout time.Duration) (int, error) {
	timeoutCh := time.After(timeout)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		pid, err := d.inspectContainerPID(ctx, containerName)
		if err == nil && pid > 0 {
			return pid, nil
		}
		if err != nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-timeoutCh:
			if lastErr != nil {
				return 0, fmt.Errorf("container %s did not report a running PID within %s: %w", containerName, timeout, lastErr)
			}
			return 0, fmt.Errorf("container %s did not report a running PID within %s", containerName, timeout)
		case <-ticker.C:
		}
	}
}

// inspectContainerPID runs `<engine> inspect --format '{{.State.Pid}}'` and
// parses the result.
func (d *DockerIsolator) inspectContainerPID(ctx context.Context, containerName string) (int, error) {
	cmd := exec.CommandContext(ctx, d.engine.binary, "inspect", "--format", "{{.State.Pid}}", containerName)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("inspect %s: %w", containerName, err)
	}
	return parseContainerPID(string(out))
}

// inspectContainerID runs `<engine> inspect --format '{{.Id}}'` and returns the
// full container ID. The full form is what appears in the container's cgroup path,
// which is how OOM monitoring proves the cgroup it found is this container's.
func (d *DockerIsolator) inspectContainerID(ctx context.Context, containerName string) (string, error) {
	out, err := exec.CommandContext(ctx, d.engine.binary, "inspect", "--format", "{{.Id}}", containerName).Output()
	if err != nil {
		return "", fmt.Errorf("inspect %s for its container ID: %w", containerName, err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("container %s reported an empty container ID", containerName)
	}
	return id, nil
}

// parseContainerPID extracts the integer PID from a `podman/docker inspect
// --format '{{.State.Pid}}'` output. A created-but-not-yet-running container
// reports 0; that is returned as an error so callers keep polling.
func parseContainerPID(inspectOutput string) (int, error) {
	s := strings.TrimSpace(inspectOutput)
	if s == "" {
		return 0, errors.New("empty PID from container inspect")
	}
	pid, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("parse container PID %q: %w", s, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("container not running yet (PID %d)", pid)
	}
	return pid, nil
}

// containerNetnsPath returns the procfs network-namespace path for a PID, the
// form OnSandboxStart and the namespace dialer consume.
func containerNetnsPath(pid int) string {
	return fmt.Sprintf("/proc/%d/ns/net", pid)
}

// execCommand is the `docker exec` that runs the workload in a container,
// whether the container was just created or reused. It is the one place that
// argv is assembled, and it goes through buildExecArgs: a second hand-built
// argv here once dropped the per-session proxy environment, so every reused
// container answered 407 while the tests over buildExecArgs stayed green.
func (d *DockerIsolator) execCommand(dockerBinary string, cfg *Config, containerName string) *exec.Cmd {
	cmd := exec.Command(dockerBinary, d.buildExecArgs(cfg, containerName)...)
	cmd.Env = d.commandEnv(cfg)
	return cmd
}

// execIntoContainer runs the workload exec attached to this terminal.
func execIntoContainer(cmd *exec.Cmd) error {
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Carry the workload's exit status up so `devsandbox`'s own exit code matches
	// (create/exec is the default keep_container path); an engine-level exec
	// failure (125) surfaces as an error rather than a silent exit code.
	return asEngineOrCommandExit(cmd.Run())
}

// readySentinel is the file the shim writes once the container is set up.
const readySentinel = "/tmp/.devsandbox-ready"

// waitForContainerReady polls until the shim has set up the current run of the
// container.
func (d *DockerIsolator) waitForContainerReady(ctx context.Context, dockerBinary, containerName string, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		ready, err := readyForCurrentRun(waitCtx, dockerBinary, containerName)
		if err != nil {
			return err
		}
		if ready {
			out, err := exec.CommandContext(waitCtx, dockerBinary, "exec", containerName, "cat", readySentinel).Output()
			if err != nil {
				return fmt.Errorf("read container %s ready sentinel: %w", containerName, err)
			}
			if len(out) > 0 {
				notice.Alert("Container setup warning: %s", termsafe.Escape(string(out)))
			}
			return nil
		}
		// `exec` fails both while the shim is still starting and after it
		// has died, so the probe alone cannot tell a slow boot from a dead
		// container. Without this check a shim that fatals a second into
		// setup still costs the caller the full timeout.
		if code, exited := d.containerExitCode(waitCtx, dockerBinary, containerName); exited {
			return fmt.Errorf("container %s exited with code %d during setup", containerName, code)
		}
		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("wait for container %s: %w", containerName, err)
			}
			return fmt.Errorf("container %s did not become ready within %s", containerName, timeout)
		case <-ticker.C:
		}
	}
}

// readyForCurrentRun reports whether the sentinel exists and belongs to the
// current run. The sentinel survives a restart in the container's filesystem, but
// one from an earlier run is older than the moment that run ended, which the
// engine keeps in FinishedAt (the zero time before the first stop). A failed
// lookup means not ready yet.
func readyForCurrentRun(ctx context.Context, dockerBinary, containerName string) (bool, error) {
	written, err := exec.CommandContext(ctx, dockerBinary, "exec", containerName, "stat", "-c", "%.9Y", readySentinel).Output()
	if err != nil {
		return false, nil
	}
	finished, err := exec.CommandContext(ctx, dockerBinary, "inspect", "--format", "{{.State.FinishedAt}}", containerName).Output()
	if err != nil {
		return false, nil
	}
	writtenAt, err := parseUnixTime(strings.TrimSpace(string(written)))
	if err != nil {
		return false, fmt.Errorf("read container %s ready sentinel time: %w", containerName, err)
	}
	finishedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(finished)))
	if err != nil {
		return false, fmt.Errorf("read container %s last stop time: %w", containerName, err)
	}
	return writtenAt.After(finishedAt), nil
}

// parseUnixTime parses the "<seconds>.<9 digits>" that stat's %.9Y prints.
func parseUnixTime(s string) (time.Time, error) {
	secText, nsecText, ok := strings.Cut(s, ".")
	if !ok || len(nsecText) != 9 {
		return time.Time{}, fmt.Errorf("unexpected time %q", s)
	}
	sec, err := strconv.ParseInt(secText, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	nsec, err := strconv.ParseInt(nsecText, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(sec, nsec), nil
}

// containerExitCode reports the exit code of a container that has stopped.
// exited is false while the container is still running, and also when its state
// cannot be read — an unreadable state is not evidence of an exit, so the caller
// keeps polling until its own timeout rather than failing on a transient
// inspect error.
func (d *DockerIsolator) containerExitCode(ctx context.Context, dockerBinary, containerName string) (code int, exited bool) {
	out, err := exec.CommandContext(ctx, dockerBinary, "inspect", "--format", "{{.State.Running}} {{.State.ExitCode}}", containerName).Output()
	if err != nil {
		return 0, false
	}
	var running bool
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%t %d", &running, &code); err != nil {
		return 0, false
	}
	if running {
		return 0, false
	}
	return code, true
}

// startupLogTailLines is how many trailing lines of container output to surface
// when a startup readiness/PID wait times out.
const startupLogTailLines = 50

// startupDiagnostics fetches the tail of a container's combined stdout/stderr so
// a startup timeout can explain itself. On the detached create/exec path the
// in-guest shim's fatal output (e.g. a permission-denied overlay-manifest read)
// goes to the container log, never to the user's terminal, so a bare "did not
// become ready" timeout hides the actual cause. This is best-effort: it returns
// "" when there is no output to show or the lookup itself fails, so it can only
// add context to the original timeout error, never mask it. It uses its own
// short-lived context rather than the (possibly already-cancelled) run context
// so log retrieval still works after a startup timeout.
func (d *DockerIsolator) startupDiagnostics(containerName string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, d.engine.binary, "logs", "--tail", strconv.Itoa(startupLogTailLines), containerName)
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil && trimmed == "" {
		return ""
	}
	return trimmed
}

// withStartupDiagnostics appends the container's recent log output to a startup
// timeout error so the user sees why readiness was never reached (typically an
// in-guest shim failure) instead of a bare timeout. Returns baseErr unchanged
// when no logs are available.
func (d *DockerIsolator) withStartupDiagnostics(baseErr error, containerName string) error {
	logs := d.startupDiagnostics(containerName)
	if logs == "" {
		return baseErr
	}
	return fmt.Errorf("%w\n\nlast %d lines of %s output from %q:\n%s",
		baseErr, startupLogTailLines, d.engine.binary, containerName, logs)
}

// miseExecArgs is the `docker exec` argv for a boot-time mise invocation in
// the project directory. MISE_OFFLINE=0 keeps this phase online regardless of
// an inherited offline default: installing the project's pinned tools is the
// one boot phase that legitimately needs the network, which in proxy mode
// means the current session's proxy environment - a reused container's own
// env holds the previous session's credential.
func (d *DockerIsolator) miseExecArgs(cfg *Config, containerName string, command ...string) []string {
	args := []string{
		"exec",
		"-u", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--workdir", cfg.ProjectDir,
	}
	args = append(args, secretEnvArgs(cfg)...)
	// After the user's variables: the engine takes the last value of a name.
	args = append(args,
		"-e", "MISE_GLOBAL_CONFIG_FILE=/dev/null",
		"-e", "MISE_OFFLINE=0",
	)
	args = append(args, d.proxyEnvArgs(cfg)...)
	args = append(args, containerName)
	return append(args, command...)
}

// installMiseTools installs mise tools if the project has a mise config file.
func (d *DockerIsolator) installMiseTools(dockerBinary, containerName string, cfg *Config) error {
	miseToml := filepath.Join(cfg.ProjectDir, ".mise.toml")
	toolVersions := filepath.Join(cfg.ProjectDir, ".tool-versions")

	hasMiseConfig := false
	if _, err := os.Stat(miseToml); err == nil {
		hasMiseConfig = true
	}
	if _, err := os.Stat(toolVersions); err == nil {
		hasMiseConfig = true
	}

	if !hasMiseConfig {
		return nil
	}

	checkCmd := exec.Command(dockerBinary, d.miseExecArgs(cfg, containerName, "mise", "ls", "--missing")...)
	checkCmd.Env = d.commandEnv(cfg)
	output, err := checkCmd.Output()
	if err == nil && len(strings.TrimSpace(string(output))) == 0 {
		return nil
	}

	notice.Info("Installing tools")
	installCmd := exec.Command(dockerBinary, d.miseExecArgs(cfg, containerName, "mise", "install", "-y")...)
	installCmd.Env = d.commandEnv(cfg)
	installCmd.Stdout = os.Stderr
	installCmd.Stderr = os.Stderr

	if err := installCmd.Run(); err != nil {
		return fmt.Errorf("mise install failed: %w", err)
	}

	return nil
}

// BuildDocker constructs the docker command based on container state.
// Returns a DockerBuildResult that indicates what action to take. With
// KeepContainer the caller must hold the container gate, because this can remove
// the container.
func (d *DockerIsolator) BuildDocker(ctx context.Context, cfg *Config) (*DockerBuildResult, error) {
	dockerPath, err := exec.LookPath(d.engine.binary)
	if err != nil {
		return nil, fmt.Errorf("%s CLI not found: %w", d.engine.binary, err)
	}

	// Resolve Dockerfile and determine image tag
	dockerfilePath, err := d.resolveDockerfile(cfg.ProjectDir, d.config.ConfigDir)
	if err != nil {
		return nil, err
	}
	imageTag := d.determineImageTag(dockerfilePath, d.config.ConfigDir, cfg.ProjectDir)
	d.imageTag = imageTag

	containerName := d.containerName(cfg.ProjectDir)

	// The run directory mount needs its source and its mount point before
	// every start, a kept container's included: the engine creates a missing
	// one itself, owned by root.
	if d.runDirMount(cfg) != "" {
		if err := tools.PrepareRunDirMount(cfg.SandboxHome); err != nil {
			return nil, err
		}
	}

	// When KeepContainer is enabled, check if an existing container can be
	// reused before paying the cost of an image build.
	if d.config.KeepContainer {
		exists, running, err := d.getContainerState(ctx, containerName)
		if err != nil {
			return nil, err
		}

		if exists {
			// Check if the container's config still matches what we need.
			// Settings like proxy, network, and resource limits are baked at
			// creation time and cannot be changed via docker exec.
			wantHash := d.configHash(cfg)
			haveHash, err := d.getContainerConfigHash(ctx, containerName)
			if err != nil {
				return nil, err
			}

			if haveHash != wantHash {
				d.logInfo("Container config changed (have=%s want=%s), recreating...", haveHash, wantHash)
				if err := d.replaceContainer(ctx, cfg.HomeDir, containerName); err != nil {
					return nil, err
				}
				// Fall through to image build + create path below.
			} else {
				if !running {
					// Seed contents can change without changing the container fingerprint.
					_, _, manifest := d.getToolBindings(cfg)
					if len(manifest.Overlays) > 0 || len(manifest.Seeds) > 0 {
						if _, err := d.writeOverlayManifest(cfg, manifest); err != nil {
							return nil, fmt.Errorf("write overlay manifest: %w", err)
						}
					}
					// Container exists but stopped - start it.
					// If start fails (e.g., its Docker network was removed),
					// remove the stale container and fall through to recreate.
					if out, err := d.runEngine(ctx, (*exec.Cmd).CombinedOutput, "start", containerName); endedEarly(err) {
						return nil, fmt.Errorf("failed to restart container: %w", err)
					} else if err != nil {
						d.logWarn("failed to restart container, recreating: %s", strings.TrimSpace(string(out)))
						if err := d.replaceContainer(ctx, cfg.HomeDir, containerName); err != nil {
							return nil, err
						}
						// Fall through to image build + create below.
					} else {
						return &DockerBuildResult{
							Action:               DockerActionExec,
							BinaryPath:           dockerPath,
							Args:                 d.buildExecArgs(cfg, containerName),
							Env:                  d.commandEnv(cfg),
							ContainerName:        containerName,
							ContainerJustStarted: true,
						}, nil
					}
				} else {
					return &DockerBuildResult{
						Action:        DockerActionExec,
						BinaryPath:    dockerPath,
						Args:          d.buildExecArgs(cfg, containerName),
						Env:           d.commandEnv(cfg),
						ContainerName: containerName,
					}, nil
				}
			}
		}
	}

	// No reusable container — build the image before creating/running.
	if err := d.buildImage(ctx, dockerfilePath, imageTag); err != nil {
		return nil, err
	}

	if d.config.KeepContainer {
		// Create a persistent container.
		args, err := d.buildCreateArgs(cfg, containerName)
		if err != nil {
			return nil, err
		}
		return &DockerBuildResult{
			Action:        DockerActionCreate,
			BinaryPath:    dockerPath,
			Args:          args,
			Env:           d.commandEnv(cfg),
			ContainerName: containerName,
		}, nil
	}

	// Ephemeral mode — docker run --rm.
	//
	// krun reuses a deterministic per-project --name so Run can resolve the
	// guest PID for session registration, paired with --replace to clear a
	// stopped leftover from a hard-killed prior run. But --replace would also
	// silently destroy a sibling microVM still running for this project, so
	// refuse loudly here instead of killing a live session. Docker stays
	// anonymous and is unaffected.
	if d.engine.microVM {
		_, running, err := d.getContainerState(ctx, containerName)
		if err != nil {
			return nil, err
		}
		if running {
			return nil, d.microVMSessionActiveError(containerName)
		}
	}

	args, err := d.buildRunArgs(cfg)
	if err != nil {
		return nil, err
	}
	res := &DockerBuildResult{
		Action:     DockerActionRun,
		BinaryPath: dockerPath,
		Args:       args,
		Env:        d.commandEnv(cfg),
	}
	// Surface the krun container name so Run can resolve the guest PID for
	// session registration (buildRunArgs injected the matching --name).
	if d.engine.microVM {
		res.ContainerName = containerName
	}
	return res, nil
}

// Preflight refuses to start a krun launch when another microVM session is
// already running for this project. It runs before proxy startup and the image
// build so the conflict surfaces in milliseconds instead of after that work is
// wasted; BuildDocker keeps the identical guard (under the per-project session
// lock) as the authoritative TOCTOU check for two launches racing past here.
// Docker and bwrap have no launch-time conflict (anonymous --rm containers /
// overlay-based concurrency), so Preflight is a no-op for them.
func (d *DockerIsolator) Preflight(ctx context.Context, projectDir string) error {
	if !d.engine.microVM {
		return nil
	}
	containerName := d.containerName(projectDir)
	_, running, err := d.getContainerState(ctx, containerName)
	if err != nil {
		return err
	}
	if running {
		return d.microVMSessionActiveError(containerName)
	}
	return nil
}

// microVMSessionActiveError reports that a krun microVM is already running for
// this project and tells the user exactly how to clear it. krun runs one
// ephemeral microVM per project, so a second launch would have to clobber the
// live guest; the engine binary (podman) name is interpolated so the remediation
// command is copy-pasteable.
func (d *DockerIsolator) microVMSessionActiveError(containerName string) error {
	return fmt.Errorf(
		"a krun session is already active for this project (container %q); stop it before starting another:\n  %s rm -f %s",
		containerName, d.engine.binary, containerName,
	)
}

// acquireMicroVMSessionLock takes an exclusive, cross-process lock so only one
// krun microVM session runs per project at a time. It is keyed on the container
// name (unique per project) and held by Run across the guard check and the
// `podman run --replace`, closing the TOCTOU window between them. A non-blocking
// try-lock means a concurrent same-project launch fails fast with a clear error
// rather than silently replacing the first live microVM. A lock file left by a
// hard-killed prior run never blocks acquisition: the kernel auto-releases the
// flock when the holder's fd closes on exit, so the leftover file (which is
// never unlinked) is simply re-locked. The lock lives in the host temp dir, not
// the guest-visible sandbox home, so untrusted guest code cannot remove it to
// defeat the exclusion.
func acquireMicroVMSessionLock(containerName string) (*fsutil.FileLock, error) {
	lockPath := filepath.Join(os.TempDir(), containerName+".krun.lock")
	lock, err := fsutil.TryFileLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire krun session lock for container %q (a session may already be active; stop it before starting another): %w", containerName, err)
	}
	return lock, nil
}

// userConfiguredEnv reports whether the user set name through any env mechanism -
// an explicit value (Environment/EnvVars) or passthrough of a host var that is
// actually set - so a hardcoded default can defer to it instead of clobbering it
// via a later `-e` (which docker/podman resolve last-wins).
func userConfiguredEnv(cfg *Config, name string) bool {
	if _, ok := cfg.Environment[name]; ok {
		return true
	}
	if _, ok := cfg.EnvVars[name]; ok {
		return true
	}
	if _, ok := cfg.SecretEnvVars[name]; ok {
		return true
	}
	for _, n := range cfg.EnvPassthrough {
		if n == name {
			if _, set := os.LookupEnv(name); set {
				return true
			}
		}
	}
	return false
}

// buildExecArgs builds arguments for docker exec into a running container.
//
// The proxy environment is re-injected here rather than trusted from the
// container: a kept container carries the env it was created with, and the
// proxy credential is per session, so an exec into it must hand the workload
// the current session's URL. The credential is deliberately not part of
// configHash - recreating the container per session would defeat
// keep_container - and the port and CA path, which are, stay create-time.
func (d *DockerIsolator) buildExecArgs(cfg *Config, containerName string) []string {
	args := []string{"exec"}
	// Attach stdin (-i) so piped input reaches the exec'd command; add a TTY only
	// for interactive sessions.
	if cfg.Interactive {
		args = append(args, "-it")
	} else {
		args = append(args, "-i")
	}
	args = append(args, "-u", sandboxUserSpec())
	args = append(args, d.toolEnvArgs(cfg)...)
	args = append(args, secretEnvArgs(cfg)...)
	args = append(args, d.proxyEnvArgs(cfg)...)
	args = append(args, containerName)
	if len(cfg.Command) > 0 {
		args = append(args, cfg.Command...)
	} else {
		args = append(args, cfg.Shell)
	}
	return args
}

// sandboxUserSpec is the `-u` value every workload-side exec runs as: the
// invoking user's ids, which the shim provisioned as the sandbox user.
func sandboxUserSpec() string {
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
}

// buildRunArgs builds arguments for docker run with --rm.
func (d *DockerIsolator) buildRunArgs(cfg *Config) ([]string, error) {
	args := []string{"run"}
	args = append(args, d.engine.runtimeArgs...)
	args = append(args, "--rm")

	// microVM (krun) ephemeral runs get a deterministic name so the run path can
	// `podman inspect` the booted guest's PID and register a session for port
	// forwarding. Docker keeps its anonymous --rm run (its forward path differs).
	// --replace atomically removes a same-named container left behind by a prior
	// run that was hard-killed (SIGKILL/OOM/host crash) before --rm cleanup, so a
	// relaunch never fails with "container name already in use".
	if d.engine.microVM {
		args = append(args, "--replace", "--name", d.containerName(cfg.ProjectDir))
	}

	// Attach stdin so piped input reaches the workload; add a TTY only for an
	// interactive session. Without -i, `podman/docker run` leaves the container's
	// stdin closed, so `data | devsandbox -- cmd` silently loses its input.
	if cfg.Interactive {
		args = append(args, "-it")
	} else {
		args = append(args, "-i")
	}

	args = append(args, "--hostname", "sandbox")

	// Add common args
	commonArgs, err := d.buildCommonArgs(cfg)
	if err != nil {
		return nil, err
	}
	args = append(args, commonArgs...)

	// Image
	args = append(args, d.imageTag)

	// Command — use shell name (not host path) so the container's PATH
	// resolves it. Host path (e.g., /bin/fish on Arch) may not match the
	// container path (e.g., /usr/bin/fish on Debian).
	if len(cfg.Command) > 0 {
		args = append(args, cfg.Command...)
	} else {
		args = append(args, cfg.Shell)
	}

	return args, nil
}

// buildCreateArgs builds arguments for docker create.
func (d *DockerIsolator) buildCreateArgs(cfg *Config, containerName string) ([]string, error) {
	args := []string{"create"}
	args = append(args, d.engine.runtimeArgs...)
	args = append(args, "--name", containerName)

	// Add labels (include config hash for stale-container detection on reuse)
	args = append(args, d.buildLabels(cfg.ProjectDir,
		"--label", LabelConfigHash+"="+d.configHash(cfg),
	)...)

	// Always create with -it to support both interactive and non-interactive use.
	// The container may be reused later for interactive sessions even if initially
	// created for a non-interactive command. TTY allocation at creation time is
	// required for interactive shells to work properly.
	args = append(args, "-it")

	args = append(args, "--hostname", "sandbox")

	// Add common args
	commonArgs, err := d.buildCommonArgs(cfg)
	if err != nil {
		return nil, err
	}
	args = append(args, commonArgs...)

	// Image
	args = append(args, d.imageTag)

	// Use /bin/sh as the keep-alive process. The user's preferred shell is
	// started via "docker exec" — using the host shell here would fail if it
	// isn't installed in the image (e.g., fish on a minimal base image).
	args = append(args, "/bin/sh")

	return args, nil
}

// buildCommonArgs builds arguments common to both run and create.
func (d *DockerIsolator) buildCommonArgs(cfg *Config) ([]string, error) {
	var args []string

	// Security: drop all capabilities, add back only what the shim needs
	args = append(args, "--cap-drop", "ALL")
	args = append(args, "--cap-add", "CHOWN")  // chown dirs during setup
	args = append(args, "--cap-add", "SETUID") // privilege drop
	args = append(args, "--cap-add", "SETGID") // privilege drop
	// DAC_OVERRIDE is needed during the shim's root-phase setup, which must
	// populate and chown a /home/sandboxuser that is NOT owned by container-root:
	// rootful Docker bind-mounts it from the host (owned by the host UID) and the
	// :ro overlay manifest is a host temp file (mode 0600, host-owned); krun shares
	// it over virtio-fs under keep-id (owned by the mapped host user). With
	// DAC_OVERRIDE dropped, container-root still obeys those DAC bits and cannot
	// create files in the home or read the manifest (the read is fatal), so startup
	// hangs on the readiness timeout. The shim setuids to the unprivileged user -
	// which clears its capability set - before exec'ing the workload, and
	// no-new-privileges blocks regaining anything, so the workload never holds it.
	args = append(args, "--cap-add", "DAC_OVERRIDE")
	args = append(args, "--security-opt", "no-new-privileges:true")

	// microVM (krun) runs under rootless podman: keep-id maps the host user 1:1
	// into the guest so files the workload writes to the virtio-fs-shared project
	// dir/home come back owned by the host user instead of an unprivileged subuid.
	// Rootful Docker needs no such remap.
	if d.engine.microVM {
		args = append(args, "--userns", "keep-id")
	}

	// User mapping - pass host UID/GID for entrypoint to use
	args = append(args,
		"-e", fmt.Sprintf("HOST_UID=%d", os.Getuid()),
		"-e", fmt.Sprintf("HOST_GID=%d", os.Getgid()),
	)

	// Working directory - match host PWD
	args = append(args, "-w", cfg.ProjectDir)

	// Project mount - same path as host for PWD consistency
	args = append(args, "-v", cfg.ProjectDir+":"+cfg.ProjectDir)

	// Sandbox home - platform specific
	if runtime.GOOS == "darwin" {
		// Named volume on macOS for better performance
		volumeName := d.sandboxVolumeName(cfg.SandboxHome)
		args = append(args, "-v", volumeName+":/home/sandboxuser")
	} else {
		// Bind mount on Linux for consistency with bwrap
		args = append(args, "-v", cfg.SandboxHome+":/home/sandboxuser")
	}

	if mount := d.runDirMount(cfg); mount != "" {
		args = append(args, "-v", mount)
	}

	// Tool bindings (nvim, mise, git, starship, etc.)
	toolMounts, toolEnvVars, overlayManifest := d.getToolBindings(cfg)
	for _, mount := range toolMounts {
		args = append(args, "-v", mount)
	}
	for _, env := range toolEnvVars {
		args = append(args, "-e", env)
	}
	// The mise tool's Environment grants the project's mise configs in-sandbox
	// trust, but that tool is only consulted when mise is on the host PATH,
	// while the image carries its own mise and installMiseTools runs either
	// way. Grant it here too, so a host without mise does not boot a guest
	// whose project config is untrusted.
	if cfg.ProjectDir != "" && !slices.ContainsFunc(toolEnvVars, func(env string) bool {
		return strings.HasPrefix(env, "MISE_TRUSTED_CONFIG_PATHS=")
	}) {
		args = append(args, "-e", "MISE_TRUSTED_CONFIG_PATHS="+cfg.ProjectDir)
	}

	if len(overlayManifest.Overlays) > 0 || len(overlayManifest.Seeds) > 0 {
		manifestPath, err := d.writeOverlayManifest(cfg, overlayManifest)
		if err != nil {
			return nil, fmt.Errorf("write overlay manifest: %w", err)
		}
		args = append(args, "-v", manifestPath+":"+OverlayManifestPath+":ro")
	}

	// Per-project cache volume for tools (mise, go, etc.)
	cacheMounts := tools.CollectCacheMounts()
	if len(cacheMounts) > 0 {
		args = append(args, "-v", CacheVolumeName(cfg.ProjectDir)+":"+CacheMountPath)
		for _, cm := range cacheMounts {
			args = append(args, "-e", cm.EnvVar+"="+cm.FullPath())
		}
	}

	// Static container paths (HOME, PATH, XDG_*, MISE_DATA_DIR, MISE_STATE_DIR,
	// MISE_SYSTEM_CONFIG_FILE, __fish_user_data_dir) are defined once in the image
	// ENV and inherited here and by `exec`, so they are deliberately NOT restated
	// as -e overrides. This block sets only values the isolator authoritatively
	// owns at runtime: session/project metadata, and (below) cache-volume
	// redirections, proxy, and user-supplied env. MISE_DATA_DIR points at the
	// persistent sandbox home via the image ENV, so tools the project installs
	// survive across runs; the in-guest shim seeds the image's pre-baked node into
	// it (seedBakedMiseTools) so node resolves without a startup reinstall.
	args = append(args, "-e", "DEVSANDBOX=1")
	if cfg.ProjectDir != "" {
		// Extract project name from path
		projectName := filepath.Base(cfg.ProjectDir)
		args = append(args, "-e", "DEVSANDBOX_PROJECT="+projectName)
		// Pass project dir for entrypoint
		args = append(args, "-e", "PROJECT_DIR="+cfg.ProjectDir)
	}
	args = append(args, "-e", "GOTOOLCHAIN=local")

	// XDG_*, __fish_user_data_dir, MISE_DATA_DIR/STATE_DIR, HOME and PATH come from
	// the image ENV (single source of truth) - see the note above.

	// User-provided environment variables (sorted for deterministic ordering)
	envKeys := make([]string, 0, len(cfg.Environment))
	for k := range cfg.Environment {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		args = append(args, "-e", k+"="+cfg.Environment[k])
	}

	// Pass through host environment variables, named without a value: the
	// engine CLI then reads the value from its own environment, which is the
	// host's. A passed-through variable is often a token, and argv is readable
	// by every local user. NO_PROXY keeps its value, because commandEnv sets
	// that name to a wildcard for the CLI itself.
	for _, name := range cfg.EnvPassthrough {
		val, ok := os.LookupEnv(name)
		switch {
		case !ok:
		case strings.EqualFold(name, "NO_PROXY"):
			args = append(args, "-e", name+"="+val)
		default:
			args = append(args, "-e", name)
		}
	}

	// Explicit env vars from config.sandbox.environment override everything above.
	evNames := make([]string, 0, len(cfg.EnvVars))
	for k := range cfg.EnvVars {
		evNames = append(evNames, k)
	}
	sort.Strings(evNames)
	for _, k := range evNames {
		args = append(args, "-e", k+"="+cfg.EnvVars[k])
	}
	// The engine stores these values in the container config. A kept container
	// gets them on every exec instead, so none outlives the session.
	if !d.config.KeepContainer {
		args = append(args, secretEnvArgs(cfg)...)
	}

	// .env hiding — mount /dev/null over .env files at container creation time.
	// This is a security default that can be disabled via config or --no-hide-env flag.
	if cfg.HideEnvFiles {
		envFiles := sandbox.FindEnvFiles(cfg.ProjectDir, 3)
		for _, hostPath := range envFiles {
			relPath, err := filepath.Rel(cfg.ProjectDir, hostPath)
			if err != nil {
				continue
			}
			containerPath := filepath.Join(cfg.ProjectDir, relPath)
			args = append(args, "-v", "/dev/null:"+containerPath+":ro")
		}
	}

	if mount := configVisibilityMount(cfg); mount != "" {
		args = append(args, "-v", mount)
	}

	// On Linux, add host.docker.internal mapping for proxy access.
	// Use the per-session network gateway IP (where the proxy binds) instead of
	// host-gateway, which resolves to the default bridge (docker0) gateway —
	// a different IP that doesn't have the proxy listening on it.
	// krun is excluded: rootless podman already injects a working
	// host.containers.internal that reaches the host loopback (where the proxy
	// binds), so an explicit --add-host would override it with a wrong target.
	if cfg.ProxyEnabled && runtime.GOOS == "linux" && !d.engine.microVM {
		hostIP := "host-gateway"
		if d.gatewayIP != "" {
			hostIP = d.gatewayIP
		}
		args = append(args, "--add-host", d.engine.hostAlias+":"+hostIP)
	}

	// Proxy mode. PROXY_MODE/PROXY_HOST/PROXY_PORT are shim-facing and the CA
	// mount is create-time (its path is in configHash); the proxy environment
	// itself comes from proxyEnvArgs, which docker exec renders again.
	if cfg.ProxyEnabled {
		args = append(args, "-e", "PROXY_MODE=true")
		args = append(args, "-e", fmt.Sprintf("PROXY_HOST=%s", d.resolveProxyHost(cfg)))
		args = append(args, "-e", fmt.Sprintf("PROXY_PORT=%d", cfg.ProxyPort))

		// Mount CA certificate for HTTPS MITM. Unlike bwrap, /etc/ssl/certs is
		// writable here, so the certificate lands where tools already look.
		if cfg.ProxyCAPath != "" {
			args = append(args, "-v", fmt.Sprintf("%s:%s:ro", cfg.ProxyCAPath, containerCACertPath))
		}

		args = append(args, d.proxyEnvArgs(cfg)...)
	}

	// Per-session network for proxy isolation
	if d.networkName != "" {
		args = append(args, "--network", d.networkName)
	}

	// krun proxy mode: bind the proxy to host loopback (never LAN-reachable) and
	// have pasta map the gateway alias to the host's 127.0.0.1, so only this
	// microVM can reach it - the same model the bwrap backend uses. d.engine.hostAlias
	// holds the gateway IP for krun, and PROXY_HOST below points the guest at it.
	if d.engine.microVM && cfg.ProxyEnabled {
		// -4: give the guest IPv4 only. Without it pasta configures IPv6 too on a
		// dual-stack host, and the egress lockdown (nft family ip, `ip route del
		// default`) is IPv4 only - an IPv6 route (and IPv6 host-loopback map) would
		// escape it entirely. IPv4-only closes that path at the source.
		// -T none,-U none: drop pasta's automatic namespace->init port forwarding.
		// At its `auto` default it binds every host-listening port inside the netns
		// on loopback, which the lockdown's `oif lo accept` permits - leaving the
		// host's own 127.0.0.1 services directly reachable from the guest at
		// 127.0.0.1:<port>. krun configures no port forwards, so nothing needs the
		// automatic behaviour here.
		pastaOpts := append([]string{"-4", "--map-host-loopback", d.engine.hostAlias}, egress.NoAutoForwardArgs(nil)...)
		args = append(args, "--network", "pasta:"+strings.Join(pastaOpts, ","))

		// Egress lockdown: a deny-by-default firewall in the VMM netns drops all
		// guest egress except loopback, established/related return traffic, and TCP
		// to the proxy gateway:port, paired with route surgery that removes the
		// default route - so direct-IP egress (LAN, cloud metadata) and DNS
		// exfiltration have no path out. Under libkrun TSI the guest has no
		// routable interface, so this CANNOT run in-guest; the host applies it in
		// the VMM's pasta netns after boot (see runMicroVMSession -> egress.go).
		// The shim only WAITS for that to finish (DEVSANDBOX_EGRESS_LOCKDOWN=1)
		// before exec'ing the workload - no in-guest NET_ADMIN is needed. Gated on
		// Linux: the surgery uses nsenter into the VMM netns.
		if runtime.GOOS == "linux" {
			if cfg.SandboxRoot == "" {
				return nil, errors.New("sandbox root is not set: the egress gate has no directory")
			}
			args = append(args, "-e", "DEVSANDBOX_EGRESS_LOCKDOWN=1",
				"-v", egressGateDir(cfg.SandboxRoot)+":"+egressGateMount+":ro")
		}

		// The egress-locked guest gets offline mise. Some mise backends' remote
		// version-list lookups (npm registry, python-build) never traverse the
		// proxy and hang to their timeout, and mise re-resolves the toolset per
		// listed row with no negative cache, so one `mise ls` against a config
		// with `@latest` specs turns into hundreds of doomed lookups (measured:
		// 14 minutes). Offline mode resolves from installed/cached data instantly
		// - with host installs seeded, that is the full host toolchain. There is no
		// online boot-time project install to override it here: krun is always
		// constructed with KeepContainer=false, so it takes DockerActionRun, and
		// installMiseTools only runs on the DockerActionCreate/Exec paths. A manual
		// in-sandbox install still opts out: MISE_OFFLINE=0 mise install.
		args = append(args, "-e", "MISE_OFFLINE=1")
	}

	// Resource limits
	if d.config.MemoryLimit != "" {
		args = append(args, "--memory", d.config.MemoryLimit)
	}
	if d.config.CPULimit != "" {
		args = append(args, "--cpus", d.config.CPULimit)
	}
	// --pids-limit caps the container's PID cgroup. Under krun the container is
	// the libkrun VMM process, so the flag would cap host-side VMM threads (vcpu,
	// IO) instead of guest processes - the guest kernel owns its own PID space and
	// cannot be capped from the host. Applying it there would break the VM while
	// providing none of the fork-bomb protection the user asked for, so skip it
	// and say so.
	if d.config.PIDsLimit > 0 {
		if d.engine.microVM {
			d.logAlert("krun: pids = %d was NOT applied. The pids limit caps a container's process cgroup, "+
				"but a krun sandbox is a microVM: the flag would cap the host-side VMM's own threads, not the "+
				"processes inside the guest, whose PID space belongs to the guest kernel and cannot be limited "+
				"from the host. Processes inside this sandbox are unlimited. Use the bwrap or docker backend to "+
				"enforce a pids limit.", d.config.PIDsLimit)
		} else {
			args = append(args, "--pids-limit", strconv.Itoa(d.config.PIDsLimit))
		}
	}

	// cpu_weight is deliberately not translated to --cpu-shares. The container
	// cgroup sits under the engine's own slice (system.slice for rootful docker,
	// user@<uid>.service/user.slice for rootless podman), so its weight ranks it
	// against other containers and services, not against the desktop apps in
	// app.slice the setting exists to protect. The shares-to-weight conversion
	// also differs between runtime versions (runc 1.3.2 and crun 1.23 changed
	// the formula), so the applied value would not be the configured one.
	if d.config.CPUWeight != 0 {
		d.logAlert("%s: cpu_weight = %s was NOT applied. The container's cgroup competes with other "+
			"containers and services, not with your desktop apps, so the weight would not do what it "+
			"promises. The sandbox runs at the default CPU share. Use the bwrap backend to apply cpu_weight, "+
			"or cpus to cap the sandbox.", d.engine.binary, d.config.CPUWeight)
	}

	// Read-only bindings (host configs)
	for _, b := range cfg.Bindings {
		if _, err := os.Stat(b.Source); os.IsNotExist(err) {
			if b.Optional {
				continue
			}
			return nil, fmt.Errorf("binding source does not exist: %s", b.Source)
		}
		mount := b.Source + ":" + b.Dest
		if b.ReadOnly {
			mount += ":ro"
		}
		args = append(args, "-v", mount)
	}

	return args, nil
}

// Cleanup performs any post-sandbox cleanup.
// Removes the project's Docker network unless another launch or a kept container
// needs it.
//
// The overlay manifest is deliberately not removed: a kept container binds it
// by path, so deleting it here would break the next restart. It lives in the
// per-project sandbox state directory and is rewritten on every launch.
func (d *DockerIsolator) Cleanup() error {
	if d.networkLock == nil {
		return nil
	}
	err := d.networkLock.Release()
	d.networkLock = nil
	return errors.Join(err, sandbox.RemoveDockerNetwork(d.engine.binary, d.networkName, d.networkContainer))
}

// Private setup data must never reuse the old, publicly readable overlays.json
// inode: chmod cannot revoke a descriptor another host user already opened.
const overlayManifestFileName = "container-setup.json"

// writeOverlayManifest writes the manifest into the per-project sandbox state
// directory and returns the host path.
//
// The path must be stable across runs, not a temp file: a kept container binds
// this host path permanently, so a per-run name would leave every later `docker
// start` pointing at a path that no longer exists. Docker then materializes the
// missing bind source as a directory and refuses to mount it over a file,
// failing the restart and forcing a full recreate on every launch.
//
// The manifest is rewritten in place (same inode) rather than replaced via
// rename, so a kept container's existing bind keeps resolving to the current
// content.
//
// SandboxRoot rather than SandboxHome: only SandboxHome is mounted into the
// container, so a manifest written here cannot be rewritten by the sandbox
// between the host writing it and the shim reading it.
func (d *DockerIsolator) writeOverlayManifest(cfg *Config, manifest *OverlayManifest) (string, error) {
	if cfg.SandboxRoot == "" {
		return "", errors.New("sandbox root is not set")
	}
	path := filepath.Join(cfg.SandboxRoot, overlayManifestFileName)
	if err := manifest.Write(path); err != nil {
		return "", err
	}
	return path, nil
}

// NetworkName returns the project's Docker network name, if any.
func (d *DockerIsolator) NetworkName() string {
	return d.networkName
}

// containerCACertPath is where the docker/krun backend mounts the proxy CA
// certificate: /etc/ssl/certs is writable here, so it lands where tools look.
const containerCACertPath = "/etc/ssl/certs/devsandbox-ca.crt"

// resolveProxyHost returns the host the container reaches the proxy at: the
// configured one, else the engine's host alias.
func (d *DockerIsolator) resolveProxyHost(cfg *Config) string {
	if cfg.ProxyHost != "" {
		return cfg.ProxyHost
	}
	return d.proxyHost()
}

// proxyVars is the shared proxy environment for this launch: proxyenv.Vars,
// plus proxyenv.CAVars when a CA certificate is mounted, minus a Default the
// user configured themselves. Nil when the proxy is off.
func (d *DockerIsolator) proxyVars(cfg *Config) []proxyenv.Var {
	if !cfg.ProxyEnabled {
		return nil
	}
	proxyURL := proxyenv.URL(d.resolveProxyHost(cfg), cfg.ProxyPort, cfg.ProxyAuthToken)
	vars := proxyenv.Vars(proxyURL, cfg.ProxyExtraEnv)
	if cfg.ProxyCAPath != "" {
		vars = append(vars, proxyenv.CAVars(containerCACertPath, cfg.ProxyExtraCAEnv)...)
	}
	kept := vars[:0]
	for _, v := range vars {
		// A Default must not clobber a value the user configured: `-e` is
		// last-wins and the user's env is emitted before this block, so skip
		// it entirely when they set the var themselves (documented override).
		if v.Default && userConfiguredEnv(cfg, v.Name) {
			continue
		}
		kept = append(kept, v)
	}
	return kept
}

// proxyEnvArgs renders the shared proxy environment as `-e` arguments, set
// directly so every process in the container sees them, not just the
// entrypoint shell. The set itself lives in internal/proxyenv, shared with the
// bwrap backend so a variable added there reaches both. Both `docker create`
// (buildCommonArgs) and `docker exec` (buildExecArgs, miseExecArgs) call this,
// so a reused container gets the current session's proxy URL. Empty when the
// proxy is off.
//
// A Secret variable is named without its value: docker and podman both read a
// bare `-e NAME` from the CLI's own environment, which commandEnv supplies.
// The CLI stays attached for the whole session and /proc/<pid>/cmdline is
// readable by every local user, so a credential spelled into argv would be
// readable by exactly the processes it exists to keep out.
func (d *DockerIsolator) proxyEnvArgs(cfg *Config) []string {
	var args []string
	for _, v := range d.proxyVars(cfg) {
		if v.Secret {
			args = append(args, "-e", v.Name)
			continue
		}
		args = append(args, "-e", fmt.Sprintf("%s=%s", v.Name, v.Value))
	}
	return args
}

// secretEnvArgs names each SecretEnvVars entry without its value, for the
// reason proxyEnvArgs gives; commandEnv supplies the values.
func secretEnvArgs(cfg *Config) []string {
	var args []string
	for _, name := range slices.Sorted(maps.Keys(cfg.SecretEnvVars)) {
		args = append(args, "-e", name)
	}
	return args
}

// CheckSecretEnvNames refuses a secret variable whose name the engine CLI or
// its loader reads itself. The value travels through the CLI's environment, so
// a DOCKER_HOST meant for the sandbox would send the launch to another daemon.
// bwrap has no such CLI and takes any name.
func CheckSecretEnvNames(backend Backend, vars map[string]string) error {
	if backend == BackendBwrap {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		upper := strings.ToUpper(name)
		reserved := slices.Contains([]string{"PATH", "HOME", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}, upper) ||
			slices.ContainsFunc([]string{"DOCKER_", "CONTAINER", "PODMAN_", "XDG_", "LD_", "DYLD_", "SSL_CERT_"}, func(prefix string) bool {
				return strings.HasPrefix(upper, prefix)
			})
		if reserved {
			return fmt.Errorf("sandbox.environment[%q]: a command cannot set this variable on the %s backend, because the %s CLI reads it too; use env or file", name, backend, backend)
		}
	}
	return nil
}

// commandEnv is the environment the engine CLI runs with: the invoking
// environment plus every variable secretEnvArgs and proxyEnvArgs named without
// a value. Nil - inherit unchanged - when there is nothing to add, so a launch
// without the proxy is exactly what it was.
func (d *DockerIsolator) commandEnv(cfg *Config) []string {
	var env []string
	for _, name := range slices.Sorted(maps.Keys(cfg.SecretEnvVars)) {
		env = append(env, name+"="+cfg.SecretEnvVars[name])
	}
	proxied := false
	for _, v := range d.proxyVars(cfg) {
		if v.Secret {
			env = append(env, v.Name+"="+v.Value)
			proxied = true
		}
	}
	if env == nil {
		return nil
	}
	if !proxied {
		return append(os.Environ(), env...)
	}
	// The engine CLI honours HTTP(S)_PROXY for its own daemon transport on a
	// tcp:// DOCKER_HOST (go-connections ConfigureTransport), which would send
	// every control-plane call through the sandbox proxy. NO_PROXY is never
	// bare in argv, so this reaches the CLI only, never the container.
	env = append(env, "NO_PROXY=*", "no_proxy=*")
	return append(os.Environ(), env...)
}

// proxyHost returns the host address for proxy connections from within the container.
func (d *DockerIsolator) proxyHost() string {
	// host.docker.internal (Docker) / host.containers.internal (podman) resolve to
	// the host natively on macOS and on Linux via the --add-host mapping above.
	return d.engine.hostAlias
}

// sandboxVolumeName generates a Docker volume name for the sandbox home.
// Uses a hash of the sandbox home path for uniqueness.
func (d *DockerIsolator) sandboxVolumeName(sandboxHome string) string {
	hash := sha256.Sum256([]byte(sandboxHome))
	return fmt.Sprintf("devsandbox-%x", hash[:8])
}

// containerHome is the home directory inside the Docker container.
const containerHome = "/home/sandboxuser"

// runDirMount returns the -v value that publishes the host socket directories
// read-only in the container home. It is empty when the socket relay carries
// the sockets: the relay listens in that same guest directory, and a read-only
// mount there would stop it from creating them.
func (d *DockerIsolator) runDirMount(cfg *Config) string {
	if d.relaySockets {
		return ""
	}
	b := tools.RunDirBinding(containerHome, cfg.SandboxHome)
	return b.Source + ":" + b.Dest + ":ro"
}

// GuestHomeFor reports where the sandbox sees its home on the given backend,
// or "" when that is the host home path (bwrap). Tools that validate a path
// the sandbox reports take it through tools.GlobalConfig.GuestHome.
func GuestHomeFor(t sandbox.IsolationType) string {
	switch t {
	case sandbox.IsolationDocker, sandbox.IsolationKrun:
		return containerHome
	default:
		return ""
	}
}

// remapToContainerHome converts a host path to its equivalent container path.
// Paths under the project directory keep their original path (project is mounted
// at its host path for PWD consistency). Other paths under homeDir are remapped
// to /home/sandboxuser.
func (d *DockerIsolator) remapToContainerHome(hostPath, homeDir, projectDir string) string {
	// Paths under project directory stay the same - project is mounted at host path
	if projectDir != "" && strings.HasPrefix(hostPath, projectDir+"/") {
		return hostPath
	}
	// Check if path is under home directory (exact match or subpath)
	if hostPath == homeDir {
		return containerHome
	}
	if strings.HasPrefix(hostPath, homeDir+"/") {
		relPath := strings.TrimPrefix(hostPath, homeDir)
		return containerHome + relPath
	}
	// Non-home paths stay the same
	return hostPath
}

// remapHomePrefix rewrites a path under the host home directory to the same
// path under the container home. Unlike remapToContainerHome it has no project
// directory exception: the caller has already declared the path to name a
// location inside the sandbox home, which the project directory never is.
// A path that is not under homeDir is returned unchanged - see the
// HomeRelativeDest invariant test in internal/sandbox/tools.
func remapHomePrefix(dest, homeDir string) string {
	if homeDir == "" {
		return dest
	}
	if dest == homeDir {
		return containerHome
	}
	if strings.HasPrefix(dest, homeDir+"/") {
		return containerHome + strings.TrimPrefix(dest, homeDir)
	}
	return dest
}

// copyOverlayShadowPath returns a deterministic shadow mount path for a container
// destination. The source is bound read-only there and the shim copies it onto the
// real destination, which is how every engine this isolator drives realizes a
// tmpoverlay directory (see getToolBindings for the per-engine reasons).
func copyOverlayShadowPath(containerDest string) string {
	h := sha256.Sum256([]byte(containerDest))
	return fmt.Sprintf("/tmp/.overlay-shadow/%x", h[:8])
}

// getToolBindings retrieves bindings from registered tools and converts them
// to Docker volume mount strings.
func (d *DockerIsolator) getToolBindings(cfg *Config) (mounts []string, envVars []string, manifest *OverlayManifest) {
	manifest = &OverlayManifest{}

	globalCfg := tools.GlobalConfig{
		DefaultMountMode: cfg.DefaultMountMode,
		ProjectDir:       cfg.ProjectDir,
		HomeDir:          cfg.HomeDir,
		GuestHome:        containerHome,
		GitRepoRoot:      cfg.GitRepoRoot,
		LaunchedAgent:    cfg.LaunchedAgent,
	}

	// $TMPDIR for the shared temp directory, exported once when any tool
	// depends on it rather than by each dependent tool.
	if tools.NeedsSharedTmp(cfg.HomeDir) {
		for _, env := range tools.SharedTmpEnv(cfg.HomeDir, cfg.SandboxHome) {
			envVars = append(envVars, env.Name+"="+strings.ReplaceAll(env.Value, cfg.HomeDir, containerHome))
		}
	}

	sharedTmpApplied := false
	for _, tool := range tools.Available(cfg.HomeDir) {
		// Configure tool if it supports configuration
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			toolCfg := config.ToolSection(cfg.ToolsConfig, tool.Name())
			configurable.Configure(globalCfg, toolCfg)
		}

		// Run setup if tool requires it (e.g., generate safe gitconfig)
		if setupTool, ok := tool.(tools.ToolWithSetup); ok {
			if err := setupTool.Setup(cfg.HomeDir, cfg.SandboxHome); err != nil {
				notice.Warn("tool %s setup: %v", tool.Name(), err)
			}
		}

		// Skip disabled tools
		toolMountMode := config.ToolMountMode(cfg.ToolsConfig, tool.Name())
		if toolMountMode == "disabled" {
			continue
		}

		if seeded, ok := tool.(tools.ToolWithHomeSeedFiles); ok {
			seeds, err := collectHomeSeeds(cfg.SandboxHome, seeded.HomeSeedFiles())
			if err != nil {
				notice.Alert("tool %s: cannot seed container home: %v", tool.Name(), err)
			} else {
				manifest.Seeds = append(manifest.Seeds, seeds...)
			}
		}

		// The shared temp directory is emitted once for the first enabled tool
		// that declares it, independently of whether that tool also provides
		// Docker-specific bindings — several tools may depend on it, and
		// mounting the same destination twice is an error.
		var toolBindings []tools.Binding
		if _, ok := tool.(tools.ToolWithSharedTmp); ok && !sharedTmpApplied {
			toolBindings = tools.SharedTmpBinding(cfg.HomeDir, cfg.SandboxHome)
			sharedTmpApplied = true
		}

		// Get Docker-specific bindings if available
		if dockerTool, ok := tool.(tools.ToolWithDocker); ok {
			dockerMounts := dockerTool.DockerBindings(cfg.HomeDir, cfg.SandboxHome)
			for _, m := range dockerMounts {
				if m.Source == "" {
					continue
				}
				if _, err := os.Stat(m.Source); os.IsNotExist(err) {
					continue // Skip non-existent optional paths
				}
				mount := m.Source + ":" + m.Dest
				if m.ReadOnly {
					mount += ":ro"
				}
				mounts = append(mounts, mount)
			}
		} else {
			toolBindings = append(toolBindings, tool.Bindings(cfg.HomeDir, cfg.SandboxHome)...)
		}

		// Convert regular bindings to Docker mounts
		for _, b := range toolBindings {
			sandbox.ResolveBindingType(&b, toolMountMode, cfg.DefaultMountMode)
			if b.Source == "" {
				continue
			}
			if _, err := os.Stat(b.Source); os.IsNotExist(err) {
				if b.Optional {
					continue
				}
			}
			// A unix socket bind-mounted into a named-volume home accepts no
			// connections, and the relay listens at the same guest path
			// instead - a dead mount there would block the relay from
			// creating its socket. Only socket sources are dropped; everything
			// else binds as on Linux.
			if d.relaySockets && isUnixSocket(b.Source) {
				continue
			}
			dest := b.Dest
			switch {
			case dest == "":
				// Remap home directory paths to /home/sandboxuser
				// Paths under project dir stay unchanged (project mounted at host path)
				dest = d.remapToContainerHome(b.Source, cfg.HomeDir, cfg.ProjectDir)
			case b.HomeRelativeDest:
				// A destination inside the sandbox home, spelled with the host
				// home prefix because bwrap binds the sandbox home there. This
				// backend puts it at /home/sandboxuser, so the prefix has to be
				// rewritten or the mount lands at a path the guest never reads.
				dest = remapHomePrefix(dest, cfg.HomeDir)
			}

			// Determine if this is a tmpoverlay candidate
			isTmpOverlay := b.Type == tools.MountTmpOverlay
			isDir := false
			if info, err := os.Stat(b.Source); err == nil {
				isDir = info.IsDir()
			}

			// Every engine this isolator drives reaches a tmpoverlay directory
			// through a copy, never a kernel overlayfs mount inside the guest:
			//   - macOS: overlayfs is unavailable in Docker Desktop.
			//   - krun: the mount returns EPERM for an overlay whose lowerdir
			//     is on virtio-fs inside a nested userns.
			//   - Docker on Linux: the shim's overlayfs needs a child in a new
			//     CLONE_NEWUSER|CLONE_NEWNS, and Docker's default seccomp
			//     profile denies clone/unshare carrying namespace flags unless
			//     the container holds CAP_SYS_ADMIN - which this one
			//     deliberately never gets (see buildCommonArgs).
			// Mount the source read-only at a shadow path; the shim copies it
			// onto the target during startup.
			if isTmpOverlay && isDir {
				shadowDest := copyOverlayShadowPath(dest)
				mounts = append(mounts, b.Source+":"+shadowDest+":ro")
				manifest.Overlays = append(manifest.Overlays, OverlayEntry{
					Path:   dest,
					Source: shadowDest,
					Type:   "copyoverlay",
				})
			} else {
				mount := b.Source + ":" + dest
				if isTmpOverlay || b.Type == tools.MountOverlay {
					// A tmpoverlay file (not a directory) and a plain overlay
					// both mount read-only; only directories get a copy.
					mount += ":ro"
				} else if b.ReadOnly {
					mount += ":ro"
				}
				mounts = append(mounts, mount)
			}
		}

		envVars = append(envVars, toolEnv(cfg, tool, false)...)
	}

	return mounts, envVars, manifest
}

// toolEnv renders one tool's environment as NAME=VALUE pairs for the
// container. Paths are remapped: tools spell them against the host home, but
// inside the container the sandbox home is containerHome. With sessionOnly,
// only variables the tool marked Session are rendered.
func toolEnv(cfg *Config, tool tools.Tool, sessionOnly bool) []string {
	var envVars []string
	for _, env := range tool.Environment(cfg.HomeDir, cfg.SandboxHome) {
		if sessionOnly && !env.Session {
			continue
		}
		if env.FromHost {
			if val := os.Getenv(env.Name); val != "" {
				envVars = append(envVars, env.Name+"="+val)
			}
		} else if env.Value != "" {
			envVars = append(envVars, env.Name+"="+remapEnvValue(env.Value, cfg.HomeDir, cfg.ProjectDir))
		}
	}
	return envVars
}

// toolEnvArgs renders the tool environment a workload exec has to re-send as
// `-e` arguments. A kept container was created with the environment of the
// session that created it, and a value keyed on that session - the per-pid
// proxy socket paths herdr and kitty export, marked EnvVar.Session - is dead
// for every later one; `docker exec -e` overrides it for the workload. Only
// those are re-sent: `-e` on exec beats everything `docker create` set, so a
// stable tool value would silently override the user's own setting for the
// same name, which create emitted after the tool's. For the same reason a
// name the user configured is skipped even when it is a session variable.
// Tools are configured here as getToolBindings does, since Environment may
// depend on it.
func (d *DockerIsolator) toolEnvArgs(cfg *Config) []string {
	globalCfg := tools.GlobalConfig{
		DefaultMountMode: cfg.DefaultMountMode,
		ProjectDir:       cfg.ProjectDir,
		HomeDir:          cfg.HomeDir,
		GuestHome:        containerHome,
		GitRepoRoot:      cfg.GitRepoRoot,
		LaunchedAgent:    cfg.LaunchedAgent,
	}
	var args []string
	for _, tool := range tools.Available(cfg.HomeDir) {
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			configurable.Configure(globalCfg, config.ToolSection(cfg.ToolsConfig, tool.Name()))
		}
		if config.ToolMountMode(cfg.ToolsConfig, tool.Name()) == "disabled" {
			continue
		}
		for _, env := range toolEnv(cfg, tool, true) {
			name, _, _ := strings.Cut(env, "=")
			if userConfiguredEnv(cfg, name) {
				continue
			}
			args = append(args, "-e", env)
		}
	}
	return args
}

// isUnixSocket reports whether path is a unix socket on the host.
func isUnixSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// remapEnvValue rewrites a tool environment value for the container, where the
// sandbox home is containerHome. It is a substring replace, not a prefix one,
// because socket addresses carry a scheme in front of the path
// (KITTY_LISTEN_ON=unix:..., DBUS_SESSION_BUS_ADDRESS=unix:path=...,
// DOCKER_HOST=unix://...). The project directory is the one exception: it is
// mounted at its identical host path, so a value naming it or a path below it
// (MISE_TRUSTED_CONFIG_PATHS, for a project under $HOME) must reach the guest
// unchanged, or it names a directory nothing mounts.
func remapEnvValue(value, homeDir, projectDir string) string {
	return remapEnvHome(value, homeDir, projectDir, containerHome)
}

// remapEnvHome is shared by container and native backends. A tool may export
// a socket URI, a path list, or a project path that must retain its identity.
func remapEnvHome(value, homeDir, projectDir, targetHome string) string {
	if projectDir != "" {
		path := value
		for _, scheme := range []string{"unix:path=", "unix://", "unix:"} {
			if strings.HasPrefix(value, scheme) {
				path = strings.TrimPrefix(value, scheme)
				break
			}
		}
		if path == projectDir || strings.HasPrefix(path, projectDir+"/") {
			return value
		}
	}
	if homeDir == "" {
		return value
	}
	return strings.ReplaceAll(value, homeDir, targetHome)
}

// containerName generates a Docker container name for the sandbox.
func (d *DockerIsolator) containerName(projectDir string) string {
	return sandbox.DockerContainerName(projectDir)
}

// getContainerState checks if a container exists and its state. The error is set
// only when the engine did not answer.
func (d *DockerIsolator) getContainerState(ctx context.Context, name string) (exists, running bool, err error) {
	output, err := d.runEngine(ctx, (*exec.Cmd).Output, "inspect", "--format", "{{.State.Running}}", name)
	if endedEarly(err) {
		return false, false, fmt.Errorf("check container %s: %w", name, err)
	}
	if err != nil {
		return false, false, nil // Container doesn't exist
	}

	isRunning := strings.TrimSpace(string(output)) == "true"
	return true, isRunning, nil
}

// configVisibilityMount returns the -v value that applies sandbox.config_visibility
// to the project's .devsandbox.toml, mirroring the bwrap builder's
// AddProjectBindings, or "" when the file is absent or left writable.
func configVisibilityMount(cfg *Config) string {
	source := config.ProjectConfigMountSource(cfg.ProjectDir, config.ConfigVisibility(cfg.ConfigVisibility))
	if source == "" {
		return ""
	}
	return source + ":" + filepath.Join(cfg.ProjectDir, config.LocalConfigFile) + ":ro"
}

// configHash computes a hash of the container-creation-time settings that cannot
// be changed after `docker create`. When any of these change, the container must
// be recreated. This includes network/proxy settings, resource limits, volume
// mounts (bindings, tool mounts, .env hiding), and environment variables — all
// of which are baked into the container at creation and not passed via docker exec.
func (d *DockerIsolator) configHash(cfg *Config) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "proxy=%t\n", cfg.ProxyEnabled)
	_, _ = fmt.Fprintf(h, "proxy_port=%d\n", cfg.ProxyPort)
	_, _ = fmt.Fprintf(h, "proxy_ca=%s\n", cfg.ProxyCAPath)
	_, _ = fmt.Fprintf(h, "network=%s\n", d.networkName)
	_, _ = fmt.Fprintf(h, "gateway=%s\n", d.gatewayIP)
	_, _ = fmt.Fprintf(h, "image=%s\n", d.imageTag)
	_, _ = fmt.Fprintf(h, "mem=%s\n", d.config.MemoryLimit)
	_, _ = fmt.Fprintf(h, "cpu=%s\n", d.config.CPULimit)
	_, _ = fmt.Fprintf(h, "pids=%d\n", d.config.PIDsLimit)

	// Bindings — volume mounts passed to docker create.
	_, _ = fmt.Fprintf(h, "mount_mode=%s\n", cfg.DefaultMountMode)
	for _, b := range cfg.Bindings {
		_, _ = fmt.Fprintf(h, "bind=%s:%s:ro=%t:opt=%t\n", b.Source, b.Dest, b.ReadOnly, b.Optional)
	}

	// Tool bindings — derived from tools config, so hash the config inputs.
	toolKeys := make([]string, 0, len(cfg.ToolsConfig))
	for k := range cfg.ToolsConfig {
		toolKeys = append(toolKeys, k)
	}
	sort.Strings(toolKeys)
	for _, k := range toolKeys {
		_, _ = fmt.Fprintf(h, "tool=%s:%v\n", k, cfg.ToolsConfig[k])
	}

	// Environment variables — baked into docker create. The exec re-sends only
	// per-session tool variables (toolEnvArgs), which are not hashed either.
	envKeys := make([]string, 0, len(cfg.Environment))
	for k := range cfg.Environment {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		_, _ = fmt.Fprintf(h, "env=%s=%s\n", k, cfg.Environment[k])
	}
	// Names only: every exec re-sends the current values, so a rotated secret
	// needs no new container, but a removed one must leave the kept container.
	for _, k := range slices.Sorted(maps.Keys(cfg.SecretEnvVars)) {
		_, _ = fmt.Fprintf(h, "secretenv=%s\n", k)
	}

	// .env file hiding — bind /dev/null over .env files at creation time.
	envFiles := sandbox.FindEnvFiles(cfg.ProjectDir, 3)
	for _, f := range envFiles {
		_, _ = fmt.Fprintf(h, "envhide=%s\n", f)
	}
	_, _ = fmt.Fprintf(h, "configvisibility=%s\n", configVisibilityMount(cfg))

	// Tool mounts — the resolved mount strings, not just the config inputs that
	// feed them. A tool's destination or the set of files it copies in can
	// change while every other hashed input stays byte-identical: a devsandbox
	// upgrade that remaps a destination, or a host-side change that makes an
	// Optional source exist for the first time (git's sanitized ignore and
	// attributes copies appear only once the resolved global config names
	// them). Hashing the tool config alone left a kept container running with
	// mounts baked at the old paths, and a generated config key pointing at a
	// path nothing mounts resolves to nothing, silently.
	//
	// The tool environment is deliberately not hashed. The values that move are
	// the FromHost terminal identifiers (KITTY_WINDOW_ID, HERDR_PANE_ID,
	// ZELLIJ_PANE_ID, SSH_AUTH_SOCK), which differ per pane and would recreate
	// the container on every launch from a new window. The FromHost values that
	// do select state - CODEX_HOME, CLAUDE_CONFIG_DIR, PI_CODING_AGENT_DIR,
	// OPENCODE_CONFIG_DIR - each name the directory their tool binds, so a
	// change to one moves the mount set hashed here; everything else derives
	// from the home/sandbox paths and the tool config already hashed above.
	// A container kept from before the socket directories left the sandbox
	// home has no mount for them, and would never see a new session's sockets.
	_, _ = fmt.Fprintf(h, "rundir=%s\n", d.runDirMount(cfg))

	toolMounts, _, overlayManifest := d.getToolBindings(cfg)
	for _, m := range toolMounts {
		_, _ = fmt.Fprintf(h, "toolmount=%s\n", m)
		if digest, ok := generatedMountDigest(m, tools.GeneratedDir(cfg.SandboxHome)); ok {
			_, _ = fmt.Fprintf(h, "toolfile=%s\n", digest)
		}
	}

	// Changing the manifest path must recreate kept containers bound to the old file.
	if len(overlayManifest.Overlays) > 0 || len(overlayManifest.Seeds) > 0 {
		_, _ = fmt.Fprintf(h, "manifest=%s\n", filepath.Join(cfg.SandboxRoot, overlayManifestFileName))
	}
	for _, entry := range overlayManifest.Overlays {
		_, _ = fmt.Fprintf(h, "overlay=%s:%s\n", entry.Path, entry.Type)
	}
	for _, seed := range overlayManifest.Seeds {
		_, _ = fmt.Fprintf(h, "seed=%s\n", seed.Name)
	}

	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}

// generatedMountDigest returns a content digest for a tool mount whose source
// is a file devsandbox generated under generatedDir (tools.GeneratedDir), and
// false for every other mount.
//
// The mount string alone does not cover these. The git tool rewrites
// .gitconfig.safe, .gitignore.safe, .gitattributes.safe and .git-config.safe on
// every launch and writes them with a rename, so a host identity or ignore-rule
// change produces a *new inode* behind an unchanged path. Docker binds the file
// at container creation and pins the inode it had then, so a kept container
// whose mount set is byte-identical keeps serving the bytes it was created
// with - the sandbox's git identity silently stays at whatever the host had
// when the container was first made. Hashing the bytes makes that a config
// change like any other, so the container is recreated.
//
// Only sources under generatedDir are read, because those are the files
// devsandbox itself produced from host state during this launch, and all of
// them are small. A host file bound directly is left alone: it is the user's
// own, an in-place rewrite is visible through the bind mount already, and
// hashing them would recreate the container on any unrelated dotfile edit.
func generatedMountDigest(mount, generatedDir string) (string, bool) {
	if generatedDir == "" {
		return "", false
	}
	// Same split Docker itself applies to a -v argument: everything up to the
	// first colon is the host source.
	src, _, ok := strings.Cut(mount, ":")
	if !ok || !strings.HasPrefix(src, generatedDir+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(src)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(src)
	if err != nil {
		// An unreadable generated file is a state change in its own right, and
		// must not hash the same as any content it could have held.
		return "unreadable", true
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), true
}

// getContainerConfigHash reads the config hash label from an existing container.
// The error is set only when the engine did not answer.
func (d *DockerIsolator) getContainerConfigHash(ctx context.Context, name string) (string, error) {
	output, err := d.runEngine(ctx, (*exec.Cmd).Output, "inspect", "--format",
		fmt.Sprintf("{{index .Config.Labels %q}}", LabelConfigHash), name)
	if endedEarly(err) {
		return "", fmt.Errorf("check the settings of container %s: %w", name, err)
	}
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(string(output)), nil
}

// replaceContainer removes the kept container so that this launch can create its
// own, and refuses while a session uses it: joining it instead would run this
// launch without the settings it asked for. The caller must hold the gate. A
// stopped container is checked too, because a session that is between two execs
// addresses it by name and would end up in the replacement.
func (d *DockerIsolator) replaceContainer(ctx context.Context, homeDir, name string) error {
	inUse, err := d.containerInUse(ctx, homeDir, name)
	if inUse {
		return d.containerInUseError(name)
	}
	if err == nil {
		err = d.removeContainer(ctx, name)
	}
	if err == nil || endedEarly(err) {
		return err
	}
	// Someone else can have removed it since this launch looked.
	if exists, _, stateErr := d.getContainerState(ctx, name); stateErr == nil && !exists {
		return nil
	}
	return err
}

// containerInUse reports whether a session uses the container.
func (d *DockerIsolator) containerInUse(ctx context.Context, homeDir, name string) (bool, error) {
	locks, err := sandbox.ContainerLocksFor(homeDir, name)
	if err != nil {
		return false, err
	}
	// Output, not CombinedOutput: the CLI prints warnings to stderr on success.
	return locks.InUse(func(args ...string) ([]byte, error) {
		return d.runEngine(ctx, (*exec.Cmd).Output, args...)
	})
}

// containerInUseError names the settings that differ between launches on their
// own, because the user usually changed nothing.
func (d *DockerIsolator) containerInUseError(name string) error {
	return fmt.Errorf(
		"container %q must be recreated for this launch, but another session uses it\n"+
			"Its settings can differ without a config change: in proxy mode each session has its own proxy port, "+
			"and on Linux each launch from herdr has its own socket\n"+
			"Exit the other session first. If no other session is open, remove the container:\n  %s rm -f %s\n"+
			"keep_container = false in [sandbox.docker] starts a separate container, but it shares the sandbox home: "+
			"its start discards changes that the open session made to tool configuration",
		name, d.engine.binary, name,
	)
}

// removeContainer stops and removes a container by name.
func (d *DockerIsolator) removeContainer(ctx context.Context, name string) error {
	if out, err := d.runEngine(ctx, (*exec.Cmd).CombinedOutput, "rm", "-f", name); err != nil {
		return fmt.Errorf("remove container %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// buildLabels returns Docker label arguments for a container/volume.
func (d *DockerIsolator) buildLabels(projectDir string, extraLabels ...string) []string {
	projectName := filepath.Base(projectDir)
	labels := []string{
		"--label", LabelDevsandbox + "=true",
		"--label", LabelProjectDir + "=" + projectDir,
		"--label", LabelProjectName + "=" + projectName,
		"--label", LabelCreatedAt + "=" + time.Now().Format(time.RFC3339),
	}
	if d.networkName != "" {
		labels = append(labels, "--label", LabelNetworkName+"="+d.networkName)
	}
	labels = append(labels, extraLabels...)
	return labels
}
