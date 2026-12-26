package tools

import (
	"os"
	"path/filepath"
)

func init() {
	Register(&OhMyZsh{})
}

// OhMyZsh provides oh-my-zsh framework configuration.
// Adds a sandbox indicator function that can be used in custom themes.
type OhMyZsh struct{ Mounting }

func (o *OhMyZsh) Name() string {
	return "oh-my-zsh"
}

func (o *OhMyZsh) Description() string {
	return "Oh My Zsh framework with sandbox indicator"
}

func (o *OhMyZsh) Available(homeDir string) bool {
	omzDir := filepath.Join(homeDir, ".oh-my-zsh")
	_, err := os.Stat(omzDir)
	return err == nil
}

func (o *OhMyZsh) Bindings(homeDir, sandboxHome string) []Binding {
	return []Binding{
		// Oh-my-zsh installation, the user's custom directory included. The
		// sandbox indicator comes from ShellInit. It used to be a generated
		// plugin as well, but a plugin has to sit in the custom directory, and
		// a mount below this one needs a mount point there: that is a write to
		// the host's copy, or a failed launch when this mount is read-only.
		{Source: filepath.Join(homeDir, ".oh-my-zsh"), Category: CategoryData, Optional: true},
	}
}

func (o *OhMyZsh) Environment(homeDir, sandboxHome string) []EnvVar {
	return nil
}

func (o *OhMyZsh) ShellInit(shell string) string {
	if shell != "zsh" {
		return ""
	}

	// Add sandbox indicator to RPROMPT if DEVSANDBOX is set
	return `
# Sandbox indicator for oh-my-zsh
if [[ -n "$DEVSANDBOX" ]]; then
  RPROMPT="%F{red}[sandbox${DEVSANDBOX_PROJECT:+:$DEVSANDBOX_PROJECT}]%f ${RPROMPT}"
fi`
}

func (o *OhMyZsh) Check(homeDir string) CheckResult {
	// oh-my-zsh is a directory, not a binary
	result := CheckResult{
		BinaryName:  "omz",
		InstallHint: "sh -c \"$(curl -fsSL https://raw.github.com/ohmyzsh/ohmyzsh/master/tools/install.sh)\"",
	}

	result.AddConfigPath(filepath.Join(homeDir, ".oh-my-zsh"))
	result.Available = len(result.ConfigPaths) > 0

	if !result.Available {
		result.AddIssue("~/.oh-my-zsh not found")
	}

	return result
}
