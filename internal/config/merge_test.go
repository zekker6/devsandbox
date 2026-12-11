// internal/config/merge_test.go
package config

import (
	"slices"
	"testing"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/source"
)

func Test_mergeConfigs_ScalarOverride(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			Enabled: new(false),
			Port:    8080,
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			Enabled: new(true),
			Port:    9090,
		},
	}

	result := mergeConfigs(base, overlay)

	if !result.Proxy.IsEnabled() {
		t.Error("expected proxy.enabled to be overridden to true")
	}
	if result.Proxy.Port != 9090 {
		t.Errorf("expected port 9090, got %d", result.Proxy.Port)
	}
}

func Test_mergeConfigs_ToolsDeepMerge(t *testing.T) {
	base := &Config{
		Tools: map[string]any{
			"git":  map[string]any{"mode": "readonly"},
			"mise": map[string]any{"writable": false},
		},
	}
	overlay := &Config{
		Tools: map[string]any{
			"git": map[string]any{"mode": "readwrite"},
		},
	}

	result := mergeConfigs(base, overlay)

	gitCfg := result.GetToolConfig("git")
	if gitCfg["mode"] != "readwrite" {
		t.Errorf("expected git mode 'readwrite', got %v", gitCfg["mode"])
	}

	miseCfg := result.GetToolConfig("mise")
	if miseCfg == nil {
		t.Error("expected mise config to be preserved from base")
	}
}

func Test_mergeConfigs_ArrayConcat(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			Filter: ProxyFilterConfig{
				Rules: []ProxyFilterRule{
					{Pattern: "*.github.com", Action: "allow"},
				},
			},
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			Filter: ProxyFilterConfig{
				Rules: []ProxyFilterRule{
					{Pattern: "*.npm.com", Action: "allow"},
				},
			},
		},
	}

	result := mergeConfigs(base, overlay)

	if len(result.Proxy.Filter.Rules) != 2 {
		t.Errorf("expected 2 rules, got %d", len(result.Proxy.Filter.Rules))
	}
	// Overlay rules come first (higher priority)
	if result.Proxy.Filter.Rules[0].Pattern != "*.npm.com" {
		t.Error("expected overlay rule first")
	}
	if result.Proxy.Filter.Rules[1].Pattern != "*.github.com" {
		t.Error("expected base rule second")
	}
}

func Test_mergeConfigs_LogSkipRulesPrepend(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			LogSkip: ProxyLogSkipConfig{
				Rules: []ProxyLogSkipRule{
					{Pattern: "base.example.com"},
				},
			},
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			LogSkip: ProxyLogSkipConfig{
				Rules: []ProxyLogSkipRule{
					{Pattern: "overlay.example.com"},
					{Pattern: "/v1/traces", Scope: "path", Type: "exact"},
				},
			},
		},
	}

	result := mergeConfigs(base, overlay)

	if len(result.Proxy.LogSkip.Rules) != 3 {
		t.Fatalf("expected 3 log_skip rules, got %d", len(result.Proxy.LogSkip.Rules))
	}
	// Overlay rules come first (higher priority, first-match-wins)
	if result.Proxy.LogSkip.Rules[0].Pattern != "overlay.example.com" {
		t.Errorf("expected overlay.example.com first, got %q", result.Proxy.LogSkip.Rules[0].Pattern)
	}
	if result.Proxy.LogSkip.Rules[1].Pattern != "/v1/traces" {
		t.Errorf("expected /v1/traces second, got %q", result.Proxy.LogSkip.Rules[1].Pattern)
	}
	if result.Proxy.LogSkip.Rules[2].Pattern != "base.example.com" {
		t.Errorf("expected base.example.com last, got %q", result.Proxy.LogSkip.Rules[2].Pattern)
	}
}

func Test_mergeConfigs_NilOverlay(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{Port: 8080},
	}

	result := mergeConfigs(base, nil)

	if result.Proxy.Port != 8080 {
		t.Error("expected base config unchanged with nil overlay")
	}
}

