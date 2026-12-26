// Package tools provides modular tool configurations for the sandbox.
// Each tool defines its own filesystem bindings, environment variables,
// and shell initialization commands.
package tools

import (
	"context"
	"reflect"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/herdrproxy"
	"devsandbox/internal/kittyproxy"
)

// MountType defines how a binding is mounted in the sandbox.
type MountType string

const (
	// MountBind is a regular bind mount (default behavior).
	MountBind MountType = "bind"

	// MountOverlay uses overlayfs with persistent writes.
	// Changes are stored in the sandbox directory and persist across sessions.
	MountOverlay MountType = "overlay"

	// MountTmpOverlay uses overlayfs with writes to an invisible tmpfs.
	// Changes are discarded when the sandbox exits.
	MountTmpOverlay MountType = "tmpoverlay"
)

// BindingCategory classifies what a binding represents for mount mode policy.
type BindingCategory string

const (
	// CategoryConfig is for configuration files and directories (~/.config/*, dotfiles).
	CategoryConfig BindingCategory = "config"
	// CategoryCache is for cache directories (~/.cache/*).
	CategoryCache BindingCategory = "cache"
	// CategoryData is for data directories (~/.local/share/*).
	CategoryData BindingCategory = "data"
	// CategoryState is for state directories (~/.local/state/*).
	CategoryState BindingCategory = "state"
	// CategoryRuntime is for runtime files (XDG_RUNTIME_DIR, sockets).
	CategoryRuntime BindingCategory = "runtime"
)

// Binding represents a filesystem binding for bwrap.
type Binding struct {
	Source   string // Host path (lower layer for overlays)
	Dest     string // Container path (defaults to Source if empty)
	ReadOnly bool   // Mount as read-only (only for bind mounts)
	Optional bool   // Skip if source doesn't exist

	// HomeRelativeDest marks Dest as a path *inside the sandbox home*, spelled
	// with the host home prefix. bwrap binds the sandbox home at the host home
	// path, so the two spellings coincide there; Docker and krun mount it at
	// /home/sandboxuser, and a destination left spelled with the host prefix
	// lands where nothing in the guest reads it - for a generated config that
	// is a silent no-op, since the tool simply does not find the file.
	//
	// Leave it false whenever Dest must be used verbatim: an identical-path
	// pin (a host binary, the shared temp directory), or a path outside the
	// sandbox home such as a repository's .git.
	HomeRelativeDest bool

	// Category classifies this binding for mount mode policy resolution.
	// Empty defaults to CategoryConfig (safest — gets tmpoverlay under split policy).
	Category BindingCategory

	// Type specifies how to mount (bind, overlay, tmpoverlay).
	// Defaults to MountBind if empty.
	Type MountType

	// OverlaySources specifies additional lower layers for overlay mounts.
	// These are stacked below the primary Source (first is bottom layer).
	OverlaySources []string
}

// EnvVar represents an environment variable.
type EnvVar struct {
	Name     string // Variable name
	Value    string // Variable value (ignored if FromHost is true)
	FromHost bool   // Copy value from host environment
	// Session marks a value that is only right for the launch that produced
	// it: a socket path under RunDir, keyed on this pid, or a pane, tab or
	// window id read from the host environment of this launch. A backend
	// that reuses a container created by an earlier session has to re-send
	// these on the workload exec. A value that is the same for every launch
	// of the project is left as created, so it cannot override the user's
	// own setting for that name.
	Session bool
}

// Tool defines the interface for sandbox tools.
// Each tool provides its own bindings, environment, and initialization.
type Tool interface {
	// Name returns a unique identifier for this tool.
	Name() string

	// Description returns a short description of what this tool provides.
	Description() string

	// Available checks if this tool is installed/usable on the host.
	// homeDir is the user's home directory.
	Available(homeDir string) bool

	// Bindings returns filesystem bindings for this tool.
	// homeDir is the host home, sandboxHome is the sandbox home directory.
	Bindings(homeDir, sandboxHome string) []Binding

	// Environment returns environment variables for this tool.
	// homeDir is the host home, sandboxHome is the sandbox home directory.
	Environment(homeDir, sandboxHome string) []EnvVar

	// ShellInit returns shell-specific initialization commands.
	// shell is one of: "fish", "bash", "zsh".
	// Returns empty string if no initialization is needed.
	ShellInit(shell string) string
}

