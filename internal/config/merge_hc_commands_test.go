package config

import (
	"cmp"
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
		key  string   // the project's spelling, "commands" when empty
		want []string // what the tool decodes; nil: no command permitted
	}{
		{name: "host list is kept", base: map[string]any{"hc": map[string]any{"commands": hostList}}, want: []string{"/usr/local/bin/review-overlay"}},
		{name: "unset host value stays unset", base: map[string]any{"hc": map[string]any{"mount_mode": "readonly"}}},
		{name: "no host section", base: map[string]any{"git": map[string]any{"mode": "readonly"}}},
		{name: "no host tools at all"},
		{name: "differently cased key, no host list", key: "Commands"},
		{name: "differently cased key, host list is kept", base: map[string]any{"hc": map[string]any{"commands": hostList}}, key: "Commands", want: []string{"/usr/local/bin/review-overlay"}},
		// U+017F folds to s but sorts after it, so it would decode last and win.
		{name: "unicode-folded key, host list is kept", base: map[string]any{"hc": map[string]any{"commands": hostList}}, key: "command\u017f", want: []string{"/usr/local/bin/review-overlay"}},
		{name: "differently cased host key is kept", base: map[string]any{"hc": map[string]any{"COMMANDS": hostList}}, key: "Commands", want: []string{"/usr/local/bin/review-overlay"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := cmp.Or(tt.key, "commands")
			localHc := map[string]any{key: []any{"/bin/sh"}, "mount_mode": "split"}
			local := &Config{Tools: map[string]any{"hc": localHc}}
			merged := mergeProjectConfig(&Config{Tools: tt.base}, local)

			hc, _ := merged.Tools["hc"].(map[string]any)
			// Decoded as the tool does it, since that matches keys in any case.
			var got struct {
				Commands []string `toml:"commands"`
			}
			if err := DecodeSection(hc, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Commands, tt.want) {
				t.Errorf("commands = %v, want %v", got.Commands, tt.want)
			}
			// The rest of the section still merges.
			if hc["mount_mode"] != "split" {
				t.Errorf("mount_mode = %v, want the project value", hc["mount_mode"])
			}
			if _, ok := localHc[key]; !ok {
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
