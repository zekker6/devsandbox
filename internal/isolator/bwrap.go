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
	"sync"

	"devsandbox/internal/bwrap"
	"devsandbox/internal/cgroups"
	"devsandbox/internal/egress"
	"devsandbox/internal/embed"
	"devsandbox/internal/logging"
	"devsandbox/internal/network"
	"devsandbox/internal/notice"
	"devsandbox/internal/proxy"
	"devsandbox/internal/sandbox"
)

// BwrapConfig contains bwrap-specific settings.
type BwrapConfig struct {
	// Limits are the sandbox resource caps. A zero value means unlimited, which
	// is the bwrap default: limits are opt-in.
	Limits cgroups.Limits
}

// BwrapIsolator implements Isolator using bubblewrap.
type BwrapIsolator struct {
	config BwrapConfig
}

// NewBwrapIsolator creates a new bwrap isolator.
func NewBwrapIsolator(cfg BwrapConfig) *BwrapIsolator {
	return &BwrapIsolator{config: cfg}
}

// Name returns the backend name.
func (b *BwrapIsolator) Name() Backend {
	return BackendBwrap
}

// Available checks if bwrap is available (embedded or system-installed).
func (b *BwrapIsolator) Available() error {
	_, err := embed.BwrapPath()
	if err != nil {
		return errors.New("bubblewrap (bwrap) is not available\n" +
			"Embedded binary extraction failed and system binary not found.\n" +
			"Install with:\n" +
			"  Arch:   pacman -S bubblewrap\n" +
			"  Debian: apt install bubblewrap\n" +
			"  Fedora: dnf install bubblewrap\n\n" +
			"Or use Docker backend: devsandbox --isolation=docker")
	}
	return nil
}

// IsolationType returns the sandbox isolation type for metadata.
func (b *BwrapIsolator) IsolationType() sandbox.IsolationType {
	return sandbox.IsolationBwrap
}

// Preflight verifies the configured resource limits can actually be enforced,
// so a limit that would be silently ignored aborts the run before any mount or
// namespace setup happens. It is otherwise a no-op: concurrent same-project
// sessions are supported via per-session overlay dirs, not refused, so there is
// no launch-time conflict to detect.
func (b *BwrapIsolator) Preflight(_ context.Context, _ string) error {
	return cgroups.Preflight(b.config.Limits)
}

// PrepareNetwork is a no-op for bwrap. Network setup (pasta) is handled inside Run().
func (b *BwrapIsolator) PrepareNetwork(_ context.Context, _ string) (*NetworkInfo, error) {
	return nil, nil
}