// ToolWithSetup extends Tool with a setup phase that runs before bindings.
// Use this for tools that need to generate files (like safe gitconfig).
type ToolWithSetup interface {
	Tool

	// Setup performs any necessary preparation before bindings are applied.
	// This can create files, modify configs, etc.
	// sandboxHome is the sandbox home directory where files can be written.
	Setup(homeDir, sandboxHome string) error
}

// ToolWithHomeSeedFiles names private files Setup seeds directly into the
// sandbox home. Container backends carry their contents into the guest so a
// named-volume home gets the same initial state as a bind-mounted home.
type ToolWithHomeSeedFiles interface {
	Tool
	HomeSeedFiles() []string
}

// CheckResult contains detailed availability information for a tool.
type CheckResult struct {
	Available   bool     // Whether the tool is available
	BinaryPath  string   // Path to the tool's binary (if applicable)
	BinaryName  string   // Name of the binary to look for
	ConfigPaths []string // Configuration paths that exist
	Issues      []string // Any issues or warnings
	Info        []string // Informational messages (not problems)
	InstallHint string   // How to install if missing
}

// ToolWithCheck extends Tool with detailed availability checking.
// Use this to provide richer information for the `tools check` command.
type ToolWithCheck interface {
	Tool

	// Check performs detailed availability checking.
	// Returns information about binary location, config paths, and any issues.
	Check(homeDir string) CheckResult
}

// GlobalConfig contains global settings that tools may need.
type GlobalConfig struct {
	// DefaultMountMode is the global mount mode for tool bindings.
	DefaultMountMode string

	// ProjectDir is the current project directory (where .git may reside).
	ProjectDir string

	// HomeDir is the user's home directory on the host.
	HomeDir string

	// GuestHome is where the sandbox sees its home when that differs from
	// HomeDir: /home/sandboxuser on the Docker and krun backends, empty on
	// bwrap, which binds the sandbox home at the host path. A tool that
	// validates a path the sandbox reports needs it to translate the guest
	// spelling back to the host one.
	GuestHome string

	// GitRepoRoot is the main repo root when ProjectDir is a git worktree path.
	// Empty otherwise. Tools that need to reach git metadata (e.g. the git
	// tool's .git bindings) should prefer this over ProjectDir whenever it is
	// non-empty and different from ProjectDir.
	GitRepoRoot string

	// LaunchedAgent is the canonical name of the AI agent devsandbox was asked
	// to run, derived host-side from the command argv. Empty when the command
	// is not a known agent — including when the user launches a shell and types
	// the agent name inside it. Tools must treat it as the only trusted source
	// of agent identity; nothing reported from inside the sandbox may set it.
	LaunchedAgent string
}

// ToolWithConfig extends Tool with configuration support.
// Tools that have configurable options should implement this interface.
type ToolWithConfig interface {
	Tool

	// Configure applies configuration to the tool.
	// globalCfg contains global settings (overlay enabled, etc.)
	// toolCfg contains the tool's section from [tools.<name>] in config.toml.
	// Called before Bindings() to set up tool state.
	Configure(globalCfg GlobalConfig, toolCfg map[string]any)
}

// Config is what a [tools.<name>] section holds before the tool adds anything:
// nothing. No setting is common to every tool, so a tool that declares no
// config type gets this and every key in its section is reported.
type Config struct{}

