package tools

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hcFixture listens where the hc client would look, in a directory short
// enough for sun_path, and writes a wrapper the sandbox cannot reach.
type hcFixture struct {
	homeDir, sandboxHome, projectDir string
	command                          string
}

func newHcFixture(t *testing.T) hcFixture {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := hcFixture{
		homeDir:     filepath.Join(dir, "home"),
		sandboxHome: filepath.Join(dir, "sbx"),
		projectDir:  filepath.Join(dir, "project"),
		command:     filepath.Join(dir, "bin", "review-overlay"),
	}
	for _, d := range []string{f.homeDir, f.sandboxHome, f.projectDir, filepath.Dir(f.command)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(t, f.command)

	sock := filepath.Join(dir, "core.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("HC_SOCKET", sock)
	t.Setenv("HC_TERMINAL_ID", "t7")
	return f
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f hcFixture) start(t *testing.T, commands ...string) *Hc {
	t.Helper()
	h := &Hc{}
	h.Configure(GlobalConfig{HomeDir: f.homeDir, ProjectDir: f.projectDir}, map[string]any{"commands": toAny(commands)})
	if err := h.Start(t.Context(), f.homeDir, f.sandboxHome); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop() })
	return h
}

func toAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func TestHc_AvailableNeedsTerminalID(t *testing.T) {
	t.Setenv("HC_TERMINAL_ID", "")
	if (&Hc{}).Available("") {
		t.Error("Available() = true outside a herdr-core terminal")
	}
}

func TestHcHostSocket(t *testing.T) {
	tests := []struct {
		name                        string
		socket, runtimeDir, session string
		want                        string
	}{
		{name: "HC_SOCKET wins", socket: "/custom/hc.sock", runtimeDir: "/run/user/1000", want: "/custom/hc.sock"},
		{name: "default session", runtimeDir: "/run/user/1000", want: "/run/user/1000/herdr-core/default.sock"},
		{name: "named session", runtimeDir: "/run/user/1000", session: "work", want: "/run/user/1000/herdr-core/work.sock"},
		{name: "nothing names one", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HC_SOCKET", tt.socket)
			t.Setenv("XDG_RUNTIME_DIR", tt.runtimeDir)
			t.Setenv("HC_SESSION", tt.session)
			if got := hcHostSocket(); got != tt.want {
				t.Errorf("hcHostSocket() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHc_StartStartsProxyForListedCommand(t *testing.T) {
	f := newHcFixture(t)
	h := f.start(t, f.command)

	if h.proxy == nil {
		t.Fatal("proxy did not start with a listed command")
	}
	if _, err := os.Stat(filepath.Join(HostRunDir(f.sandboxHome), hcProxySocketName)); err != nil {
		t.Errorf("proxy socket: %v", err)
	}

	env := map[string]EnvVar{}
	for _, e := range h.Environment(f.homeDir, f.sandboxHome) {
		env[e.Name] = e
		if !e.Session {
			t.Errorf("%s is not marked Session; a reused container would keep the first launch's value", e.Name)
		}
	}
	// The path must be the sandbox's spelling of the run directory.
	if got, want := env["HC_SOCKET"].Value, filepath.Join(RunDir(f.homeDir), hcProxySocketName); got != want {
		t.Errorf("HC_SOCKET = %q, want %q", got, want)
	}
	if !env["HC_TERMINAL_ID"].FromHost {
		t.Error("HC_TERMINAL_ID is not taken from the host")
	}
	for _, b := range h.Bindings(f.homeDir, f.sandboxHome) {
		if b.Source == os.Getenv("HC_SOCKET") {
			t.Errorf("host socket is bind-mounted: %+v", b)
		}
	}
	if got := h.RelaySockets(f.homeDir); len(got) != 1 || got[0].Name != hcProxySocketName {
		t.Errorf("RelaySockets = %+v, want %s", got, hcProxySocketName)
	}
}

// TestHc_StartOpensNothingWithoutAListedCommand pins the default: with no
// command listed there is no socket, no HC_SOCKET and so no reach at all.
func TestHc_StartOpensNothingWithoutAListedCommand(t *testing.T) {
	f := newHcFixture(t)
	h := f.start(t)
	if h.proxy != nil {
		t.Error("proxy started with no command listed")
	}
	if env := h.Environment(f.homeDir, f.sandboxHome); len(env) != 0 {
		t.Errorf("Environment = %+v, want none without a proxy", env)
	}
	if got := (&Hc{}).RelaySockets(""); len(got) != 0 {
		t.Errorf("RelaySockets with no proxy = %+v, want none", got)
	}
}

func TestHc_StartOutsideTerminalDoesNothing(t *testing.T) {
	f := newHcFixture(t)
	t.Setenv("HC_TERMINAL_ID", "")
	if h := f.start(t, f.command); h.proxy != nil {
		t.Error("proxy started outside a herdr-core terminal")
	}
}

func TestHc_UnreachableSocketDoesNotFailTheLaunch(t *testing.T) {
	f := newHcFixture(t)
	t.Setenv("HC_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	if h := f.start(t, f.command); h.proxy != nil {
		t.Error("proxy reported despite an unreachable host socket")
	}
}

// TestHc_AllowedCommandsRefusesWhatTheSandboxCanWrite pins the one property a
// listed command must have beyond existing: the sandbox cannot supply its bytes.
func TestHc_AllowedCommandsRefusesWhatTheSandboxCanWrite(t *testing.T) {
	f := newHcFixture(t)

	inProject := filepath.Join(f.projectDir, "wrapper")
	writeExecutable(t, inProject)
	inSandboxHome := filepath.Join(f.sandboxHome, "wrapper")
	writeExecutable(t, inSandboxHome)
	// A link in a directory the sandbox cannot write, naming a file it can.
	linked := filepath.Join(filepath.Dir(f.command), "linked")
	if err := os.Symlink(inProject, linked); err != nil {
		t.Fatal(err)
	}
	notExecutable := filepath.Join(filepath.Dir(f.command), "data")
	if err := os.WriteFile(notExecutable, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	h := &Hc{}
	h.Configure(GlobalConfig{HomeDir: f.homeDir, ProjectDir: f.projectDir}, map[string]any{"commands": toAny([]string{
		f.command + " review <file>", inProject + " <file>", inSandboxHome, linked, notExecutable,
		f.command + " --file=<path>",
		"review-overlay", filepath.Dir(f.command) + "/../bin/review-overlay", filepath.Join(filepath.Dir(f.command), "absent"),
	})})
	got := h.allowedCommands(f.homeDir, f.sandboxHome)
	if len(got) != 1 || !got[0].Match([]string{f.command, "review", "plan.md"}) {
		t.Errorf("allowedCommands = %+v, want only the review entry of %q", got, f.command)
	}
}

func TestHc_CheckNamesTheListedCommands(t *testing.T) {
	if binaryMissing(t, "hc") {
		t.Skip("hc is not installed")
	}
	f := newHcFixture(t)
	h := &Hc{}
	h.Configure(GlobalConfig{}, map[string]any{"commands": toAny([]string{f.command})})
	result := h.Check(f.homeDir)
	if !result.Available || !strings.Contains(strings.Join(result.Info, "\n"), f.command) {
		t.Errorf("Check = %+v, want it available and naming %s", result, f.command)
	}

	none := &Hc{}
	none.Configure(GlobalConfig{}, nil)
	if none.Check(f.homeDir).Available {
		t.Error("Check reports the tool available with no command listed")
	}
}
