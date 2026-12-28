package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestPortal_Name(t *testing.T) {
	p := &Portal{}
	if p.Name() != "portal" {
		t.Errorf("expected name 'portal', got %q", p.Name())
	}
}

func TestPortal_Available_NoBinary(t *testing.T) {
	p := &Portal{}
	t.Setenv("PATH", t.TempDir())
	if p.Available("/home/user") {
		t.Error("expected Available=false when xdg-dbus-proxy is not in PATH")
	}
}

func TestPortal_Available_NoDBusSocket(t *testing.T) {
	p := &Portal{}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/bus")
	if p.Available("/home/user") {
		t.Error("expected Available=false when D-Bus socket doesn't exist")
	}
}

func TestPortal_Configure_Defaults(t *testing.T) {
	p := &Portal{}
	p.Configure(GlobalConfig{}, nil)

	if !p.notifications {
		t.Error("expected notifications=true by default")
	}
}

func TestPortal_Configure_Disabled(t *testing.T) {
	p := &Portal{}
	p.Configure(GlobalConfig{}, map[string]any{"notifications": false})

	if p.notifications {
		t.Error("expected notifications=false")
	}
}

// Task 2 tests

func TestPortal_ProxySocketPath(t *testing.T) {
	p := &Portal{}
	path := p.proxySocketDir("/sandbox/home")
	expected := filepath.Join(HostRunDir("/sandbox/home"), "dbus")
	if path != expected {
		t.Errorf("expected %q, got %q", expected, path)
	}
}

// The socket dir must be private to this process: sandbox home is shared by
// every session for the project, and a shared socket path lets one session's
// start or exit unlink a live session's bus.
func TestPortal_ProxySocketPath_IsProcessScoped(t *testing.T) {
	p := &Portal{}
	path := p.proxySocketDir("/sandbox/home")

	if !strings.Contains(path, strconv.Itoa(os.Getpid())) {
		t.Errorf("expected proxy socket dir to be scoped to the PID, got %q", path)
	}
	if filepath.Dir(path) == "/sandbox/home" {
		t.Errorf("expected proxy socket dir below sandbox home, got %q", path)
	}
}

