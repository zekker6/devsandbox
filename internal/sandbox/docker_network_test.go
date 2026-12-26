package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devsandbox/internal/fsutil"
)

// fakeDocker puts a docker on PATH that records its calls and knows one container
// on network devsandbox-net-test until `docker rm` runs.
func fakeDocker(t *testing.T) (calls func() []string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("PATH", dir)
	t.Setenv("TEST_STATE", dir)
	script := `#!/bin/sh
case "$1" in volume) echo "volume:$3" ;; *) echo "$1" ;; esac >> "$TEST_STATE/calls"
case "$1" in
  inspect)
    if [ -e "$TEST_STATE/removed" ]; then echo 'error: no such object' >&2; exit 1; fi
    case "$3" in
      *ExecIDs*)
        [ "$TEST_EXECS" != error ] || { echo 'dial tcp: lookup docker: no such host' >&2; exit 1; }
        echo "${TEST_EXECS:-0}" ;;
      *Mounts*) echo devsandbox-cache-test; echo unrelated ;;
      *) echo devsandbox-net-test ;;
    esac ;;
  rm) : > "$TEST_STATE/removed" ;;
  network|volume) [ -e "$TEST_STATE/removed" ] || { echo 'has active endpoints' >&2; exit 1; } ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() []string {
		data, err := os.ReadFile(filepath.Join(dir, "calls"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Fields(string(data))
	}
}

// Docker refuses to remove a network while a container is attached to it.
func TestRemoveDockerContainer_RemovesNetworkAfterContainer(t *testing.T) {
	calls := fakeDocker(t)
	if err := RemoveDockerContainer("devsandbox-test", false); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if rm, network := slices.Index(got, "rm"), slices.Index(got, "network"); rm < 0 || network < rm {
		t.Fatalf("calls = %q, want the network removed after the container", got)
	}
}

func TestRemoveDockerContainer_KeepsNetworkOfLaunchInProgress(t *testing.T) {
	calls := fakeDocker(t)
	hold, err := HoldDockerNetwork(context.Background(), "devsandbox-net-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Release() }()
	if err := RemoveDockerContainer("devsandbox-test", false); err != nil {
		t.Fatal(err)
	}
	if got := calls(); slices.Contains(got, "network") {
		t.Fatalf("calls = %q, want the network kept", got)
	}
}

func TestHoldDockerNetwork_WaitsForRemoval(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")
	path, err := dockerNetworkLockPath("devsandbox-net-test")
	if err != nil {
		t.Fatal(err)
	}
	removal, err := fsutil.TryFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := HoldDockerNetwork(ctx, "devsandbox-net-test"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the end of the context", err)
	}
	if err := removal.Release(); err != nil {
		t.Fatal(err)
	}
	hold, err := HoldDockerNetwork(context.Background(), "devsandbox-net-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Release(); err != nil {
		t.Error(err)
	}
}
