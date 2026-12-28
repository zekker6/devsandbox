package tools

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

func init() {
	Register(&Portal{})
}

// Portal provides XDG Desktop Portal notifications via xdg-dbus-proxy.
// It launches a filtered D-Bus proxy that exposes the portal's Notification
// interface to the sandbox and nothing else on the session bus.
type Portal struct {
	notifications bool
	xdgRuntime    string // XDG_RUNTIME_DIR value (from host env or /run/user/<uid>)
	logger        ErrorLogger
	proxyCmd      *exec.Cmd
	proxyDir      string // host directory holding the proxy socket
	proxySocket   string // path to the proxy socket file
}

func (p *Portal) Name() string              { return "portal" }
func (p *Portal) Description() string       { return "XDG Desktop Portal (notifications)" }
func (p *Portal) ShellInit(_ string) string { return "" }

// Available checks if xdg-dbus-proxy binary and a D-Bus session bus exist.
func (p *Portal) Available(homeDir string) bool {
	if _, err := exec.LookPath("xdg-dbus-proxy"); err != nil {
		return false
	}
	addr := dbusSessionBusAddress()
	if addr == "" {
		return false
	}
	socketPath := dbusSocketPath(addr)
	if socketPath == "" {
		return false
	}
	_, err := os.Stat(socketPath)
	return err == nil
}

// Configure applies portal-specific settings.
// Default: notifications=true.
// portalConfig is the [tools.portal] section.
type portalConfig struct {
	MountModeConfig
	Notifications bool `toml:"notifications"`
}

// ConfigType implements ToolWithConfigType.
func (p *Portal) ConfigType() reflect.Type { return reflect.TypeFor[portalConfig]() }

func (p *Portal) Configure(globalCfg GlobalConfig, toolCfg map[string]any) {
	p.xdgRuntime = os.Getenv("XDG_RUNTIME_DIR")
	if p.xdgRuntime == "" {
		p.xdgRuntime = fmt.Sprintf("/run/user/%d", os.Getuid())
	}

	cfg := portalConfig{Notifications: true}
	decodeConfig(p.Name(), toolCfg, &cfg)
	p.notifications = cfg.Notifications
}

// SetLogger sets the logger for portal proxy errors.
// Implements ToolWithLogger.
func (p *Portal) SetLogger(logger ErrorLogger) {
	p.logger = logger
}

// proxySocketDir returns the host directory for the proxy socket.
// It is private to this process so that a concurrent session for the same
// project cannot unlink a live socket. Its own subdirectory keeps the other
// tools' sockets out of the read-only bind published at XDG_RUNTIME_DIR.
func (p *Portal) proxySocketDir(sandboxHome string) string {
	return filepath.Join(HostRunDir(sandboxHome), "dbus")
}

const (
	// Every portal interface is served by this one bus name at this one object,
	// so the name cannot be what separates notifications from the rest.
	portalBusName     = "org.freedesktop.portal.Desktop"
	portalObjectPath  = "/org/freedesktop/portal/desktop"
	portalNotifyIface = "org.freedesktop.portal.Notification"
)

// buildProxyArgs constructs xdg-dbus-proxy arguments.
//
// The rules name methods, never `--talk`. TALK on the portal's bus name is the
// whole portal API - OpenURI, Screenshot, ScreenCast, RemoteDesktop, Background,
// FileChooser - and the portal sees the proxy, a host process, as the caller, so
// it treats those requests as coming from an unsandboxed application. OpenURI
// alone is a way around the egress filter.
//
// Properties.Get and GetAll are here because libnotify reads the interface
// version before it will use the portal. xdg-dbus-proxy cannot filter on a
// call's arguments, so they also return the properties of the other portal
// interfaces: version numbers and capability flags, nothing a call can act on.
func (p *Portal) buildProxyArgs(busAddr, socketPath string) []string {
	args := []string{busAddr, socketPath, "--filter"}
	if !p.notifications {
		return args
	}
	rule := func(method string) string {
		return portalBusName + "=" + method + "@" + portalObjectPath
	}
	return append(args,
		"--call="+rule(portalNotifyIface+".*"),
		"--call="+rule("org.freedesktop.DBus.Properties.Get"),
		"--call="+rule("org.freedesktop.DBus.Properties.GetAll"),
		// ActionInvoked, when the user clicks a notification button.
		"--broadcast="+rule(portalNotifyIface+".*"),
	)
}

