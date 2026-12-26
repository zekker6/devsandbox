package isolator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devsandbox/internal/sandbox"
)

// The config hash moves without any config change: in proxy mode the first
// session holds the proxy port, so a second launch always hashes another one.
func TestBuildDocker_KeepContainer_ConfigChanged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		running    string
		execs      string // empty makes the exec lookup fail
		rm         string // engine code that runs on rm
		registered string // project directory of a session that holds the lock
		wantErr    string
		wantRemove bool
	}{
		{name: "live exec", running: "true", execs: "1", wantErr: "another session uses it"},
		{name: "live session between execs", running: "true", execs: "0", registered: "same", wantErr: "another session uses it"},
		{name: "live session, stopped container", running: "false", execs: "0", registered: "same", wantErr: "another session uses it"},
		{name: "live session in another worktree", running: "true", execs: "0", registered: "other", wantRemove: true},
		{name: "unknown sessions", running: "true", wantErr: "check container"},
		{name: "idle", running: "true", execs: "0", wantRemove: true},
		{name: "stopped", running: "false", execs: "0", wantRemove: true},
		{name: "remove failure", running: "false", execs: "0", rm: "exit 1", wantErr: "remove container", wantRemove: true},
		{name: "removed by someone else", running: "false", execs: "0", rm: `: > "$TEST_GONE"; exit 1`, wantRemove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := claudeSeedConfig(t)
			callsPath := filepath.Join(t.TempDir(), "calls")
			t.Setenv("TEST_ENGINE_CALLS", callsPath)
			t.Setenv("TEST_RUNNING", tc.running)
			t.Setenv("TEST_EXECS", tc.execs)
			t.Setenv("TEST_GONE", filepath.Join(t.TempDir(), "gone"))
			if tc.registered != "" {
				project := cfg.ProjectDir
				if tc.registered == "other" {
					project = t.TempDir()
				}
				locks, err := sandbox.ContainerLocksFor(cfg.HomeDir, sandbox.DockerContainerName(project))
				if err != nil {
					t.Fatal(err)
				}
				session, err := locks.RegisterSession()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = session.Release() }()
			}
			bin := writeFakeEngine(t, `printf '%s\n' "$1" >> "$TEST_ENGINE_CALLS"
echo 'a warning of the CLI' >&2
case "$1:$3" in
  inspect:'{{.State.Running}}') [ ! -e "$TEST_GONE" ] || exit 1; printf '%s\n' "$TEST_RUNNING" ;;
  inspect:'{{len .ExecIDs}}') [ -n "$TEST_EXECS" ] || exit 1; printf '%s\n' "$TEST_EXECS" ;;
  inspect:*) printf 'stale\n' ;;
  rm:*) `+tc.rm+` ;;
esac`)
			d := newFakeEngineIsolator(bin)
			d.config = DockerConfig{KeepContainer: true, ConfigDir: setupTestDockerfile(t)}

			result, err := d.BuildDocker(context.Background(), cfg)

			calls, readErr := os.ReadFile(callsPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if removed := strings.Contains(string(calls), "rm\n"); removed != tc.wantRemove {
				t.Errorf("container removed = %t, want %t (calls %q)", removed, tc.wantRemove, calls)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Action != DockerActionCreate {
				t.Fatalf("action = %v, want create", result.Action)
			}
		})
	}
}