func Test_mergeConfigs_ExplicitFalseOverridesTrue(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			Enabled: new(true),
			Port:    8080,
		},
	}
	// Explicit false should override true
	overlay := &Config{
		Proxy: ProxyConfig{
			Enabled: new(false),
		},
	}

	result := mergeConfigs(base, overlay)

	if result.Proxy.IsEnabled() {
		t.Error("explicit false should override true")
	}
	// Port should remain from base since overlay is 0
	if result.Proxy.Port != 8080 {
		t.Errorf("expected port 8080, got %d", result.Proxy.Port)
	}
}

func Test_mergeConfigs_NilValuesNotOverride(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			Enabled: new(true),
			Port:    9090,
		},
	}
	// Overlay with nil/zero values should not override
	overlay := &Config{
		Proxy: ProxyConfig{
			// Enabled: nil (not set)
			// Port: 0 (zero value)
		},
	}

	result := mergeConfigs(base, overlay)

	if !result.Proxy.IsEnabled() {
		t.Error("nil value should not override true")
	}
	if result.Proxy.Port != 9090 {
		t.Error("zero value should not override non-zero port")
	}
}

func Test_mergeConfigs_CredentialsDeepMerge(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			Credentials: map[string]any{
				"github": map[string]any{"enabled": true},
				"gitlab": map[string]any{"enabled": false},
			},
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			Credentials: map[string]any{
				"github": map[string]any{"enabled": false},
			},
		},
	}

	result := mergeConfigs(base, overlay)

	ghCfg, ok := result.Proxy.Credentials["github"].(map[string]any)
	if !ok {
		t.Fatal("expected github credentials config")
	}
	if ghCfg["enabled"] != false {
		t.Errorf("expected github enabled=false from overlay, got %v", ghCfg["enabled"])
	}

	glCfg, ok := result.Proxy.Credentials["gitlab"].(map[string]any)
	if !ok {
		t.Fatal("expected gitlab credentials config preserved from base")
	}
	if glCfg["enabled"] != false {
		t.Errorf("expected gitlab enabled=false preserved, got %v", glCfg["enabled"])
	}
}

func Test_mergeConfigs_CredentialsNilBase(t *testing.T) {
	base := &Config{}
	overlay := &Config{
		Proxy: ProxyConfig{
			Credentials: map[string]any{
				"github": map[string]any{"enabled": true},
			},
		},
	}

	result := mergeConfigs(base, overlay)

	if result.Proxy.Credentials == nil {
		t.Fatal("expected credentials from overlay")
	}
	ghCfg, ok := result.Proxy.Credentials["github"].(map[string]any)
	if !ok {
		t.Fatal("expected github credentials config")
	}
	if ghCfg["enabled"] != true {
		t.Errorf("expected github enabled=true, got %v", ghCfg["enabled"])
	}
}

func Test_mergeConfigs_DockerDockerfile(t *testing.T) {
	base := &Config{
		Sandbox: SandboxConfig{
			Docker: DockerConfig{
				Dockerfile: "/global/Dockerfile",
			},
		},
	}
	overlay := &Config{
		Sandbox: SandboxConfig{
			Docker: DockerConfig{
				Dockerfile: "/project/Dockerfile",
			},
		},
	}

	result := mergeConfigs(base, overlay)

	if result.Sandbox.Docker.Dockerfile != "/project/Dockerfile" {
		t.Errorf("expected dockerfile '/project/Dockerfile', got %q", result.Sandbox.Docker.Dockerfile)
	}
}

