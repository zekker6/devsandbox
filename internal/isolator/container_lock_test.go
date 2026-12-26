package isolator

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devsandbox/internal/sandbox"
)

// containerLockEngine keeps one container in $TEST_STATE. Its start and the
// workload block until the test lets them go on. ExecIDs is always 0, so only
// the session lock can report a live session. PATH is empty: builtins only.
const containerLockEngine = `S="$TEST_STATE"
printf '%s\n' "$TEST_LAUNCH $1" >> "$S/calls"
case "$1:$3" in
  inspect:'{{.State.Running}}')
    [ -e "$S/container" ] || exit 1
    if [ -e "$S/running" ]; then echo true; else echo false; fi ;;
  inspect:'{{len .ExecIDs}}') echo 0 ;;
  inspect:'{{index .Config.Labels'*) read -r hash < "$S/container"; echo "$hash" ;;
  inspect:'{{.State.FinishedAt}}') echo 0001-01-01T00:00:00Z ;;
  inspect:*) exit 1 ;;
  create:*)
    [ ! -e "$S/container" ] || exit 1
    for arg in "$@"; do
      case "$arg" in devsandbox.config_hash=*) echo "${arg#*=}" > "$S/container" ;; esac
    done ;;
  start:*)
    : > "$S/starting"
    while [ ! -e "$S/finish-start" ]; do :; done
    : > "$S/running" ;;
  exec:stat) echo 1766750000.000000000 ;;
  exec:*)
    case "$*" in *' test-workload')
      : > "$S/workload-$TEST_LAUNCH"
      while [ ! -e "$S/finish-workload" ]; do :; done ;;
    esac ;;
esac`