// Regression test for the reported failure: a second session for the same
// project exiting must not delete a live session's bus socket.
func TestPortal_Stop_KeepsConcurrentSessionSocket(t *testing.T) {
	sandboxHome := t.TempDir()

	// Stand in for a session that is still running: same sandbox home, its own
	// run dir, socket in place.
	peerDir := filepath.Join(HostRunDirRoot(sandboxHome), "1", "dbus")
	if err := os.MkdirAll(peerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	peerSocket := filepath.Join(peerDir, "bus")
	if err := os.WriteFile(peerSocket, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Stand in for this session's proxy without needing xdg-dbus-proxy.
	p := &Portal{notifications: true}
	p.proxyDir = p.proxySocketDir(sandboxHome)
	if err := os.MkdirAll(p.proxyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p.proxySocket = filepath.Join(p.proxyDir, "bus")
	if err := os.WriteFile(p.proxySocket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start stand-in proxy: %v", err)
	}
	p.proxyCmd = cmd

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	if _, err := os.Stat(p.proxySocket); !os.IsNotExist(err) {
		t.Error("expected this session's socket to be removed")
	}
	if _, err := os.Stat(peerSocket); err != nil {
		t.Errorf("Stop removed a concurrent session's socket: %v", err)
	}
}

func TestPortal_BuildProxyArgs_AllEnabled(t *testing.T) {
	p := &Portal{notifications: true}
	busAddr := "unix:path=/run/user/1000/bus"

	args := p.buildProxyArgs(busAddr, "/tmp/proxy.sock")

	if args[0] != busAddr {
		t.Errorf("first arg should be bus address, got %q", args[0])
	}
	if args[1] != "/tmp/proxy.sock" {
		t.Errorf("second arg should be proxy socket, got %q", args[1])
	}

	want := []string{
		"--filter",
		"--call=org.freedesktop.portal.Desktop=org.freedesktop.portal.Notification.*@/org/freedesktop/portal/desktop",
		"--call=org.freedesktop.portal.Desktop=org.freedesktop.DBus.Properties.Get@/org/freedesktop/portal/desktop",
		"--call=org.freedesktop.portal.Desktop=org.freedesktop.DBus.Properties.GetAll@/org/freedesktop/portal/desktop",
		"--broadcast=org.freedesktop.portal.Desktop=org.freedesktop.portal.Notification.*@/org/freedesktop/portal/desktop",
	}
	if !slices.Equal(args[2:], want) {
		t.Errorf("proxy rules = %q, want %q", args[2:], want)
	}
}

// TestPortal_BuildProxyArgs_NeverGrantsTalk pins the rule shape. TALK on the
// portal's bus name is every portal interface, OpenURI and Screenshot included,
// so a rule set that carries it exposes far more than notifications.
func TestPortal_BuildProxyArgs_NeverGrantsTalk(t *testing.T) {
	for _, notifications := range []bool{true, false} {
		p := &Portal{notifications: notifications}
		for _, arg := range p.buildProxyArgs("unix:path=/run/user/1000/bus", "/tmp/proxy.sock") {
			if strings.HasPrefix(arg, "--talk=") || strings.HasPrefix(arg, "--own=") {
				t.Errorf("notifications=%v: proxy argument %q grants a whole bus name", notifications, arg)
			}
		}
	}
}

func TestPortal_BuildProxyArgs_Disabled(t *testing.T) {
	p := &Portal{notifications: false}
	args := p.buildProxyArgs("unix:path=/run/user/1000/bus", "/tmp/proxy.sock")
	if !slices.Equal(args[2:], []string{"--filter"}) {
		t.Errorf("proxy rules = %q, want only --filter", args[2:])
	}
}

func TestDbusSocketPath(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{"unix:path=/run/user/1000/bus", "/run/user/1000/bus"},
		{"unix:path=/run/user/1000/bus,guid=abc123", "/run/user/1000/bus"},
		{"unix:abstract=/tmp/dbus-xyz", ""},
		{"tcp:host=127.0.0.1,port=1234", ""},
		{"", ""},
	}
	for _, tt := range tests {
		got := dbusSocketPath(tt.addr)
		if got != tt.want {
			t.Errorf("dbusSocketPath(%q) = %q, want %q", tt.addr, got, tt.want)
		}
	}
}

// Task 3 tests

func TestPortal_Bindings(t *testing.T) {
	p := &Portal{
		notifications: true,
		xdgRuntime:    "/run/user/1000",
	}

	bindings := p.Bindings("/home/user", "/sandbox/home")

	// Should have 2 bindings: proxy socket dir + .flatpak-info
	if len(bindings) != 2 {
		t.Fatalf("expected 2 bindings, got %d", len(bindings))
	}

	b := bindings[0]
	if want := p.proxySocketDir("/sandbox/home"); b.Source != want {
		t.Errorf("expected source %q, got %q", want, b.Source)
	}
	if !strings.HasSuffix(b.Dest, ".dbus-proxy") {
		t.Errorf("expected dest ending in .dbus-proxy, got %q", b.Dest)
	}
	if !b.ReadOnly {
		t.Error("expected read-only binding")
	}

	flatpakBinding := bindings[1]
	if flatpakBinding.Dest != "/.flatpak-info" {
		t.Errorf("expected dest /.flatpak-info, got %q", flatpakBinding.Dest)
	}
	if !flatpakBinding.ReadOnly {
		t.Error("expected .flatpak-info to be read-only")
	}
}

func TestPortal_Bindings_Disabled(t *testing.T) {
	p := &Portal{notifications: false}
	bindings := p.Bindings("/home/user", "/sandbox/home")
	if bindings != nil {
		t.Errorf("expected nil bindings when disabled, got %d", len(bindings))
	}
}

func TestPortal_Environment(t *testing.T) {
	p := &Portal{
		notifications: true,
		xdgRuntime:    "/run/user/1000",
	}
	env := p.Environment("/home/user", "/sandbox/home")

	var foundBusAddr bool
	for _, e := range env {
		if e.Name == "DBUS_SESSION_BUS_ADDRESS" {
			foundBusAddr = true
			expected := "unix:path=/run/user/1000/.dbus-proxy/bus"
			if e.Value != expected {
				t.Errorf("expected %q, got %q", expected, e.Value)
			}
		}
	}
	if !foundBusAddr {
		t.Error("expected DBUS_SESSION_BUS_ADDRESS in environment")
	}
}

func TestPortal_Environment_Disabled(t *testing.T) {
	p := &Portal{notifications: false}
	env := p.Environment("/home/user", "/sandbox/home")
	if env != nil {
		t.Errorf("expected nil environment when disabled, got %d", len(env))
	}
}

// Task 4 tests

func TestPortal_Setup_CreatesFlatpakInfo(t *testing.T) {
	sandboxHome := t.TempDir()

	p := &Portal{notifications: true}
	err := p.Setup("/home/user", sandboxHome)
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}

	infoPath := generatedPath(sandboxHome, ".flatpak-info")
	data, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("failed to read .flatpak-info: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "[Application]") {
		t.Error("expected [Application] section in .flatpak-info")
	}
	if !strings.Contains(content, "name=dev.devsandbox.App") {
		t.Error("expected app name in .flatpak-info")
	}
}

func TestPortal_Setup_Disabled(t *testing.T) {
	sandboxHome := t.TempDir()

	p := &Portal{notifications: false}
	err := p.Setup("/home/user", sandboxHome)
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}

	infoPath := generatedPath(sandboxHome, ".flatpak-info")
	if _, err := os.Stat(infoPath); !os.IsNotExist(err) {
		t.Error("expected .flatpak-info to NOT be created when disabled")
	}
}

// Task 5 tests

func TestPortal_Check_NoBinary(t *testing.T) {
	p := &Portal{}
	t.Setenv("PATH", t.TempDir())

	result := p.Check("/home/user")
	if result.Available {
		t.Error("expected Available=false when binary not found")
	}
	if result.BinaryName != "xdg-dbus-proxy" {
		t.Errorf("expected BinaryName xdg-dbus-proxy, got %q", result.BinaryName)
	}
	if result.InstallHint == "" {
		t.Error("expected non-empty InstallHint")
	}
}

// Task 6 tests

func TestPortal_InterfaceCompliance(t *testing.T) {
	var _ Tool = (*Portal)(nil)
	var _ ToolWithConfig = (*Portal)(nil)
	var _ ToolWithSetup = (*Portal)(nil)
	var _ ToolWithCheck = (*Portal)(nil)
	var _ ActiveTool = (*Portal)(nil)
	var _ ToolWithLogger = (*Portal)(nil)
}

func TestPortal_Registered(t *testing.T) {
	tool := Get("portal")
	if tool == nil {
		t.Fatal("expected portal tool to be registered")
	}
	if tool.Name() != "portal" {
		t.Errorf("expected name 'portal', got %q", tool.Name())
	}
}