func TestMergeConfigs_ProxyExtraEnv(t *testing.T) {
	base := DefaultConfig()
	base.Proxy.ExtraEnv = []string{"BASE_PROXY"}

	overlay := &Config{
		Proxy: ProxyConfig{
			ExtraEnv: []string{"OVERLAY_PROXY"},
		},
	}

	result := mergeConfigs(base, overlay)

	// Overlay prepends (higher priority, consistent with filter rules)
	if len(result.Proxy.ExtraEnv) != 2 {
		t.Fatalf("expected 2 entries, got %d: %v", len(result.Proxy.ExtraEnv), result.Proxy.ExtraEnv)
	}
	if result.Proxy.ExtraEnv[0] != "OVERLAY_PROXY" {
		t.Errorf("expected overlay entry first, got %q", result.Proxy.ExtraEnv[0])
	}
	if result.Proxy.ExtraEnv[1] != "BASE_PROXY" {
		t.Errorf("expected base entry second, got %q", result.Proxy.ExtraEnv[1])
	}
}

func TestMergeConfigs_ProxyExtraCAEnv(t *testing.T) {
	base := DefaultConfig()
	base.Proxy.ExtraCAEnv = []string{"BASE_CA"}

	overlay := &Config{
		Proxy: ProxyConfig{
			ExtraCAEnv: []string{"OVERLAY_CA"},
		},
	}

	result := mergeConfigs(base, overlay)

	if len(result.Proxy.ExtraCAEnv) != 2 {
		t.Fatalf("expected 2 entries, got %d: %v", len(result.Proxy.ExtraCAEnv), result.Proxy.ExtraCAEnv)
	}
	if result.Proxy.ExtraCAEnv[0] != "OVERLAY_CA" {
		t.Errorf("expected overlay entry first, got %q", result.Proxy.ExtraCAEnv[0])
	}
	if result.Proxy.ExtraCAEnv[1] != "BASE_CA" {
		t.Errorf("expected base entry second, got %q", result.Proxy.ExtraCAEnv[1])
	}
}

func TestMergeConfigs_SandboxEnvPassthrough(t *testing.T) {
	base := DefaultConfig()
	base.Sandbox.EnvPassthrough = []string{"BASE_VAR"}

	overlay := &Config{
		Sandbox: SandboxConfig{
			EnvPassthrough: []string{"OVERLAY_VAR"},
		},
	}

	result := mergeConfigs(base, overlay)

	if len(result.Sandbox.EnvPassthrough) != 2 {
		t.Fatalf("expected 2 entries, got %d: %v", len(result.Sandbox.EnvPassthrough), result.Sandbox.EnvPassthrough)
	}
	if result.Sandbox.EnvPassthrough[0] != "OVERLAY_VAR" {
		t.Errorf("expected overlay entry first, got %q", result.Sandbox.EnvPassthrough[0])
	}
	if result.Sandbox.EnvPassthrough[1] != "BASE_VAR" {
		t.Errorf("expected base entry second, got %q", result.Sandbox.EnvPassthrough[1])
	}
}

func Test_mergeConfigs_DockerDockerfileNotOverriddenByEmpty(t *testing.T) {
	base := &Config{
		Sandbox: SandboxConfig{
			Docker: DockerConfig{
				Dockerfile: "/global/Dockerfile",
			},
		},
	}
	overlay := &Config{}

	result := mergeConfigs(base, overlay)

	if result.Sandbox.Docker.Dockerfile != "/global/Dockerfile" {
		t.Errorf("expected dockerfile preserved from base, got %q", result.Sandbox.Docker.Dockerfile)
	}
}

func Test_mergeConfigs_MITMOverlay(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			MITM: new(true),
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			MITM: new(false),
		},
	}

	result := mergeConfigs(base, overlay)

	if result.Proxy.IsMITMEnabled() {
		t.Error("overlay MITM=false should override base MITM=true")
	}
}

func Test_mergeConfigs_MITMNilNotOverride(t *testing.T) {
	base := &Config{
		Proxy: ProxyConfig{
			MITM: new(false),
		},
	}
	overlay := &Config{
		Proxy: ProxyConfig{
			// MITM: nil (not set)
		},
	}

	result := mergeConfigs(base, overlay)

	if result.Proxy.IsMITMEnabled() {
		t.Error("nil overlay should not override base MITM=false")
	}
}

