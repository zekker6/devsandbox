package bwrap

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/egress"
	"devsandbox/internal/embed"
	"devsandbox/internal/network"
	"devsandbox/internal/procstate"
)

// wrapLimits places a launch inside a systemd transient scope carrying the
// sandbox resource limits, returning the program and its arguments unchanged
// when no limits are configured. It is a variable so the argv assembly tests
// stay deterministic on hosts without systemd-run installed.
var wrapLimits = cgroups.Wrap

func CheckInstalled() error {
	_, err := embed.BwrapPath()
	if err != nil {
		return fmt.Errorf("bubblewrap (bwrap) is not available: %w\nRun 'devsandbox doctor' for details", err)
	}
	return nil
}

// waitForSandboxChildPID polls /proc/<parentPID>/task/<parentPID>/children until
// it lists a child in a network namespace of its own, or the timeout elapses.
// Returns that child's PID (host-visible) or an error on timeout / unreadable
// procfs entry.
//
// The first child is not necessarily the sandbox: pasta clones a user namespace
// holder before it clones the sandbox child, kills it once it has joined the
// namespace and reaps it only later. Until then the holder is listed first,
// alive in the host netns or as a zombie with no netns entry, and recording its
// PID leaves the session pointing at a namespace that no longer exists.
func waitForSandboxChildPID(parentPID int, timeout time.Duration) (int, error) {
	if parentPID <= 0 {
		return 0, fmt.Errorf("invalid parent PID %d", parentPID)
	}

	host, err := procstate.NetNSOf("/proc/self/ns/net")
	if err != nil {
		return 0, fmt.Errorf("inspect own network namespace: %w", err)
	}
	netnsOf := func(pid int) (procstate.NetNS, error) {
		return procstate.NetNSOf(fmt.Sprintf("/proc/%d/ns/net", pid))
	}

	path := fmt.Sprintf("/proc/%d/task/%d/children", parentPID, parentPID)
	pollInterval := time.Millisecond
	const maxPollInterval = 10 * time.Millisecond
	nextSleep := func() {
		time.Sleep(pollInterval)
		if pollInterval < maxPollInterval {
			pollInterval = min(pollInterval*2, maxPollInterval)
		}
	}
	deadline := time.Now().Add(timeout)

	var lastReadErr error
	sawChild := false
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err != nil {
			lastReadErr = err
			nextSleep()
			continue
		}
		var children []int
		for field := range strings.FieldsSeq(string(data)) {
			pid, parseErr := strconv.Atoi(field)
			if parseErr == nil && pid > 0 {
				children = append(children, pid)
			}
		}
		sawChild = sawChild || len(children) > 0
		if pid := sandboxChild(children, host, netnsOf); pid != 0 {
			return pid, nil
		}
		// A process that died before forking still has a children file, and it
		// reads empty - identical to one that has not forked yet. Without this
		// check a launcher that failed outright is waited out for the whole
		// budget and then reported as a missing sandbox PID, hiding the real
		// cause behind a timeout.
		if processExited(parentPID) {
			return 0, fmt.Errorf("process %d exited without a visible child; the sandbox either failed to start or finished before it could be observed", parentPID)
		}
		nextSleep()
	}

	if lastReadErr != nil {
		return 0, fmt.Errorf("read %s: %w", path, lastReadErr)
	}
	if sawChild {
		return 0, fmt.Errorf("no child of PID %d entered its own network namespace within %s", parentPID, timeout)
	}
	return 0, fmt.Errorf("no child of PID %d within %s", parentPID, timeout)
}

// sandboxChild returns the first of children whose network namespace exists
// and differs from host, or 0 when none qualifies yet. A child whose namespace
// cannot be read has exited (or is about to), so it is skipped, not trusted.
func sandboxChild(children []int, host procstate.NetNS, netnsOf func(int) (procstate.NetNS, error)) int {
	for _, pid := range children {
		ns, err := netnsOf(pid)
		if err == nil && ns != host {
			return pid
		}
	}
	return 0
}