// Run executes the full bwrap sandbox lifecycle.
func (b *BwrapIsolator) Run(ctx context.Context, cfg *RunConfig) error {
	if err := bwrap.CheckInstalled(); err != nil {
		return err
	}

	sandboxCfg := cfg.SandboxCfg

	// Set up structured logging. Under SandboxRoot: SandboxHome is bound
	// read-write into the sandbox, so a host-written log there is on a path
	// sandboxed code can replace.
	logDir := filepath.Join(sandboxCfg.SandboxRoot, proxy.LogBaseDirName, proxy.InternalLogDirName)
	sandboxLogger := cfg.SandboxLogger
	if sandboxLogger == nil {
		sandboxLogger, _ = logging.NewErrorLogger(filepath.Join(logDir, "sandbox.log"))
	}

	sandboxCfg.Logger = logging.NewComponentLogger("builder", sandboxLogger, cfg.LogDispatcher)
	if sandboxCfg.MountsConfig != nil {
		sandboxCfg.MountsConfig.SetLogger(logging.NewComponentLogger("mounts", sandboxLogger, cfg.LogDispatcher))
	}

	// Handle proxy mode — detect pasta for network isolation
	var netProvider network.Provider
	if sandboxCfg.ProxyEnabled {
		var err error
		netProvider, err = network.SelectProvider()
		if err != nil {
			return fmt.Errorf("proxy mode requires pasta: %w\nRun 'devsandbox doctor' for installation instructions", err)
		}

		sandboxCfg.NetworkIsolated = netProvider.NetworkIsolated()
		sandboxCfg.ProxyPort = cfg.ProxyPort
		sandboxCfg.ProxyAuthToken = cfg.ProxyAuthToken
		sandboxCfg.GatewayIP = netProvider.GatewayIP()
		sandboxCfg.ProxyCAPath = cfg.ProxyCAPath
	}

	var awaitEgress func() egressPreflight
	if sandboxCfg.ProxyEnabled {
		awaitEgress = startEgressPreflight(cfg)
	}

	// Build sandbox arguments
	stopBuilder := cfg.StartupTimer.Phase("builder")
	builder := sandbox.NewBuilder(sandboxCfg)
	builder.AddBaseArgs()
	builder.AddSystemBindings()
	builder.AddNetworkBindings()
	builder.AddLocaleBindings()
	builder.AddCABindings()
	builder.AddCustomMounts()
	builder.AddSandboxHome()
	builder.AddHomeCustomMounts()
	builder.AddProjectBindings()
	builder.AddTools()
	builder.SuppressSSHAgent()
	builder.AddProxyCACertificate()
	builder.AddEnvironment()
	stopBuilder()

	// Wait here even when the builder failed, so no probe namespace outlives
	// the launch.
	if awaitEgress != nil {
		awaitEgress()
	}

	if err := builder.Err(); err != nil {
		return fmt.Errorf("failed to build sandbox: %w", err)
	}

	bwrapArgs := builder.Build()
	secretArgs := builder.SecretArgs()
	shellCmd := sandbox.BuildShellCommand(sandboxCfg, cfg.Command)

	if err := b.debugArgs(bwrapArgs, secretArgs, shellCmd); err != nil {
		return err
	}

	// Validate port forwarding requirements
	if cfg.AppCfg.PortForwarding.IsEnabled() && len(cfg.AppCfg.PortForwarding.Rules) > 0 {
		if !sandboxCfg.NetworkIsolated {
			return fmt.Errorf("port forwarding requires network isolation (pasta), but network is not isolated; " +
				"without network isolation, the sandbox already has direct network access to the host; " +
				"either enable proxy mode (--proxy) or remove port_forwarding configuration")
		}
	}

	// Build port forwarding args for pasta
	var portForwardArgs []string
	if cfg.AppCfg.PortForwarding.IsEnabled() {
		portForwardArgs = sandbox.BuildPastaPortArgs(cfg.AppCfg.PortForwarding.Rules)
	}

	return b.launch(cfg, bwrapArgs, secretArgs, shellCmd, portForwardArgs, awaitEgress)
}

// egressPreflight is the outcome of preflightEgressLockdown for one launch.
type egressPreflight struct {
	lockdown egress.Lockdown
	tools    egress.Tools
	err      error
}

// startEgressPreflight starts the egress preflight in the background and
// returns a function that waits for its outcome; calling it again returns the
// same outcome. Run starts it before the builder so the probe overlaps argument
// assembly. The lockdown is described here, on the caller's goroutine, because
// it reads cfg fields the builder may touch.
func startEgressPreflight(cfg *RunConfig) func() egressPreflight {
	lockdown := egressLockdown(cfg)
	done := make(chan egressPreflight, 1)
	go func() {
		stop := cfg.StartupTimer.Phase("egress_preflight")
		tools, err := preflightEgressLockdown(lockdown)
		stop()
		done <- egressPreflight{lockdown: lockdown, tools: tools, err: err}
	}()
	return sync.OnceValue(func() egressPreflight { return <-done })
}

