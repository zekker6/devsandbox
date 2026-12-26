package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"devsandbox/internal/fsutil"
)

const (
	dockerNetworkLockRetryDelay = 50 * time.Millisecond
	dockerNetworkRemoveTimeout  = time.Minute
)

// ContainerLockDir returns the host-owned directory with the lock files of
// containers and their networks: $XDG_STATE_HOME/devsandbox/container-locks, or
// the same under ~/.local/state.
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

func dockerNetworkLockPath(network string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("lock docker network %s: %w", network, err)
	}
	dir := ContainerLockDir(homeDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create container lock directory: %w", err)
	}
	return filepath.Join(dir, network+".lock"), nil
}

// HoldDockerNetwork keeps RemoveDockerNetwork away from a network until the
// returned lock is released. All launches of a project share one network, and
// Docker itself protects it only while a container is attached, which a launch
// that still builds its image does not have. Take the lock before the network is
// created.
func HoldDockerNetwork(ctx context.Context, network string) (*fsutil.FileLock, error) {
	path, err := dockerNetworkLockPath(network)
	if err != nil {
		return nil, err
	}
	for {
		lock, err := fsutil.TrySharedFileLock(path)
		if err == nil {
			return lock, nil
		}
		// Held exclusively only while RemoveDockerNetwork runs, which is limited.
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock docker network %s: %w", network, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("lock docker network %s: %w", network, ctx.Err())
		case <-time.After(dockerNetworkLockRetryDelay):
		}
	}
}

// RemoveDockerNetwork removes a project's network when nothing needs it any more.
// It leaves the network in place, without an error, while a launch holds it,
// because the last launch removes it, and while the kept container was created
// on it, because a stopped container cannot start again without its network.
func RemoveDockerNetwork(engine, network, container string) error {
	path, err := dockerNetworkLockPath(network)
	if err != nil {
		return err
	}
	lock, err := fsutil.TryFileLock(path)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock docker network %s: %w", network, err)
	}
	defer func() { _ = lock.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), dockerNetworkRemoveTimeout)
	defer cancel()
	used, err := containerNetwork(ctx, engine, container)
	if err != nil {
		return fmt.Errorf("remove docker network %s: %w", network, err)
	}
	if used == network {
		return nil
	}
	out, err := exec.CommandContext(ctx, engine, "network", "rm", network).CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("remove docker network %s: %s did not answer within %s", network, engine, dockerNetworkRemoveTimeout)
	}
	msg := strings.TrimSpace(string(out))
	if strings.Contains(msg, "not found") || isNoSuchObject(msg) {
		return nil
	}
	return fmt.Errorf("remove docker network %s: %w: %s", network, err, msg)
}

// containerNetwork returns the project network a container was created on, or ""
// when it has none or does not exist.
func containerNetwork(ctx context.Context, engine, container string) (string, error) {
	out, err := exec.CommandContext(ctx, engine, "inspect", "--format",
		`{{index .Config.Labels "devsandbox.network_name"}}`, container).Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	var msg string
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		msg = strings.TrimSpace(string(exitErr.Stderr))
	}
	if isNoSuchObject(msg) {
		return "", nil
	}
	return "", fmt.Errorf("read the network of container %s: %w: %s", container, err, msg)
}

// isNoSuchObject ignores case because Docker changed it between versions. It
// names the object, because "no such host" says nothing about a container.
func isNoSuchObject(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container") || strings.Contains(msg, "no such network")
}