// MountModeConfig is the section of a tool that contributes mounts. It carries
// the one setting that is not a tool's own - and only reaches the tools it
// means something for, so a section copied from another tool cannot look
// applied when nothing would read it.
//
// A tool with settings of its own embeds it in that struct; a tool with none
// embeds Mounting in the tool struct to take this as its whole section.
type MountModeConfig struct {
	Config

	// MountMode overrides the global [overlay] default for this tool's
	// bindings, and additionally accepts "disabled" to drop them all. It does
	// not stop a tool that also runs a background process - a socket proxy
	// has its own enabled flag.
	MountMode string `toml:"mount_mode"`
}

// ToolWithConfigType is implemented by tools whose [tools.<name>] section holds
// anything: settings of their own, mount_mode, or both.
//
// The struct it names is the single declaration of that section: the loader
// derives the recognized key names from it and rejects a value that does not
// fit the field it names, and Configure decodes into it. A setting added to one
// and not the other therefore cannot go unnoticed - the key is either
// unrecognized or unread.
type ToolWithConfigType interface {
	Tool

	// ConfigType returns the struct type the section decodes into. It must
	// embed MountModeConfig if the tool contributes any mount, and must not
	// otherwise.
	ConfigType() reflect.Type
}

// Mounting declares that a tool contributes mounts and reads no settings of its
// own, making MountModeConfig its whole section. Embed it in the tool struct.
//
// Declaring it is opt-in because the alternative defaults the wrong way: a tool
// that mounts nothing would accept a mount_mode nothing reads, and would keep
// accepting it until someone noticed.
type Mounting struct{}

// ConfigType implements ToolWithConfigType.
func (Mounting) ConfigType() reflect.Type { return reflect.TypeFor[MountModeConfig]() }

// ActiveTool is implemented by tools that run background processes.
// These tools are started before the sandbox launches and stopped after it exits.
type ActiveTool interface {
	Tool

	// Start launches the tool's background process.
	// ctx can be used for cancellation.
	// homeDir is the user's home directory.
	// sandboxHome is the sandbox home directory.
	// Returns error if startup fails; sandbox launch will be aborted.
	Start(ctx context.Context, homeDir, sandboxHome string) error

	// Stop gracefully shuts down the background process.
	// Should wait for cleanup to complete before returning.
	Stop() error
}

// ErrorLogger is the interface for logging tool events.
// This is compatible with logging.ErrorLogger.
type ErrorLogger interface {
	LogErrorf(component, format string, args ...any)
	LogInfof(component, format string, args ...any)
}

// ToolWithLogger is implemented by tools that can accept an error logger.
// If set, the tool should log errors to the provided logger.
type ToolWithLogger interface {
	// SetLogger sets the logger for tool errors.
	SetLogger(logger ErrorLogger)
}

// DockerMount represents a Docker volume mount.
type DockerMount struct {
	Source   string // Host path or volume name
	Dest     string // Container path
	ReadOnly bool
	Type     string // "bind" or "volume"
}

// ToolWithDocker extends Tool with Docker-specific bindings.
// Tools that need different behavior in Docker mode should implement this.
type ToolWithDocker interface {
	Tool

	// DockerBindings returns Docker-specific mounts.
	// If not implemented, regular Bindings are converted to Docker mounts.
	DockerBindings(homeDir, sandboxHome string) []DockerMount
}

// CacheMount describes a cache directory a tool needs in Docker mode.
// Cache directories are shared across all projects via a single volume.
type CacheMount struct {
	Name   string // Subdirectory under /cache (e.g., "mise", "go/mod")
	EnvVar string // Environment variable to set (e.g., "MISE_DATA_DIR")
}

// FullPath returns the full container path for this cache mount.
func (c CacheMount) FullPath() string {
	return "/cache/" + c.Name
}

// ToolWithCache is implemented by tools that use shared caches in Docker mode.
// These caches are shared across all projects to avoid re-downloading tools.
type ToolWithCache interface {
	Tool

	// CacheMounts returns cache directories this tool needs.
	// Each mount creates a subdirectory under /cache and sets an env var.
	CacheMounts() []CacheMount
}