// processExited reports whether pid has terminated. A process the caller has
// not reaped yet is a zombie, which still has a /proc entry, so the state field
// is what distinguishes it from one that is merely slow to fork.
func processExited(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// Field 2 is the executable name in parentheses and may itself contain
	// spaces and parentheses, so the state field is the first one after the
	// final ')'.
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 || i+2 >= len(data) {
		return false
	}
	switch data[i+2] {
	case 'Z', 'X', 'x':
		return true
	default:
		return false
	}
}

// pastaSupportsMapHostLoopback checks if the pasta binary at the given path
// supports --map-host-loopback. For embedded binaries, use embed.PastaHasMapHostLoopback instead.
func pastaSupportsMapHostLoopback(pastaPath string) bool {
	cmd := exec.Command(pastaPath, "--help")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(output), "--map-host-loopback")
}

// bwrapCmdline assembles bwrap's own arguments, excluding argv[0].
func bwrapCmdline(bwrapArgs, shellCmd []string) []string {
	args := make([]string, 0, len(bwrapArgs)+len(shellCmd)+1)
	args = append(args, bwrapArgs...)
	args = append(args, "--")
	args = append(args, shellCmd...)
	return args
}

// runInvocation returns the program and the arguments after argv[0], which
// exec.Command derives from the program path itself.
//
// secretArgsFile is the private argument file written by writeSecretArgs, or
// empty. With one, a shell opens it for bwrap the way the pasta wrapper does and
// then execs bwrap, so the PID stays the launched process' own.
func runInvocation(limits cgroups.Limits, bwrapPath string, bwrapArgs []string, secretArgsFile string, shellCmd []string) (string, []string, error) {
	if secretArgsFile == "" {
		return wrapLimits(limits, bwrapPath, bwrapCmdline(bwrapArgs, shellCmd))
	}
	rmPath, err := resolveSecretArgsRM(exec.LookPath)
	if err != nil {
		return "", nil, err
	}
	args := []string{"-c", secretArgsPrologue + `exec "$@"`, "_", secretArgsFile, rmPath, bwrapPath}
	args = append(args, bwrapCmdline(slices.Concat(bwrapArgs, []string{"--args", secretArgsFD}), shellCmd)...)
	return wrapLimits(limits, "/bin/sh", args)
}

// ExecRun runs bwrap with exec.Command, keeping this process alive as its parent.
//
// A parent has to survive the launch for anything host-side to observe the
// sandbox: background goroutines (ActiveTool proxies) need to keep running, and
// nothing can watch a sandbox for OOM kills - or report that it was killed - once
// devsandbox has replaced itself with bwrap.
//
// onStart is called with the launched process' PID once it is running and before
// it is waited on. It may be nil. The PID is the systemd scope wrapper's when
// limits are configured, which is the process whose cgroup the sandbox runs in.
//
// secretArgs are bwrap arguments that must not appear on any command line; see
// StartWithPasta. Pass nil when nothing is private.
func ExecRun(limits cgroups.Limits, bwrapArgs, secretArgs, shellCmd []string, onStart func(pid int)) error {
	bwrapPath, err := embed.BwrapPath()
	if err != nil {
		return fmt.Errorf("bwrap not available: %w", err)
	}

	secretArgsFile := ""
	if len(secretArgs) > 0 {
		secretArgsFile, err = writeSecretArgs(secretArgs)
		if err != nil {
			return err
		}
		defer removeSecretArgsFile(secretArgsFile)
	}

	prog, args, err := runInvocation(limits, bwrapPath, bwrapArgs, secretArgsFile, shellCmd)
	if err != nil {
		return err
	}

	cmd := exec.Command(prog, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()

	if err := cmd.Start(); err != nil {
		return err
	}

	// Stay out of the way of the sandbox's own signal handling. Go's default
	// handler would exit devsandbox on the terminal's SIGINT and leave bwrap
	// running in the foreground with no parent; forwarding instead means a signal
	// aimed at devsandbox alone still reaches the sandbox, which is what happened
	// for free while this path replaced the process with bwrap outright.
	stopForwarding := forwardSignals(cmd.Process)
	defer stopForwarding()

	if onStart != nil {
		onStart(cmd.Process.Pid)
	}
	return cmd.Wait()
}

// forwardSignals relays the termination signals a foreground supervisor is
// expected to pass on to the process it is waiting for. The returned function
// stops the relay.
//
// The sandbox usually receives the terminal's signals directly - it shares this
// process' group - so the relay matters for the signals aimed at devsandbox
// alone. Delivering one twice is harmless for all four.
func forwardSignals(p *os.Process) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)

	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-ch:
				_ = p.Signal(sig)
			case <-done:
				return
			}
		}
	}()

	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// SandboxProcess holds a running sandbox process started by StartWithPasta.
