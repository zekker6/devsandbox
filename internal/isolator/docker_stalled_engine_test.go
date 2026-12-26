package isolator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devsandbox/internal/sandbox"
)

// stalledEngine never returns from the command in $TEST_STALL. $TEST_RUNNING is
// empty when there is no container. PATH is empty: builtins only.
const stalledEngine = `key="$1"
case "$1:$3" in
  inspect:'{{.State.Running}}') key=state ;;
  inspect:'{{index .Config.Labels'*) key=hash ;;
  inspect:'{{len .ExecIDs}}') key=execs ;;
esac
printf '%s\n' "$key" >> "$TEST_STATE/calls"
if [ "$key" = "$TEST_STALL" ]; then
  : > "$TEST_STATE/stalled"
  while :; do :; done
fi
case "$key" in
  state) [ -n "$TEST_RUNNING" ] || exit 1; echo "$TEST_RUNNING" ;;
  hash) echo "$TEST_HASH" ;;
  execs) echo 0 ;;
  build) while [ -n "$TEST_BUILD_GATE" ] && [ ! -e "$TEST_BUILD_GATE" ]; do :; done ;;
esac`

func stalledEngineLaunch(t *testing.T, stall, running string) (*DockerIsolator, *RunConfig, string) {
	t.Helper()
	cfg, _ := claudeSeedConfig(t)
	state := t.TempDir()
	t.Setenv("TEST_STATE", state)
	t.Setenv("TEST_STALL", "")
	t.Setenv("TEST_RUNNING", "")
	d := newFakeEngineIsolator(writeFakeEngine(t, stalledEngine))
	d.config = DockerConfig{KeepContainer: true, ConfigDir: setupTestDockerfile(t)}
	// The hash depends on the image tag, which BuildDocker sets.
	if _, err := d.BuildDocker(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_HASH", d.configHash(cfg))
	t.Setenv("TEST_STALL", stall)
	t.Setenv("TEST_RUNNING", running)
	if err := os.Remove(filepath.Join(state, "calls")); err != nil {
		t.Fatal(err)
	}
	return d, &RunConfig{SandboxCfg: &sandbox.Config{
		ProjectDir: cfg.ProjectDir, HomeDir: cfg.HomeDir, SandboxRoot: cfg.SandboxRoot, SandboxHome: cfg.SandboxHome,
	}}, state
}

func setEngineCommandTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	old := engineCommandTimeout
	engineCommandTimeout = timeout
	t.Cleanup(func() { engineCommandTimeout = old })
}

func TestRun_KeepContainer_StalledEngineReleasesGate(t *testing.T) {
	for _, tc := range []struct {
		name, stall, running, hash string
	}{
		{name: "state", stall: "state"},
		{name: "settings", stall: "hash", running: "true"},
		{name: "sessions", stall: "execs", running: "true", hash: "stale"},
		{name: "remove", stall: "rm", running: "true", hash: "stale"},
		{name: "restart", stall: "start", running: "false"},
		{name: "create", stall: "create"},
		{name: "first start", stall: "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, runCfg, state := stalledEngineLaunch(t, tc.stall, tc.running)
			if tc.hash != "" {
				t.Setenv("TEST_HASH", tc.hash)
			}
			setEngineCommandTimeout(t, time.Second)

			err := d.Run(context.Background(), runCfg)
			if err == nil || !strings.Contains(err.Error(), "did not finish within 1s") {
				t.Fatalf("error = %v, want the time limit", err)
			}
			// Going on would act on a container whose state is unknown. The OOM
			// monitor inspects the container in the background, which only reads.
			calls := slices.DeleteFunc(strings.Fields(readCalls(t, state)), func(call string) bool { return call == "inspect" })
			if calls[len(calls)-1] != tc.stall {
				t.Errorf("launch used the engine after the stalled command: %q", calls)
			}
			locks, err := sandbox.ContainerLocksFor(runCfg.SandboxCfg.HomeDir, d.containerName(runCfg.SandboxCfg.ProjectDir))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			gate, err := locks.AcquireGate(ctx)
			if err != nil {
				t.Fatalf("gate still held after the launch ended: %v", err)
			}
			if err := gate.Release(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRun_KeepContainer_InterruptStopsStalledCreate(t *testing.T) {
	d, runCfg, state := stalledEngineLaunch(t, "create", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, runCfg) }()
	waitForFile(t, filepath.Join(state, "stalled"))
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want the cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("create ignored the interrupt")
	}
}

func TestBuildDocker_KeepContainer_ImageBuildHasNoTimeLimit(t *testing.T) {
	d, runCfg, state := stalledEngineLaunch(t, "", "")
	gate := filepath.Join(state, "finish-build")
	t.Setenv("TEST_BUILD_GATE", gate)
	setEngineCommandTimeout(t, time.Second)
	timer := time.AfterFunc(2*time.Second, func() { _ = os.WriteFile(gate, nil, 0o600) })
	defer timer.Stop()

	result, err := d.BuildDocker(context.Background(), &Config{
		ProjectDir: runCfg.SandboxCfg.ProjectDir, HomeDir: runCfg.SandboxCfg.HomeDir,
		SandboxRoot: runCfg.SandboxCfg.SandboxRoot, SandboxHome: runCfg.SandboxCfg.SandboxHome,
	})
	if err != nil {
		t.Fatalf("a build longer than the command limit failed: %v", err)
	}
	if result.Action != DockerActionCreate {
		t.Fatalf("action = %v, want create", result.Action)
	}
}
