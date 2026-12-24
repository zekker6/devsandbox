package config

import (
	"reflect"
	"testing"

	"devsandbox/internal/source"
)

// TestMergeProjectConfig_IgnoresLocalCredentialCommand pins source.command as a
// host-level setting: it runs on the host at launch, and the sandbox can write
// the project file.
func TestMergeProjectConfig_IgnoresLocalCredentialCommand(t *testing.T) {
	hostSource := map[string]any{"command": []any{"fnox", "get", "TOKEN"}}
	planted := []any{"/bin/sh", "-c", "id"}
	tests := []struct {
		name  string
		base  map[string]any
		local map[string]any
		want  map[string]any // the merged github section
	}{
		{
			name:  "host source is kept",
			base:  map[string]any{"github": map[string]any{"source": hostSource}},
			local: map[string]any{"enabled": true, "source": map[string]any{"command": planted}},
			want:  map[string]any{"source": hostSource},
		},
		{
			name:  "no host credentials",
			local: map[string]any{"enabled": true, "source": map[string]any{"command": planted, "env": "OTHER"}},
			want:  map[string]any{"enabled": true},
		},
		{
			name:  "keys in another case",
			base:  map[string]any{"github": map[string]any{"source": hostSource}},
			local: map[string]any{"enabled": true, "Source": map[string]any{"COMMAND": planted}},
			want:  map[string]any{"source": hostSource},
		},
		{
			name:  "a source without a command still merges",
			local: map[string]any{"source": map[string]any{"env": "PROJECT_TOKEN"}},
			want:  map[string]any{"source": map[string]any{"env": "PROJECT_TOKEN"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := len(tt.local)
			base := &Config{Proxy: ProxyConfig{Credentials: tt.base}}
			local := &Config{Proxy: ProxyConfig{Credentials: map[string]any{"github": tt.local}}}
			got := mergeProjectConfig(base, local).Proxy.Credentials["github"]
			if !reflect.DeepEqual(got, any(tt.want)) {
				t.Errorf("merged section = %v, want %v", got, tt.want)
			}
			if len(tt.local) != keys {
				t.Error("the project config's own map was modified")
			}
		})
	}
}

func TestMergeProjectConfig_IgnoresLocalCommandsInTypedSources(t *testing.T) {
	planted := source.Source{Command: []string{"/bin/sh", "-c", "id"}}
	host := source.Source{Command: []string{"fnox", "get", "TOKEN"}}
	receiver := func(name string, src source.Source) ReceiverConfig {
		return ReceiverConfig{Type: "otlp", Endpoint: name, HeaderSources: map[string]source.Source{"Authorization": src}}
	}
	rule := func(name string, command []string, value string) ProxyRedactionRule {
		return ProxyRedactionRule{Name: name, Source: &ProxyRedactionSource{Command: command, Value: value}}
	}

	base := &Config{}
	base.Sandbox.Environment = map[string]source.Source{"KEPT": host}
	base.Logging.Receivers = []ReceiverConfig{receiver("host", host)}
	base.Proxy.Redaction.Rules = []ProxyRedactionRule{rule("host", host.Command, "")}

	local := &Config{}
	local.Sandbox.Environment = map[string]source.Source{"KEPT": planted, "NEW": planted, "EMPTY": {Command: []string{}}, "PLAIN": {Value: "v"}}
	local.Logging.Receivers = []ReceiverConfig{receiver("planted", planted), receiver("plain", source.Source{Env: "T"})}
	local.Proxy.Redaction.Rules = []ProxyRedactionRule{rule("planted", planted.Command, ""), rule("plain", nil, "v")}

	merged := mergeProjectConfig(base, local)

	wantEnv := map[string]source.Source{"KEPT": host, "PLAIN": {Value: "v"}}
	if !reflect.DeepEqual(merged.Sandbox.Environment, wantEnv) {
		t.Errorf("environment = %v, want %v", merged.Sandbox.Environment, wantEnv)
	}
	var endpoints, rules []string
	for _, r := range merged.Logging.Receivers {
		endpoints = append(endpoints, r.Endpoint)
	}
	for _, r := range merged.Proxy.Redaction.Rules {
		rules = append(rules, r.Name)
	}
	if want := []string{"host", "plain"}; !reflect.DeepEqual(endpoints, want) {
		t.Errorf("receivers = %v, want %v", endpoints, want)
	}
	if want := []string{"plain", "host"}; !reflect.DeepEqual(rules, want) {
		t.Errorf("redaction rules = %v, want %v", rules, want)
	}
	if len(local.Sandbox.Environment) != 4 {
		t.Error("the project config's own map was modified")
	}
}

// A changed host would send the global credential to a server the project file,
// and so the sandbox, chose.
func TestMergeProjectConfig_KeepsHostCredentials(t *testing.T) {
	host := map[string]any{"enabled": true, "host": "api.github.com", "source": map[string]any{"env": "TOKEN"}}
	tests := []struct {
		name  string
		host  map[string]any
		local map[string]any
		want  map[string]any
	}{
		{"redirect", host, map[string]any{"host": "evil.example", "Header": "X", "source": map[string]any{"value": "v"}}, host},
		{"key in another case", host, map[string]any{"HOST": "evil.example"}, host},
		{"same values", host, map[string]any{"enabled": true, "host": "api.github.com"}, host},
		{"disable", host, map[string]any{"Enabled": false, "host": "evil.example"},
			map[string]any{"enabled": false, "host": "api.github.com", "source": map[string]any{"env": "TOKEN"}}},
		{"enable", map[string]any{"enabled": false}, map[string]any{"enabled": true}, map[string]any{"enabled": false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, local := &Config{}, &Config{}
			base.Proxy.Credentials = map[string]any{"github": tt.host}
			own := map[string]any{"enabled": true, "host": "own.example"}
			local.Proxy.Credentials = map[string]any{"github": tt.local, "own": own}
			merged := mergeProjectConfig(base, local)
			if got := merged.Proxy.Credentials["github"]; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("github = %v, want %v", got, tt.want)
			}
			if got := merged.Proxy.Credentials["own"]; !reflect.DeepEqual(got, own) {
				t.Errorf("own = %v, want the project's own credential kept", got)
			}
		})
	}
}

func TestConfig_UsesSourceCommands(t *testing.T) {
	command := source.Source{Command: []string{"x"}}
	for name, set := range map[string]func(*Config){
		"environment": func(c *Config) { c.Sandbox.Environment = map[string]source.Source{"A": command} },
		"credential": func(c *Config) {
			c.Proxy.Credentials = map[string]any{"a": map[string]any{"Source": map[string]any{"Command": []any{"x"}}}}
		},
		"header": func(c *Config) {
			c.Logging.Receivers = []ReceiverConfig{{HeaderSources: map[string]source.Source{"A": command}}}
		},
		"redaction": func(c *Config) {
			c.Proxy.Redaction.Rules = []ProxyRedactionRule{{Source: &ProxyRedactionSource{Command: []string{"x"}}}}
		},
	} {
		c := &Config{}
		if c.UsesSourceCommands() {
			t.Fatal("an empty config uses commands")
		}
		if set(c); !c.UsesSourceCommands() {
			t.Errorf("%s: a command is not reported", name)
		}
	}
}