// debugArgs wraps an argv-less bwrap to show the same scope prefix as the launch.
func (b *BwrapIsolator) debugArgs(bwrapArgs, secretArgs, shellCmd []string) error {
	if os.Getenv("DEVSANDBOX_DEBUG") == "" {
		return nil
	}
	launcher, prefix, err := cgroups.Wrap(b.config.Limits, "bwrap", nil)
	if err != nil {
		return fmt.Errorf("failed to apply resource limits: %w", err)
	}
	var sb strings.Builder
	sb.WriteString("=== Sandbox Debug ===\n")
	fmt.Fprintf(&sb, "%s \\\n", launcher)
	for _, arg := range slices.Concat(prefix, bwrapArgs) {
		fmt.Fprintf(&sb, "    %s \\\n", arg)
	}
	if len(secretArgs) > 0 {
		sb.WriteString("    [private arguments omitted]\n")
	}
	fmt.Fprintf(&sb, "    -- %v\n", shellCmd)
	sb.WriteString("===================")
	notice.Info("%s", sb.String())
	return nil
}

// bwrapLaunchers holds the two bwrap entry points the dispatch chooses between.
// They are indirected so a test can observe what each one is handed: the
// configured limits reach the sandbox through these arguments and through nothing
// else, so an argument that silently stopped carrying them would otherwise leave
// every check in this package - and in internal/bwrap - green.
type bwrapLaunchers struct {
	startWithPasta func(cgroups.Limits, []string, []string, []string, []string, egress.Lockdown, egress.Tools) (*bwrap.SandboxProcess, error)
	execRun        func(cgroups.Limits, []string, []string, func(pid int)) error
}

// launchers is process-global and swapped by tests, so those tests must not call
// t.Parallel().
var launchers = bwrapLaunchers{
	startWithPasta: bwrap.StartWithPasta,
	execRun:        bwrap.ExecRun,
}

// launch runs the sandbox through the bwrap entry point cfg selects. Every
// launch path funnels through here, so there is exactly one place a configured
// limit could fail to reach the sandbox.
//
// Both paths keep this process alive as the sandbox's parent. Replacing it with
// bwrap outright - which the plain path used to do via syscall.Exec - leaves
// nothing host-side to notice that the sandbox was OOM-killed, and a sandbox that
// dies without a trace is exactly what the monitoring here exists to end.
//
// awaitEgress is the preflight Run started with startEgressPreflight; it is nil
// outside proxy mode.
func (b *BwrapIsolator) launch(cfg *RunConfig, bwrapArgs, secretArgs, shellCmd, portForwardArgs []string, awaitEgress func() egressPreflight) error {
	if cfg.SandboxCfg.ProxyEnabled {
		if awaitEgress == nil {
			return errors.New("proxy mode launch without an egress preflight")
		}
		return b.launchWithEgress(cfg, bwrapArgs, secretArgs, shellCmd, portForwardArgs, awaitEgress())
	}
	return b.launchPlain(cfg, bwrapArgs, secretArgs, shellCmd)
}

func (b *BwrapIsolator) launchWithEgress(cfg *RunConfig, bwrapArgs, secretArgs, shellCmd, portForwardArgs []string, pf egressPreflight) error {
	if pf.err != nil {
		return pf.err
	}
	lockdown, tools := pf.lockdown, pf.tools
	// The wrapper prologue creates this file immediately before it execs the
	// workload, which is what lets asLockdownOrCommandExit tell an aborted
	// lockdown from a workload that exits with the same status. It lives
	// where the sandbox cannot write, and is removed when the launch returns.
	readyDir, err := egressMarkerDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(readyDir) }()
	lockdown.ReadyFile = filepath.Join(readyDir, "applied")

	stopPastaStart := cfg.StartupTimer.Phase("pasta_start")
	proc, err := launchers.startWithPasta(b.config.Limits, bwrapArgs, secretArgs, shellCmd, portForwardArgs, lockdown, tools)
	stopPastaStart()
	cfg.StartupTimer.FlushToInfo()
	if err != nil {
		// A lockdown that aborted before the sandbox PID was observable
		// surfaces here as the wrapper's exit status rather than as a start
		// failure, so it goes through the same mapping as an abort seen by
		// Wait.
		return asLockdownOrCommandExit(err, lockdown.ReadyFile)
	}
	if cfg.OnSandboxStart != nil {
		cfg.OnSandboxStart(proc.NamespacePID, proc.NamespacePath())
	}
	monitor := startOOMMonitor(cfg, b.config.Limits, proc.Pid())
	waitErr := proc.Wait()
	monitor.finish(waitErr)
	return asLockdownOrCommandExit(waitErr, lockdown.ReadyFile)
}

