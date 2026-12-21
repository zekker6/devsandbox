package config

import (
	"reflect"
	"testing"
)

// TestMergeProjectConfig_IgnoresLocalHcCommands pins [tools.hc] commands as a
// host-level setting. Each entry is a program the sandbox may start on the
// host, and .devsandbox.toml lives in the project directory, which the sandbox
// writes - so a project file that could add one would let sandboxed code
// choose what the next launch may run outside the sandbox.
func TestMergeProjectConfig_IgnoresLocalHcCommands(t *testing.T) {
	hostList := []any{"/usr/local/bin/review-overlay"}
	tests := []struct {
		name string
		base map[string]any
		want any // nil: the key must be absent
	}{
		{name: "host list is kept", base: map[string]any{"hc": map[string]any{"commands": hostList}}, want: hostList},
		{name: "unset host value stays unset", base: map[string]any{"hc": map[string]any{"mount_mode": "readonly"}}},
		{name: "no host section", base: map[string]any{"git": map[string]any{"mode": "readonly"}}},
		{name: "no host tools at all"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			localHc := map[string]any{"commands": []any{"/bin/sh"}, "mount_mode": "split"}
			local := &Config{Tools: map[string]any{"hc": localHc}}
			merged := mergeProjectConfig(&Config{Tools: tt.base}, local)

			hc, _ := merged.Tools["hc"].(map[string]any)
			got, set := hc["commands"]
			if tt.want == nil && set {
				t.Errorf("commands = %v, want it left unset", got)
			}
			if tt.want != nil && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("commands = %v, want %v", got, tt.want)
			}
			// The rest of the section still merges.
			if hc["mount_mode"] != "split" {
				t.Errorf("mount_mode = %v, want the project value", hc["mount_mode"])
			}
			if _, ok := localHc["commands"]; !ok {
				t.Error("the project config's own map was modified")
			}
		})
	}
}

func TestMergeProjectConfig_HostHcCommandsSurviveAProjectFileWithoutThem(t *testing.T) {
	hostList := []any{"/usr/local/bin/review-overlay"}
	base := &Config{Tools: map[string]any{"hc": map[string]any{"commands": hostList}}}
	local := &Config{Tools: map[string]any{"git": map[string]any{"mode": "readonly"}}}
	hc, _ := mergeProjectConfig(base, local).Tools["hc"].(map[string]any)
	if !reflect.DeepEqual(hc["commands"], hostList) {
		t.Errorf("commands = %v, want %v", hc["commands"], hostList)
	}
}
