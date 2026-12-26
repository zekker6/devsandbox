package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"devsandbox/internal/notice"
	"devsandbox/internal/procstate"
)

const (
	// runDirName is where the socket directories appear inside the sandbox,
	// below the home.
	runDirName = ".run"
	// hostRunDirName is the directory that holds them on the host, below the
	// sandbox root.
	hostRunDirName = "run"
)

// HostRunDirRoot returns the host directory holding one socket directory per
// running devsandbox instance, for the sandbox whose home is sandboxHome. It
// is the path internal/reclaim reports for the location, taken from here so
// the catalogue cannot drift from the directory cleanupStaleRunDirs sweeps.
//
// It sits beside the sandbox home, not in it. The home is writable from inside
// the sandbox, so a directory there could be swapped for a symlink before the
// host binds a socket in it or sweeps it. RunDirBinding publishes the
// directory read-only inside the sandbox.
//
// filepath.Dir inverts sandbox.SandboxHomePath, which this package cannot
// import; TestHostRunDirRoot_IsUnderSandboxRoot in internal/sandbox pins the
// two together.
func HostRunDirRoot(sandboxHome string) string {
	return filepath.Join(filepath.Dir(sandboxHome), hostRunDirName)
}

// HostRunDir returns the host socket directory owned by this devsandbox
// process. Tools listen under it.
//
// The sandbox root is keyed on the project, so concurrent sessions for the same
// project share it. A socket at a fixed path there belongs to whichever session
// started last: the next session's start unlinks it and its exit deletes it,
// leaving live sessions pointing at a path that no longer exists. Keying the
// directory on the owning PID gives every instance a private path.
func HostRunDir(sandboxHome string) string {
	return filepath.Join(HostRunDirRoot(sandboxHome), strconv.Itoa(os.Getpid()))
}

// RunDirRoot returns the directory the socket directories appear under inside
// the sandbox, where homeDir is the home as the sandbox sees it.
func RunDirRoot(homeDir string) string {
	return filepath.Join(homeDir, runDirName)
}

// RunDir returns HostRunDir as the sandbox sees it. It is exported for the
// socket relay in internal/isolator, which derives the guest socket paths from
// the same function the tools build their environment from.
func RunDir(homeDir string) string {
	return filepath.Join(RunDirRoot(homeDir), strconv.Itoa(os.Getpid()))
}

// RunDirBinding returns the read-only bind that publishes HostRunDirRoot at
// RunDirRoot inside the sandbox. A backend emits it once per launch. Read-only
// is enough: connect(2) on a unix socket does not need a writable mount.
func RunDirBinding(homeDir, sandboxHome string) Binding {
	return Binding{
		Source:           HostRunDirRoot(sandboxHome),
		Dest:             RunDirRoot(homeDir),
		Type:             MountBind,
		Category:         CategoryRuntime,
		ReadOnly:         true,
		HomeRelativeDest: true,
	}
}

// PrepareRunDirMount creates the source and the mount point of RunDirBinding.
//
// The mount point is inside the sandbox home, so the last session may have
// left anything there. A symlink or a file is replaced, never followed: the
// engine would otherwise create or mount through it. A directory is kept as
// it is, because removing a directory another session has mounted over
// detaches that session's mount.
func PrepareRunDirMount(sandboxHome string) error {
	home, err := os.OpenRoot(sandboxHome)
	if err != nil {
		return fmt.Errorf("open sandbox home: %w", err)
	}
	defer func() { _ = home.Close() }()

	if err := os.MkdirAll(HostRunDirRoot(sandboxHome), 0o700); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}

	fi, err := home.Lstat(runDirName)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		if err := home.Remove(runDirName); err != nil {
			return fmt.Errorf("replace %s in the sandbox home: %w", runDirName, err)
		}
		notice.Alert("replaced %s in the sandbox home: it was not a directory, and the socket directory is mounted there",
			filepath.Join(sandboxHome, runDirName))
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("inspect %s in the sandbox home: %w", runDirName, err)
	}
	if err := home.Mkdir(runDirName, 0o700); err != nil {
		// A launch for the same project that started at the same time may
		// have created it first.
		if fi, statErr := home.Lstat(runDirName); errors.Is(err, fs.ErrExist) && statErr == nil && fi.IsDir() {
			return nil
		}
		return fmt.Errorf("create %s in the sandbox home: %w", runDirName, err)
	}
	return nil
}

