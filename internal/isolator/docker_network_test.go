package isolator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// networkEngine records its calls. $TEST_CONTAINER_NETWORK is the network label of
// the kept container; "none" means that there is no container.
const networkEngine = `printf '%s\n' "$1 $2" >> "$TEST_STATE/calls"
case "$1 $2" in
  'network inspect') [ -z "$TEST_NO_GATEWAY" ] || exit 1; echo 172.18.0.1 ;;
  'network rm') [ -z "$TEST_RM_ERROR" ] || { echo "$TEST_RM_ERROR" >&2; exit 1; } ;;
  'inspect --format')
    case "$TEST_CONTAINER_NETWORK" in
      none) echo 'Error: No such object: devsandbox-test' >&2; exit 1 ;;
      error) echo 'Cannot connect to the Docker daemon' >&2; exit 1 ;;
    esac
    echo "$TEST_CONTAINER_NETWORK" ;;
esac`

func setupNetworkEngine(t *testing.T) (bin, state string) {
	t.Helper()
	state = t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("TEST_STATE", state)
	t.Setenv("TEST_CONTAINER_NETWORK", "none")
	return writeFakeEngine(t, networkEngine), state
}

func networkRemoved(t *testing.T, state string) bool {
	t.Helper()
	return strings.Contains(readCalls(t, state), "network rm\n")
}

// A launch that builds its image has no container on the network yet, so Docker
// does not protect the network from another launch that ends.
func TestCleanup_KeepsNetworkOfAnotherLaunch(t *testing.T) {
	bin, state := setupNetworkEngine(t)
	project := t.TempDir()
	building, aborted := newFakeEngineIsolator(bin), newFakeEngineIsolator(bin)
	for _, d := range []*DockerIsolator{building, aborted} {
		if _, err := d.PrepareNetwork(context.Background(), project); err != nil {
			t.Fatal(err)
		}
	}

	if err := aborted.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if networkRemoved(t, state) {
		t.Fatal("an aborted launch removed the network of a launch in progress")
	}
	if err := building.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if !networkRemoved(t, state) {
		t.Fatal("the last launch left the network behind")
	}
}

func TestCleanup_NetworkOfKeptContainer(t *testing.T) {
	for _, tc := range []struct {
		name, container, rmError string // container "same" is on this project's network
		noGateway                bool
		wantRemove               bool
		wantErr                  string
	}{
		{name: "no container", container: "none", wantRemove: true},
		{name: "container on the network", container: "same"},
		{name: "container without a network", container: "", wantRemove: true},
		{name: "unknown container state", container: "error", wantErr: "Cannot connect"},
		{name: "network already gone", container: "none", rmError: "Error response from daemon: network x not found", wantRemove: true},
		{name: "remove failure", container: "none", rmError: "has active endpoints", wantRemove: true, wantErr: "active endpoints"},
		{name: "failed setup", container: "none", noGateway: true, wantRemove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, state := setupNetworkEngine(t)
			if tc.noGateway {
				t.Setenv("TEST_NO_GATEWAY", "1")
			}
			t.Setenv("TEST_RM_ERROR", tc.rmError)
			d := newFakeEngineIsolator(bin)
			if _, err := d.PrepareNetwork(context.Background(), t.TempDir()); (err != nil) != tc.noGateway {
				t.Fatalf("PrepareNetwork error = %v", err)
			}
			network := tc.container
			if network == "same" {
				network = d.NetworkName()
			}
			t.Setenv("TEST_CONTAINER_NETWORK", network)

			err := d.Cleanup()
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			if got := networkRemoved(t, state); got != tc.wantRemove {
				t.Errorf("network removed = %t, want %t", got, tc.wantRemove)
			}
		})
	}
}

func TestPrepareNetwork_ReservesNetworkBeforeItCreatesIt(t *testing.T) {
	bin, state := setupNetworkEngine(t)
	d := newFakeEngineIsolator(bin)
	project := t.TempDir()
	if _, err := d.PrepareNetwork(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	if err := d.Cleanup(); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(os.Getenv("HOME"), ".local", "state", "devsandbox", "container-locks", d.NetworkName()+".lock")
	// A directory in place of the lock file makes the lock fail.
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, "calls")); err != nil {
		t.Fatal(err)
	}
	if _, err := newFakeEngineIsolator(bin).PrepareNetwork(context.Background(), project); err == nil {
		t.Fatal("PrepareNetwork went on without the lock")
	}
	if _, err := os.Stat(filepath.Join(state, "calls")); !os.IsNotExist(err) {
		t.Fatalf("engine used without the lock: %v", err)
	}
}