type SandboxProcess struct {
	Cmd          *exec.Cmd
	NamespacePID int // PID inside the sandbox network namespace
	// secretArgsFile is the file the wrapper hands bwrap through --args. The
	// wrapper unlinks it once opened; this copy of the path covers a wrapper
	// that died before reaching that line.
	secretArgsFile string
}

// NamespacePath returns the /proc path to the sandbox network namespace.
func (p *SandboxProcess) NamespacePath() string {
	return fmt.Sprintf("/proc/%d/ns/net", p.NamespacePID)
}

// Pid returns the PID of the process devsandbox started: pasta, or the systemd
// scope wrapper in front of it when limits are configured. That is the process
// whose cgroup the whole sandbox runs in, which is why it is not NamespacePID -
// pasta's first child sits in the same cgroup but is not what was launched. It is
// zero when there is no started process to name.
func (p *SandboxProcess) Pid() int {
	if p == nil || p.Cmd == nil || p.Cmd.Process == nil {
		return 0
	}
	return p.Cmd.Process.Pid
}

// Wait waits for the sandbox process to exit.
func (p *SandboxProcess) Wait() error {
	err := p.Cmd.Wait()
	removeSecretArgsFile(p.secretArgsFile)
	return err
}

// secretArgsFD is the descriptor the wrapper opens the private argument file
// on and names in bwrap's --args. 3 is the first free descriptor after the
// standard three; pasta closes every other inherited descriptor at startup,
// which is why the file is opened by the wrapper rather than passed down.
const secretArgsFD = "3"

// secretArgsPrologue is prepended to the script that execs bwrap when bwrap has
// private arguments. It opens the file named by the first positional argument
// on secretArgsFD, unlinks it using the absolute rm path in the second
// argument, and shifts both out so the wrapper sees `bwrap ...` as "$@". The read test
// fails with its own message: a bare `exec 3<` failure exits with the shell's
// wording and status, which names neither devsandbox nor the file.
const secretArgsPrologue = `[ -r "$1" ] || { echo "devsandbox: cannot read the private bwrap argument file $1" >&2; exit 1; }
exec 3<"$1"
"$2" -f -- "$1" || { echo "devsandbox: cannot remove the private bwrap argument file $1" >&2; exit 1; }
shift 2
`

func resolveSecretArgsRM(lookup func(string) (string, error)) (string, error) {
	// Do not look up bare rm in the launcher's PATH, which can include project bins.
	paths := []string{"/bin/rm", "/run/current-system/sw/bin/rm"}
	for _, path := range paths {
		if resolved, err := lookup(path); err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("cannot remove the private bwrap argument file: no executable rm at %s", strings.Join(paths, " or "))
}

// secretArgsMaxAge is when a private argument file is stale whatever its pid
// says: the wrapper reads and unlinks it before the sandbox starts.
const secretArgsMaxAge = 24 * time.Hour

// SecretArgsRoot returns the directory of the private argument files:
// $XDG_STATE_HOME/devsandbox/bwrap-args, or the same under ~/.local/state. It
// does not create it.
func SecretArgsRoot(homeDir string) string {
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = filepath.Join(homeDir, ".local", "state")
	}
	return filepath.Join(stateHome, "devsandbox", "bwrap-args")
}

