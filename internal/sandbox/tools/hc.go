package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/hcproxy"
	"devsandbox/internal/notice"
)

func init() {
	Register(&Hc{})
}

const hcProxySocketName = "hc.sock"

// Hc exposes a filtering proxy for the host's herdr-core (`hc`) socket.
//
// The host socket is NOT bind-mounted into the sandbox; only the proxy socket
// is, and the sandboxed hc CLI is pointed at it via HC_SOCKET. The proxy runs
// only when the host configuration lists commands a launch may run: there is
// no default list, because every entry is a program the sandbox can start on
// the host.
type Hc struct {
	commands []string

	projectDir string
	homeDir    string

	logger ErrorLogger
	proxy  *hcproxy.Proxy
}

func (h *Hc) Name() string { return "hc" }
func (h *Hc) Description() string {
	return "herdr-core (hc) terminal runtime socket proxy (command allowlist)"
}
func (h *Hc) ShellInit(_ string) string { return "" }

// Available reports whether this process runs in a herdr-core terminal and the
// hc binary is reachable.
func (h *Hc) Available(_ string) bool {
	if os.Getenv("HC_TERMINAL_ID") == "" {
		return false
	}
	_, err := exec.LookPath("hc")
	return err == nil
}

// hcConfig is the [tools.hc] section.
type hcConfig struct {
	MountModeConfig
	// Commands is host-level: config.mergeProjectConfig drops it from a
	// project file, which the sandbox can write.
	Commands []string `toml:"commands"`
}

// ConfigType implements ToolWithConfigType.
func (h *Hc) ConfigType() reflect.Type { return reflect.TypeFor[hcConfig]() }

// Configure implements ToolWithConfig.
func (h *Hc) Configure(globalCfg GlobalConfig, toolCfg map[string]any) {
	h.projectDir = globalCfg.ProjectDir
	h.homeDir = globalCfg.HomeDir

	var cfg hcConfig
	decodeConfig(h.Name(), toolCfg, &cfg)
	h.commands = cfg.Commands
}

// SetLogger implements ToolWithLogger.
func (h *Hc) SetLogger(l ErrorLogger) { h.logger = l }

// hcHostSocket returns the host socket path, following the hc client's own
// resolution: HC_SOCKET, else the session's socket in the runtime directory.
// Empty when neither names one.
func hcHostSocket() string {
	if p := os.Getenv("HC_SOCKET"); p != "" {
		return p
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return ""
	}
	session := os.Getenv("HC_SESSION")
	if session == "" {
		session = "default"
	}
	return filepath.Join(runtimeDir, "herdr-core", session+".sock")
}

// commandReason says why a configured program cannot be allowed, or returns ""
// when it can.
//
// An entry is the user's word that the sandbox may start this program on the
// host, so the one thing checked beyond its shape is that the sandbox cannot
// also write it. writable lists the directories the sandbox writes at a path
// the host reads; both spellings of the entry are tested, because a symlink in
// a safe directory can name a file inside one of them.
func commandReason(command string, writable []string) string {
	if !filepath.IsAbs(command) || filepath.Clean(command) != command {
		return "it is not a clean absolute path"
	}
	info, err := os.Stat(command)
	if err != nil {
		return err.Error()
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "it is not an executable file"
	}
	for _, spelling := range cmdpattern.ResolvedSpellings(command) {
		if root, ok := cmdpattern.PathUnderRoot(spelling, writable); ok {
			return fmt.Sprintf("it is inside %s, which the sandbox can write", root)
		}
	}
	return ""
}

// parseCommand reads one [tools.hc] commands entry and vets its program.
func parseCommand(entry string, writable []string) (hcproxy.Command, string) {
	cmd, err := hcproxy.ParseCommand(entry)
	if err != nil {
		return hcproxy.Command{}, err.Error()
	}
	return cmd, commandReason(cmd.Program, writable)
}

// allowedCommands returns the configured commands that pass parseCommand, and
// warns about each one that does not: a listed command that is not applied is
// a setting the user has to act on.
func (h *Hc) allowedCommands(homeDir, sandboxHome string) []hcproxy.Command {
	writable := cmdpattern.ResolveRoots(sandboxVisiblePaths(homeDir, sandboxHome, h.projectDir))
	var allowed []hcproxy.Command
	for _, entry := range h.commands {
		cmd, reason := parseCommand(entry, writable)
		if reason != "" {
			notice.Warn("hc: ignoring [tools.hc] commands entry %q: %s", entry, reason)
			continue
		}
		allowed = append(allowed, cmd)
	}
	return allowed
}

