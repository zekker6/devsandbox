package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/notice"
	"devsandbox/internal/source"

	"github.com/BurntSushi/toml"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.Proxy.IsEnabled() {
		t.Error("expected proxy to be disabled by default")
	}
	if cfg.Proxy.Port != 8080 {
		t.Errorf("expected default proxy port 8080, got %d", cfg.Proxy.Port)
	}
	if cfg.Sandbox.BasePath != "" {
		t.Error("expected empty base path by default")
	}
	if cfg.Overlay.GetDefault() != "split" {
		t.Errorf("expected overlay default to be 'split', got %q", cfg.Overlay.GetDefault())
	}
}

func TestOverlayGetDefault(t *testing.T) {
	tests := []struct {
		name     string
		cfg      OverlayConfig
		expected string
	}{
		{"nil default returns split", OverlayConfig{}, "split"},
		{"explicit split", OverlayConfig{Default: "split"}, "split"},
		{"explicit overlay", OverlayConfig{Default: "overlay"}, "overlay"},
		{"explicit tmpoverlay", OverlayConfig{Default: "tmpoverlay"}, "tmpoverlay"},
		{"explicit readonly", OverlayConfig{Default: "readonly"}, "readonly"},
		{"explicit readwrite", OverlayConfig{Default: "readwrite"}, "readwrite"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.GetDefault()
			if got != tt.expected {
				t.Errorf("GetDefault() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestValidate_OverlayDefault(t *testing.T) {
	valid := []string{"", "split", "overlay", "tmpoverlay", "readonly", "readwrite"}
	for _, v := range valid {
		cfg := &Config{Overlay: OverlayConfig{Default: v}}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate() with overlay.default=%q returned error: %v", v, err)
		}
	}

	cfg := &Config{Overlay: OverlayConfig{Default: "invalid"}}
	if err := cfg.Validate(); err == nil {
		t.Error("Validate() with overlay.default='invalid' should return error")
	}
}

func TestSandboxIsUseEmbeddedEnabled(t *testing.T) {
	tests := []struct {
		name     string
		enabled  *bool
		expected bool
	}{
		{"nil defaults to true", nil, true},
		{"explicit true", new(true), true},
		{"explicit false", new(false), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := SandboxConfig{UseEmbedded: tt.enabled}
			if got := sc.IsUseEmbeddedEnabled(); got != tt.expected {
				t.Errorf("IsUseEmbeddedEnabled() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestSandboxGetConfigVisibility(t *testing.T) {
	tests := []struct {
		name       string
		visibility ConfigVisibility
		expected   ConfigVisibility
	}{
		{"empty defaults to hidden", "", ConfigVisibilityHidden},
		{"explicit hidden", ConfigVisibilityHidden, ConfigVisibilityHidden},
		{"explicit readonly", ConfigVisibilityReadOnly, ConfigVisibilityReadOnly},
		{"explicit readwrite", ConfigVisibilityReadWrite, ConfigVisibilityReadWrite},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := SandboxConfig{ConfigVisibility: tt.visibility}
			if got := sc.GetConfigVisibility(); got != tt.expected {
				t.Errorf("GetConfigVisibility() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestProjectConfigMountSource(t *testing.T) {
	regular := t.TempDir()
	regularPath := filepath.Join(regular, LocalConfigFile)
	if err := os.WriteFile(regularPath, []byte("[sandbox]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The link names a host file the sandbox cannot otherwise reach.
	secret := filepath.Join(t.TempDir(), "credentials.toml")
	if err := os.WriteFile(secret, []byte("token = \"secret\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := t.TempDir()
	if err := os.Symlink(secret, filepath.Join(linked, LocalConfigFile)); err != nil {
		t.Fatal(err)
	}
	absent := t.TempDir()

	tests := []struct {
		name       string
		projectDir string
		visibility ConfigVisibility
		want       string
	}{
		{"absent", absent, ConfigVisibilityHidden, ""},
		{"empty is hidden", regular, "", os.DevNull},
		{"hidden", regular, ConfigVisibilityHidden, os.DevNull},
		{"readonly", regular, ConfigVisibilityReadOnly, regularPath},
		{"readwrite", regular, ConfigVisibilityReadWrite, ""},
		{"readonly symlink is hidden", linked, ConfigVisibilityReadOnly, os.DevNull},
		{"hidden symlink", linked, ConfigVisibilityHidden, os.DevNull},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ProjectConfigMountSource(tt.projectDir, tt.visibility); got != tt.want {
				t.Errorf("ProjectConfigMountSource() = %q, want %q", got, tt.want)
			}
		})
	}
}

// emptyTrustStore returns an empty trust store for tests that don't involve local configs.
func emptyTrustStore() *TrustStore {
	return &TrustStore{}
}

func TestLoadFromNonExistent(t *testing.T) {
	cfg, err := LoadFrom("/nonexistent/path/config.toml")
	if err != nil {
		t.Fatalf("unexpected error for non-existent file: %v", err)
	}

	// Should return default config
	if cfg.Proxy.IsEnabled() {
		t.Error("expected default config with proxy disabled")
	}
}

func TestLoadFromValidFile(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	content := `
[proxy]
enabled = true
port = 9090

[sandbox]
base_path = "~/sandbox"

[overlay]
default = "readonly"

[tools.git]
mode = "readwrite"
`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadFrom(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if !cfg.Proxy.IsEnabled() {
		t.Error("expected proxy to be enabled")
	}
	if cfg.Proxy.Port != 9090 {
		t.Errorf("expected port 9090, got %d", cfg.Proxy.Port)
	}
	if cfg.Overlay.GetDefault() != "readonly" {
		t.Errorf("expected overlay default 'readonly', got %q", cfg.Overlay.GetDefault())
	}

	// Check tool config
	gitCfg := cfg.GetToolConfig("git")
	if gitCfg == nil {
		t.Fatal("expected git config")
	}
	if mode, ok := gitCfg["mode"].(string); !ok || mode != "readwrite" {
		t.Errorf("expected git mode 'readwrite', got %v", gitCfg["mode"])
	}
}

func TestLoadFromUseEmbeddedFalse(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	content := `
[sandbox]
use_embedded = false
`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadFrom(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Sandbox.IsUseEmbeddedEnabled() {
		t.Error("expected use_embedded to be false")
	}
}

func TestLoadFromEmptyPath(t *testing.T) {
	cfg, err := LoadFrom("")
	if err != nil {
		t.Fatalf("unexpected error for empty path: %v", err)
	}

	// Should return default config
	if cfg.Proxy.IsEnabled() {
		t.Error("expected default config")
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("cannot get home dir")
	}

	tests := []struct {
		input    string
		expected string
	}{
		{"", ""},
		{"~", home},
		{"~/foo", filepath.Join(home, "foo")},
		{"~foo", "~foo"}, // Not expanded (no slash)
		{"/absolute", "/absolute"},
		{"relative", "relative"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := expandHome(tt.input)
			if got != tt.expected {
				t.Errorf("expandHome(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestGetToolConfig(t *testing.T) {
	cfg := &Config{
		Tools: map[string]any{
			"git": map[string]any{
				"mode": "readonly",
			},
			"invalid": "not a map",
		},
	}

	// Valid tool config
	gitCfg := cfg.GetToolConfig("git")
	if gitCfg == nil {
		t.Error("expected git config")
	}
	if mode := gitCfg["mode"]; mode != "readonly" {
		t.Errorf("expected mode 'readonly', got %v", mode)
	}

	// Non-existent tool
	if cfg.GetToolConfig("nonexistent") != nil {
		t.Error("expected nil for non-existent tool")
	}

	// Invalid type (not a map)
	if cfg.GetToolConfig("invalid") != nil {
		t.Error("expected nil for invalid tool config type")
	}

	// Nil tools map
	nilCfg := &Config{}
	if nilCfg.GetToolConfig("git") != nil {
		t.Error("expected nil for nil tools map")
	}
}

func TestLoadFromInvalidTOML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	// Invalid TOML content
	if err := os.WriteFile(configPath, []byte("invalid = [unclosed"), 0o644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	_, err := LoadFrom(configPath)
	if err == nil {
		t.Error("expected error for invalid TOML")
	}
}

func TestGenerateDefault(t *testing.T) {
	output := GenerateDefault()
	if len(output) == 0 {
		t.Error("expected non-empty default config")
	}
	if !contains(output, "[proxy]") {
		t.Error("expected [proxy] section in default config")
	}
	if !contains(output, "[sandbox]") {
		t.Error("expected [sandbox] section in default config")
	}
}

// TestGenerateDefaultRoundTrip asserts the generated template loads through the
// normal config loader and emits no keys the current schema has dropped.
func TestGenerateDefaultRoundTrip(t *testing.T) {
	output := GenerateDefault()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(output), 0o644); err != nil {
		t.Fatalf("write generated config: %v", err)
	}
	if _, err := LoadFrom(path); err != nil {
		t.Fatalf("generated config failed to load: %v", err)
	}

	var cfg Config
	md, err := toml.Decode(output, &cfg)
	if err != nil {
		t.Fatalf("decode generated config: %v", err)
	}
	for _, key := range md.Undecoded() {
		// Tools decodes into map[string]any, so its keys land in Undecoded even
		// though they are consumed; they are checked against the allowlist below.
		if strings.HasPrefix(key.String(), "tools.") {
			continue
		}
		t.Errorf("generated config emits key not in the schema: %s", key)
	}

	assertToolKeys(t, cfg.Tools)
}

// TestGenerateDefaultCommentedKeys asserts the template's commented example keys
// name real schema keys, and sit under the section a user uncommenting them in
// place would land in. Most of the template's documentation lives in commented
// lines that toml.Decode never sees, which is how an obsolete `[overlay] enabled`
// key survived several releases; TestGenerateDefaultRoundTrip covers only the
// handful of keys the template emits live.
func TestGenerateDefaultCommentedKeys(t *testing.T) {
	doc := uncommentTemplate(GenerateDefault())

	var cfg Config
	md, err := toml.Decode(doc, &cfg)
	if err != nil {
		t.Fatalf("uncommented template is not valid TOML: %v", err)
	}
	for _, key := range md.Undecoded() {
		// Tools and Proxy.Credentials decode into map[string]any, so their keys
		// land in Undecoded even though they are consumed.
		name := key.String()
		if strings.HasPrefix(name, "tools.") || strings.HasPrefix(name, "proxy.credentials.") {
			continue
		}
		t.Errorf("template documents a key the schema does not recognize: %s", name)
	}

	assertToolKeys(t, cfg.Tools)
}

// tomlKeyLine matches a bare `key = ...` assignment, so prose comments (which
// carry no `=`, or reach it only past a colon or leading punctuation) are left
// commented rather than being uncommented into invalid TOML.
var tomlKeyLine = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_."-]*\s*=`)

// uncommentTemplate returns the generated template with every commented table
// header and key assignment uncommented in place, so the whole documented
// surface reaches the decoder. Doubly commented lines (`# # key = ...`) stay
// commented: they are alternatives to the line above and would collide.
func uncommentTemplate(template string) string {
	var out []string
	for line := range strings.SplitSeq(template, "\n") {
		body, ok := strings.CutPrefix(strings.TrimSpace(line), "# ")
		if !ok {
			out = append(out, line)
			continue
		}
		body = strings.TrimSpace(body)
		if strings.HasPrefix(body, "#") {
			continue
		}
		if strings.HasPrefix(body, "[") || tomlKeyLine.MatchString(body) {
			out = append(out, body)
		}
	}
	return strings.Join(out, "\n")
}

// assertToolKeys checks the decoded [tools.*] sections against the keys each
// tool implementation actually reads. Tools is a map[string]any, so the decoder
// accepts anything and cannot report an unknown key itself. The allowlist mirrors
// the toolCfg[...] lookups in internal/sandbox/tools (plus mount_mode and
// ignore_global_config, read here in config.go) and must be updated alongside
// them; it is keyed per tool so a key valid for one tool is not accepted for all.
func assertToolKeys(t *testing.T, toolsCfg map[string]any) {
	t.Helper()

	knownToolKeys := map[string][]string{
		"git":    {"mode", "mount_mode"},
		"mise":   {"mount_mode", "ignore_global_config"},
		"docker": {"enabled", "socket", "mount_mode"},
		"portal": {"notifications", "mount_mode"},
		"kitty":  {"mode", "extra_capabilities", "mount_mode"},
		"herdr":  {"mode", "mount_mode"},
		"zellij": {"enabled", "mount_mode"},
	}

	for tool, raw := range toolsCfg {
		toolCfg, ok := raw.(map[string]any)
		if !ok {
			t.Errorf("tools.%s is not a table", tool)
			continue
		}
		known, ok := knownToolKeys[tool]
		if !ok {
			t.Errorf("template documents [tools.%s], which has no known key set", tool)
			continue
		}
		for key := range toolCfg {
			if !slices.Contains(known, key) {
				t.Errorf("generated config emits unrecognized key tools.%s.%s", tool, key)
			}
		}
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid default config",
			cfg:     DefaultConfig(),
			wantErr: false,
		},
		{
			name: "invalid port too low",
			cfg: &Config{
				Proxy: ProxyConfig{Port: 0},
			},
			wantErr: false, // 0 is allowed (means use default)
		},
		{
			name: "invalid port negative",
			cfg: &Config{
				Proxy: ProxyConfig{Port: -1},
			},
			wantErr: true,
			errMsg:  "proxy.port must be between",
		},
		{
			name: "invalid port too high",
			cfg: &Config{
				Proxy: ProxyConfig{Port: 70000},
			},
			wantErr: true,
			errMsg:  "proxy.port must be between",
		},
		{
			name: "valid port",
			cfg: &Config{
				Proxy: ProxyConfig{Port: 8080},
			},
			wantErr: false,
		},
		{
			name: "negative ask timeout",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{AskTimeout: -1},
				},
			},
			wantErr: true,
			errMsg:  "ask_timeout cannot be negative",
		},
		{
			name: "ask timeout too high",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{AskTimeout: 1000},
				},
			},
			wantErr: true,
			errMsg:  "ask_timeout cannot exceed",
		},
		{
			name: "negative max log body bytes",
			cfg: &Config{
				Proxy: ProxyConfig{MaxLogBodyBytes: new(-1)},
			},
			wantErr: true,
			errMsg:  "max_log_body_bytes cannot be negative",
		},
		{
			name: "zero max log body bytes",
			cfg: &Config{
				Proxy: ProxyConfig{MaxLogBodyBytes: new(0)},
			},
			wantErr: false, // explicit opt-out of body capture
		},
		{
			name: "path traversal in base path",
			cfg: &Config{
				Sandbox: SandboxConfig{BasePath: "/home/user/../../../etc/passwd"},
			},
			wantErr: true,
			errMsg:  "path contains traversal",
		},
		{
			name: "relative base path",
			cfg: &Config{
				Sandbox: SandboxConfig{BasePath: "relative/path"},
			},
			wantErr: true,
			errMsg:  "path must be absolute",
		},
		{
			name: "valid absolute base path",
			cfg: &Config{
				Sandbox: SandboxConfig{BasePath: "/home/user/.local/share/devsandbox"},
			},
			wantErr: false,
		},
		{
			name: "invalid filter action",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{DefaultAction: "invalid"},
				},
			},
			wantErr: true,
			errMsg:  "default_action must be",
		},
		{
			name: "valid filter actions",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{
						DefaultAction: "block",
						Rules: []ProxyFilterRule{
							{Pattern: "*.example.com", Action: "allow"},
							{Pattern: "bad.com", Action: "block"},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "empty rule pattern",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{
						Rules: []ProxyFilterRule{
							{Pattern: "", Action: "allow"},
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "pattern cannot be empty",
		},
		{
			name: "invalid rule action",
			cfg: &Config{
				Proxy: ProxyConfig{
					Filter: ProxyFilterConfig{
						Rules: []ProxyFilterRule{
							{Pattern: "*.com", Action: "invalid"},
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "action must be",
		},
		{
			name: "valid log_skip rules",
			cfg: &Config{
				Proxy: ProxyConfig{
					LogSkip: ProxyLogSkipConfig{
						Rules: []ProxyLogSkipRule{
							{Pattern: "telemetry.example.com"},
							{Pattern: "/v1/traces", Scope: "path", Type: "exact"},
							{Pattern: `^https://api\..*$`, Scope: "url", Type: "regex"},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "log_skip empty pattern",
			cfg: &Config{
				Proxy: ProxyConfig{
					LogSkip: ProxyLogSkipConfig{
						Rules: []ProxyLogSkipRule{{Pattern: ""}},
					},
				},
			},
			wantErr: true,
			errMsg:  "proxy.log_skip.rules[0].pattern cannot be empty",
		},
		{
			name: "log_skip invalid scope",
			cfg: &Config{
				Proxy: ProxyConfig{
					LogSkip: ProxyLogSkipConfig{
						Rules: []ProxyLogSkipRule{{Pattern: "x", Scope: "bogus"}},
					},
				},
			},
			wantErr: true,
			errMsg:  "proxy.log_skip.rules[0].scope must be",
		},
		{
			name: "log_skip invalid type",
			cfg: &Config{
				Proxy: ProxyConfig{
					LogSkip: ProxyLogSkipConfig{
						Rules: []ProxyLogSkipRule{{Pattern: "x", Type: "bogus"}},
					},
				},
			},
			wantErr: true,
			errMsg:  "proxy.log_skip.rules[0].type must be",
		},
		{
			name: "invalid isolation backend",
			cfg: &Config{
				Sandbox: SandboxConfig{Isolation: "podman"},
			},
			wantErr: true,
			errMsg:  "invalid isolation backend \"podman\": must be one of: auto, bwrap, docker, krun, seatbelt",
		},
		{
			name: "valid isolation backends",
			cfg: &Config{
				Sandbox: SandboxConfig{Isolation: IsolationDocker},
			},
			wantErr: false,
		},
		{
			name: "valid krun isolation backend",
			cfg: &Config{
				Sandbox: SandboxConfig{Isolation: IsolationKrun},
			},
			wantErr: false,
		},
		{
			name: "valid seatbelt isolation backend",
			cfg: &Config{
				Sandbox: SandboxConfig{Isolation: IsolationSeatbelt},
			},
			wantErr: false,
		},
		{
			name: "invalid docker memory",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{
						Resources: DockerResourcesConfig{Memory: "not-a-number"},
					},
				},
			},
			wantErr: true,
			errMsg:  "[sandbox.docker.resources]: invalid memory limit",
		},
		{
			name: "valid docker memory",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{
						Resources: DockerResourcesConfig{Memory: "4g"},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid docker cpus",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{
						Resources: DockerResourcesConfig{CPUs: "abc"},
					},
				},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.docker.resources] cpu limit",
		},
		{
			name: "valid docker cpus",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{
						Resources: DockerResourcesConfig{CPUs: "2.5"},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "zero docker cpus invalid",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{
						Resources: DockerResourcesConfig{CPUs: "0"},
					},
				},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.docker.resources] cpu limit",
		},
		{
			name: "invalid sandbox memory",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{Memory: "lots"},
				},
			},
			wantErr: true,
			errMsg:  "[sandbox.resources]: invalid memory limit",
		},
		{
			name: "valid sandbox resources",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{Memory: "512m", CPUs: "0.5", PIDs: 2048},
				},
			},
			wantErr: false,
		},
		// A zero memory limit is valid config: `docker --memory 0` is the
		// documented way to say unlimited, and rejecting it here would stop
		// devsandbox from starting at all for a docker or macOS user. Only the
		// systemd scope path rejects it, where MemoryMax=0 means the opposite;
		// see TestLimits_PropertiesErrors in internal/cgroups.
		{
			name: "zero sandbox memory accepted",
			cfg: &Config{
				Sandbox: SandboxConfig{Resources: ResourcesConfig{Memory: "0"}},
			},
			wantErr: false,
		},
		{
			name: "zero sandbox memory with suffix accepted",
			cfg: &Config{
				Sandbox: SandboxConfig{Resources: ResourcesConfig{Memory: "0g"}},
			},
			wantErr: false,
		},
		{
			name: "zero docker memory accepted",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Docker: DockerConfig{Resources: DockerResourcesConfig{Memory: "0m"}},
				},
			},
			wantErr: false,
		},
		// ParseFloat accepts these, and NaN fails every comparison, so a plain
		// positivity check lets both through to a backend as a nonsense quota.
		{
			name: "nan sandbox cpus",
			cfg: &Config{
				Sandbox: SandboxConfig{Resources: ResourcesConfig{CPUs: "NaN"}},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.resources] cpu limit",
		},
		{
			name: "infinite sandbox cpus",
			cfg: &Config{
				Sandbox: SandboxConfig{Resources: ResourcesConfig{CPUs: "Inf"}},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.resources] cpu limit",
		},
		{
			name: "invalid sandbox cpus",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUs: "abc"},
				},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.resources] cpu limit",
		},
		{
			name: "zero sandbox cpus invalid",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUs: "0"},
				},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.resources] cpu limit",
		},
		{
			name: "negative sandbox pids",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{PIDs: -1},
				},
			},
			wantErr: true,
			errMsg:  "invalid [sandbox.resources] pids limit",
		},
		{
			name: "zero sandbox pids accepted as unset",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{PIDs: 0},
				},
			},
			wantErr: false,
		},
		{
			name: "valid sandbox cpu_weight",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUWeight: 20},
				},
			},
			wantErr: false,
		},
		{
			name: "valid sandbox cpu_weight idle",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUWeight: cgroups.CPUWeightIdle},
				},
			},
			wantErr: false,
		},
		{
			name: "sandbox cpu_weight above max",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUWeight: 10001},
				},
			},
			wantErr: true,
			errMsg:  "[sandbox.resources]: invalid cpu_weight",
		},
		{
			name: "negative sandbox cpu_weight",
			cfg: &Config{
				Sandbox: SandboxConfig{
					Resources: ResourcesConfig{CPUWeight: -5},
				},
			},
			wantErr: true,
			errMsg:  "invalid cpu_weight",
		},
		{
			name: "valid otlp header_sources",
			cfg: &Config{
				Logging: LoggingConfig{
					Receivers: []ReceiverConfig{
						{
							Type:     "otlp",
							Endpoint: "http://localhost:4318/v1/logs",
							HeaderSources: map[string]source.Source{
								"Authorization": {Env: "OTLP_AUTH_TOKEN"},
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "otlp header_sources with empty source",
			cfg: &Config{
				Logging: LoggingConfig{
					Receivers: []ReceiverConfig{
						{
							Type:     "otlp",
							Endpoint: "http://localhost:4318/v1/logs",
							HeaderSources: map[string]source.Source{
								"Authorization": {},
							},
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "must set value, env, file, or command",
		},
		{
			name: "otlp header_sources with empty header name",
			cfg: &Config{
				Logging: LoggingConfig{
					Receivers: []ReceiverConfig{
						{
							Type:     "otlp",
							Endpoint: "http://localhost:4318/v1/logs",
							HeaderSources: map[string]source.Source{
								"": {Env: "OTLP_AUTH_TOKEN"},
							},
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "header name cannot be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				} else if tt.errMsg != "" && !contains(err.Error(), tt.errMsg) {
					t.Errorf("expected error containing %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestValidatePath(t *testing.T) {
	tests := []struct {
		path    string
		wantErr bool
	}{
		{"/absolute/path", false},
		{"/home/user/.config", false},
		{"relative/path", true},
		{"/path/with/../traversal", true},
		{"/normal/path", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			err := validatePath(tt.path)
			if tt.wantErr && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsAt(s, substr, 0))
}

func containsAt(s, substr string, start int) bool {
	for i := start; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestLoadWithProjectDir_IncludeMatch(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "config")
	projectDir := filepath.Join(tmpDir, "work", "myproject")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("failed to create config dir: %v", err)
	}
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("failed to create project dir: %v", err)
	}

	// Main config with include
	mainConfig := fmt.Sprintf(`
[proxy]
port = 8080

[[include]]
if = "dir:%s/**"
path = "%s"
`, filepath.Join(tmpDir, "work"), filepath.Join(configDir, "work.toml"))

	mainPath := filepath.Join(configDir, "config.toml")
	if err := os.WriteFile(mainPath, []byte(mainConfig), 0644); err != nil {
		t.Fatalf("failed to write main config: %v", err)
	}

	// Include file
	includeConfig := `
[proxy]
port = 9090
enabled = true
`
	if err := os.WriteFile(filepath.Join(configDir, "work.toml"), []byte(includeConfig), 0644); err != nil {
		t.Fatalf("failed to write include config: %v", err)
	}

	cfg, err := LoadWithProjectDir(mainPath, projectDir, &LoadOptions{
		TrustStore: emptyTrustStore(),
	})
	if err != nil {
		t.Fatalf("failed to load: %v", err)
	}

	if cfg.Proxy.Port != 9090 {
		t.Errorf("expected port 9090 from include, got %d", cfg.Proxy.Port)
	}
	if !cfg.Proxy.IsEnabled() {
		t.Error("expected proxy enabled from include")
	}
}

func TestLoadWithProjectDir_NoIncludeMatch(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "config")
	projectDir := filepath.Join(tmpDir, "personal", "myproject")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("failed to create config dir: %v", err)
	}
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("failed to create project dir: %v", err)
	}

	// Main config with include that won't match
	mainConfig := fmt.Sprintf(`
[proxy]
port = 8080

[[include]]
if = "dir:%s/**"
path = "%s"
`, filepath.Join(tmpDir, "work"), filepath.Join(configDir, "work.toml"))

	mainPath := filepath.Join(configDir, "config.toml")
	if err := os.WriteFile(mainPath, []byte(mainConfig), 0644); err != nil {
		t.Fatalf("failed to write main config: %v", err)
	}

	cfg, err := LoadWithProjectDir(mainPath, projectDir, &LoadOptions{
		TrustStore: emptyTrustStore(),
	})
	if err != nil {
		t.Fatalf("failed to load: %v", err)
	}

	// Should use base config values since include doesn't match
	if cfg.Proxy.Port != 8080 {
		t.Errorf("expected port 8080, got %d", cfg.Proxy.Port)
	}
}

func TestLoadWithProjectDir_MissingIncludeFile(t *testing.T) {
	tmpDir := t.TempDir()
	projectDir := filepath.Join(tmpDir, "work", "project")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("failed to create project dir: %v", err)
	}

	mainConfig := fmt.Sprintf(`
[proxy]
port = 8080

[[include]]
if = "dir:%s/**"
path = "/nonexistent/config.toml"
`, filepath.Join(tmpDir, "work"))

	mainPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(mainPath, []byte(mainConfig), 0644); err != nil {
		t.Fatalf("failed to write main config: %v", err)
	}

	// Missing include file should produce a warning and succeed
	cfg, err := LoadWithProjectDir(mainPath, projectDir, &LoadOptions{
		TrustStore: emptyTrustStore(),
	})
	if err != nil {
		t.Fatalf("missing include should warn, not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected config to be returned even with missing include")
	}
	// Verify the main config was still loaded correctly
	if cfg.Proxy.Port != 8080 {
		t.Errorf("expected proxy port 8080, got %d", cfg.Proxy.Port)
	}
}

func TestConfig_PortForwarding(t *testing.T) {
	content := `
[port_forwarding]
enabled = true

[[port_forwarding.rules]]
name = "devserver"
direction = "inbound"
protocol = "tcp"
host_port = 3000
sandbox_port = 3000

[[port_forwarding.rules]]
direction = "outbound"
host_port = 5432
sandbox_port = 5432
`
	tmpFile := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(tmpFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(tmpFile)
	if err != nil {
		t.Fatalf("LoadFrom failed: %v", err)
	}

	if !cfg.PortForwarding.IsEnabled() {
		t.Error("PortForwarding should be enabled")
	}
	if len(cfg.PortForwarding.Rules) != 2 {
		t.Errorf("expected 2 rules, got %d", len(cfg.PortForwarding.Rules))
	}

	// First rule: explicit name
	r1 := cfg.PortForwarding.Rules[0]
	if r1.Name != "devserver" {
		t.Errorf("expected name 'devserver', got %q", r1.Name)
	}
	if r1.Direction != "inbound" {
		t.Errorf("expected direction 'inbound', got %q", r1.Direction)
	}
	if r1.Protocol != "tcp" {
		t.Errorf("expected protocol 'tcp', got %q", r1.Protocol)
	}

	// Second rule: no name (will be auto-generated during validation)
	r2 := cfg.PortForwarding.Rules[1]
	if r2.Direction != "outbound" {
		t.Errorf("expected direction 'outbound', got %q", r2.Direction)
	}
}

func TestDockerConfig_Defaults(t *testing.T) {
	cfg := DockerConfig{}

	if !cfg.IsKeepContainerEnabled() {
		t.Error("KeepContainer should default to true")
	}
}

func TestDockerConfig_Dockerfile(t *testing.T) {
	content := `
[sandbox.docker]
dockerfile = "/custom/Dockerfile"
`
	tmpFile := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(tmpFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(tmpFile)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Sandbox.Docker.Dockerfile != "/custom/Dockerfile" {
		t.Errorf("expected dockerfile '/custom/Dockerfile', got %q", cfg.Sandbox.Docker.Dockerfile)
	}
}

func TestConfigDir(t *testing.T) {
	tmpDir := t.TempDir()
	origXDG := os.Getenv("XDG_CONFIG_HOME")
	if err := os.Setenv("XDG_CONFIG_HOME", tmpDir); err != nil {
		t.Fatalf("failed to set XDG_CONFIG_HOME: %v", err)
	}
	defer func() { _ = os.Setenv("XDG_CONFIG_HOME", origXDG) }()

	dir := ConfigDir()
	expected := filepath.Join(tmpDir, "devsandbox")
	if dir != expected {
		t.Errorf("ConfigDir() = %q, want %q", dir, expected)
	}
}

func TestDefaultDockerfilePath(t *testing.T) {
	tmpDir := t.TempDir()
	origXDG := os.Getenv("XDG_CONFIG_HOME")
	if err := os.Setenv("XDG_CONFIG_HOME", tmpDir); err != nil {
		t.Fatalf("failed to set XDG_CONFIG_HOME: %v", err)
	}
	defer func() { _ = os.Setenv("XDG_CONFIG_HOME", origXDG) }()

	path := DefaultDockerfilePath()
	expected := filepath.Join(tmpDir, "devsandbox", "Dockerfile")
	if path != expected {
		t.Errorf("DefaultDockerfilePath() = %q, want %q", path, expected)
	}
}

func TestSandboxConfig_GetIsolation(t *testing.T) {
	tests := []struct {
		isolation IsolationBackend
		expected  IsolationBackend
	}{
		{"", IsolationAuto},
		{IsolationAuto, IsolationAuto},
		{IsolationBwrap, IsolationBwrap},
		{IsolationDocker, IsolationDocker},
		{IsolationKrun, IsolationKrun},
		{IsolationSeatbelt, IsolationSeatbelt},
	}

	for _, tt := range tests {
		cfg := SandboxConfig{Isolation: tt.isolation}
		if got := cfg.GetIsolation(); got != tt.expected {
			t.Errorf("GetIsolation() = %s, want %s", got, tt.expected)
		}
	}
}

func TestSandboxConfig_ResolvedResources(t *testing.T) {
	tests := []struct {
		name     string
		sandbox  SandboxConfig
		expected ResourcesConfig
	}{
		{
			name:     "neither set",
			sandbox:  SandboxConfig{},
			expected: ResourcesConfig{},
		},
		{
			name: "only new section",
			sandbox: SandboxConfig{
				Resources: ResourcesConfig{Memory: "4g", CPUs: "2", PIDs: 2048},
			},
			expected: ResourcesConfig{Memory: "4g", CPUs: "2", PIDs: 2048},
		},
		{
			name: "only deprecated section",
			sandbox: SandboxConfig{
				Docker: DockerConfig{
					Resources: DockerResourcesConfig{Memory: "512m", CPUs: "0.5"},
				},
			},
			expected: ResourcesConfig{Memory: "512m", CPUs: "0.5"},
		},
		{
			name: "both set, new section wins",
			sandbox: SandboxConfig{
				Docker: DockerConfig{
					Resources: DockerResourcesConfig{Memory: "512m", CPUs: "0.5"},
				},
				Resources: ResourcesConfig{Memory: "4g", CPUs: "2"},
			},
			expected: ResourcesConfig{Memory: "4g", CPUs: "2"},
		},
		{
			name: "partial overlap combines new pids with deprecated memory",
			sandbox: SandboxConfig{
				Docker: DockerConfig{
					Resources: DockerResourcesConfig{Memory: "512m", CPUs: "0.5"},
				},
				Resources: ResourcesConfig{PIDs: 128},
			},
			expected: ResourcesConfig{Memory: "512m", CPUs: "0.5", PIDs: 128},
		},
		{
			name: "cpu weight comes from the new section only",
			sandbox: SandboxConfig{
				Docker: DockerConfig{
					Resources: DockerResourcesConfig{Memory: "512m"},
				},
				Resources: ResourcesConfig{CPUWeight: 20},
			},
			expected: ResourcesConfig{Memory: "512m", CPUWeight: 20},
		},
		{
			name: "new memory overrides deprecated, deprecated cpus kept",
			sandbox: SandboxConfig{
				Docker: DockerConfig{
					Resources: DockerResourcesConfig{Memory: "512m", CPUs: "0.5"},
				},
				Resources: ResourcesConfig{Memory: "8g"},
			},
			expected: ResourcesConfig{Memory: "8g", CPUs: "0.5"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.sandbox.ResolvedResources(); got != tt.expected {
				t.Errorf("ResolvedResources() = %+v, want %+v", got, tt.expected)
			}
		})
	}
}
func TestConfig_PortForwarding_Validation(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "invalid_direction",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "invalid"
host_port = 3000
sandbox_port = 3000
`,
			wantErr: "direction must be",
		},
		{
			name: "invalid_protocol",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "inbound"
protocol = "http"
host_port = 3000
sandbox_port = 3000
`,
			wantErr: "protocol must be",
		},
		{
			name: "invalid_host_port_zero",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "inbound"
host_port = 0
sandbox_port = 3000
`,
			wantErr: "host_port must be",
		},
		{
			name: "invalid_host_port_too_high",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "inbound"
host_port = 70000
sandbox_port = 3000
`,
			wantErr: "host_port must be",
		},
		{
			name: "duplicate_inbound_host_port",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
name = "first"
direction = "inbound"
host_port = 3000
sandbox_port = 3000
[[port_forwarding.rules]]
name = "second"
direction = "inbound"
host_port = 3000
sandbox_port = 4000
`,
			wantErr: "conflict",
		},
		{
			name: "duplicate_outbound_sandbox_port",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
name = "first"
direction = "outbound"
host_port = 5432
sandbox_port = 5432
[[port_forwarding.rules]]
name = "second"
direction = "outbound"
host_port = 5433
sandbox_port = 5432
`,
			wantErr: "conflict",
		},
		{
			name: "valid_same_port_different_protocol",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "inbound"
protocol = "tcp"
host_port = 3000
sandbox_port = 3000
[[port_forwarding.rules]]
direction = "inbound"
protocol = "udp"
host_port = 3000
sandbox_port = 3000
`,
			wantErr: "",
		},
		{
			name: "auto_generated_name",
			content: `
[port_forwarding]
enabled = true
[[port_forwarding.rules]]
direction = "inbound"
host_port = 8080
sandbox_port = 8080
`,
			wantErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpFile := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(tmpFile, []byte(tt.content), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadFrom(tmpFile)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}
}

func TestProxyRedactionConfig_ParseAndValidate(t *testing.T) {
	tomlStr := `
[proxy]
enabled = true

[proxy.redaction]
enabled = true
default_action = "block"

[[proxy.redaction.rules]]
name = "api-secret"
action = "block"
[proxy.redaction.rules.source]
env = "SECRET_TOKEN"

[[proxy.redaction.rules]]
name = "openai-pattern"
action = "redact"
pattern = "sk-[a-zA-Z0-9]+"
`
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(tomlStr), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(cfgPath)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}

	if cfg.Proxy.Redaction.DefaultAction != "block" {
		t.Errorf("default_action = %q, want %q", cfg.Proxy.Redaction.DefaultAction, "block")
	}
	if len(cfg.Proxy.Redaction.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(cfg.Proxy.Redaction.Rules))
	}
	if cfg.Proxy.Redaction.Rules[0].Name != "api-secret" {
		t.Errorf("rule[0].name = %q, want %q", cfg.Proxy.Redaction.Rules[0].Name, "api-secret")
	}
	if cfg.Proxy.Redaction.Rules[0].Source == nil {
		t.Fatal("rule[0].source is nil")
	}
	if cfg.Proxy.Redaction.Rules[0].Source.Env != "SECRET_TOKEN" {
		t.Errorf("rule[0].source.env = %q, want %q", cfg.Proxy.Redaction.Rules[0].Source.Env, "SECRET_TOKEN")
	}
	if cfg.Proxy.Redaction.Rules[1].Pattern != "sk-[a-zA-Z0-9]+" {
		t.Errorf("rule[1].pattern = %q, want %q", cfg.Proxy.Redaction.Rules[1].Pattern, "sk-[a-zA-Z0-9]+")
	}
}

func TestProxyRedactionConfig_ValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			"invalid default action",
			`[proxy.redaction]
enabled = true
default_action = "explode"`,
			"invalid default_action",
		},
		{
			"both source and pattern",
			`[proxy.redaction]
enabled = true
default_action = "block"
[[proxy.redaction.rules]]
pattern = "sk-.*"
[proxy.redaction.rules.source]
env = "TOKEN"`,
			"source and pattern are mutually exclusive",
		},
		{
			"neither source nor pattern",
			`[proxy.redaction]
enabled = true
default_action = "block"
[[proxy.redaction.rules]]
name = "empty"`,
			"either source or pattern is required",
		},
		{
			"invalid regex",
			`[proxy.redaction]
enabled = true
default_action = "block"
[[proxy.redaction.rules]]
pattern = "[invalid"`,
			"invalid regex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			cfgPath := filepath.Join(tmpDir, "config.toml")
			if err := os.WriteFile(cfgPath, []byte(tt.toml), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadFrom(cfgPath)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestSandboxEnvPassthrough_ParseAndValidate(t *testing.T) {
	tomlData := `
[sandbox]
env_passthrough = ["MY_API_KEY", "CUSTOM_TOOL_CONFIG", "CI"]
`
	cfg := DefaultConfig()
	if err := toml.Unmarshal([]byte(tomlData), cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sandbox.EnvPassthrough) != 3 {
		t.Fatalf("expected 3 env_passthrough entries, got %d", len(cfg.Sandbox.EnvPassthrough))
	}
	if cfg.Sandbox.EnvPassthrough[0] != "MY_API_KEY" {
		t.Errorf("expected first entry MY_API_KEY, got %q", cfg.Sandbox.EnvPassthrough[0])
	}
}

func TestSandboxEnvPassthrough_ValidationErrors(t *testing.T) {
	cfg := &Config{
		Sandbox: SandboxConfig{
			EnvPassthrough: []string{"VALID", ""},
		},
	}
	if err := cfg.Validate(); err == nil {
		t.Error("expected validation error for empty env_passthrough name")
	}
}

func TestProxyExtraEnv_ParseAndValidate(t *testing.T) {
	tomlStr := `
[proxy]
enabled = true
extra_env = ["YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "CUSTOM_PROXY"]
`
	cfg := &Config{}
	if err := toml.Unmarshal([]byte(tomlStr), cfg); err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	if len(cfg.Proxy.ExtraEnv) != 3 {
		t.Fatalf("expected 3 extra_env entries, got %d", len(cfg.Proxy.ExtraEnv))
	}
	if cfg.Proxy.ExtraEnv[0] != "YARN_HTTP_PROXY" {
		t.Errorf("expected first entry YARN_HTTP_PROXY, got %q", cfg.Proxy.ExtraEnv[0])
	}
}

func TestProxyExtraCAEnv_ParseAndValidate(t *testing.T) {
	tomlStr := `
[proxy]
enabled = true
extra_ca_env = ["MY_CA_BUNDLE", "CUSTOM_SSL_CERT"]
`
	cfg := &Config{}
	if err := toml.Unmarshal([]byte(tomlStr), cfg); err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	if len(cfg.Proxy.ExtraCAEnv) != 2 {
		t.Fatalf("expected 2 extra_ca_env entries, got %d", len(cfg.Proxy.ExtraCAEnv))
	}
	if cfg.Proxy.ExtraCAEnv[0] != "MY_CA_BUNDLE" {
		t.Errorf("expected first entry MY_CA_BUNDLE, got %q", cfg.Proxy.ExtraCAEnv[0])
	}
}

func TestProxyExtraCAEnv_ValidationErrors(t *testing.T) {
	cfg := &Config{
		Proxy: ProxyConfig{
			ExtraCAEnv: []string{"VALID", ""},
		},
	}
	if err := cfg.Validate(); err == nil {
		t.Error("expected validation error for empty extra_ca_env entry")
	}
}

func TestProxyExtraEnv_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		toml string
	}{
		{
			name: "empty var name",
			toml: `
[proxy]
extra_env = ["VALID", ""]
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			if err := toml.Unmarshal([]byte(tt.toml), cfg); err != nil {
				return // Parse failure is acceptable
			}
			if err := cfg.Validate(); err == nil {
				t.Error("expected validation error")
			}
		})
	}
}

func TestApplyIncludes_MissingFileWarns(t *testing.T) {
	projectDir := t.TempDir()
	cfg := &Config{
		Include: []Include{
			{If: "dir:" + projectDir, Path: "/nonexistent/path/config.toml"},
		},
	}
	result, err := applyIncludes(cfg, projectDir)
	if err != nil {
		t.Errorf("missing include should warn, not error: %v", err)
	}
	if result == nil {
		t.Error("should return config even with missing include")
	}
}

func TestMergeConfigs_RedactionEnabledCannotBeDisabledByOverlay(t *testing.T) {
	base := &Config{}
	base.Proxy.Redaction.Enabled = new(true)
	base.Proxy.Redaction.DefaultAction = "block"

	overlay := &Config{}
	overlay.Proxy.Redaction.Enabled = new(false)
	overlay.Proxy.Redaction.DefaultAction = "log"

	result := mergeConfigs(base, overlay)

	if result.Proxy.Redaction.Enabled == nil || !*result.Proxy.Redaction.Enabled {
		t.Error("overlay should not be able to disable globally-enabled redaction")
	}
	if result.Proxy.Redaction.DefaultAction != "block" {
		t.Errorf("overlay should not be able to weaken default action from block to %s",
			result.Proxy.Redaction.DefaultAction)
	}
}

func TestMergeConfigs_RedactionOverlayCanEnable(t *testing.T) {
	base := &Config{}
	overlay := &Config{}
	overlay.Proxy.Redaction.Enabled = new(true)

	result := mergeConfigs(base, overlay)

	if result.Proxy.Redaction.Enabled == nil || !*result.Proxy.Redaction.Enabled {
		t.Error("overlay should be able to enable redaction when base has no setting")
	}
}

func TestMergeConfigs_RedactionRulesAdditive(t *testing.T) {
	base := &Config{}
	base.Proxy.Redaction.Rules = []ProxyRedactionRule{{Name: "base-rule"}}

	overlay := &Config{}
	overlay.Proxy.Redaction.Rules = []ProxyRedactionRule{{Name: "overlay-rule"}}

	result := mergeConfigs(base, overlay)

	if len(result.Proxy.Redaction.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(result.Proxy.Redaction.Rules))
	}
	// Overlay rules should be prepended (higher priority)
	if result.Proxy.Redaction.Rules[0].Name != "overlay-rule" {
		t.Errorf("expected overlay rule first, got %s", result.Proxy.Redaction.Rules[0].Name)
	}
	if result.Proxy.Redaction.Rules[1].Name != "base-rule" {
		t.Errorf("expected base rule second, got %s", result.Proxy.Redaction.Rules[1].Name)
	}
}

func TestMergeConfigs_RedactionMostRestrictiveAction(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		overlay  string
		expected string
	}{
		{"block beats log", "block", "log", "block"},
		{"block beats redact", "block", "redact", "block"},
		{"redact beats log", "log", "redact", "redact"},
		{"overlay can escalate from log to block", "log", "block", "block"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Config{}
			base.Proxy.Redaction.DefaultAction = tt.base

			overlay := &Config{}
			overlay.Proxy.Redaction.DefaultAction = tt.overlay

			result := mergeConfigs(base, overlay)

			if result.Proxy.Redaction.DefaultAction != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, result.Proxy.Redaction.DefaultAction)
			}
		})
	}
}

func TestLoadConfigWithOptions_SkipLocalConfig(t *testing.T) {
	// Arrange: create a temp dir, chdir into it, drop a .devsandbox.toml
	// that would normally be merged into the config.
	tmp := t.TempDir()
	// On macOS, t.TempDir() returns a /var/folders/... path but os.Getwd()
	// after chdir returns the canonical /private/var/folders/... path because
	// /var is a symlink to /private/var. Resolve upfront so comparisons match.
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	localPath := filepath.Join(tmp, LocalConfigFile)
	localContent := []byte("[sandbox]\nbase_path = \"/should/not/appear\"\n")
	if err := os.WriteFile(localPath, localContent, 0o600); err != nil {
		t.Fatalf("write local config: %v", err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	// Act: load with SkipLocalConfig.
	cfg, _, projectDir, err := LoadConfigWithOptions(&LoadOptions{SkipLocalConfig: true})
	if err != nil {
		t.Fatalf("LoadConfigWithOptions: %v", err)
	}

	// Assert: the local override did NOT land in the merged config.
	if cfg.Sandbox.BasePath == "/should/not/appear" {
		t.Error("SkipLocalConfig=true did not skip local config")
	}
	if projectDir != tmp {
		t.Errorf("projectDir = %q, want %q", projectDir, tmp)
	}
}

func TestLoadConfigWithOptions_NilMatchesLoadConfig(t *testing.T) {
	tmp := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	a, _, _, errA := LoadConfig()
	b, _, _, errB := LoadConfigWithOptions(nil)
	if (errA == nil) != (errB == nil) {
		t.Fatalf("error mismatch: LoadConfig=%v LoadConfigWithOptions=%v", errA, errB)
	}
	if errA == nil && a.Sandbox.BasePath != b.Sandbox.BasePath {
		t.Errorf("base_path mismatch: %q vs %q", a.Sandbox.BasePath, b.Sandbox.BasePath)
	}
}

func TestPortForwardingConfig_AutoDetect(t *testing.T) {
	input := `
[port_forwarding]
enabled = true
auto_detect = true
scan_interval = "3s"
exclude_ports = [22, 80, 443]
`
	var cfg Config
	if _, err := toml.Decode(input, &cfg); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !cfg.PortForwarding.IsAutoDetectEnabled() {
		t.Error("expected auto_detect to be true")
	}
	if cfg.PortForwarding.GetScanInterval() != 3*time.Second {
		t.Errorf("scan_interval = %v, want 3s", cfg.PortForwarding.GetScanInterval())
	}
	if len(cfg.PortForwarding.ExcludePorts) != 3 {
		t.Errorf("exclude_ports len = %d, want 3", len(cfg.PortForwarding.ExcludePorts))
	}
}

func TestPortForwardingConfig_AutoDetectDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.PortForwarding.IsAutoDetectEnabled() {
		t.Error("auto_detect should default to false")
	}
	if cfg.PortForwarding.GetScanInterval() != 2*time.Second {
		t.Errorf("default scan_interval = %v, want 2s", cfg.PortForwarding.GetScanInterval())
	}
}

func TestValidate_PortForwardingScanInterval(t *testing.T) {
	for _, tt := range []struct {
		interval string
		wantErr  string
	}{
		{"", ""},
		{"2s", ""},
		{"1ns", ""},
		{"invalid", "invalid duration"},
		{"0", "must be positive"},
		{"0s", "must be positive"},
		{"-1s", "must be positive"},
		{"-1ns", "must be positive"},
	} {
		t.Run(tt.interval, func(t *testing.T) {
			cfg := &Config{PortForwarding: PortForwardingConfig{ScanInterval: tt.interval}}
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				if cfg.PortForwarding.GetScanInterval() <= 0 {
					t.Error("validated scan interval must be positive")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "port_forwarding.scan_interval") || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate = %v, want scan_interval error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestSandboxEnvironment_Parse(t *testing.T) {
	raw := `
[sandbox.environment.GH_TOKEN]
value = "placeholder"

[sandbox.environment.FROM_HOST]
env = "HOST_VAR"

[sandbox.environment.FROM_FILE]
file = "~/.secret"
`
	var cfg Config
	if _, err := toml.Decode(raw, &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := cfg.Sandbox.Environment
	if len(got) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(got))
	}
	if got["GH_TOKEN"].Value != "placeholder" {
		t.Errorf("GH_TOKEN.Value = %q", got["GH_TOKEN"].Value)
	}
	if got["FROM_HOST"].Env != "HOST_VAR" {
		t.Errorf("FROM_HOST.Env = %q", got["FROM_HOST"].Env)
	}
	if got["FROM_FILE"].File != "~/.secret" {
		t.Errorf("FROM_FILE.File = %q", got["FROM_FILE"].File)
	}
}

func TestSandboxEnvironment_ConflictWithPassthrough(t *testing.T) {
	cfg := &Config{
		Sandbox: SandboxConfig{
			EnvPassthrough: []string{"GH_TOKEN", "OTHER"},
			Environment: map[string]source.Source{
				"GH_TOKEN": {Value: "placeholder"},
			},
		},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error for var present in both env_passthrough and environment")
	}
	msg := err.Error()
	if !strings.Contains(msg, "GH_TOKEN") {
		t.Errorf("error should name the conflicting var; got %q", msg)
	}
	if !strings.Contains(msg, "env_passthrough") || !strings.Contains(msg, "environment") {
		t.Errorf("error should mention both sources; got %q", msg)
	}
}

func TestSandboxEnvironment_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]source.Source
		want string // substring of expected error message
	}{
		{
			name: "empty key",
			env:  map[string]source.Source{"": {Value: "x"}},
			want: "empty",
		},
		{
			name: "all source fields empty",
			env:  map[string]source.Source{"X": {}},
			want: "must set value, env, file, or command",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Sandbox: SandboxConfig{Environment: tt.env}}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Validate() err = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestProxyLogSkip_ParseAndValidate(t *testing.T) {
	tomlStr := `
[proxy]
enabled = true

[[proxy.log_skip.rules]]
pattern = "telemetry.example.com"

[[proxy.log_skip.rules]]
pattern = "*/v1/traces"
scope = "url"
type = "glob"

[[proxy.log_skip.rules]]
pattern = "/v1/metrics"
scope = "path"
type = "exact"
`
	cfg := &Config{}
	if err := toml.Unmarshal([]byte(tomlStr), cfg); err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	rules := cfg.Proxy.LogSkip.Rules
	if len(rules) != 3 {
		t.Fatalf("expected 3 log_skip rules, got %d", len(rules))
	}
	if rules[0].Pattern != "telemetry.example.com" || rules[0].Scope != "" || rules[0].Type != "" {
		t.Errorf("rule[0] = %+v, defaults not preserved", rules[0])
	}
	if rules[1].Pattern != "*/v1/traces" || rules[1].Scope != "url" || rules[1].Type != "glob" {
		t.Errorf("rule[1] = %+v, fields mismatched", rules[1])
	}
	if rules[2].Pattern != "/v1/metrics" || rules[2].Scope != "path" || rules[2].Type != "exact" {
		t.Errorf("rule[2] = %+v, fields mismatched", rules[2])
	}
}

func TestLoadWithProjectDir_DeprecatedDockerResourcesWarnsOnce(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "config.toml")
	projectDir := filepath.Join(tmpDir, "project")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}

	globalConfig := `
[sandbox.docker.resources]
memory = "4g"
cpus = "2"
`
	if err := os.WriteFile(globalPath, []byte(globalConfig), 0644); err != nil {
		t.Fatalf("write global config: %v", err)
	}

	localPath := filepath.Join(projectDir, LocalConfigFile)
	localConfig := `
[sandbox.docker.resources]
memory = "8g"
`
	if err := os.WriteFile(localPath, []byte(localConfig), 0644); err != nil {
		t.Fatalf("write local config: %v", err)
	}

	trustStore := &TrustStore{}
	hash, err := HashFile(localPath)
	if err != nil {
		t.Fatalf("hash local config: %v", err)
	}
	trustStore.AddTrust(projectDir, hash)

	stderr := captureDeprecationWarnings(t)

	cfg, err := LoadWithProjectDir(globalPath, projectDir, &LoadOptions{TrustStore: trustStore})
	if err != nil {
		t.Fatalf("LoadWithProjectDir: %v", err)
	}
	if cfg.Sandbox.Docker.Resources.Memory != "8g" {
		t.Errorf("memory = %q, want 8g", cfg.Sandbox.Docker.Resources.Memory)
	}

	if got := strings.Count(stderr.String(), "[sandbox.docker.resources] is deprecated"); got != 1 {
		t.Errorf("deprecation warning count = %d, want 1; output: %q", got, stderr.String())
	}

	// One command can load the config more than once - devsandbox doctor loads
	// it for the run and again for its config file check - and the same warning
	// twice reads like two separate problems.
	if _, err := LoadWithProjectDir(globalPath, projectDir, &LoadOptions{TrustStore: trustStore}); err != nil {
		t.Fatalf("second LoadWithProjectDir: %v", err)
	}
	if got := strings.Count(stderr.String(), "[sandbox.docker.resources] is deprecated"); got != 1 {
		t.Errorf("deprecation warning count after a second load = %d, want 1; output: %q", got, stderr.String())
	}
}

// captureDeprecationWarnings routes notices to a buffer and resets the
// once-per-process guard, so the count a test observes is its own and not
// whatever an earlier test in this binary already consumed.
func captureDeprecationWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	var stderr strings.Builder
	if err := notice.Setup("", false, &stderr); err != nil {
		t.Fatalf("notice.Setup: %v", err)
	}
	deprecatedDockerResourcesWarned = sync.Once{}
	t.Cleanup(func() {
		deprecatedDockerResourcesWarned = sync.Once{}
		_ = notice.Setup("", false, io.Discard)
	})
	return &stderr
}

// TestLoadFrom_CPUWeight pins the decoding of both cpu_weight forms through the
// real loader, including that a negative integer cannot reach the idle sentinel.
func TestLoadFrom_CPUWeight(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    cgroups.CPUWeight
		wantErr string
	}{
		{name: "integer", value: "20", want: 20},
		{name: "idle", value: `"idle"`, want: cgroups.CPUWeightIdle},
		{name: "minus one", value: "-1", wantErr: "invalid cpu_weight -1"},
		{name: "unknown string", value: `"low"`, wantErr: `the only string value is "idle"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			data := "[sandbox.resources]\ncpu_weight = " + tt.value + "\n"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			cfg, err := LoadFrom(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("LoadFrom() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFrom() unexpected error: %v", err)
			}
			if got := cfg.Sandbox.Resources.CPUWeight; got != tt.want {
				t.Errorf("cpu_weight = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadWithProjectDir_NoDeprecationWarningWithoutDockerResources(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "config.toml")
	projectDir := filepath.Join(tmpDir, "project")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}

	globalConfig := `
[sandbox.resources]
memory = "4g"
pids = 2048
`
	if err := os.WriteFile(globalPath, []byte(globalConfig), 0644); err != nil {
		t.Fatalf("write global config: %v", err)
	}

	stderr := captureDeprecationWarnings(t)

	cfg, err := LoadWithProjectDir(globalPath, projectDir, &LoadOptions{SkipLocalConfig: true})
	if err != nil {
		t.Fatalf("LoadWithProjectDir: %v", err)
	}
	if cfg.Sandbox.Resources.PIDs != 2048 {
		t.Errorf("pids = %d, want 2048", cfg.Sandbox.Resources.PIDs)
	}

	if strings.Contains(stderr.String(), "deprecated") {
		t.Errorf("unexpected deprecation warning: %q", stderr.String())
	}
}

// TestValidate_MaxLogBodyBytesUpperBound pins the limit against the reader:
// `devsandbox logs proxy` bounds a log line at 8 MiB, so a capture limit set
// past that produces records it refuses - and it drops the remainder of any
// file holding one.
func TestValidate_MaxLogBodyBytesUpperBound(t *testing.T) {
	tests := []struct {
		name    string
		value   int
		wantErr bool
	}{
		{"at the limit", MaxLogBodyBytesLimit, false},
		{"past the limit", MaxLogBodyBytesLimit + 1, true},
		{"far past the limit", 64 * 1024 * 1024, true},
		{"opt-out", 0, false},
		{"default", DefaultMaxLogBodyBytes, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := tt.value
			c := &Config{}
			c.Proxy.MaxLogBodyBytes = &v
			err := c.Validate()
			if tt.wantErr && err == nil {
				t.Fatalf("max_log_body_bytes = %d was accepted", tt.value)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("max_log_body_bytes = %d was rejected: %v", tt.value, err)
			}
		})
	}
}

// TestValidate_MaxRedactionScanBytes covers the one value the key cannot take:
// a negative limit would otherwise reach the proxy and refuse every body.
func TestValidate_MaxRedactionScanBytes(t *testing.T) {
	tests := []struct {
		name    string
		value   int
		wantErr bool
	}{
		{"unset", 0, false},
		{"explicit", 4 * 1024 * 1024, false},
		{"negative", -1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{}
			c.Proxy.Redaction.MaxScanBytes = tt.value
			err := c.Validate()
			if tt.wantErr && err == nil {
				t.Fatalf("max_scan_bytes = %d was accepted", tt.value)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("max_scan_bytes = %d was rejected: %v", tt.value, err)
			}
		})
	}
}

// TestGetMaxScanBytes pins the default for an unset key.
func TestGetMaxScanBytes(t *testing.T) {
	if got := (ProxyRedactionConfig{}).GetMaxScanBytes(); got != DefaultMaxRedactionScanBytes {
		t.Errorf("unset GetMaxScanBytes() = %d, want %d", got, DefaultMaxRedactionScanBytes)
	}
	if got := (ProxyRedactionConfig{MaxScanBytes: 42}).GetMaxScanBytes(); got != 42 {
		t.Errorf("explicit GetMaxScanBytes() = %d, want 42", got)
	}
}

// TestMergeProjectConfig_RedactionScanLimitOnlyTightens covers the direction the
// overlay may move the limit. The project file is writable from inside the
// sandbox, so a larger value there would be the sandbox choosing how much host
// memory one request may hold.
func TestMergeProjectConfig_RedactionScanLimitOnlyTightens(t *testing.T) {
	tests := []struct {
		name          string
		base, overlay int
		want          int
	}{
		{"overlay tightens", 4096, 1024, 1024},
		{"overlay widens", 1024, 4096, 1024},
		{"overlay widens past default", 0, DefaultMaxRedactionScanBytes * 2, 0},
		{"overlay tightens from default", 0, 1024, 1024},
		{"overlay unset", 2048, 0, 2048},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Config{}
			base.Proxy.Redaction.MaxScanBytes = tt.base
			overlay := &Config{}
			overlay.Proxy.Redaction.MaxScanBytes = tt.overlay

			got := mergeProjectConfig(base, overlay).Proxy.Redaction.MaxScanBytes
			if got != tt.want {
				t.Errorf("merged max_scan_bytes = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestMergeProjectConfig_LogBodyLimitOnlyTightens pins the same policy for the
// request-log capture limit, which merged unconditionally beside it. 0 is the
// value that matters: it records no bodies at all, so an unconditional merge
// let a .devsandbox.toml writable from inside the sandbox blank the sandbox's
// own audit trail.
func TestMergeProjectConfig_LogBodyLimitOnlyTightens(t *testing.T) {
	ptr := func(v int) *int { return &v }
	tests := []struct {
		name          string
		base, overlay *int
		want          int
	}{
		{"overlay tightens", ptr(4096), ptr(1024), 1024},
		{"overlay widens", ptr(1024), ptr(4096), 1024},
		{"overlay disables body capture", ptr(4096), ptr(0), 4096},
		{"overlay tightens from default", nil, ptr(1024), 1024},
		{"overlay widens past default", nil, ptr(DefaultMaxLogBodyBytes * 2), DefaultMaxLogBodyBytes},
		{"overlay unset", ptr(2048), nil, 2048},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Config{}
			base.Proxy.MaxLogBodyBytes = tt.base
			overlay := &Config{}
			overlay.Proxy.MaxLogBodyBytes = tt.overlay

			got := mergeProjectConfig(base, overlay).Proxy.GetMaxLogBodyBytes()
			if got != tt.want {
				t.Errorf("merged max_log_body_bytes = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestMergeConfigs_TrustedOverlayMayRaiseLimits is the other half of
// TestMergeProjectConfig_RedactionScanLimitOnlyTightens.
//
// mergeConfigs merges two kinds of file: the project-local `.devsandbox.toml`,
// which the sandbox can rewrite, and `[[include]]` files, which are host-owned
// config the user wrote. Clamping in mergeConfigs applied the project file's
// rule to both, so an include raising either limit was silently ignored - a
// limit the user configured failing to apply with no error, which is the one
// failure mode a limit must never have. The clamp lives in mergeProjectConfig.
func TestMergeConfigs_TrustedOverlayMayRaiseLimits(t *testing.T) {
	ptr := func(v int) *int { return &v }

	base := &Config{}
	base.Proxy.Redaction.MaxScanBytes = 1024
	base.Proxy.MaxLogBodyBytes = ptr(1024)

	overlay := &Config{}
	overlay.Proxy.Redaction.MaxScanBytes = 4096
	overlay.Proxy.MaxLogBodyBytes = ptr(4096)

	merged := mergeConfigs(base, overlay)
	if got := merged.Proxy.Redaction.MaxScanBytes; got != 4096 {
		t.Errorf("include raised max_scan_bytes to 4096, merged = %d", got)
	}
	if got := merged.Proxy.GetMaxLogBodyBytes(); got != 4096 {
		t.Errorf("include raised max_log_body_bytes to 4096, merged = %d", got)
	}

	// The same overlay through the project-file path is clamped back.
	clamped := mergeProjectConfig(base, overlay)
	if got := clamped.Proxy.Redaction.MaxScanBytes; got != 1024 {
		t.Errorf("project file raised max_scan_bytes, merged = %d, want 1024", got)
	}
	if got := clamped.Proxy.GetMaxLogBodyBytes(); got != 1024 {
		t.Errorf("project file raised max_log_body_bytes, merged = %d, want 1024", got)
	}
}

func TestDefaultConfig_ShellWrappersEmpty(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.ShellWrappers.Commands != nil {
		t.Errorf("default shell_wrappers.commands = %v, want nil", cfg.ShellWrappers.Commands)
	}
	if got := cfg.ShellWrappers.EffectiveCommands(); len(got) != 0 {
		t.Errorf("default EffectiveCommands() = %v, want empty", got)
	}
}

func TestLoadFrom_ShellWrappers(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"absent section", "[proxy]\nport = 8080\n", nil},
		{"empty section", "[shell_wrappers]\n", nil},
		{"empty list", "[shell_wrappers]\ncommands = []\n", nil},
		{"commands", "[shell_wrappers]\ncommands = [\"npm\", \"bun\", \"node\"]\n", []string{"bun", "node", "npm"}},
		{"duplicates", "[shell_wrappers]\ncommands = [\"npm\", \"node\", \"npm\"]\n", []string{"node", "npm"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := LoadFrom(path)
			if err != nil {
				t.Fatalf("LoadFrom: %v", err)
			}
			if got := cfg.ShellWrappers.EffectiveCommands(); !slices.Equal(got, tt.want) {
				t.Errorf("EffectiveCommands() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShellWrappersConfig_EffectiveCommandsDoesNotMutate(t *testing.T) {
	s := ShellWrappersConfig{Commands: []string{"npm", "bun", "npm"}}
	got := s.EffectiveCommands()
	if !slices.Equal(got, []string{"bun", "npm"}) {
		t.Fatalf("EffectiveCommands() = %v, want [bun npm]", got)
	}
	if !slices.Equal(s.Commands, []string{"npm", "bun", "npm"}) {
		t.Errorf("EffectiveCommands mutated Commands to %v", s.Commands)
	}
}

func TestValidate_ShellWrappersCommands(t *testing.T) {
	tests := []struct {
		name     string
		commands []string
		wantErr  []string
	}{
		{"valid", []string{"npm", "bun", "config"}, nil},
		{"empty name", []string{"npm", ""}, []string{"shell_wrappers.commands[1]", "empty command name"}},
		{"path", []string{"/usr/bin/npm"}, []string{"shell_wrappers.commands[0]", `"/usr/bin/npm"`}},
		{"reserved word", []string{"npm", "bun", "exec"}, []string{"shell_wrappers.commands[2]", `"exec"`}},
		{"bypass suffix", []string{"npm-no-ds"}, []string{"shell_wrappers.commands[0]", `"npm-no-ds"`}},
		{"agent", []string{"claude"}, []string{"shell_wrappers.commands[0]", `"claude"`}},
		{"devsandbox", []string{"devsandbox"}, []string{"shell_wrappers.commands[0]", `"devsandbox"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ShellWrappers.Commands = tt.commands
			err := cfg.Validate()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %v", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() error = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestLoadFrom_ShellWrappersInvalidRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[shell_wrappers]\ncommands = [\"npm\", \"npm-no-ds\"]\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := LoadFrom(path)
	if err == nil || !strings.Contains(err.Error(), "shell_wrappers.commands[1]") {
		t.Fatalf("LoadFrom error = %v, want shell_wrappers.commands[1] rejection", err)
	}
}

// generatedShellWrappersBlock is the documented [shell_wrappers] example. It is
// pinned verbatim so the template keeps showing the section as opt-in.
const generatedShellWrappersBlock = `# Shell command wrappers
# Commands listed here run inside devsandbox when typed in a host shell that
# evaluates "devsandbox shell-wrappers activate". Nothing is wrapped by default.
# Lists from this file, matching includes, and a trusted .devsandbox.toml are
# combined. "<name>-no-ds" or "command <name>" still runs the host command.
#
# [shell_wrappers]
# commands = ["npm", "bun", "node"]
`

func TestGenerateDefault_ShellWrappersExampleEnablesNothing(t *testing.T) {
	output := GenerateDefault()
	if !strings.Contains(output, generatedShellWrappersBlock) {
		t.Fatalf("generated config does not contain the [shell_wrappers] example:\n%s", generatedShellWrappersBlock)
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(output), 0o644); err != nil {
		t.Fatalf("write generated config: %v", err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("generated config failed to load: %v", err)
	}
	if got := cfg.ShellWrappers.EffectiveCommands(); len(got) != 0 {
		t.Errorf("generated config wraps %v by default, want nothing", got)
	}

	var uncommented Config
	if _, err := toml.Decode(uncommentTemplate(output), &uncommented); err != nil {
		t.Fatalf("decode uncommented template: %v", err)
	}
	// Only the section under test: other commented examples, such as a
	// "~"-relative base_path, are valid solely after LoadFrom expands them.
	example := Config{ShellWrappers: uncommented.ShellWrappers}
	if err := example.Validate(); err != nil {
		t.Errorf("uncommented [shell_wrappers] example fails validation: %v", err)
	}
	if got := uncommented.ShellWrappers.EffectiveCommands(); !slices.Equal(got, []string{"bun", "node", "npm"}) {
		t.Errorf("uncommented example commands = %v, want [bun node npm]", got)
	}
}

func TestValidate_CAKeyType(t *testing.T) {
	for _, v := range []string{"", CAKeyTypeECDSA, CAKeyTypeRSA} {
		cfg := DefaultConfig()
		cfg.Proxy.CAKeyType = v
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate() with proxy.ca_key_type=%q returned error: %v", v, err)
		}
	}
	for _, v := range []string{"RSA", "ed25519", "rsa4096"} {
		cfg := DefaultConfig()
		cfg.Proxy.CAKeyType = v
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate() with proxy.ca_key_type=%q should return error", v)
		}
	}
}