// SweepSecretArgs removes the files under root that a killed launch left behind
// and reports how many. The name starts with the pid of the launch. A missing
// root is not an error.
func SweepSecretArgs(root string) (int, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the private bwrap argument directory: %w", err)
	}
	removed := 0
	var errs []error
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		owner, _, _ := strings.Cut(e.Name(), "-")
		pid, err := strconv.Atoi(owner)
		dead := err == nil && !procstate.Alive(pid)
		if !dead && time.Since(info.ModTime()) < secretArgsMaxAge {
			continue
		}
		if err := os.Remove(filepath.Join(root, e.Name())); err == nil {
			removed++
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// writeSecretArgs writes args NUL-separated - the form bwrap's --args reads -
// to a fresh 0600 file under the devsandbox state directory and returns its
// path. That directory is chosen for the same reason as the egress marker's:
// the sandbox repoints XDG_STATE_HOME at its synthetic home, and $TMPDIR may
// be a directory bound read-write into the sandbox, so neither a running
// session nor another local user can read or swap the file.
func writeSecretArgs(args []string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("XDG_STATE_HOME") == "" {
		return "", fmt.Errorf("resolve the home directory for the private bwrap arguments: %w", err)
	}
	dir := SecretArgsRoot(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the private bwrap argument directory %s: %w", dir, err)
	}
	if _, err := SweepSecretArgs(dir); err != nil {
		fmt.Fprintf(os.Stderr, "devsandbox: a private bwrap argument file of an earlier launch could not be removed: %v\n", err)
	}
	f, err := os.CreateTemp(dir, strconv.Itoa(os.Getpid())+"-*")
	if err != nil {
		return "", fmt.Errorf("create the private bwrap argument file: %w", err)
	}
	var b strings.Builder
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			_ = f.Close()
			removeSecretArgsFile(f.Name())
			return "", fmt.Errorf("private bwrap argument %q contains a NUL byte", arg)
		}
		b.WriteString(arg)
		b.WriteByte(0)
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		removeSecretArgsFile(f.Name())
		return "", fmt.Errorf("write the private bwrap argument file: %w", err)
	}
	if err := f.Close(); err != nil {
		removeSecretArgsFile(f.Name())
		return "", fmt.Errorf("write the private bwrap argument file: %w", err)
	}
	return f.Name(), nil
}

// removeSecretArgsFile unlinks path, tolerating the wrapper having done so
// first. An empty path means no file was written.
func removeSecretArgsFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "devsandbox: remove the private bwrap argument file %s: %v\n", path, err)
	}
}

