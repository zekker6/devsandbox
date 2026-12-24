package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devsandbox/internal/config"
)

func TestBuildRedactionConfig_SourceCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	build := func(enabled bool, src config.ProxyRedactionSource) (string, error) {
		cfg := &config.ProxyRedactionConfig{Enabled: &enabled, Rules: []config.ProxyRedactionRule{{Name: "api-key", Source: &src}}}
		got, err := buildRedactionConfig(t.Context(), cfg, nil)
		if err != nil {
			return "", err
		}
		return got.Rules[0].Source.Value, nil
	}
	command := []string{"/bin/sh", "-c", "touch '" + marker + "'; echo s3cret"}

	if _, err := build(false, config.ProxyRedactionSource{Command: command}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("disabled redaction ran the command (stat: %v)", err)
	}
	if got, err := build(true, config.ProxyRedactionSource{Command: command}); err != nil || got != "s3cret" {
		t.Errorf("got %q, %v; want the printed secret", got, err)
	}

	for name, src := range map[string]config.ProxyRedactionSource{
		"failing command":            {Command: []string{"/bin/sh", "-c", "exit 1"}},
		"combined with env":          {Command: command, Env: "X"},
		"combined with env_file_key": {Command: command, EnvFileKey: "X"},
	} {
		if _, err := build(true, src); err == nil || !strings.Contains(err.Error(), "api-key") {
			t.Errorf("%s: err = %v, want an error naming the rule", name, err)
		}
	}
}