// Start launches xdg-dbus-proxy as a background process.
func (p *Portal) Start(ctx context.Context, homeDir, sandboxHome string) error {
	if !p.notifications {
		return nil
	}

	busAddr := dbusSessionBusAddress()
	if busAddr == "" {
		return fmt.Errorf("portal: DBUS_SESSION_BUS_ADDRESS not set")
	}

	// Create proxy socket directory on host
	proxyDir := p.proxySocketDir(sandboxHome)
	if err := os.MkdirAll(proxyDir, 0o700); err != nil {
		return fmt.Errorf("portal: create proxy socket dir: %w", err)
	}

	p.proxyDir = proxyDir
	p.proxySocket = filepath.Join(proxyDir, "bus")

	// xdg-dbus-proxy reports an unbindable socket only by never creating it,
	// which would surface here as an opaque timeout.
	if err := checkSocketPath(p.proxySocket); err != nil {
		return fmt.Errorf("portal: %w", err)
	}

	// Remove stale socket left by an earlier run that held this PID.
	_ = os.Remove(p.proxySocket)

	proxyArgs := p.buildProxyArgs(busAddr, p.proxySocket)

	p.proxyCmd = exec.CommandContext(ctx, "xdg-dbus-proxy", proxyArgs...)
	p.proxyCmd.Stdout = nil
	p.proxyCmd.Stderr = nil

	if err := p.proxyCmd.Start(); err != nil {
		return fmt.Errorf("portal: start xdg-dbus-proxy: %w", err)
	}

	// Wait for socket to appear (proxy creates it asynchronously)
	if err := waitForSocket(p.proxySocket, 3*time.Second); err != nil {
		_ = p.proxyCmd.Process.Kill()
		_ = p.proxyCmd.Wait()
		return fmt.Errorf("portal: proxy socket not created: %w", err)
	}

	return nil
}

// Stop shuts down the xdg-dbus-proxy process.
func (p *Portal) Stop() error {
	if p.proxyCmd == nil || p.proxyCmd.Process == nil {
		return nil
	}
	_ = p.proxyCmd.Process.Kill()
	_ = p.proxyCmd.Wait()

	// Clean up socket. The directory is private to this process, so removing it
	// whole cannot affect a concurrent session.
	if p.proxyDir != "" {
		if err := os.RemoveAll(p.proxyDir); err != nil {
			return fmt.Errorf("portal: remove proxy socket dir: %w", err)
		}
	}
	return nil
}

const flatpakInfoContent = `[Application]
name=dev.devsandbox.App
runtime=dev.devsandbox.Platform/x86_64/1.0
`

// Setup generates the .flatpak-info file needed by xdg-desktop-portal.
// Implements ToolWithSetup.
func (p *Portal) Setup(homeDir, sandboxHome string) error {
	if !p.notifications {
		return nil
	}

	return writeGenerated(generatedPath(sandboxHome, ".flatpak-info"), []byte(flatpakInfoContent))
}

func (p *Portal) Bindings(homeDir, sandboxHome string) []Binding {
	if !p.notifications {
		return nil
	}

	// Bind the proxy socket directory into XDG_RUNTIME_DIR/.dbus-proxy
	proxyDir := p.proxySocketDir(sandboxHome)
	dest := filepath.Join(p.xdgRuntime, ".dbus-proxy")

	flatpakInfoSrc := generatedPath(sandboxHome, ".flatpak-info")

	return []Binding{
		{
			Source:   proxyDir,
			Dest:     dest,
			Type:     MountBind,
			Category: CategoryRuntime,
			ReadOnly: true,
			Optional: true,
		},
		{
			Source:   flatpakInfoSrc,
			Dest:     "/.flatpak-info",
			Type:     MountBind,
			Category: CategoryRuntime,
			ReadOnly: true,
			Optional: true,
		},
	}
}

