package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildShellCommand_Fish_Interactive(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellFish,
		ShellPath:   "/usr/bin/fish",
	}

	cmd := BuildShellCommand(cfg, []string{})

	if len(cmd) != 3 {
		t.Fatalf("Expected 3 elements, got %d: %v", len(cmd), cmd)
	}

	if cmd[0] != "/usr/bin/fish" {
		t.Errorf("Expected fish shell, got %s", cmd[0])
	}

	if cmd[1] != "-C" {
		t.Errorf("Expected -C flag, got %s", cmd[1])
	}

	if !strings.Contains(cmd[2], "mise activate fish") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(cmd[2], "fish_greeting") {
		t.Error("Expected fish_greeting in interactive mode")
	}

	if strings.Contains(cmd[2], "exec fish") {
		t.Error("Should use single fish -C invocation without double exec fish")
	}
}

func TestBuildShellCommand_Fish_SingleCommand(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellFish,
		ShellPath:   "/usr/bin/fish",
	}

	cmd := BuildShellCommand(cfg, []string{"npm", "install"})

	// No --no-config: a command must see the PATH and variables the user's
	// fish config sets, as an interactive shell does.
	if len(cmd) != 3 {
		t.Fatalf("Expected 3 elements, got %d: %v", len(cmd), cmd)
	}

	if cmd[0] != "/usr/bin/fish" {
		t.Errorf("Expected fish shell, got %s", cmd[0])
	}

	if cmd[1] != "-c" {
		t.Errorf("Expected -c flag, got %s", cmd[1])
	}

	if !strings.Contains(cmd[2], "mise activate fish") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(cmd[2], "npm install") {
		t.Error("Expected 'npm install' in command")
	}

	if strings.Contains(cmd[2], "fish_greeting") {
		t.Error("Should not have fish_greeting in single command mode")
	}
}

func TestBuildShellCommand_Bash_Interactive(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellBash,
		ShellPath:   "/bin/bash",
	}

	cmd := BuildShellCommand(cfg, []string{})

	if len(cmd) != 3 {
		t.Fatalf("Expected 3 elements, got %d: %v", len(cmd), cmd)
	}

	if cmd[0] != "/bin/bash" {
		t.Errorf("Expected bash shell, got %s", cmd[0])
	}

	script := cmd[len(cmd)-1]
	if !strings.Contains(script, "mise activate bash") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(script, "PS1=") {
		t.Error("Expected PS1 prompt in interactive mode")
	}

	if !strings.Contains(script, "exec bash") {
		t.Error("Expected exec bash in interactive mode")
	}
}

func TestBuildShellCommand_Bash_SingleCommand(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellBash,
		ShellPath:   "/bin/bash",
	}

	cmd := BuildShellCommand(cfg, []string{"npm", "install"})

	if cmd[0] != "/bin/bash" {
		t.Errorf("Expected bash shell, got %s", cmd[0])
	}

	script := cmd[len(cmd)-1]
	if !strings.Contains(script, "mise activate bash") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(script, "npm install") {
		t.Error("Expected 'npm install' in command")
	}
}

func TestBuildShellCommand_Zsh_Interactive(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellZsh,
		ShellPath:   "/usr/bin/zsh",
	}

	cmd := BuildShellCommand(cfg, []string{})

	if len(cmd) != 3 {
		t.Fatalf("Expected 3 elements, got %d: %v", len(cmd), cmd)
	}

	if cmd[0] != "/usr/bin/zsh" {
		t.Errorf("Expected zsh shell, got %s", cmd[0])
	}

	script := cmd[len(cmd)-1]
	if !strings.Contains(script, "mise activate zsh") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(script, "PROMPT=") {
		t.Error("Expected PROMPT in interactive mode")
	}

	if !strings.Contains(script, "exec zsh") {
		t.Error("Expected exec zsh in interactive mode")
	}
}