// StartWithPasta starts bwrap inside pasta for network namespace isolation and
// returns immediately after the process is running. Call Wait() on the returned
// SandboxProcess to block until the sandbox exits.
//
// The portForwardArgs parameter accepts pasta port forwarding arguments (e.g., -t, -u, -T, -U).
// Pass nil if no port forwarding is needed.
//
// lockdown describes the proxy-only egress restriction. When it is enabled the
// wrapper script applies a deny-by-default lockdown before it execs the
// workload, and the launch aborts rather than starting the workload with egress
// open; a zero value leaves the namespace exactly as it was before.
//
// tools are the host binaries that lockdown renders into the wrapper script,
// resolved by the caller. They are passed in rather than resolved here so the
// binaries the caller's preflight proved usable are the exact ones the script
// runs; a second resolution could disagree with the one that was verified. They
// are unused when the lockdown is disabled.
//
// secretArgs are bwrap arguments that must not appear on any command line:
// pasta's argv carries the whole bwrap invocation for the life of the session
// and /proc/<pid>/cmdline is readable by every local user. They are written to
// a private file the wrapper opens for bwrap's --args, and applied after
// bwrapArgs. Pass nil when nothing is private.
func StartWithPasta(limits cgroups.Limits, bwrapArgs, secretArgs []string, shellCmd []string, portForwardArgs []string, lockdown egress.Lockdown, tools egress.Tools) (*SandboxProcess, error) {
	pastaPath, err := embed.PastaPath()
	if err != nil {
		return nil, fmt.Errorf("pasta not available (required for proxy mode): %w\nRun 'devsandbox doctor' for details", err)
	}

	bwrapPath, err := embed.BwrapPath()
	if err != nil {
		return nil, fmt.Errorf("bwrap not available: %w", err)
	}

	secretArgsFile := ""
	if len(secretArgs) > 0 {
		secretArgsFile, err = writeSecretArgs(secretArgs)
		if err != nil {
			return nil, err
		}
	}

	// Use --map-host-loopback if supported.
	// For embedded pasta, we know the version at build time.
	// For system pasta (fallback), check at runtime.
	supportsMapHostLoopback := embed.PastaHasMapHostLoopback
	if !embed.IsEmbedded(pastaPath) {
		supportsMapHostLoopback = pastaSupportsMapHostLoopback(pastaPath)
	}

	prog, args, err := pastaInvocation(limits, pastaPath, bwrapPath, bwrapArgs, secretArgsFile, shellCmd, portForwardArgs, supportsMapHostLoopback, lockdown, tools)
	if err != nil {
		removeSecretArgsFile(secretArgsFile)
		return nil, err
	}

	// Use exec.Command instead of syscall.Exec so the parent process stays alive.
	// This is necessary because we have a proxy server goroutine running.
	cmd := exec.Command(prog, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()

	if err := cmd.Start(); err != nil {
		removeSecretArgsFile(secretArgsFile)
		return nil, fmt.Errorf("failed to start pasta/bwrap: %w", err)
	}

	// Pasta creates a new PID namespace for its child, so `echo $$` inside the
	// wrapper would record PID 1 (namespace-local), not a host-visible PID.
	// Instead, find pasta's sandbox child via procfs - that PID is host-visible
	// and lives inside pasta's network namespace, which is exactly what callers
	// need for /proc/<pid>/ns/net and liveness checks.
	namespacePID, err := waitForSandboxChildPID(cmd.Process.Pid, pastaStartTimeout(limits))
	if err != nil {
		_ = cmd.Process.Kill()
		waitErr := cmd.Wait()
		removeSecretArgsFile(secretArgsFile)
		// A lockdown that aborts before the child is observable exits the wrapper
		// with LockdownExitCode, and that status is the only evidence of what
		// happened. Discarding it here reports an unapplied security control as a
		// PID-discovery timeout, so it is surfaced for the caller to map back to a
		// named lockdown error instead.
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) && ee.ExitCode() == egress.LockdownExitCode {
			return nil, waitErr
		}
		return nil, fmt.Errorf("locate sandbox PID under pasta: %w", err)
	}

	return &SandboxProcess{
		Cmd:            cmd,
		NamespacePID:   namespacePID,
		secretArgsFile: secretArgsFile,
	}, nil
}

// pastaInvocation returns the program and the arguments after argv[0] for the
// proxy launch path, where pasta is the outermost process and therefore the one
// the scope must contain.
func pastaInvocation(limits cgroups.Limits, pastaPath, bwrapPath string, bwrapArgs []string, secretArgsFile string, shellCmd, portForwardArgs []string, mapHostLoopback bool, lockdown egress.Lockdown, tools egress.Tools) (string, []string, error) {
	args, err := pastaCmdline(bwrapPath, bwrapArgs, secretArgsFile, shellCmd, portForwardArgs, mapHostLoopback, lockdown, tools)
	if err != nil {
		return "", nil, err
	}
	return wrapLimits(limits, pastaPath, args)
}