func TestHelperContainerLaunch(t *testing.T) {
	if os.Getenv("TEST_LAUNCH") == "" {
		t.Skip("helper process for TestRun_KeepContainer_ConcurrentLaunches")
	}
	d := newFakeEngineIsolator(os.Getenv("TEST_ENGINE"))
	d.config = DockerConfig{KeepContainer: true, ConfigDir: os.Getenv("TEST_CONFIG"), MemoryLimit: os.Getenv("TEST_MEMORY")}
	err := d.Run(context.Background(), &RunConfig{
		Command: []string{"test-workload"},
		SandboxCfg: &sandbox.Config{
			ProjectDir:  os.Getenv("TEST_PROJECT"),
			HomeDir:     os.Getenv("TEST_HOME"),
			SandboxRoot: os.Getenv("TEST_ROOT"),
			SandboxHome: os.Getenv("TEST_SANDBOX_HOME"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRun_KeepContainer_ConcurrentLaunches(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stopped      bool // the first launch restarts a container instead of creating one
		secondMemory string
		secondRoot   bool // the second launch uses another sandbox.base_path
		wantRefused  bool
	}{
		{name: "same settings", secondMemory: "1g"},
		{name: "same settings, stopped container", stopped: true, secondMemory: "1g"},
		{name: "other settings", secondMemory: "2g", wantRefused: true},
		{name: "other settings, stopped container", stopped: true, secondMemory: "2g", wantRefused: true},
		{name: "other sandbox root", secondMemory: "1g", secondRoot: true, wantRefused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := claudeSeedConfig(t)
			state := t.TempDir()
			configDir := setupTestDockerfile(t)
			engine := writeFakeEngine(t, containerLockEngine)
			t.Setenv("TEST_STATE", state)

			if tc.stopped {
				d := newFakeEngineIsolator(engine)
				d.config = DockerConfig{KeepContainer: true, ConfigDir: configDir, MemoryLimit: "1g"}
				result, err := d.BuildDocker(context.Background(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				for _, arg := range result.Args {
					if hash, ok := strings.CutPrefix(arg, LabelConfigHash+"="); ok {
						if err := os.WriteFile(filepath.Join(state, "container"), []byte(hash+"\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
			}

			launch := func(name, memory, root string) (output *bytes.Buffer, done chan error) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestHelperContainerLaunch$")
				cmd.Env = append(os.Environ(),
					"TEST_LAUNCH="+name, "TEST_MEMORY="+memory, "TEST_ENGINE="+engine, "TEST_CONFIG="+configDir,
					"TEST_PROJECT="+cfg.ProjectDir, "TEST_HOME="+cfg.HomeDir,
					"TEST_ROOT="+root, "TEST_SANDBOX_HOME="+cfg.SandboxHome)
				output = &bytes.Buffer{}
				cmd.Stdout, cmd.Stderr = output, output
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				done = make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				return output, done
			}
			release := func(name string) {
				if err := os.WriteFile(filepath.Join(state, name), nil, 0o600); err != nil {
					t.Error(err)
				}
			}
			// The fake engine spins until released, also when the test fails.
			t.Cleanup(func() { release("finish-start"); release("finish-workload"); time.Sleep(200 * time.Millisecond) })

			firstOut, firstDone := launch("first", "1g", cfg.SandboxRoot)
			waitForFile(t, filepath.Join(state, "starting"))
			root := cfg.SandboxRoot
			if tc.secondRoot {
				root = t.TempDir()
			}
			secondOut, secondDone := launch("second", tc.secondMemory, root)
			time.Sleep(500 * time.Millisecond)
			if calls := readCalls(t, state); strings.Contains(calls, "second ") {
				t.Errorf("second launch used the engine while the first was starting the container:\n%s", calls)
			}

			release("finish-start")
			waitForFile(t, filepath.Join(state, "workload-first"))
			if tc.wantRefused {
				if err := <-secondDone; err == nil || !strings.Contains(secondOut.String(), "another session uses it") {
					t.Errorf("second launch = %v, want a refusal:\n%s", err, secondOut)
				}
			} else {
				waitForFile(t, filepath.Join(state, "workload-second"))
			}

			release("finish-workload")
			if err := <-firstDone; err != nil {
				t.Errorf("first launch failed: %v\n%s", err, firstOut)
			}
			if !tc.wantRefused {
				if err := <-secondDone; err != nil {
					t.Errorf("second launch failed: %v\n%s", err, secondOut)
				}
			}
			if calls := readCalls(t, state); strings.Contains(calls, " rm\n") {
				t.Errorf("a launch removed the container:\n%s", calls)
			}
			// The session is over, so nothing may keep the container reserved.
			locks, err := sandbox.ContainerLocksFor(cfg.HomeDir, sandbox.DockerContainerName(cfg.ProjectDir))
			if err != nil {
				t.Fatal(err)
			}
			if inUse, err := locks.SessionRegistered(); inUse || err != nil {
				t.Errorf("container still registered after both launches ended: %t, %v", inUse, err)
			}
		})
	}
}

func TestAcquireGate_StopsWaitingWhenCanceled(t *testing.T) {
	locks, err := sandbox.ContainerLocksFor(t.TempDir(), "devsandbox-test")
	if err != nil {
		t.Fatal(err)
	}
	held, err := locks.AcquireGate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := locks.AcquireGate(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the end of the context", err)
	}
}

// The gate can become free in the same moment as the interrupt, and the launch
// must not go on with its proxy stopped.
func TestRun_KeepContainer_InterruptedLaunchDoesNotUseTheEngine(t *testing.T) {
	cfg, _ := claudeSeedConfig(t)
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_ENGINE_CALLS", calls)
	d := newFakeEngineIsolator(writeFakeEngine(t, `echo "$1" >> "$TEST_ENGINE_CALLS"`))
	d.config = DockerConfig{KeepContainer: true, ConfigDir: setupTestDockerfile(t)}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := d.Run(ctx, &RunConfig{SandboxCfg: &sandbox.Config{
		ProjectDir: cfg.ProjectDir, HomeDir: cfg.HomeDir, SandboxRoot: cfg.SandboxRoot, SandboxHome: cfg.SandboxHome,
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if got, err := os.ReadFile(calls); err == nil {
		t.Fatalf("interrupted launch used the engine:\n%s", got)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s did not appear", path)
}

func readCalls(t *testing.T, state string) string {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(state, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(calls)
}