func TestBuildShellCommand_Zsh_SingleCommand(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellZsh,
		ShellPath:   "/usr/bin/zsh",
	}

	cmd := BuildShellCommand(cfg, []string{"npm", "install"})

	if cmd[0] != "/usr/bin/zsh" {
		t.Errorf("Expected zsh shell, got %s", cmd[0])
	}

	script := cmd[len(cmd)-1]
	if !strings.Contains(script, "mise activate zsh") {
		t.Error("Expected mise activation in command")
	}

	if !strings.Contains(script, "npm install") {
		t.Error("Expected 'npm install' in command")
	}
}

func TestDetectShell(t *testing.T) {
	tests := []struct {
		name          string
		shellEnv      string
		expectedShell Shell
		expectedPath  string
	}{
		{
			name:          "fish shell",
			shellEnv:      "/usr/bin/fish",
			expectedShell: ShellFish,
			expectedPath:  "/usr/bin/fish",
		},
		{
			name:          "bash shell",
			shellEnv:      "/bin/bash",
			expectedShell: ShellBash,
			expectedPath:  "/bin/bash",
		},
		{
			name:          "zsh shell",
			shellEnv:      "/usr/bin/zsh",
			expectedShell: ShellZsh,
			expectedPath:  "/usr/bin/zsh",
		},
		{
			name:          "zsh at bin",
			shellEnv:      "/bin/zsh",
			expectedShell: ShellZsh,
			expectedPath:  "/bin/zsh",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SHELL", tt.shellEnv)
			shell, path := DetectShell()
			if shell != tt.expectedShell {
				t.Errorf("DetectShell() shell = %v, want %v", shell, tt.expectedShell)
			}
			if path != tt.expectedPath {
				t.Errorf("DetectShell() path = %v, want %v", path, tt.expectedPath)
			}
		})
	}
}

func TestDetectShell_NixOSFallback(t *testing.T) {
	profile := t.TempDir()
	stat := func(path string) (os.FileInfo, error) {
		if path != "/run/current-system/sw" {
			t.Fatalf("stat path = %q, want the NixOS system profile", path)
		}
		return os.Stat(profile)
	}
	for _, shellEnv := range []string{"", "/bin/sh", "/usr/bin/nu"} {
		shell, path := detectShell(shellEnv, stat)
		if shell != ShellBash || path != "/run/current-system/sw/bin/bash" {
			t.Errorf("NixOS fallback for SHELL=%q = (%s, %q), want Bash in the system profile", shellEnv, shell, path)
		}
	}
}