// Budgets for pasta to fork the sandbox process. A systemd transient scope adds
// a D-Bus round trip to the user manager before systemd-run execs pasta, so the
// limited path needs headroom the original budget - sized for pasta starting
// immediately - does not have.
const (
	pastaStartBudget       = 2 * time.Second
	pastaScopedStartBudget = 10 * time.Second
)

func pastaStartTimeout(limits cgroups.Limits) time.Duration {
	if limits.IsZero() {
		return pastaStartBudget
	}
	return pastaScopedStartBudget
}

// pastaCmdline assembles pasta's arguments, excluding argv[0]. A non-empty
// secretArgsFile is the private argument file written by writeSecretArgs: the
// wrapper gets secretArgsPrologue, the file, and the absolute rm path.
// bwrap gets `--args 3` after bwrapArgs so the file's entries apply last.
func pastaCmdline(bwrapPath string, bwrapArgs []string, secretArgsFile string, shellCmd, portForwardArgs []string, mapHostLoopback bool, lockdown egress.Lockdown, tools egress.Tools) ([]string, error) {
	// Build pasta command with network isolation:
	// pasta --config-net [-4] [--map-host-loopback 10.0.2.2] -f -- sh -c '...' _ [argsfile] bwrap [args] [--args 3] -- shell
	//
	// --config-net: Configure tap interface in namespace (required for network to work)
	// -4: IPv4 only, emitted with the lockdown (see below)
	// --map-host-loopback 10.0.2.2: Map 10.0.2.2 to host's 127.0.0.1 (for proxy access)
	//   Note: This option is not available in older pasta versions (pre-2023)
	// -f: Run in foreground (pasta exits when child exits)
	wrapperScript, err := pastaWrapperScript(lockdown, tools)
	if err != nil {
		return nil, err
	}

	// The lockdown's only egress accept points at the gateway, and the gateway is
	// reachable only because --map-host-loopback maps it to the host's loopback.
	// A pasta too old for that option would therefore leave the sandbox with no
	// default route, a DROP policy, and one accept for an address that maps to
	// nothing - every connection, the proxy's included, hanging until it times
	// out with nothing said about why. Refuse instead, naming the missing
	// prerequisite. Only proxy mode gains this dependency; a non-proxy launch
	// still runs on such a pasta exactly as before.
	if lockdown.Enabled && !mapHostLoopback {
		return nil, fmt.Errorf("proxy mode needs a pasta that supports --map-host-loopback, and this one does not: "+
			"without it nothing maps the proxy gateway %s, so the egress lockdown would leave the sandbox unable to "+
			"reach anything at all\nUse the embedded pasta (remove 'use_embedded = false') or upgrade passt", lockdown.Gateway)
	}

	args := make([]string, 0, len(bwrapArgs)+len(shellCmd)+len(portForwardArgs)+16)
	args = append(args, "--config-net") // Configure network interface

	if lockdown.Enabled {
		// IPv4 only, matching internal/isolator/docker.go's krun invocation. The
		// lockdown's ruleset is IPv4 (the proxy gateway is 10.0.2.2, so every
		// permitted flow is), and `ip route del default` is IPv4-only too. On a
		// dual-stack host pasta would otherwise configure IPv6 in the namespace
		// and leave a second family for which nothing is filtered and no route is
		// removed - an IPv4-only ruleset with an IPv6-capable namespace enforces
		// nothing. Removing the family is what keeps the two in sync.
		args = append(args, "-4")
	}

	if mapHostLoopback {
		// With a lockdown, map the address the rules were built from rather than
		// the package constant. The two agree today because the only network
		// provider is pasta, but nothing enforces that, and a disagreement would
		// map the host loopback at one address while the firewall permitted only
		// another - the same total, undiagnosed egress loss the guard above
		// refuses, arriving silently instead.
		gateway := network.PastaGatewayIP
		if lockdown.Enabled {
			gateway = lockdown.Gateway
		}
		args = append(args, "--map-host-loopback", gateway)
	}

	// Add port forwarding arguments
	args = append(args, portForwardArgs...)

	if lockdown.Enabled {
		// Turn off pasta's automatic namespace->init forwarding for every protocol
		// the rules above did not already pin. Left at its `auto` default it binds
		// each host-listening port inside the namespace on loopback, where the
		// firewall's mandatory `oif lo accept` waves it through - so the host's own
		// 127.0.0.1 services would stay directly reachable from the sandbox while
		// every other direct destination was refused.
		args = append(args, egress.NoAutoForwardArgs(portForwardArgs)...)
	}

	args = append(args, "-f") // Foreground mode
	args = append(args, "--")
	var rmPath string
	if secretArgsFile != "" {
		rmPath, err = resolveSecretArgsRM(exec.LookPath)
		if err != nil {
			return nil, err
		}
		wrapperScript = secretArgsPrologue + wrapperScript
	}
	args = append(args, "sh", "-c", wrapperScript, "_") // Wrapper to capture PID and delete default route
	if secretArgsFile != "" {
		args = append(args, secretArgsFile, rmPath)
	}
	args = append(args, bwrapPath)
	args = append(args, bwrapArgs...)
	if secretArgsFile != "" {
		args = append(args, "--args", secretArgsFD)
	}
	args = append(args, "--")
	args = append(args, shellCmd...)

	return args, nil
}

