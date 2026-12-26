package isolator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/notice"
)

// containerLocks are the two lock files that belong to one kept container. All
// sessions of a project share the container, so deciding to replace it and
// joining it must exclude each other:
//
//   - The gate is exclusive. A launch holds it from the reuse decision until the
//     container is ready, so no launch sees a half-started container.
//   - The session lock is shared. A session takes it under the gate and holds it
//     until it ends, so a launch inside the gate can tell whether anyone is here,
//     including between two execs of one session.
type containerLocks struct {
	gate, sessions string
}

// ContainerLockDir returns the host-owned directory with the lock files:
// $XDG_STATE_HOME/devsandbox/container-locks, or the same under ~/.local/state.
//
// Not the sandbox root, because that is not the container's identity: --worktree
// launches share one root across containers, one container is reachable from two
// roots, and --rm and prune delete the root.
func ContainerLockDir(homeDir string) string {
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = filepath.Join(homeDir, ".local", "state")
	}
	return filepath.Join(stateHome, "devsandbox", "container-locks")
}

func containerLocksFor(homeDir, containerName string) (containerLocks, error) {
	dir := ContainerLockDir(homeDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return containerLocks{}, fmt.Errorf("create container lock directory: %w", err)
	}
	return containerLocks{
		gate:     filepath.Join(dir, containerName+".gate.lock"),
		sessions: filepath.Join(dir, containerName+".sessions.lock"),
	}, nil
}

const (
	containerGateRetryDelay  = 50 * time.Millisecond
	containerGateNoticeAfter = 2 * time.Second
)

// acquireGate waits for the gate. It polls instead of blocking in flock
// because the holder can be building an image, and the wait must stay cancellable.
func (l containerLocks) acquireGate(ctx context.Context) (*fsutil.FileLock, error) {
	started := time.Now()
	told := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("wait for another launch of this project: %w", err)
		}
		lock, err := fsutil.TryFileLock(l.gate)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock the project container: %w", err)
		}
		if !told && time.Since(started) > containerGateNoticeAfter {
			notice.Alert("Waiting for another launch of this project to start its container")
			told = true
		}
		select {
		case <-ctx.Done():
		case <-time.After(containerGateRetryDelay):
		}
	}
}

// registerSession marks this launch as a user of the container. The
// caller must hold the gate, which is what keeps it from meeting the probe in
// sessionRegistered.
func (l containerLocks) registerSession() (*fsutil.FileLock, error) {
	lock, err := fsutil.TrySharedFileLock(l.sessions)
	if err != nil {
		return nil, fmt.Errorf("register the container session: %w", err)
	}
	return lock, nil
}

// sessionRegistered reports whether another launch uses the container.
// The caller must hold the gate and must not have registered itself yet.
func (l containerLocks) sessionRegistered() (bool, error) {
	probe, err := fsutil.TryFileLock(l.sessions)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check for other container sessions: %w", err)
	}
	return false, probe.Release()
}
