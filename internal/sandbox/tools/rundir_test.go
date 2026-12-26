package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// reapedPID returns the PID of a process that has exited and been waited for,
// so the kernel no longer knows it.
func reapedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for helper process: %v", err)
	}
	return pid
}

func TestRunDir_IsScopedToProcess(t *testing.T) {
	pid := strconv.Itoa(os.Getpid())
	if got, want := RunDir("/home/user"), filepath.Join("/home/user", ".run", pid); got != want {
		t.Errorf("RunDir = %q, want %q", got, want)
	}
	// The host directory is beside the sandbox home, never inside it.
	if got, want := HostRunDir("/sandbox/home"), filepath.Join("/sandbox", "run", pid); got != want {
		t.Errorf("HostRunDir = %q, want %q", got, want)
	}
}

func TestEnsureRunDir(t *testing.T) {
	sandboxHome := t.TempDir()

	dir, err := ensureRunDir(sandboxHome)
	if err != nil {
		t.Fatalf("ensureRunDir failed: %v", err)
	}
	if dir != HostRunDir(sandboxHome) {
		t.Errorf("ensureRunDir = %q, want %q", dir, HostRunDir(sandboxHome))
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("run dir not created: %v", err)
	}
	if !info.IsDir() {
		t.Error("expected run dir to be a directory")
	}

	// Must be idempotent — docker and kitty both call it.
	if _, err := ensureRunDir(sandboxHome); err != nil {
		t.Errorf("second ensureRunDir failed: %v", err)
	}
}