// ensureRunDir creates this process's socket directory.
func ensureRunDir(sandboxHome string) (string, error) {
	dir := HostRunDir(sandboxHome)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create run dir: %w", err)
	}
	return dir, nil
}

// maxUnixSocketPath returns the longest path a unix socket can bind to:
// sockaddr_un.sun_path holds 108 bytes on Linux and 104 on macOS, including the
// terminating NUL.
func maxUnixSocketPath() int {
	if runtime.GOOS == "darwin" {
		return 103
	}
	return 107
}

// checkSocketPath rejects a socket path the kernel cannot bind. The sandbox
// root is already long, so overshooting is still reachable with a long sandbox
// base; bind(2) reports only "invalid argument", which says nothing about the
// cause.
func checkSocketPath(path string) error {
	if max := maxUnixSocketPath(); len(path) > max {
		return fmt.Errorf("socket path %q is %d bytes, over this platform's %d-byte unix socket limit: configure a shorter sandbox.base_path", path, len(path), max)
	}
	return nil
}

// runDirLocation is one directory that holds socket directories named by pid,
// as a path relative to a root the walk must not leave.
type runDirLocation struct {
	root, rel string
}

// runDirLocations returns where this sandbox's sessions register. The second
// entry is where versions before the move out of the sandbox home kept the
// directories. A session started by such a version stays registered there
// across an upgrade, and the sandbox could write that tree, so it is only ever
// reached through an os.Root at the sandbox home.
func runDirLocations(sandboxHome string) []runDirLocation {
	return []runDirLocation{
		{root: HostRunDirRoot(sandboxHome), rel: "."},
		{root: sandboxHome, rel: runDirName},
	}
}

// pids returns the pids that name a socket directory at the location. A
// location that does not exist holds none.
func (l runDirLocation) pids(root *os.Root) ([]int, error) {
	entries, err := fs.ReadDir(root.FS(), l.rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not ours to reclaim
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// open opens the root the location is confined to. A missing root answers nil.
func (l runDirLocation) open() (*os.Root, error) {
	root, err := os.OpenRoot(l.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return root, err
}

// cleanupStaleRunDirs removes socket directories left behind by devsandbox
// processes that are no longer running, and this process's own directory if a
// previous run reused the PID. It must run before any tool creates its sockets.
// Returns the number of directories removed.
func cleanupStaleRunDirs(sandboxHome string) (int, error) {
	var removed int
	var errs []error
	for _, loc := range runDirLocations(sandboxHome) {
		n, err := loc.sweep()
		removed += n
		if err != nil {
			errs = append(errs, fmt.Errorf("read run dir: %w", err))
		}
	}
	return removed, errors.Join(errs...)
}

func (l runDirLocation) sweep() (int, error) {
	root, err := l.open()
	if err != nil || root == nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()

	pids, err := l.pids(root)
	if err != nil {
		return 0, err
	}

	var removed int
	var errs []error
	for _, pid := range pids {
		// Our own PID can only be a leftover from a previous run: this runs
		// before we create anything.
		if pid != os.Getpid() && procstate.Alive(pid) {
			continue
		}
		if err := root.RemoveAll(filepath.Join(l.rel, strconv.Itoa(pid))); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// hasLiveSibling reports whether a process other than this one is registered
// at the location and alive. A location that cannot be read leaves the
// question unanswered, which counts as a sibling: an unanswered question must
// not authorize a wipe.
func (l runDirLocation) hasLiveSibling() bool {
	root, err := l.open()
	if err != nil {
		return true
	}
	if root == nil {
		return false
	}
	defer func() { _ = root.Close() }()

	pids, err := l.pids(root)
	if err != nil {
		return true
	}
	self := os.Getpid()
	for _, pid := range pids {
		if pid != self && procstate.Alive(pid) {
			return true
		}
	}
	return false
}
