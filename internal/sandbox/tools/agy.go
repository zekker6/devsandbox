package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"

	"devsandbox/internal/notice"
)

func init() {
	Register(&Agy{})
}

// Agy provides Google Antigravity CLI (`agy`) integration.
//
// agy keeps its own state under ~/.gemini/antigravity-cli: settings.json, the
// updater lock, one SQLite database per conversation under conversations/, the
// workspace-to-conversation map behind `agy -c` under cache/, and - when no
// D-Bus Secret Service is reachable, which is always the case in the sandbox -
// the OAuth token file antigravity-oauth-token. A host agy with a keyring keeps
// its token there instead, so the sandbox has no host login to inherit. The
// home is therefore a persistent overlay: a login made in the sandbox survives
// restarts of that project's sandbox, as do conversations, while every write
// stays in the sandbox's upper layer and never reaches the host.
//
// ~/.gemini/config (MCP servers, hooks, plugins) is shared with the Antigravity
// IDE, which reads it back, so it is a tmpoverlay and never a writable bind.
// ~/.gemini/antigravity, the IDE's own directory holding its MCP OAuth tokens
// and conversations, is deliberately not mounted.
//
// agy has no config-directory override, so `gemini_dir` names a host directory
// to mount at ~/.gemini instead - a separate profile, the way overriding HOME
// gives one on the host.
type Agy struct {
	// geminiDir is the host directory mounted at ~/.gemini; empty means
	// ~/.gemini itself.
	geminiDir string
	// geminiDirErr is why the configured gemini_dir cannot be used. Nothing is
	// mounted then, rather than falling back to ~/.gemini: a profile chosen to
	// keep work and personal accounts apart must never quietly become the
	// other one.
	geminiDirErr error
}

type agyConfig struct {
	MountModeConfig
	GeminiDir string `toml:"gemini_dir"`
}

func (a *Agy) Name() string {
	return "agy"
}

func (a *Agy) Description() string {
	return "Google Antigravity CLI assistant"
}

// ConfigType implements ToolWithConfigType.
func (a *Agy) ConfigType() reflect.Type { return reflect.TypeFor[agyConfig]() }

// Configure implements ToolWithConfig. It assigns every field, because the
// registry singleton is configured more than once per launch.
func (a *Agy) Configure(globalCfg GlobalConfig, toolCfg map[string]any) {
	var cfg agyConfig
	decodeConfig(a.Name(), toolCfg, &cfg)
	a.geminiDir, a.geminiDirErr = "", nil
	if cfg.GeminiDir == "" {
		return
	}
	a.geminiDir, a.geminiDirErr = resolveGeminiDir(cfg.GeminiDir, globalCfg.HomeDir)
}

// resolveGeminiDir expands a `~/` or absolute gemini_dir and requires it to be
// an existing directory: every binding is Optional, so a missing one would
// otherwise mount nothing without a word.
func resolveGeminiDir(value, homeDir string) (string, error) {
	var dir string
	switch {
	case strings.HasPrefix(value, "~/"):
		if homeDir == "" {
			return "", errors.New("cannot expand ~/ without a home directory")
		}
		dir = filepath.Join(homeDir, value[2:])
	case filepath.IsAbs(value):
		dir = filepath.Clean(value)
	default:
		return "", fmt.Errorf("%q is not an absolute or ~/ path", value)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return dir, nil
}

// geminiDest is ~/.gemini as the sandbox sees it, spelled with the host home
// prefix like every HomeRelativeDest.
func (a *Agy) geminiDest(homeDir string) string {
	return filepath.Join(homeDir, ".gemini")
}

// geminiSource is the host directory mounted at ~/.gemini.
func (a *Agy) geminiSource(homeDir string) string {
	if a.geminiDir != "" {
		return a.geminiDir
	}
	return a.geminiDest(homeDir)
}

func (a *Agy) cliHome(homeDir string) string {
	return filepath.Join(a.geminiSource(homeDir), "antigravity-cli")
}

func (a *Agy) Available(homeDir string) bool {
	if _, err := exec.LookPath("agy"); err == nil {
		return true
	}
	_, err := os.Stat(a.cliHome(homeDir))
	return err == nil
}

func (a *Agy) Bindings(homeDir, sandboxHome string) []Binding {
	if a.geminiDirErr != nil {
		return nil
	}
	src, dst := a.geminiSource(homeDir), a.geminiDest(homeDir)
	// Dest is left empty for the default profile so the binding stays exactly
	// what it was; a profile directory needs it, and the Docker and krun
	// backends need HomeRelativeDest to find ~/.gemini under their own home.
	bind := func(rel string, category BindingCategory) Binding {
		b := Binding{
			Source:   filepath.Join(src, rel),
			Category: category,
			Optional: true,
		}
		if src != dst {
			b.Dest = filepath.Join(dst, rel)
			b.HomeRelativeDest = true
		}
		return b
	}
	return []Binding{
		// CLI home: token file, settings and conversations. Persistent so a
		// sandbox login and resume survive the sandbox.
		bind("antigravity-cli", CategoryData),
		// Shared with the Antigravity IDE: MCP servers, hooks, plugins, rules.
		bind("config", CategoryConfig),
		// Global instructions and skills, shared with gemini-cli.
		bind("GEMINI.md", CategoryConfig),
		bind("AGENTS.md", CategoryConfig),
		bind("skills", CategoryConfig),
	}
}

// Setup reports a gemini_dir that cannot be used. It runs in the running
// phase, hence Alert, and it does not fail the launch: the sandbox simply
// starts agy with an empty ~/.gemini.
func (a *Agy) Setup(homeDir, sandboxHome string) error {
	if a.geminiDirErr != nil {
		notice.Alert("tools.agy.gemini_dir: %v; nothing is mounted at ~/.gemini, so agy starts without a profile", a.geminiDirErr)
	}
	return nil
}

// Environment disables agy's background self-update. It renames the running
// binary aside and writes a new one into its install directory; ~/.local/bin
// is read-only in the sandbox, and an install directory the sandbox could
// write would let sandboxed code replace a binary the host runs.
func (a *Agy) Environment(homeDir, sandboxHome string) []EnvVar {
	return []EnvVar{
		{Name: "AGY_CLI_DISABLE_AUTO_UPDATE", Value: "true"},
	}
}

func (a *Agy) ShellInit(shell string) string {
	return ""
}

func (a *Agy) Check(homeDir string) CheckResult {
	result := CheckResult{
		BinaryName:  "agy",
		InstallHint: "curl -fsSL https://antigravity.google/cli/install.sh | bash",
	}

	if path, err := exec.LookPath("agy"); err == nil {
		result.BinaryPath = path
	}

	if _, err := os.Stat(a.cliHome(homeDir)); err == nil {
		result.ConfigPaths = append(result.ConfigPaths, a.cliHome(homeDir))
	}

	result.Available = result.BinaryPath != "" || len(result.ConfigPaths) > 0

	if !result.Available {
		result.Issues = append(result.Issues, "agy binary not found and no config exists")
	}
	if a.geminiDirErr != nil {
		result.Issues = append(result.Issues, "gemini_dir: "+a.geminiDirErr.Error())
	}

	return result
}

// Ensure interfaces are implemented.
var (
	_ Tool               = (*Agy)(nil)
	_ ToolWithCheck      = (*Agy)(nil)
	_ ToolWithConfig     = (*Agy)(nil)
	_ ToolWithConfigType = (*Agy)(nil)
	_ ToolWithSetup      = (*Agy)(nil)
)
