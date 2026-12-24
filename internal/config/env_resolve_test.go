package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devsandbox/internal/source"
)

// A value a command printed must be told apart from the rest, or the backends
// spell it on a command line.
func TestResolveSandboxEnvironment_CommandValuesAreSecret(t *testing.T) {
	plain, secret, err := ResolveSandboxEnvironment(t.Context(), map[string]source.Source{
		"PLAIN": {Value: "v"},
		"KEY":   {Command: []string{"/bin/sh", "-c", `printf 'line1\nline2\n'`}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 1 || plain["PLAIN"] != "v" {
		t.Errorf("plain = %v, want only PLAIN", plain)
	}
	if len(secret) != 1 || secret["KEY"] != "line1\nline2" {
		t.Errorf("secret = %q, want only KEY with both lines", secret)
	}

	_, _, err = ResolveSandboxEnvironment(t.Context(), map[string]source.Source{
		"KEY": {Env: "MISSING_X", Command: []string{"/bin/sh", "-c", "exit 4"}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "KEY") {
		t.Errorf("err = %v, want a command beside an unset env rejected, not skipped", err)
	}
}

func TestRunHeaderCommands(t *testing.T) {
	receivers := []ReceiverConfig{{Type: "otlp", HeaderSources: map[string]source.Source{
		"Authorization": {Command: []string{"/bin/sh", "-c", "echo Bearer tok"}},
		"X-Key":         {Env: "OTLP_KEY"},
	}}}
	got, err := RunHeaderCommands(t.Context(), receivers, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := got[0].HeaderSources["Authorization"]; v.Value != "Bearer tok" || v.Command != nil {
		t.Errorf("Authorization = %+v, want the printed value", v)
	}
	if v := got[0].HeaderSources["X-Key"]; v.Env != "OTLP_KEY" {
		t.Errorf("X-Key = %+v, want it unchanged", v)
	}
	if receivers[0].HeaderSources["Authorization"].Command == nil {
		t.Error("the input receivers were modified")
	}

	for name, script := range map[string]string{"failure": "exit 2", "no output": "true", "two lines": "echo a; echo b"} {
		receivers[0].HeaderSources["Authorization"] = source.Source{Command: []string{"/bin/sh", "-c", script}}
		if _, err := RunHeaderCommands(t.Context(), receivers, nil); err == nil || !strings.Contains(err.Error(), "Authorization") {
			t.Errorf("%s: err = %v, want an error naming the header", name, err)
		}
	}
}

func TestResolveSandboxEnvironment(t *testing.T) {
	t.Run("resolves value/env/file", func(t *testing.T) {
		t.Setenv("HOST_X", "host-value")
		dir := t.TempDir()
		path := filepath.Join(dir, "tok")
		if err := os.WriteFile(path, []byte("file-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		env := map[string]source.Source{
			"FROM_VAL":  {Value: "literal"},
			"FROM_ENV":  {Env: "HOST_X"},
			"FROM_FILE": {File: path},
		}

		got, _, err := ResolveSandboxEnvironment(t.Context(), env, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]string{
			"FROM_VAL":  "literal",
			"FROM_ENV":  "host-value",
			"FROM_FILE": "file-value",
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("got[%q] = %q, want %q", k, got[k], v)
			}
		}
	})

	t.Run("skips env source when host var unset", func(t *testing.T) {
		if err := os.Unsetenv("MISSING_X"); err != nil {
			t.Fatal(err)
		}
		got, _, err := ResolveSandboxEnvironment(t.Context(), map[string]source.Source{
			"PRESENT": {Value: "v"},
			"ABSENT":  {Env: "MISSING_X"},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := got["ABSENT"]; ok {
			t.Errorf("ABSENT should be skipped, got %q", got["ABSENT"])
		}
		if got["PRESENT"] != "v" {
			t.Errorf("PRESENT = %q, want v", got["PRESENT"])
		}
	})

	t.Run("errors on unreadable file", func(t *testing.T) {
		_, _, err := ResolveSandboxEnvironment(t.Context(), map[string]source.Source{
			"BAD": {File: "/no/such/path/xyzzy"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "BAD") {
			t.Errorf("expected error mentioning BAD, got %v", err)
		}
	})

	t.Run("empty input returns nil", func(t *testing.T) {
		got, _, err := ResolveSandboxEnvironment(t.Context(), nil, nil)
		if err != nil || got != nil {
			t.Errorf("got=%v err=%v, want nil,nil", got, err)
		}
	})
}
