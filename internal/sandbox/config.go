package sandbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"devsandbox/internal/config"
	"devsandbox/internal/sandbox/mounts"
)

const (
	// SandboxBaseDir is the directory under ~/.local/share for sandbox data
	SandboxBaseDir = "devsandbox"

	// Leave room for home/.run/<pid> sockets under the default sandbox base.
	// This is a soft limit: an unusually long base can still exceed sun_path.
	maxSandboxNameBytes = 24
	nixOSSystemProfile  = "/run/current-system/sw"
)

// Shell represents a supported shell type
type Shell string

const (
	ShellFish Shell = "fish"
	ShellBash Shell = "bash"
	ShellZsh  Shell = "zsh"
)

type Config struct {
	HomeDir     string
	ProjectDir  string
	ProjectName string
	SandboxBase string // Base directory for all sandboxes (e.g., ~/.local/share/devsandbox)
	SandboxRoot string // ~/.local/share/devsandbox/<project>
	SandboxHome string // ~/.local/share/devsandbox/<project>/home (mounted at $HOME)
	XDGRuntime  string
	Shell       Shell  // Detected shell (fish, bash, zsh)
	ShellPath   string // Full path to shell binary

	// CommandPathPrefix is a backend-owned command directory restored after
	// shell and mise initialization. It is not a user configuration setting.
	CommandPathPrefix string

	// Isolation backend ("bwrap", "docker", "krun", or "seatbelt")
	Isolation IsolationType

	// Proxy settings
	ProxyEnabled bool
	ProxyPort    int
	// ProxyAuthToken is the per-session credential the proxy requires; it
	// rides in the exported proxy URL (proxyenv.URL).
	ProxyAuthToken string
	ProxyCAPath    string
	ProxyMITM      bool
	GatewayIP      string
	// ProxyExtraEnv is a list of additional env var names set to the proxy URL.
	ProxyExtraEnv []string
	// ProxyExtraCAEnv is a list of additional env var names set to the CA cert path.
	ProxyExtraCAEnv []string
	// EnvPassthrough is a list of host env var names to pass through to the sandbox.
	EnvPassthrough []string
	// EnvVars maps env var names to explicit values resolved from
	// config.SandboxConfig.Environment. Names here must be disjoint from
	// EnvPassthrough — overlap is rejected at config validation time.
	EnvVars map[string]string
	// SecretEnvVars is the part of the same config whose values a host command
	// printed. The backends keep these values off every command line. The names
	// are disjoint from EnvVars.
	SecretEnvVars map[string]string

	// True if network namespace is isolated (pasta)
	NetworkIsolated bool

	// PortForwardingRules contains validated port forwarding rules.
	PortForwardingRules []config.PortForwardingRule

	// DefaultMountMode is the global mount mode for tool bindings.
	// Values: "split", "overlay", "tmpoverlay", "readonly", "readwrite"
	DefaultMountMode string
	ToolsConfig      map[string]any // Per-tool configuration from config file

	// Custom mount settings
	MountsConfig *mounts.Engine // Compiled mount rules

	// ConfigVisibility controls how .devsandbox.toml is exposed to the sandbox
	// Values: "hidden", "readonly", "readwrite"
	ConfigVisibility string

	// HideEnvFiles controls whether .env files are hidden from the sandbox.
	// Default: true
	HideEnvFiles bool

	// Logger for reporting warnings and errors during sandbox setup.
	// If nil, log messages are silently dropped.
	Logger Logger

	// SessionID is a unique identifier for concurrent sessions.
	// Empty for the primary session, set to 8 hex chars for concurrent sessions.
	SessionID string

	// IsConcurrent is true when another session is already active for this project.
	// Concurrent sessions use session-scoped overlay dirs that are cleaned up on exit.
	IsConcurrent bool

	// GitRepoRoot is the main git repo root when ProjectDir is a worktree path.
	// Empty in non-worktree mode. When set, the sandbox binds <GitRepoRoot>/.git
	// at its host path (subject to git-mode semantics) so that the worktree's
	// .git file (which stores an absolute gitdir: pointer) resolves correctly.
	GitRepoRoot string

	// LaunchedAgent is the canonical name of the AI agent devsandbox was asked
	// to run, derived host-side from the command argv and empty when the command
	// is not a known agent. It is a trust anchor for the herdr proxy's agent
	// reporting, so it must reach every place a tool is configured: the builder
	// re-Configures tools after the active-tool runner has already started them,
	// and omitting it here would zero the anchor the running proxy was built on.
	LaunchedAgent string
}

// HasWorktree reports whether this Config is rooted at a git worktree
// distinct from the main repo root.
func (c *Config) HasWorktree() bool {
	return c.GitRepoRoot != "" && c.GitRepoRoot != c.ProjectDir
}