func TestCleanupStaleRunDirs(t *testing.T) {
	sandboxHome := t.TempDir()
	root := HostRunDirRoot(sandboxHome)

	dead := strconv.Itoa(reapedPID(t))
	live := strconv.Itoa(os.Getppid())
	// Our own dir can only be a leftover from an earlier run with this PID:
	// cleanup runs before any tool creates sockets.
	own := strconv.Itoa(os.Getpid())

	survives := map[string]bool{
		dead:        false,
		live:        true,
		own:         false,
		"not-a-pid": true,
	}
	for name := range survives {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A stray file in the root must not derail the sweep.
	if err := os.WriteFile(filepath.Join(root, "stray"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := cleanupStaleRunDirs(sandboxHome)
	if err != nil {
		t.Fatalf("cleanupStaleRunDirs failed: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed = %d, want 2", removed)
	}

	for name, want := range survives {
		_, err := os.Stat(filepath.Join(root, name))
		if got := err == nil; got != want {
			t.Errorf("dir %q survived = %v, want %v", name, got, want)
		}
	}
}

func TestCleanupStaleRunDirs_NoRunDir(t *testing.T) {
	removed, err := cleanupStaleRunDirs(t.TempDir())
	if err != nil {
		t.Errorf("expected no error for missing run dir, got %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0", removed)
	}
}

func TestCheckSocketPath(t *testing.T) {
	if err := checkSocketPath("/tmp/short.sock"); err != nil {
		t.Errorf("expected a short path to pass, got %v", err)
	}

	long := "/tmp/" + strings.Repeat("a", maxUnixSocketPath()) + ".sock"
	err := checkSocketPath(long)
	if err == nil {
		t.Fatal("expected an over-long socket path to be rejected")
	}
	// The message has to name the cause; bind(2) only says "invalid argument".
	if !strings.Contains(err.Error(), "unix socket limit") {
		t.Errorf("expected the error to explain the limit, got %v", err)
	}
	if !strings.Contains(err.Error(), "shorter sandbox.base_path") {
		t.Errorf("expected the error to suggest a shorter base path, got %v", err)
	}

	exact := "/" + strings.Repeat("a", maxUnixSocketPath()-1)
	if err := checkSocketPath(exact); err != nil {
		t.Errorf("expected a path at exactly the limit to pass, got %v", err)
	}
}

// The run directory in the sandbox home was sandbox-writable, and kill(2) reads
// pid 0 as this process group and a negative pid as a process group id. A
// directory planted under either name must be swept as stale, never handed to
// the probe.
func TestCleanupStaleRunDirs_NonPositiveNamesAreStale(t *testing.T) {
	sandboxHome := t.TempDir()
	root := filepath.Join(sandboxHome, runDirName)
	planted := []string{"0", "-1"}
	for _, name := range planted {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := cleanupStaleRunDirs(sandboxHome)
	if err != nil {
		t.Fatalf("cleanupStaleRunDirs failed: %v", err)
	}
	if removed != len(planted) {
		t.Errorf("removed = %d, want %d", removed, len(planted))
	}
	for _, name := range planted {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			t.Errorf("dir %q survived, want it removed as stale", name)
		}
	}
}

func TestPrepareRunDirMount(t *testing.T) {
	tests := []struct {
		name string
		// plant puts something at <sandboxHome>/.run before the call.
		plant func(t *testing.T, mountPoint, outside string)
		// keeps names an entry below the mount point that must survive.
		keeps string
	}{
		{name: "missing"},
		{
			// Another session may have its mount on this directory, and
			// removing it would detach that mount.
			name: "directory is kept",
			plant: func(t *testing.T, mountPoint, _ string) {
				if err := os.MkdirAll(filepath.Join(mountPoint, "kept"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			keeps: "kept",
		},
		{
			name: "symlink is replaced",
			plant: func(t *testing.T, mountPoint, outside string) {
				if err := os.Symlink(outside, mountPoint); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "file is replaced",
			plant: func(t *testing.T, mountPoint, _ string) {
				if err := os.WriteFile(mountPoint, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxHome := filepath.Join(t.TempDir(), "home")
			if err := os.MkdirAll(sandboxHome, 0o700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			victim := filepath.Join(outside, "victim")
			if err := os.WriteFile(victim, []byte("host data"), 0o600); err != nil {
				t.Fatal(err)
			}
			mountPoint := filepath.Join(sandboxHome, runDirName)
			if tt.plant != nil {
				tt.plant(t, mountPoint, outside)
			}

			if err := PrepareRunDirMount(sandboxHome); err != nil {
				t.Fatalf("PrepareRunDirMount: %v", err)
			}

			for _, dir := range []string{mountPoint, HostRunDirRoot(sandboxHome)} {
				if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
					t.Errorf("%s is not a directory: %v", dir, err)
				}
			}
			if tt.keeps != "" {
				if _, err := os.Stat(filepath.Join(mountPoint, tt.keeps)); err != nil {
					t.Errorf("existing directory was replaced: %v", err)
				}
			}
			if _, err := os.Stat(victim); err != nil {
				t.Errorf("symlink target was touched: %v", err)
			}
		})
	}
}

// Versions before the move out of the sandbox home kept the run directories in
// it. A session one of them started is still registered there after an upgrade.
func TestRunDirs_LegacyLocationInSandboxHome(t *testing.T) {
	sandboxHome := filepath.Join(t.TempDir(), "home")
	legacy := filepath.Join(sandboxHome, runDirName)
	dead := filepath.Join(legacy, strconv.Itoa(reapedPID(t)))
	live := filepath.Join(legacy, strconv.Itoa(os.Getppid()))
	for _, dir := range []string{dead, live} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if !hasLiveSiblingSession(sandboxHome) {
		t.Error("a live session registered in the sandbox home was not detected")
	}

	removed, err := cleanupStaleRunDirs(sandboxHome)
	if err != nil {
		t.Fatalf("cleanupStaleRunDirs: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("dead session's directory survived: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Errorf("live session's directory was removed: %v", err)
	}
}

// The legacy location was writable from inside the sandbox. A symlink planted
// there must not turn the sweep into a recursive delete of its target.
func TestCleanupStaleRunDirs_DoesNotFollowSymlinkOutOfSandboxHome(t *testing.T) {
	deadPID := strconv.Itoa(reapedPID(t))

	sandboxHome := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(sandboxHome, 0o700); err != nil {
		t.Fatal(err)
	}
	// A directory named like a dead pid, as the sweep looks for.
	outside := t.TempDir()
	victim := filepath.Join(outside, deadPID, "data")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(sandboxHome, runDirName)); err != nil {
		t.Fatal(err)
	}

	// The error is the caller's to log; what matters is the target.
	_, _ = cleanupStaleRunDirs(sandboxHome)

	if _, err := os.Stat(victim); err != nil {
		t.Errorf("sweep deleted through the symlink: %v", err)
	}
}

// Two launches of one project that start together both find no mount point
// and both create it. The one that loses must not fail its launch.
func TestPrepareRunDirMount_ConcurrentLaunches(t *testing.T) {
	sandboxHome := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(sandboxHome, 0o755); err != nil {
		t.Fatal(err)
	}

	const launches = 16
	errs := make([]error, launches)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range launches {
		wg.Go(func() {
			<-start
			errs[i] = PrepareRunDirMount(sandboxHome)
		})
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("launch %d: %v", i, err)
		}
	}
}