func (b *BwrapIsolator) launchPlain(cfg *RunConfig, bwrapArgs, secretArgs, shellCmd []string) error {
	// Only the pasta path has a wrapper to hand bwrap a private argument file,
	// and only proxy mode produces private arguments. Refuse rather than let
	// the credential fall back onto the command line.
	if len(secretArgs) > 0 {
		return errors.New("private bwrap arguments are only supported on the proxy launch path")
	}

	cfg.StartupTimer.FlushToInfo()

	var monitor *oomMonitor
	waitErr := launchers.execRun(b.config.Limits, bwrapArgs, shellCmd, func(pid int) {
		monitor = startOOMMonitor(cfg, b.config.Limits, pid)
	})
	monitor.finish(waitErr)
	return asCommandExit(waitErr)
}

// egressMarkerDir creates the host directory the lockdown marker is written in,
// under egress.MarkerRoot: $XDG_STATE_HOME/devsandbox/egress, falling back to
// ~/.local/state/devsandbox/egress, the way every other host-owned record in
// this project is rooted - and deliberately not $TMPDIR, for the reason
// MarkerRoot gives.
//
// The launch removes its own marker when it returns, but a kill skips that, so
// the root is swept first: a marker whose recorded pid is dead, or one from
// before markers recorded a pid that is old enough for no launch to be using
// it, is removed. The sweep is best effort. A launch must never fail because
// an old marker could not be removed, so a failure is reported and the launch
// goes on with its own fresh marker.
//
// Alert, not Info: a cleanup that did not run is something the user has to act
// on, and this runs in PhaseRunning, where an ordinary warning is diverted to
// the log file. It cannot gate the launch on the warning prompt either -
// confirmWarningsStdio has already run by the time Run is called.
func egressMarkerDir() (string, error) {
	// The home is only needed when XDG_STATE_HOME is unset, which is the same
	// guard wrapperLogPath uses. Demanding it either way fails a launch that
	// has a perfectly good state root.
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("XDG_STATE_HOME") == "" {
		return "", fmt.Errorf("resolve the home directory for the egress lockdown marker: %w", err)
	}
	root := egress.MarkerRoot(home)
	if _, err := egress.SweepMarkers(root); err != nil {
		notice.Alert("egress lockdown markers: not every stale entry under %s could be reclaimed: %v", root, err)
	}
	return egress.NewMarkerDir(root)
}

// egressLockdown describes the proxy-only egress restriction the pasta wrapper
// applies before it execs the workload. A non-proxy launch gets the zero value,
// which renders no lockdown and leaves the pasta invocation exactly as it was -
// the lockdown must never become a dependency of the default path.
func egressLockdown(cfg *RunConfig) egress.Lockdown {
	if !cfg.SandboxCfg.ProxyEnabled {
		return egress.Lockdown{}
	}
	return egress.Lockdown{
		Enabled:   true,
		Gateway:   cfg.SandboxCfg.GatewayIP,
		ProxyPort: cfg.SandboxCfg.ProxyPort,
		Forwards:  outboundForwards(cfg),
	}
}

// outboundForwards collects the ports pasta forwards out of the sandbox toward
// the host (-T/-U). Only outbound rules are relevant: the lockdown filters the
// OUTPUT hook, and an inbound forward is an arriving connection whose replies
// already match the established/related accept.
func outboundForwards(cfg *RunConfig) []egress.Forward {
	if cfg.AppCfg == nil || !cfg.AppCfg.PortForwarding.IsEnabled() {
		return nil
	}
	var forwards []egress.Forward
	for _, rule := range cfg.AppCfg.PortForwarding.Rules {
		if rule.Direction != "outbound" {
			continue
		}
		forwards = append(forwards, egress.Forward{Port: rule.HostPort, UDP: rule.Protocol == "udp"})
	}
	return forwards
}

