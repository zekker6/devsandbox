package proxy

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func commandCredential(source map[string]any) map[string]any {
	return map[string]any{"svc": map[string]any{
		"enabled":      true,
		"host":         "api.example.com",
		"header":       "Authorization",
		"value_format": "Bearer {token}",
		"source":       source,
	}}
}

func TestBuildCredentialInjectors_SourceCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeScript(t, filepath.Join(home, "bin", "get-token"), `printf '%s\n' "tok-$1"`)

	injs, err := buildInjectors(t, commandCredential(map[string]any{"command": []any{"~/bin/get-token", "abc"}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(injs) != 1 {
		t.Fatalf("len(injs) = %d, want 1", len(injs))
	}
	req := httptest.NewRequest("GET", "https://api.example.com/", nil)
	injs[0].Inject(req)
	if got := req.Header.Get("Authorization"); got != "Bearer tok-abc" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer tok-abc")
	}
}

func TestBuildCredentialInjectors_SourceCommandRunsOnlyWhenEnabled(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	creds := commandCredential(map[string]any{"command": []any{"/bin/sh", "-c", "touch " + marker + "; echo tok"}})
	creds["svc"].(map[string]any)["enabled"] = false
	if _, err := buildInjectors(t, creds); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("a disabled injector ran its command (stat: %v)", err)
	}
}

// Every failure must stop the launch. A skipped injector would send requests
// without the credential the config asks for.
func TestBuildCredentialInjectors_SourceCommandErrors(t *testing.T) {
	tests := []struct{ name, script, want string }{
		{"non-zero exit", "exit 3", "exit status 3"},
		{"no output", "true", "printed nothing"},
		{"several lines", "echo log; echo tok", "more than one line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildInjectors(t, commandCredential(map[string]any{"command": []any{"/bin/sh", "-c", tt.script}}))
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range []string{tt.want, `"svc"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to contain %q", err, want)
				}
			}
		})
	}

	// An empty list is a mistake, not "no source set".
	if _, err := buildInjectors(t, commandCredential(map[string]any{"command": []any{}})); err == nil || !strings.Contains(err.Error(), "names no program") {
		t.Errorf("err = %v, want an empty command rejected", err)
	}
}