func TestMergeConfigs_SandboxEnvironment(t *testing.T) {
	base := &Config{}
	base.Sandbox.Environment = map[string]source.Source{
		"ONLY_BASE": {Value: "base"},
		"SHARED":    {Value: "base-value"},
	}
	overlay := &Config{
		Sandbox: SandboxConfig{
			Environment: map[string]source.Source{
				"ONLY_OVERLAY": {Value: "overlay"},
				"SHARED":       {Value: "overlay-value"},
			},
		},
	}

	result := mergeConfigs(base, overlay)

	got := result.Sandbox.Environment
	if len(got) != 3 {
		t.Fatalf("expected 3 keys, got %d: %+v", len(got), got)
	}
	if got["ONLY_BASE"].Value != "base" {
		t.Errorf("ONLY_BASE: %+v", got["ONLY_BASE"])
	}
	if got["ONLY_OVERLAY"].Value != "overlay" {
		t.Errorf("ONLY_OVERLAY: %+v", got["ONLY_OVERLAY"])
	}
	if got["SHARED"].Value != "overlay-value" {
		t.Errorf("SHARED: %+v (expected overlay to win)", got["SHARED"])
	}
}

func Test_mergeConfigs_SandboxResources(t *testing.T) {
	tests := []struct {
		name     string
		base     ResourcesConfig
		overlay  ResourcesConfig
		expected ResourcesConfig
	}{
		{
			name:     "overlay wins per field",
			base:     ResourcesConfig{Memory: "1g", CPUs: "1", PIDs: 128},
			overlay:  ResourcesConfig{Memory: "4g", CPUs: "2", PIDs: 2048},
			expected: ResourcesConfig{Memory: "4g", CPUs: "2", PIDs: 2048},
		},
		{
			name:     "unset overlay fields keep base",
			base:     ResourcesConfig{Memory: "1g", CPUs: "1", PIDs: 128},
			overlay:  ResourcesConfig{},
			expected: ResourcesConfig{Memory: "1g", CPUs: "1", PIDs: 128},
		},
		{
			name:     "partial overlay merges per field",
			base:     ResourcesConfig{Memory: "1g", CPUs: "1"},
			overlay:  ResourcesConfig{PIDs: 2048},
			expected: ResourcesConfig{Memory: "1g", CPUs: "1", PIDs: 2048},
		},
		{
			name:     "cpu weight overlay wins, unset keeps base",
			base:     ResourcesConfig{Memory: "1g", CPUWeight: 50},
			overlay:  ResourcesConfig{CPUWeight: 20},
			expected: ResourcesConfig{Memory: "1g", CPUWeight: 20},
		},
		{
			name:     "idle cpu weight overlay wins",
			base:     ResourcesConfig{CPUWeight: 50},
			overlay:  ResourcesConfig{CPUWeight: cgroups.CPUWeightIdle},
			expected: ResourcesConfig{CPUWeight: cgroups.CPUWeightIdle},
		},
		{
			name:     "unset cpu weight overlay keeps base",
			base:     ResourcesConfig{CPUWeight: 50},
			overlay:  ResourcesConfig{PIDs: 64},
			expected: ResourcesConfig{PIDs: 64, CPUWeight: 50},
		},
		{
			name:     "overlay sets fields on empty base",
			base:     ResourcesConfig{},
			overlay:  ResourcesConfig{Memory: "512m", CPUs: "0.5", PIDs: 64},
			expected: ResourcesConfig{Memory: "512m", CPUs: "0.5", PIDs: 64},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Config{Sandbox: SandboxConfig{Resources: tt.base}}
			overlay := &Config{Sandbox: SandboxConfig{Resources: tt.overlay}}

			result := mergeConfigs(base, overlay)

			if result.Sandbox.Resources != tt.expected {
				t.Errorf("resources = %+v, want %+v", result.Sandbox.Resources, tt.expected)
			}
		})
	}
}

