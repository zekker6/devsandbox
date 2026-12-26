package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"devsandbox/internal/fsutil"
)

// Docker refuses to remove a volume while a container uses it, also a stopped one.
func TestRemoveDockerContainer_RemovesVolumesAfterContainer(t *testing.T) {
	calls := fakeDocker(t)
	if err := RemoveDockerContainer("devsandbox-test", true); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if rm, volume := slices.Index(got, "rm"), slices.Index(got, "volume:devsandbox-cache-test"); rm < 0 || volume < rm {
		t.Errorf("calls = %q, want the volume removed after the container", got)
	}
	if slices.Contains(got, "volume:unrelated") {
		t.Errorf("calls = %q, removed a volume that is not from devsandbox", got)
	}
}

// containerUse puts a container in one of the states in which it must stay.
func containerUse(t *testing.T, container, use string) {
	t.Helper()
	locks, err := ContainerLocksFor(os.Getenv("HOME"), container)
	if err != nil {
		t.Fatal(err)
	}
	var lock *fsutil.FileLock
	switch use {
	case "exec":
		t.Setenv("TEST_EXECS", "1")
		return
	case "unknown":
		t.Setenv("TEST_EXECS", "error")
		return
	case "session":
		lock, err = locks.RegisterSession()
	case "launch":
		lock, err = locks.AcquireGate(context.Background())
	default:
		t.Fatalf("unknown use %q", use)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
}

func TestContainerInUse(t *testing.T) {
	for _, tc := range []struct {
		use       string
		wantError bool // the state cannot be read
	}{{use: "exec"}, {use: "session"}, {use: "launch"}, {use: "unknown", wantError: true}} {
		t.Run(tc.use, func(t *testing.T) {
			calls := fakeDocker(t)
			containerUse(t, "devsandbox-test", tc.use)

			active, err := SessionActive(&Metadata{Isolation: IsolationDocker, SandboxRoot: "devsandbox-test"})
			if active == tc.wantError || (err != nil) != tc.wantError {
				t.Errorf("SessionActive = %t, %v", active, err)
			}
			err = RemoveDockerContainer("devsandbox-test", true)
			if err == nil || errors.Is(err, ErrSandboxBusy) == tc.wantError {
				t.Errorf("RemoveDockerContainer = %v", err)
			}
			for _, call := range calls() {
				if call != "inspect" {
					t.Errorf("docker %s ran on a container that must stay", call)
				}
			}
		})
	}
}

func TestSessionActive_IdleContainer(t *testing.T) {
	fakeDocker(t)
	m := &Metadata{Isolation: IsolationDocker, SandboxRoot: "devsandbox-test"}
	for _, state := range []string{"idle", "removed"} {
		if active, err := SessionActive(m); active || err != nil {
			t.Errorf("%s: SessionActive = %t, %v", state, active, err)
		}
		if err := RemoveDockerContainer("devsandbox-test", false); state == "idle" && err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoveSandboxByType_KeepsSandboxInUse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		isolation IsolationType
		use       string // "directory" holds the sandbox lock, the rest is for containerUse
	}{
		{name: "bwrap session", isolation: IsolationBwrap, use: "directory"},
		{name: "docker session", isolation: IsolationDocker, use: "directory"},
		{name: "docker exec of the user", isolation: IsolationDocker, use: "exec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := fakeDocker(t)
			root := filepath.Join(t.TempDir(), "proj-a1b2c3d4")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			m := &Metadata{Isolation: tc.isolation, SandboxRoot: root, ProjectDir: "/nonexistent/project"}
			if tc.use == "directory" {
				lock, err := acquireSharedLock(root, LockFileName)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Close() }()
			} else {
				containerUse(t, DockerContainerName(m.ProjectDir), tc.use)
			}

			err := RemoveSandboxByType(m, true, func() error {
				t.Error("ran the work before the removal of a sandbox in use")
				return nil
			})
			if !errors.Is(err, ErrSandboxBusy) {
				t.Errorf("error = %v, want ErrSandboxBusy", err)
			}
			if _, err := os.Stat(root); err != nil {
				t.Errorf("sandbox in use is gone: %v", err)
			}
			if got := strings.Join(calls(), " "); strings.Contains(got, "rm") || strings.Contains(got, "stop") {
				t.Errorf("container in use removed: %s", got)
			}
		})
	}
}

func TestRemoveSandboxByType_BeforeRemove(t *testing.T) {
	fakeDocker(t)
	root := filepath.Join(t.TempDir(), "proj-a1b2c3d4")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	m := &Metadata{Isolation: IsolationDocker, SandboxRoot: root, ProjectDir: "/nonexistent/project"}
	failed := errors.New("cleanup failed")
	if err := RemoveSandboxByType(m, false, func() error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("error = %v, want the one of the cleanup", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("sandbox removed after a failed cleanup: %v", err)
	}
	// The container is gone now, which must not stop the retry.
	if err := RemoveSandboxByType(m, false, func() error {
		if !IsSessionActive(root) {
			t.Error("cleanup ran without the sandbox lock")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("sandbox still present: %v", err)
	}
}