// Bindings mounts the hc binary read-only when it lives outside the user's
// home. The host socket is deliberately absent: reaching it is what the proxy
// mediates, and the proxy socket lives in the run directory, inside the
// sandbox home.
func (h *Hc) Bindings(homeDir, _ string) []Binding {
	if os.Getenv("HC_TERMINAL_ID") == "" {
		return nil
	}
	if homeDir == "" {
		homeDir = h.homeDir
	}
	bin, err := exec.LookPath("hc")
	if err != nil || !binaryNeedsBind(bin, homeDir) {
		return nil
	}
	return []Binding{{
		Source: bin, Dest: bin,
		Category: CategoryRuntime,
		ReadOnly: true, Optional: true,
	}}
}

// RelaySockets implements ToolWithRelaySockets.
func (h *Hc) RelaySockets(_ string) []RelaySocket {
	if h.proxy == nil {
		return nil
	}
	return []RelaySocket{{Name: hcProxySocketName}}
}

// Environment points the sandboxed hc CLI at the proxy socket, and only when
// the proxy is running. The path is the one the sandbox sees; see
// Herdr.Environment. Both values belong to this launch, so both are Session.
func (h *Hc) Environment(homeDir, _ string) []EnvVar {
	if h.proxy == nil {
		return nil
	}
	return []EnvVar{
		{Name: "HC_SOCKET", Value: filepath.Join(RunDir(homeDir), hcProxySocketName), Session: true},
		{Name: "HC_TERMINAL_ID", FromHost: true, Session: true},
	}
}

// Start implements ActiveTool.
func (h *Hc) Start(ctx context.Context, homeDir, sandboxHome string) error {
	terminalID := os.Getenv("HC_TERMINAL_ID")
	if terminalID == "" || len(h.commands) == 0 {
		// Not in a herdr-core terminal, or nothing may be launched: do not
		// open a socket at all.
		return nil
	}
	if homeDir == "" {
		homeDir = h.homeDir
	}

	commands := h.allowedCommands(homeDir, sandboxHome)
	if len(commands) == 0 {
		return nil
	}

	hostSock := hcHostSocket()
	if _, err := os.Stat(hostSock); err != nil {
		// The user listed commands and they will not be reachable. That is
		// theirs to act on, and not a reason to fail the launch: a core that is
		// not running must not stop the sandbox from starting.
		notice.Warn("hc: host socket %q not reachable (%v); [tools.hc] commands are unavailable in this session", hostSock, err)
		return nil
	}

	if _, err := ensureRunDir(sandboxHome); err != nil {
		return fmt.Errorf("hc: %w", err)
	}
	listenPath := filepath.Join(HostRunDir(sandboxHome), hcProxySocketName)
	if err := checkSocketPath(listenPath); err != nil {
		return fmt.Errorf("hc: %w", err)
	}

	proxy := hcproxy.New(hostSock, listenPath, hcproxy.FilterConfig{
		TerminalID: terminalID,
		Commands:   commands,
		ProjectDir: h.projectDir,
	})
	if h.logger != nil {
		proxy.SetLogger(h.logger)
	}
	if err := proxy.Start(ctx); err != nil {
		return fmt.Errorf("hc: start proxy: %w", err)
	}

	h.proxy = proxy
	notice.Info("hc proxy active with %d permitted command(s)", len(commands))
	return nil
}

// Stop implements ActiveTool.
func (h *Hc) Stop() error {
	if h.proxy == nil {
		return nil
	}
	err := h.proxy.Stop()
	h.proxy = nil
	return err
}

// Check implements ToolWithCheck.
func (h *Hc) Check(_ string) CheckResult {
	result := CheckBinary("hc", "Install herdr-core: https://herdr.dev")
	if !result.Available {
		return result
	}

	if os.Getenv("HC_TERMINAL_ID") == "" {
		result.Available = false
		result.AddIssue("HC_TERMINAL_ID is not set - not running in a herdr-core terminal")
		return result
	}

	if len(h.commands) == 0 {
		result.Available = false
		result.AddIssue("no command is listed in [tools.hc] commands; the proxy will not start")
		return result
	}
	// The sandbox home is not known here, so only the shape and the file are
	// checked; a launch also refuses an entry the sandbox can write.
	for _, command := range h.commands {
		if _, reason := parseCommand(command, nil); reason != "" {
			result.AddIssue(fmt.Sprintf("command %q is ignored: %s", command, reason))
			continue
		}
		result.AddInfo("command: " + command)
	}

	sock := hcHostSocket()
	if _, err := os.Stat(sock); err != nil {
		result.Available = false
		result.AddIssue(fmt.Sprintf("herdr-core socket not found: %q (is the core running?)", sock))
		return result
	}
	result.AddInfo("socket: " + sock)
	return result
}

// Ensure interfaces are implemented.
var (
	_ Tool                 = (*Hc)(nil)
	_ ToolWithConfig       = (*Hc)(nil)
	_ ToolWithCheck        = (*Hc)(nil)
	_ ActiveTool           = (*Hc)(nil)
	_ ToolWithLogger       = (*Hc)(nil)
	_ ToolWithRelaySockets = (*Hc)(nil)
)
