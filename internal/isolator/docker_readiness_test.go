package isolator

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devsandbox/internal/notice"
	"devsandbox/internal/sandbox"
)

// fakeEngineExecFailsInspect builds a fake engine whose readiness probe
// (`exec ... stat`) always fails, and whose `inspect` prints the given
// "<running> <exitcode>" state line. Any other subcommand fails.
func fakeEngineExecFailsInspect(t *testing.T, state string) string {
	t.Helper()
	body := `case "$1" in
  exec) exit 1 ;;
  inspect) echo "` + state + `"; exit 0 ;;
  *) exit 1 ;;
esac`
	return writeFakeEngine(t, body)
}

// TestWaitForContainerReady_SentinelPresent verifies the happy path: the probe
// succeeding ends the wait immediately.
func TestWaitForContainerReady_SentinelPresent(t *testing.T) {
	bin := writeFakeEngine(t, `case "$1:$3" in
  exec:stat) echo 1766750000.000000000 ;;
  exec:cat) exit 0 ;;
  inspect:'{{.State.FinishedAt}}') echo 0001-01-01T00:00:00Z ;;
  *) exit 1 ;;
esac`)

	if err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", 5*time.Second); err != nil {
		t.Errorf("waitForContainerReady with sentinel present = %v, want nil", err)
	}
}

func TestWaitForContainerReady_WarningsVisibleWhileRunning(t *testing.T) {
	var stderr bytes.Buffer
	if err := notice.Setup("", false, &stderr); err != nil {
		t.Fatal(err)
	}
	notice.SetRunning()
	t.Cleanup(func() {
		notice.Flush()
		notice.SetStartup()
		if err := notice.Setup("", false, io.Discard); err != nil {
			t.Errorf("reset notice: %v", err)
		}
	})
	bin := writeFakeEngine(t, `case "$1:$3:$4" in
  exec:stat:-c) echo 1766750000.000000000 ;;
  inspect:'{{.State.FinishedAt}}':*) echo 0001-01-01T00:00:00Z ;;
  exec:cat:/tmp/.devsandbox-ready) printf 'seed warning: .claude.json is a directory\033[2J\302\233\342\200\256'; exit 0 ;;
  *) exit 1 ;;
esac`)
	if err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	got := stderr.String()
	if !strings.Contains(got, `seed warning: .claude.json is a directory\x1b[2J\u009b\u202e`) {
		t.Fatalf("warning missing or not escaped in PhaseRunning: %q", got)
	}
	if strings.ContainsAny(got, "\x1b\u009b\u202e") {
		t.Fatalf("guest terminal controls reached stderr: %q", got)
	}
}

func TestWaitForContainerReady_UnreadableSentinelFails(t *testing.T) {
	bin := writeFakeEngine(t, `case "$1:$3" in
  exec:stat) echo 1766750000.000000000 ;;
  inspect:'{{.State.FinishedAt}}') echo 0001-01-01T00:00:00Z ;;
  *) exit 1 ;;
esac`)
	err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "ready sentinel") {
		t.Fatalf("unreadable readiness warnings = %v, want a read error", err)
	}
}

// TestWaitForContainerReady_ExitedContainerFailsFast verifies a container that
// died during setup is reported as soon as it is observed, rather than costing
// the caller the full readiness timeout. A crashing shim (e.g. an unreadable
// overlay manifest) previously stalled the launch for the whole 90s.
func TestWaitForContainerReady_ExitedContainerFailsFast(t *testing.T) {
	bin := fakeEngineExecFailsInspect(t, "false 1")

	const timeout = 10 * time.Second
	start := time.Now()
	err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", timeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("waitForContainerReady on an exited container = nil, want an error")
	}
	if !strings.Contains(err.Error(), "exited with code 1") {
		t.Errorf("error = %q, want it to report the container exit code", err)
	}
	if elapsed >= timeout/2 {
		t.Errorf("waitForContainerReady took %s, want a fast fail well under the %s timeout", elapsed, timeout)
	}
}

// TestWaitForContainerReady_RunningContainerWaits verifies a still-running
// container is not mistaken for a dead one: a slow but healthy boot must keep
// polling until the sentinel appears or the timeout elapses.
func TestWaitForContainerReady_RunningContainerWaits(t *testing.T) {
	bin := fakeEngineExecFailsInspect(t, "true 0")

	err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitForContainerReady = nil, want a timeout error")
	}
	if !strings.Contains(err.Error(), "did not become ready") {
		t.Errorf("error = %q, want the timeout error for a running container", err)
	}
}