// Options allows customizing sandbox configuration.
type Options struct {
	// BasePath overrides the default sandbox base directory.
	BasePath string
}

func NewConfig(opts *Options) (*Config, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	baseDir := filepath.Join(homeDir, ".local", "share", SandboxBaseDir)
	if opts != nil && opts.BasePath != "" {
		baseDir = opts.BasePath
	}

	projectName := GenerateProjectName(projectDir)

	sandboxRoot, err := ResolveSandboxRoot(baseDir, projectDir)
	if err != nil {
		return nil, err
	}
	sandboxHome := SandboxHomePath(sandboxRoot)

	xdgRuntime := os.Getenv("XDG_RUNTIME_DIR")
	if xdgRuntime == "" {
		xdgRuntime = filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	}

	shell, shellPath := DetectShell()

	return &Config{
		HomeDir:     homeDir,
		ProjectDir:  projectDir,
		ProjectName: projectName,
		SandboxBase: baseDir,
		SandboxRoot: sandboxRoot,
		SandboxHome: sandboxHome,
		XDGRuntime:  xdgRuntime,
		Shell:       shell,
		ShellPath:   shellPath,
	}, nil
}

func DetectShell() (Shell, string) {
	return detectShell(os.Getenv("SHELL"), os.Stat)
}

func detectShell(shellEnv string, stat func(string) (os.FileInfo, error)) (Shell, string) {
	shellName := filepath.Base(shellEnv)

	switch {
	case strings.Contains(shellName, "fish"):
		return ShellFish, shellEnv
	case strings.Contains(shellName, "zsh"):
		return ShellZsh, shellEnv
	case strings.Contains(shellName, "bash"):
		return ShellBash, shellEnv
	}

	if nixOS, err := hasNixOSSystemProfile(stat); err == nil && nixOS {
		return ShellBash, nixOSSystemProfile + "/bin/bash"
	}
	return ShellBash, "/bin/bash"
}

func hasNixOSSystemProfile(stat func(string) (os.FileInfo, error)) (bool, error) {
	info, err := stat(nixOSSystemProfile)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect NixOS system profile %s: %w", nixOSSystemProfile, err)
	}
	return info.IsDir(), nil
}

var nonAlphanumericRe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

func SanitizeProjectName(name string) string {
	return nonAlphanumericRe.ReplaceAllString(name, "_")
}

// GenerateProjectName returns the full display name retained in metadata and prompts.
// Format: <basename>-<short-hash> (e.g., "myproject-a1b2c3d4").
func GenerateProjectName(projectDir string) string {
	basename := SanitizeProjectName(filepath.Base(projectDir))
	hash := sha256.Sum256([]byte(projectDir))
	shortHash := hex.EncodeToString(hash[:])[:8]
	return basename + "-" + shortHash
}

// GenerateSandboxName returns the directory name for a project. Names exceeding
// the soft byte limit use only the hash to leave room for Unix socket paths.
func GenerateSandboxName(projectDir string) string {
	name := GenerateProjectName(projectDir)
	if len(name) > maxSandboxNameBytes {
		return name[len(name)-8:]
	}
	return name
}

// ResolveSandboxRoot preserves existing legacy directories before applying the
// shorter naming scheme. Every current-project lookup must use the same choice.
func ResolveSandboxRoot(baseDir, projectDir string) (string, error) {
	name := GenerateSandboxName(projectDir)
	legacyName := GenerateProjectName(projectDir)
	if name != legacyName {
		legacyRoot := filepath.Join(baseDir, legacyName)
		info, err := os.Stat(legacyRoot)
		switch {
		case err == nil:
			if !info.IsDir() {
				return "", fmt.Errorf("legacy sandbox path %q is not a directory", legacyRoot)
			}
			return legacyRoot, nil
		case os.IsNotExist(err), errors.Is(err, syscall.ENAMETOOLONG):
			// A legacy name too long for the filesystem could never hold state.
		default:
			return "", fmt.Errorf("inspect legacy sandbox %q: %w", legacyRoot, err)
		}
	}
	return filepath.Join(baseDir, name), nil
}