func (p *Portal) Environment(homeDir, sandboxHome string) []EnvVar {
	if !p.notifications {
		return nil
	}

	// Point DBUS_SESSION_BUS_ADDRESS at the proxy socket inside sandbox
	socketPath := filepath.Join(p.xdgRuntime, ".dbus-proxy", "bus")

	return []EnvVar{
		{Name: "DBUS_SESSION_BUS_ADDRESS", Value: "unix:path=" + socketPath},
	}
}

// Check provides detailed availability information.
// Implements ToolWithCheck.
func (p *Portal) Check(homeDir string) CheckResult {
	result := CheckResult{
		BinaryName:  "xdg-dbus-proxy",
		InstallHint: "Install xdg-dbus-proxy (usually in xdg-dbus-proxy package) and ensure xdg-desktop-portal is running.",
	}

	binaryPath, err := exec.LookPath("xdg-dbus-proxy")
	if err != nil {
		result.Available = false
		result.AddIssue("xdg-dbus-proxy not found in PATH")
		return result
	}
	result.BinaryPath = binaryPath

	busAddr := dbusSessionBusAddress()
	if busAddr == "" {
		result.Available = false
		result.AddIssue("DBUS_SESSION_BUS_ADDRESS not set")
		return result
	}

	socketPath := dbusSocketPath(busAddr)
	if socketPath == "" {
		result.Available = false
		result.AddIssue("D-Bus session bus address is not a unix socket: " + busAddr)
		return result
	}

	if _, err := os.Stat(socketPath); err != nil {
		result.Available = false
		result.AddIssue("D-Bus session bus socket not found: " + socketPath)
		return result
	}

	result.Available = true
	result.ConfigPaths = []string{binaryPath, socketPath}

	if p.notifications {
		result.AddInfo("notifications: enabled")
	} else {
		result.AddInfo("notifications: disabled")
	}

	return result
}

// Ensure interfaces are implemented.
var (
	_ Tool           = (*Portal)(nil)
	_ ToolWithConfig = (*Portal)(nil)
	_ ToolWithSetup  = (*Portal)(nil)
	_ ToolWithCheck  = (*Portal)(nil)
	_ ActiveTool     = (*Portal)(nil)
	_ ToolWithLogger = (*Portal)(nil)
)

// dbusSessionBusAddress returns the D-Bus session bus address from environment.
func dbusSessionBusAddress() string {
	return os.Getenv("DBUS_SESSION_BUS_ADDRESS")
}

// dbusSocketPath extracts the unix socket path from a D-Bus address string.
// Handles formats like "unix:path=/run/user/1000/bus" and
// "unix:path=/run/user/1000/bus,guid=...".
func dbusSocketPath(addr string) string {
	for part := range strings.SplitSeq(addr, ",") {
		if path, ok := strings.CutPrefix(part, "unix:path="); ok {
			return path
		}
	}
	return ""
}

// waitForSocket polls for a unix socket to appear, up to timeout.
// Starts with a 1ms backoff and doubles up to 25ms so a fast xdg-dbus-proxy
// startup (~1-2ms) is observed immediately without a fixed 50ms stall.
func waitForSocket(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	backoff := time.Millisecond
	const maxBackoff = 25 * time.Millisecond
	for {
		if _, err := os.Stat(path); err == nil {
			conn, err := net.DialTimeout("unix", path, 500*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timeout waiting for %s", path)
		}
		sleep := min(backoff, remaining)
		time.Sleep(sleep)
		if backoff < maxBackoff {
			backoff = min(backoff*2, maxBackoff)
		}
	}
}