// TestWaitForContainerReady_UnreadableStateWaits verifies an inspect failure is
// not treated as an exit. An unreadable state is not evidence the container
// died, so the wait must fall through to its own timeout.
func TestWaitForContainerReady_UnreadableStateWaits(t *testing.T) {
	bin := writeFakeEngine(t, `exit 1`)

	err := newFakeEngineIsolator(bin).waitForContainerReady(context.Background(), bin, "devsandbox-test", 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitForContainerReady = nil, want a timeout error")
	}
	if !strings.Contains(err.Error(), "did not become ready") {
		t.Errorf("error = %q, want the timeout error when state is unreadable", err)
	}
}

// TestReadyForCurrentRun covers a sentinel that survived a restart: it is only
// valid when it was written after the previous run ended.
func TestReadyForCurrentRun(t *testing.T) {
	for _, tc := range []struct {
		name, written, finished string
		want, wantErr           bool
	}{
		{name: "first run", written: "100.000000000", finished: "0001-01-01T00:00:00Z", want: true},
		{name: "left by the previous run", written: "100.900000000", finished: "1970-01-01T00:01:40.95Z"},
		{name: "written after a fast restart", written: "100.990000000", finished: "1970-01-01T00:01:40.95Z", want: true},
		{name: "unreadable time", written: "100", finished: "0001-01-01T00:00:00Z", wantErr: true},
		{name: "unreadable stop time", written: "100.000000000", finished: "never", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeFakeEngine(t, `case "$1" in exec) echo '`+tc.written+`' ;; inspect) echo '`+tc.finished+`' ;; esac`)
			got, err := readyForCurrentRun(context.Background(), bin, "devsandbox-test")
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("ready = %t, %v; want %t, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// A launch can be killed after it started the container and before the setup was
// done, so the next one must not run its workload in it unchecked.
func TestRunAction_RunningContainerIsCheckedForReadiness(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_ENGINE_CALLS", calls)
	bin := writeFakeEngine(t, `printf '%s\n' "$*" >> "$TEST_ENGINE_CALLS"
case "$1:$3" in
  inspect:'{{.State.Running}} {{.State.ExitCode}}') echo "false 1" ;;
  inspect:*|exec:stat) exit 1 ;;
esac`)
	d := newFakeEngineIsolator(bin)
	cfg := &Config{ProjectDir: t.TempDir(), HomeDir: t.TempDir(), Command: []string{"test-workload"}}
	err := d.runAction(context.Background(), &RunConfig{SandboxCfg: &sandbox.Config{}}, cfg,
		&DockerBuildResult{Action: DockerActionExec, BinaryPath: bin, ContainerName: "devsandbox-test"}, func() {})
	if err == nil || !strings.Contains(err.Error(), "exited with code 1") {
		t.Fatalf("error = %v, want the failed setup", err)
	}
	got, readErr := os.ReadFile(calls)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(got), "test-workload") {
		t.Fatalf("workload ran in a container that was not ready:\n%s", got)
	}
}

// TestContainerExitCode verifies state parsing across the cases the readiness
// loop depends on.
func TestContainerExitCode(t *testing.T) {
	tests := []struct {
		name       string
		state      string
		wantCode   int
		wantExited bool
	}{
		{name: "exited nonzero", state: "false 137", wantCode: 137, wantExited: true},
		{name: "exited zero", state: "false 0", wantCode: 0, wantExited: true},
		{name: "still running", state: "true 0", wantExited: false},
		{name: "unparseable", state: "<no value>", wantExited: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := fakeEngineExecFailsInspect(t, tt.state)
			code, exited := newFakeEngineIsolator(bin).containerExitCode(context.Background(), bin, "devsandbox-test")
			if exited != tt.wantExited {
				t.Fatalf("containerExitCode(%q) exited = %v, want %v", tt.state, exited, tt.wantExited)
			}
			if exited && code != tt.wantCode {
				t.Errorf("containerExitCode(%q) code = %d, want %d", tt.state, code, tt.wantCode)
			}
		})
	}
}