func TestMergeConfigs_ShellWrappersUnion(t *testing.T) {
	global := &Config{ShellWrappers: ShellWrappersConfig{Commands: []string{"npm", "node"}}}
	include := &Config{ShellWrappers: ShellWrappersConfig{Commands: []string{"bun", "npm"}}}
	project := &Config{ShellWrappers: ShellWrappersConfig{Commands: []string{"pnpm", "node", "bun"}}}

	withInclude := mergeConfigs(global, include)
	if want := []string{"bun", "node", "npm"}; !slices.Equal(withInclude.ShellWrappers.Commands, want) {
		t.Errorf("global+include commands = %v, want %v", withInclude.ShellWrappers.Commands, want)
	}

	merged := mergeProjectConfig(withInclude, project)
	if want := []string{"bun", "node", "npm", "pnpm"}; !slices.Equal(merged.ShellWrappers.Commands, want) {
		t.Errorf("global+include+project commands = %v, want %v", merged.ShellWrappers.Commands, want)
	}

	if want := []string{"npm", "node"}; !slices.Equal(global.ShellWrappers.Commands, want) {
		t.Errorf("merge mutated global commands to %v, want %v", global.ShellWrappers.Commands, want)
	}
	if want := []string{"bun", "npm"}; !slices.Equal(include.ShellWrappers.Commands, want) {
		t.Errorf("merge mutated include commands to %v, want %v", include.ShellWrappers.Commands, want)
	}
	if want := []string{"pnpm", "node", "bun"}; !slices.Equal(project.ShellWrappers.Commands, want) {
		t.Errorf("merge mutated project commands to %v, want %v", project.ShellWrappers.Commands, want)
	}
	if want := []string{"bun", "node", "npm"}; !slices.Equal(withInclude.ShellWrappers.Commands, want) {
		t.Errorf("project merge mutated its base commands to %v, want %v", withInclude.ShellWrappers.Commands, want)
	}
}

func TestMergeConfigs_ShellWrappersResultDoesNotAliasInputs(t *testing.T) {
	base := &Config{ShellWrappers: ShellWrappersConfig{Commands: []string{"bun", "npm"}}}
	overlay := &Config{ShellWrappers: ShellWrappersConfig{Commands: []string{"node"}}}

	result := mergeConfigs(base, overlay)
	result.ShellWrappers.Commands[0] = "changed"

	if base.ShellWrappers.Commands[0] != "bun" || overlay.ShellWrappers.Commands[0] != "node" {
		t.Errorf("merged slice aliases an input: base=%v overlay=%v", base.ShellWrappers.Commands, overlay.ShellWrappers.Commands)
	}
}

func TestMergeConfigs_ShellWrappersEmptyLayers(t *testing.T) {
	tests := []struct {
		name    string
		base    []string
		overlay []string
		want    []string
	}{
		{"both empty", nil, nil, nil},
		{"base only", []string{"npm", "bun", "npm"}, nil, []string{"bun", "npm"}},
		{"overlay only", nil, []string{"node"}, []string{"node"}},
		{"empty overlay list keeps base", []string{"npm"}, []string{}, []string{"npm"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Config{ShellWrappers: ShellWrappersConfig{Commands: tt.base}}
			overlay := &Config{ShellWrappers: ShellWrappersConfig{Commands: tt.overlay}}
			got := mergeConfigs(base, overlay).ShellWrappers.Commands
			if !slices.Equal(got, tt.want) {
				t.Errorf("merged commands = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_mergeConfigs_CAKeyType(t *testing.T) {
	base := &Config{Proxy: ProxyConfig{CAKeyType: CAKeyTypeRSA}}
	if got := mergeConfigs(base, &Config{}).Proxy.CAKeyType; got != CAKeyTypeRSA {
		t.Errorf("unset overlay ca_key_type = %q, want base %q", got, CAKeyTypeRSA)
	}
	if got := mergeConfigs(base, &Config{Proxy: ProxyConfig{CAKeyType: CAKeyTypeECDSA}}).Proxy.CAKeyType; got != CAKeyTypeECDSA {
		t.Errorf("overlay ca_key_type = %q, want %q", got, CAKeyTypeECDSA)
	}
}
