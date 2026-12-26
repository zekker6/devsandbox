package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/notice"
)

// ContainerLocks are the two lock files that belong to one kept container. All
// sessions of a project share the container, so deciding to replace it and
// joining it must exclude each other:
//
//   - The gate is exclusive. A launch holds it from the reuse decision until the
//     container is ready, so no launch sees a half-started container.
//   - The session lock is shared. A session takes it under the gate and holds it
//     until it ends, so a launch inside the gate can tell whether anyone is here,
//     including between two execs of one session.
type ContainerLocks struct {
	container, gate, sessions string
}

// ContainerLocksFor returns the locks of a container and creates their directory.
func ContainerLocksFor(homeDir, containerName string) (ContainerLocks, error) {
	dir := ContainerLockDir(homeDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ContainerLocks{}, fmt.Errorf("create container lock directory: %w", err)
	}
	return ContainerLocks{
		container: containerName,
		gate:      filepath.Join(dir, containerName+".gate.lock"),
		sessions:  filepath.Join(dir, containerName+".sessions.lock"),
	}, nil
}

const (
	containerGateRetryDelay  = 50 * time.Millisecond
	containerGateNoticeAfter = 2 * time.Second
	// containerGateProbeTimeout outlasts the probes of other commands, but not a
	// launch that builds its image.
	containerGateProbeTimeout = time.Second
)

// AcquireGate waits for the gate. It polls instead of blocking in flock
// because the holder can be building an image, and the wait must stay cancellable.
func (l ContainerLocks) AcquireGate(ctx context.Context) (*fsutil.FileLock, error) {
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

// RegisterSession marks this launch as a user of the container. The
// caller must hold the gate, which is what keeps it from meeting the probe in
// SessionRegistered.
func (l ContainerLocks) RegisterSession() (*fsutil.FileLock, error) {
	lock, err := fsutil.TrySharedFileLock(l.sessions)
	if err != nil {
		return nil, fmt.Errorf("register the container session: %w", err)
	}
	return lock, nil
}

// SessionRegistered reports whether another launch uses the container.
// The caller must hold the gate and must not have registered itself yet.
func (l ContainerLocks) SessionRegistered() (bool, error) {
	probe, err := fsutil.TryFileLock(l.sessions)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check for other container sessions: %w", err)
	}
	return false, probe.Release()
}

// InUse reports whether a session uses the container. The engine's list of
// running execs covers what the session lock cannot see: a session of an older
// devsandbox, and a `docker exec` the user started. inspect runs the engine with
// the arguments and returns its stdout. The caller must hold the gate and must
// not have registered itself yet.
func (l ContainerLocks) InUse(inspect func(args ...string) ([]byte, error)) (bool, error) {
	registered, err := l.SessionRegistered()
	if registered || err != nil {
		return registered, err
	}
	out, err := inspect("inspect", "--format", "{{len .ExecIDs}}", l.container)
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return false, fmt.Errorf("check container %s for active sessions: %w", l.container, err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false, fmt.Errorf("check container %s for active sessions: %w", l.container, err)
	}
	return count > 0, nil
}

// reserveIdleContainer takes the gate of a container that no session uses, so
// that none can join it until the gate is released. It returns an error wrapping
// ErrSandboxBusy when a session uses the container or a launch prepares it.
func reserveIdleContainer(ctx context.Context, containerName string) (*fsutil.FileLock, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("lock container %s: %w", containerName, err)
	}
	locks, err := ContainerLocksFor(homeDir, containerName)
	if err != nil {
		return nil, err
	}
	gateCtx, cancel := context.WithTimeout(ctx, containerGateProbeTimeout)
	defer cancel()
	gate, err := locks.AcquireGate(gateCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w: a launch prepares container %s", ErrSandboxBusy, containerName)
	}
	if err != nil {
		return nil, err
	}
	inUse, err := locks.InUse(func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", args...).Output()
	})
	if err == nil && inUse {
		err = fmt.Errorf("%w: a session uses container %s", ErrSandboxBusy, containerName)
	}
	if err != nil {
		return nil, errors.Join(err, gate.Release())
	}
	return gate, nil
}
