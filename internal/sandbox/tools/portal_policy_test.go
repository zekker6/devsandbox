package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPortal_ProxyPolicy runs the real xdg-dbus-proxy with the production rule
// set against a private bus, because the rule syntax is the proxy's and a test
// over the argument list alone cannot tell a rule that narrows from one the
// proxy reads as something else.
func TestPortal_ProxyPolicy(t *testing.T) {
	for _, bin := range []string{"xdg-dbus-proxy", "dbus-daemon", "dbus-send", "dbus-test-tool"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	// A short directory: a unix socket path is limited to about 107 bytes.
	dir, err := os.MkdirTemp("", "dsp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	busSocket := filepath.Join(dir, "bus")
	proxySocket := filepath.Join(dir, "proxy")
	if err := checkSocketPath(proxySocket); err != nil {
		t.Skipf("temporary directory is too deep for a socket: %v", err)
	}

	conf := filepath.Join(dir, "bus.conf")
	confBody := fmt.Sprintf(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>unix:path=%s</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>
`, busSocket)
	if err := os.WriteFile(conf, []byte(confBody), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	start := func(env []string, name string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = append(os.Environ(), env...)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		t.Cleanup(func() {
			cancel()
			_ = cmd.Wait()
		})
	}
	busAddr := "unix:path=" + busSocket

	start(nil, "dbus-daemon", "--config-file="+conf, "--nofork")
	if err := waitForSocket(busSocket, 5*time.Second); err != nil {
		t.Fatalf("private bus: %v", err)
	}

	// A stand-in for xdg-desktop-portal: it owns the name and answers every
	// call, so a call that returns is one the proxy let through.
	start([]string{"DBUS_SESSION_BUS_ADDRESS=" + busAddr}, "dbus-test-tool", "echo", "--name="+portalBusName)

	p := &Portal{notifications: true}
	start(nil, "xdg-dbus-proxy", p.buildProxyArgs(busAddr, proxySocket)...)
	if err := waitForSocket(proxySocket, 5*time.Second); err != nil {
		t.Fatalf("proxy: %v", err)
	}

	call := func(addr, path, method string, args ...string) (string, error) {
		argv := append([]string{
			"--session", "--print-reply", "--reply-timeout=3000",
			"--dest=" + portalBusName, path, method,
		}, args...)
		cmd := exec.CommandContext(ctx, "dbus-send", argv...)
		cmd.Env = append(os.Environ(), "DBUS_SESSION_BUS_ADDRESS="+addr)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Wait until the stand-in owns the name, asking the bus directly.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := call(busAddr, portalObjectPath, "org.freedesktop.DBus.Peer.Ping"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stand-in portal never took its bus name")
		}
		time.Sleep(20 * time.Millisecond)
	}

	tests := []struct {
		name    string
		path    string
		method  string
		args    []string
		allowed bool
	}{
		{"add notification", portalObjectPath, portalNotifyIface + ".AddNotification", []string{"string:id"}, true},
		{"remove notification", portalObjectPath, portalNotifyIface + ".RemoveNotification", []string{"string:id"}, true},
		{"read properties", portalObjectPath, "org.freedesktop.DBus.Properties.GetAll", []string{"string:" + portalNotifyIface}, true},
		{"read one property", portalObjectPath, "org.freedesktop.DBus.Properties.Get", []string{"string:" + portalNotifyIface, "string:version"}, true},

		{"open a URI", portalObjectPath, "org.freedesktop.portal.OpenURI.OpenURI", []string{"string:", "string:https://example.com"}, false},
		{"take a screenshot", portalObjectPath, "org.freedesktop.portal.Screenshot.Screenshot", []string{"string:"}, false},
		{"start a screen cast", portalObjectPath, "org.freedesktop.portal.ScreenCast.CreateSession", nil, false},
		{"request background", portalObjectPath, "org.freedesktop.portal.Background.RequestBackground", []string{"string:"}, false},
		{"write a property", portalObjectPath, "org.freedesktop.DBus.Properties.Set", []string{"string:a", "string:b", "variant:string:c"}, false},
		{"introspect", portalObjectPath, "org.freedesktop.DBus.Introspectable.Introspect", nil, false},
		{"notification interface on another object", "/org/freedesktop/portal/documents", portalNotifyIface + ".AddNotification", []string{"string:id"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := call("unix:path="+proxySocket, tt.path, tt.method, tt.args...)
			if tt.allowed {
				if err != nil {
					t.Errorf("%s refused: %v\n%s", tt.method, err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s went through the proxy", tt.method)
			}
			if !strings.Contains(out, "AccessDenied") {
				t.Errorf("%s failed for another reason than the proxy's policy:\n%s", tt.method, out)
			}
		})
	}
}