// pastaWrapperScript returns the shell prologue pasta runs before it execs
// bwrap. With a lockdown it is the fail-closed egress prologue: the wrapper runs
// as root in pasta's user namespace, holding CAP_NET_ADMIN over the netns,
// before the workload exists - so there is no window in which sandboxed code
// runs with egress open, and any failing step aborts instead of exec'ing.
//
// Without one (a non-proxy launch) it is the historical best-effort route
// surgery, unchanged: the ip calls discard errors and the exec is unconditional.
// That path has no proxy to steer traffic to, so nothing about it changes here.
func pastaWrapperScript(lockdown egress.Lockdown, tools egress.Tools) (string, error) {
	if !lockdown.Enabled {
		return fmt.Sprintf(`
		dev=$(ip -o route show default | awk '{print $5}')
		ip route add %s/32 dev "$dev" 2>/dev/null
		ip route del default 2>/dev/null
		exec "$@"
	`, network.PastaGatewayIP), nil
	}

	script, err := egress.Script(tools, lockdown)
	if err != nil {
		return "", fmt.Errorf("render the egress lockdown: %w", err)
	}
	return script, nil
}

// ExecWithPasta wraps bwrap execution inside pasta for network namespace isolation.
// This creates an isolated network namespace whose only interface is pasta's tap
// device. With a lockdown, StartWithPasta additionally applies a deny-by-default
// egress restriction inside that namespace before the workload starts, so the
// only reachable destination is the proxy port on the gateway.
//
// It returns the wrapper's exit error as-is, which for a lockdown launch is
// ambiguous: an abort and a workload that exits egress.LockdownExitCode look
// identical here. A caller that needs to tell them apart must check
// lockdown.ReadyFile with egress.LockdownApplied, as internal/isolator does.
//
// The portForwardArgs parameter accepts pasta port forwarding arguments (e.g., -t, -u, -T, -U).
// Pass nil if no port forwarding is needed.
//
// Unlike the regular Exec function, this uses exec.Command instead of syscall.Exec
// so that the calling process (and its proxy server goroutine) stays alive.
func ExecWithPasta(limits cgroups.Limits, bwrapArgs, secretArgs []string, shellCmd []string, portForwardArgs []string, lockdown egress.Lockdown, tools egress.Tools) error {
	proc, err := StartWithPasta(limits, bwrapArgs, secretArgs, shellCmd, portForwardArgs, lockdown, tools)
	if err != nil {
		return err
	}
	return proc.Wait()
}