// ToolWithKittyRequirements is implemented by tools that need access to the
// kitty remote-control socket. The kitty tool aggregates declarations from all
// enabled tools to build the proxy capability allowlist.
type ToolWithKittyRequirements interface {
	Tool

	// KittyCapabilities returns the kitty capabilities this tool needs.
	// Returning an empty slice means "do not enable kitty for me."
	KittyCapabilities() []kittyproxy.Capability
}

// ToolWithKittyLaunchPatterns is implemented by tools that declare any
// launch_* capability and want their launchable commands restricted. A tool
// that declares launch_* without also implementing this interface gets a
// startup warning and is allowed to launch any command (audit-friendly degraded
// mode rather than silent breakage).
type ToolWithKittyLaunchPatterns interface {
	Tool

	// bounds carries the host-derived directories a pattern anchors to: the
	// shared temp directory, taken from SharedTmpPath so a pattern bounding a
	// path the host will write cannot drift from the bind mount that produces
	// it, and the project directory, which is bind-mounted read-write and so
	// cannot supply a program the host resolves. An empty shared directory must
	// be treated as "deny", not "unbounded".
	KittyLaunchPatterns(bounds cmdpattern.LaunchBounds) []kittyproxy.CommandPattern
}

// ToolWithHerdrRequirements is implemented by tools that need access to the
// herdr control socket. The herdr tool aggregates declarations from all enabled
// tools to build the proxy capability allowlist.
type ToolWithHerdrRequirements interface {
	Tool

	// HerdrCapabilities returns the herdr capabilities this tool needs.
	// Returning an empty slice means "do not enable herdr for me."
	HerdrCapabilities() []herdrproxy.Capability
}

// ToolWithAgentSessionDir is implemented by agent tools whose native session
// records live in a known directory.
//
// The path returned is the one the SANDBOX sees, because that is what the
// in-sandbox integration reports and therefore what the herdr proxy filter
// bounds agent_session_path against. It is host-computed only because the
// sandbox's HOME is the host home path and the agent's config-dir environment
// is passed through unchanged.
type ToolWithAgentSessionDir interface {
	Tool

	AgentSessionDir(homeDir string) string
}

// RelaySocket is a proxy socket a tool listens on under HostRunDir(sandboxHome)
// that must reach the sandbox through the socket relay on backends where a
// unix socket cannot be bind-mounted (Docker on macOS, krun). Name is the
// socket's file name in the run directory on both sides. Aliases are extra
// guest paths the relay listens on for the same socket, spelled with the host
// home prefix like a HomeRelativeDest binding, for clients that derive a
// default path on their own instead of reading the environment.
type RelaySocket struct {
	Name    string
	Aliases []string
	// Required marks a socket the user asked for by name (`mode = "enforce"`):
	// a relay that cannot bring it into the sandbox fails the launch, as the
	// tool's own Start does for an unreachable host socket. Otherwise the
	// failure is announced and the launch goes on without the socket.
	Required bool
}

// ToolWithRelaySockets is implemented by tools whose proxy socket lives in the
// run directory. RelaySockets must return nothing while the proxy is not
// running: a relay listener with nothing behind it is a dead endpoint.
type ToolWithRelaySockets interface {
	Tool

	RelaySockets(homeDir string) []RelaySocket
}

// ToolWithHerdrLaunchScript is implemented by tools that declare a launch
// capability and want the scripts they run restricted.
//
// This is the herdr counterpart to ToolWithKittyLaunchPatterns, but it declares
// a ScriptPattern rather than argv patterns: herdr's `pane run` is invoked as
// `sh <path>`, so what needs validating is a script body, not a command line.
// Unlike the kitty case, a tool that declares a launch capability without a
// script pattern is denied rather than warned — an unconstrained script here
// means arbitrary host execution, so degraded-but-open is not a safe default.
type ToolWithHerdrLaunchScript interface {
	Tool

	// bounds carries the same meaning as in ToolWithKittyLaunchPatterns.
	HerdrLaunchScript(bounds cmdpattern.LaunchBounds) cmdpattern.ScriptPattern
}