// The two host-touching halves of the preflight, indirected so a test can drive
// both outcomes on any host: the check runs before every proxy launch, so a test
// that could not stub it would depend on whether the machine running it has
// netfilter.
var (
	resolveEgressTools  = func() (egress.Tools, error) { return egress.ResolveTools(exec.LookPath) }
	probeEgressLockdown = egress.ProbeCached
)

// ErrEgressPreflight reports that proxy mode was requested on a host that cannot
// apply the egress lockdown. Without the preflight the same host still fails -
// the wrapper script aborts - but only after pasta and bwrap have started, and
// the user sees an exit code where they should see a missing prerequisite.
var ErrEgressPreflight = errors.New("proxy mode needs an enforceable egress lockdown, and this host cannot apply one")

// preflightEgressLockdown verifies the lockdown is applicable before pasta and
// bwrap are started, and returns the resolved binaries for the launch to render.
// The proxy server and the CA are already up by this point - it is the sandbox,
// and with it the workload, that has not started yet. It
// applies the rule set in a throwaway namespace, so a missing binary, an
// unloadable netfilter module, or a refused rule is named here rather than
// surfacing as an opaque abort mid-launch. Returning the tools rather than
// letting the wrapper resolve its own is what makes "the same binaries the
// wrapper script will run" literally true: a second resolution could pick up a
// different PATH and run something the probe never verified. A launch with no
// lockdown - every non-proxy launch - skips it entirely and gets a zero Tools:
// the lockdown must not become a dependency of the default path.
func preflightEgressLockdown(l egress.Lockdown) (egress.Tools, error) {
	if !l.Enabled {
		return egress.Tools{}, nil
	}
	tools, err := resolveEgressTools()
	if err != nil {
		return egress.Tools{}, preflightError(err)
	}
	if err := probeEgressLockdown(tools, l); err != nil {
		return egress.Tools{}, preflightError(err)
	}
	return tools, nil
}

// preflightError attaches the remediation to whatever the preflight found. The
// underlying error already names which piece is missing - the binary, the
// namespace, or the rule application - so this only adds what to do about it.
func preflightError(err error) error {
	return fmt.Errorf("%w: %w\n\n%s\nRun 'devsandbox doctor' and see the 'proxy: firewall' row", ErrEgressPreflight, err, egress.CheckHint)
}

// ErrEgressLockdown reports that the egress lockdown aborted the launch from
// inside the pasta wrapper. The workload never started on this path.
var ErrEgressLockdown = errors.New("the proxy-only egress lockdown could not be applied inside the sandbox network namespace, so the sandbox was never started")

// asLockdownOrCommandExit is asCommandExit for the pasta launch path. The
// wrapper script exits egress.LockdownExitCode when a lockdown step fails, and
// `sh` is pasta's sandbox child - so waitForSandboxChildPID has typically already
// returned and the abort arrives here, via Wait, carrying the same shape as a
// workload exit status. Mapping it back to a named error is what keeps an
// unapplied security control from being reported as if the sandboxed program had
// exited 78. The script writes its own diagnostic to stderr first, so the error
// points there rather than restating it.
//
// The status alone does not settle it, and readyFile is why this is not a guess.
// The script clears its EXIT trap before `exec "$@"`, so a workload that exits 78
// of its own accord reaches here with exactly the same status as an abort -
// while the marker exists only on the path that got as far as the exec. So a 78
// with the marker present is the workload's own status and propagates silently,
// like any other; a 78 without it is the lockdown, named. Getting this backwards
// is harmful in both directions: it either hides an unenforced security control
// behind a plausible exit code, or turns a normal command exit into a security
// error and replaces its status with 1.
func asLockdownOrCommandExit(err error, readyFile string) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == egress.LockdownExitCode && !egress.LockdownApplied(readyFile) {
		egress.InvalidateProbeCache()
		return fmt.Errorf("%w (see the 'devsandbox: egress lockdown:' message above): %w", ErrEgressLockdown, err)
	}
	return asCommandExit(err)
}

// Cleanup performs any post-sandbox cleanup.
// BwrapIsolator has no cleanup requirements.
func (b *BwrapIsolator) Cleanup() error {
	return nil
}