func TestEscapeForShellDoubleQuote(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"simple", "simple"},
		{`has"quote`, `has\"quote`},
		{"has$dollar", `has\$dollar`},
		{"has`backtick`", "has\\`backtick\\`"},
		{`has\backslash`, `has\\backslash`},
		{`all"$` + "`" + `\special`, `all\"\$` + "\\`" + `\\special`},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := escapeForShellDoubleQuote(tt.input)
			if result != tt.expected {
				t.Errorf("escapeForShellDoubleQuote(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestEscapeForFishDoubleQuote(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"simple", "simple"},
		{`has"quote`, `has\"quote`},
		{"has$dollar", `has\$dollar`},
		{"has`backtick`", "has`backtick`"}, // backtick NOT escaped in fish
		{`has\backslash`, `has\\backslash`},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := escapeForFishDoubleQuote(tt.input)
			if result != tt.expected {
				t.Errorf("escapeForFishDoubleQuote(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestBuildShellCommand_ProjectNameEscaping(t *testing.T) {
	t.Run("bash escapes project name", func(t *testing.T) {
		cfg := &Config{
			ProjectName: `test"$(whoami)`,
			Shell:       ShellBash,
			ShellPath:   "/bin/bash",
		}
		cmd := BuildShellCommand(cfg, []string{})
		script := cmd[len(cmd)-1]
		// $ and " must be escaped in the output
		if !strings.Contains(script, `\$(whoami)`) {
			t.Errorf("bash prompt missing escaped $: %s", script)
		}
		if !strings.Contains(script, `\"`) {
			t.Errorf("bash prompt missing escaped quote: %s", script)
		}
	})

	t.Run("bash escapes backticks", func(t *testing.T) {
		cfg := &Config{
			ProjectName: "test`id`end",
			Shell:       ShellBash,
			ShellPath:   "/bin/bash",
		}
		cmd := BuildShellCommand(cfg, []string{})
		script := cmd[len(cmd)-1]
		if !strings.Contains(script, "\\`id\\`") {
			t.Errorf("bash prompt missing escaped backticks: %s", script)
		}
	})

	t.Run("zsh escapes project name", func(t *testing.T) {
		cfg := &Config{
			ProjectName: `test"$(whoami)`,
			Shell:       ShellZsh,
			ShellPath:   "/usr/bin/zsh",
		}
		cmd := BuildShellCommand(cfg, []string{})
		script := cmd[len(cmd)-1]
		if !strings.Contains(script, `\$(whoami)`) {
			t.Errorf("zsh prompt missing escaped $: %s", script)
		}
		if !strings.Contains(script, `\"`) {
			t.Errorf("zsh prompt missing escaped quote: %s", script)
		}
	})

	t.Run("fish escapes project name", func(t *testing.T) {
		cfg := &Config{
			ProjectName: `test"$(whoami)`,
			Shell:       ShellFish,
			ShellPath:   "/usr/bin/fish",
		}
		cmd := BuildShellCommand(cfg, []string{})
		script := cmd[len(cmd)-1]
		if !strings.Contains(script, `\$(whoami)`) {
			t.Errorf("fish greeting missing escaped $: %s", script)
		}
		if !strings.Contains(script, `\"`) {
			t.Errorf("fish greeting missing escaped quote: %s", script)
		}
	})
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		// Simple strings that don't need quoting
		{"simple", "simple"},
		{"file.txt", "file.txt"},
		{"path/to/file", "path/to/file"},
		{"-flag", "-flag"},
		{"--option=value", "--option=value"},

		// Empty string
		{"", "''"},

		// Strings with spaces need quoting
		{"hello world", "'hello world'"},
		{"test commit message", "'test commit message'"},

		// Strings with special characters
		{"file name.txt", "'file name.txt'"},
		{"$variable", "'$variable'"},
		{"`command`", "'`command`'"},
		{"path with spaces/file", "'path with spaces/file'"},
		{"foo*bar", "'foo*bar'"},
		{"foo?bar", "'foo?bar'"},

		// Strings with quotes need special escaping
		{"it's", "'it'\\''s'"},
		{"say 'hello'", "'say '\\''hello'\\'''"},

		// Double quotes
		{`say "hello"`, `'say "hello"'`},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := shellQuote(tt.input, ShellBash)
			if result != tt.expected {
				t.Errorf("shellQuote(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestShellJoinArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		expected string
	}{
		{
			name:     "simple command",
			args:     []string{"git", "status"},
			expected: "git status",
		},
		{
			name:     "command with flag",
			args:     []string{"git", "commit", "-m", "test message"},
			expected: "git commit -m 'test message'",
		},
		{
			name:     "command with special chars",
			args:     []string{"echo", "hello world", "$HOME"},
			expected: "echo 'hello world' '$HOME'",
		},
		{
			name:     "npm install",
			args:     []string{"npm", "install"},
			expected: "npm install",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shellJoinArgs(tt.args, ShellBash)
			if result != tt.expected {
				t.Errorf("shellJoinArgs(%v) = %q, want %q", tt.args, result, tt.expected)
			}
		})
	}
}

// TestBuildShellCommand_ArgsSurviveRealShell runs the generated -c string
// through each real shell and checks every argument arrives byte for byte.
func TestBuildShellCommand_ArgsSurviveRealShell(t *testing.T) {
	args := []string{
		"plain", "", "two words", `a\b`, `a\\b`, `trailing\`, `\'`, "it's",
		"=ls", "--opt=val", "$HOME", "`id`", "*", "~", "line\nbreak", `"dq"`,
	}
	for _, shell := range []Shell{ShellFish, ShellBash, ShellZsh} {
		t.Run(string(shell), func(t *testing.T) {
			bin, err := exec.LookPath(string(shell))
			if err != nil {
				t.Skipf("%s not installed", shell)
			}
			cfg := &Config{ProjectName: "testproject", Shell: shell, ShellPath: bin}
			argv := BuildShellCommand(cfg, append([]string{"printf", `<%s>\n`}, args...))

			home := t.TempDir()
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = []string{"PATH=", "HOME=" + home, "XDG_CONFIG_HOME=" + home, "ZDOTDIR=" + home}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("%s failed: %v\nstdout:\n%s\nstderr:\n%s", shell, err, out, stderr.String())
			}

			var want strings.Builder
			for _, a := range args {
				want.WriteString("<" + a + ">\n")
			}
			if string(out) != want.String() {
				t.Errorf("%s altered arguments:\ngot:\n%s\nwant:\n%s", shell, out, want.String())
			}
		})
	}
}

func TestBuildShellCommand_CommandPathPrefix(t *testing.T) {
	for _, shell := range []Shell{ShellBash, ShellZsh, ShellFish} {
		t.Run(string(shell), func(t *testing.T) {
			path, err := exec.LookPath(string(shell))
			if err != nil {
				t.Skipf("shell unavailable: %v", err)
			}
			base := t.TempDir()
			prefix, hijack := filepath.Join(base, "private' commands"), filepath.Join(base, "mise-bin")
			for _, dir := range []string{prefix, hijack} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(name, text string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(prefix, "prefix-probe"), "#!/bin/sh\nprintf protected")
			write(filepath.Join(hijack, "prefix-probe"), "#!/bin/sh\nprintf bypassed")
			activation := "export PATH=" + shellQuote(hijack, ShellBash) + ":\"$PATH\""
			if shell == ShellFish {
				activation = "set -gx PATH " + shellQuote(hijack, ShellFish) + " $PATH"
			}
			write(filepath.Join(base, "mise"), "#!/bin/sh\nprintf '%s\\n' "+shellQuote(activation, ShellBash))
			cfg := &Config{Shell: shell, ShellPath: path, CommandPathPrefix: prefix}
			args := BuildShellCommand(cfg, []string{"prefix-probe"})
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = []string{"PATH=" + base + ":" + os.Getenv("PATH"), "HOME=" + base, "XDG_CONFIG_HOME=" + base, "ZDOTDIR=" + base}
			if out, err := cmd.CombinedOutput(); err != nil || string(out) != "protected" {
				t.Fatalf("mise overrode command prefix: %s: %v", out, err)
			}
			if shell != ShellFish {
				return
			}
			if err := os.MkdirAll(filepath.Join(base, "fish"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(base, "fish/config.fish"), activation)
			args = BuildShellCommand(cfg, nil)
			interactive := exec.Command(args[0], args[1:]...)
			interactive.Env = cmd.Env
			interactive.Stdin = strings.NewReader("prefix-probe\nexit\n")
			if out, err := interactive.CombinedOutput(); err != nil || string(out) != "protected" {
				t.Fatalf("fish rc overrode command prefix: %s: %v", out, err)
			}
		})
	}
}

func TestBuildShellCommand_QuotedArgs(t *testing.T) {
	cfg := &Config{
		ProjectName: "testproject",
		Shell:       ShellBash,
		ShellPath:   "/bin/bash",
	}

	// Test command with spaces in argument
	cmd := BuildShellCommand(cfg, []string{"git", "commit", "-m", "test commit message"})

	if len(cmd) != 3 {
		t.Fatalf("Expected 3 elements, got %d: %v", len(cmd), cmd)
	}

	// The command should contain the properly quoted message
	script := cmd[len(cmd)-1]
	if !strings.Contains(script, "'test commit message'") {
		t.Errorf("Expected quoted message in command, got: %s", script)
	}
}