func (c *Config) EnsureSandboxDirs() error {
	// The root holds devsandbox's own state for this sandbox: locks, logs,
	// sockets, overlay data. Only the owner may enter it. The chmod is for a
	// root that an earlier version created with 0755.
	if err := os.MkdirAll(c.SandboxRoot, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.SandboxRoot, 0o700); err != nil {
		return fmt.Errorf("restrict sandbox root: %w", err)
	}

	dirs := []string{
		".config",
		".cache",
		filepath.Join(".cache", "go-build"), // Go build cache (isolated)
		filepath.Join(".cache", "go-mod"),   // Go module cache (isolated)
		filepath.Join(".local", "share"),
		filepath.Join(".local", "state"),
		"go", // GOPATH (isolated)
	}

	if c.Isolation == IsolationSeatbelt {
		if err := c.ensureNativeHomeDirs(dirs); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(c.SandboxHome, 0o755); err != nil {
			return err
		}
		// The home is writable from inside the sandbox, so a path below it may be
		// a symlink the last session planted. os.Root refuses one that leaves the
		// home; os.MkdirAll would create the directories in its target.
		home, err := os.OpenRoot(c.SandboxHome)
		if err != nil {
			return err
		}
		defer func() { _ = home.Close() }()

		for _, dir := range dirs {
			if err := home.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create %s: %w", filepath.Join(c.SandboxHome, dir), err)
			}
		}
	}

	metadataPath := filepath.Join(c.SandboxRoot, MetadataFile)
	if _, err := os.Stat(metadataPath); os.IsNotExist(err) {
		m := CreateMetadata(c)
		if err := SaveMetadata(m, c.SandboxRoot); err != nil {
			return err
		}
	} else {
		m, err := LoadMetadata(c.SandboxRoot)
		if err == nil {
			// A new session starts with no OOM record: the mark reports what
			// happened to the session you are looking at, so leaving the
			// previous one in place would keep flagging a sandbox that has since
			// run fine.
			m.LastOOM = nil
			_ = m.UpdateLastUsed()
		}
	}

	return nil
}

// GenerateSessionID returns a random 8-character hex string for session identification.
func GenerateSessionID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate session ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// SandboxBasePath returns the base path for all sandboxes given a home directory
func SandboxBasePath(homeDir string) string {
	return filepath.Join(homeDir, ".local", "share", SandboxBaseDir)
}

// SandboxHomePath returns the sandbox home of the sandbox rooted at
// sandboxRoot. It is the one spelling of that path: the shared temp directory
// is keyed on a hash of it, so a caller that spells it differently - through a
// symlink, with a trailing slash, from a staged copy of the root - derives a
// name nothing ever created and removes nothing, silently.
func SandboxHomePath(sandboxRoot string) string {
	return filepath.Join(sandboxRoot, "home")
}

// Scratchpad directory layout.
const (
	// ScratchpadBaseDir is the directory under ~/.local/share for scratchpad
	// working directories. Deliberately separate from SandboxBaseDir so that
	// ListSandboxes does not enumerate scratchpad working dirs as bogus
	// sandbox entries.
	ScratchpadBaseDir = "devsandbox-scratchpads"

	// ScratchpadPrefix is prepended to the scratchpad name to form the
	// on-disk directory basename. The prefix flows through
	// GenerateSandboxName so sandbox state is visibly tagged in
	// `sandboxes list`.
	ScratchpadPrefix = "scratchpad-"

	// DefaultScratchpadName is used when the user runs
	// `devsandbox scratchpad` with no name argument.
	DefaultScratchpadName = "default"
)

// validScratchpadNameRe permits only characters that are safe as a
// filesystem path component and not confusable with flag syntax. Leading
// dashes are additionally rejected by ValidateScratchpadName.
var validScratchpadNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ScratchpadBasePath returns the base directory for scratchpad working dirs
// given a home directory. This location is outside SandboxBasePath on
// purpose (see ScratchpadBaseDir).
func ScratchpadBasePath(homeDir string) string {
	return filepath.Join(homeDir, ".local", "share", ScratchpadBaseDir)
}

// ScratchpadDir returns the working directory for a named scratchpad. The
// name must be validated with ValidateScratchpadName first.
func ScratchpadDir(homeDir, name string) string {
	return filepath.Join(ScratchpadBasePath(homeDir), ScratchpadPrefix+name)
}

// ValidateScratchpadName enforces the [a-zA-Z0-9._-]+ rule and rejects a
// few additional unsafe or confusing shapes.
func ValidateScratchpadName(name string) error {
	if name == "" {
		return fmt.Errorf("scratchpad name must not be empty")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("scratchpad name %q is reserved", name)
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("scratchpad name must not start with '-'")
	}
	if strings.HasPrefix(name, ScratchpadPrefix) {
		return fmt.Errorf("scratchpad name must not start with %q (reserved prefix)", ScratchpadPrefix)
	}
	if !validScratchpadNameRe.MatchString(name) {
		return fmt.Errorf("scratchpad name %q contains invalid characters (allowed: a-z, A-Z, 0-9, '.', '_', '-')", name)
	}
	return nil
}
