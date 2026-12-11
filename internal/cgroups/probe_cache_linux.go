//go:build linux

package cgroups

import (
	"os"
	"path/filepath"
	"strconv"

	"devsandbox/internal/probecache"
)

const scopeProbeCacheFilename = "cgroups-probe.json"

type scopeProbeCacheKey struct {
	BootID          string   `json:"boot_id"`
	UID             int      `json:"uid"`
	GID             int      `json:"gid"`
	SystemdRunPath  string   `json:"systemd_run_path"`
	SystemdRunSize  int64    `json:"systemd_run_size"`
	SystemdRunMtime int64    `json:"systemd_run_mtime"`
	SocketPath      string   `json:"socket_path"`
	SocketMtime     int64    `json:"socket_mtime"`
	ManagerCgroup   string   `json:"manager_cgroup"`
	InUserManager   bool     `json:"in_user_manager"`
	Props           []string `json:"props"`
}

// runScopeProbeCached caches successful systemd-run scope probes per boot,
// systemd user-manager instance, caller cgroup placement, and exact property
// list (see internal/probecache). Static checks (unified hierarchy,
// delegation, live user-manager socket dial, cpu.idle) still run on every
// launch; only the expensive transient-scope D-Bus round trip is cached.
// Failures are never cached.
func runScopeProbeCached(props []string) error {
	return runScopeProbeCachedWith(props, probecache.Path(scopeProbeCacheFilename), probecache.BootID, runScopeProbe)
}

func runScopeProbeCachedWith(
	props []string,
	cachePath string,
	bootIDFn func() string,
	probeFn func([]string) error,
) error {
	want, ok := buildScopeProbeCacheKey(props, bootIDFn)
	ok = ok && cachePath != ""
	if ok && probecache.Hit(cachePath, want) {
		return nil
	}

	if err := probeFn(props); err != nil {
		return err
	}

	if ok {
		probecache.Store(cachePath, want)
	}
	return nil
}

func buildScopeProbeCacheKey(props []string, bootIDFn func() string) (scopeProbeCacheKey, bool) {
	bootID := bootIDFn()
	if bootID == "" {
		return scopeProbeCacheKey{}, false
	}
	systemdRun, err := resolveSystemdRun()
	if err != nil {
		return scopeProbeCacheKey{}, false
	}
	binInfo, err := os.Stat(systemdRun)
	if err != nil {
		return scopeProbeCacheKey{}, false
	}
	socket := userManagerSocketPath()
	sockInfo, err := os.Stat(socket)
	if err != nil {
		return scopeProbeCacheKey{}, false
	}
	mgrCgroup, inMgr := userManagerCgroup()
	propsCopy := make([]string, len(props))
	copy(propsCopy, props)
	return scopeProbeCacheKey{
		BootID:          bootID,
		UID:             os.Getuid(),
		GID:             os.Getgid(),
		SystemdRunPath:  systemdRun,
		SystemdRunSize:  binInfo.Size(),
		SystemdRunMtime: binInfo.ModTime().UnixNano(),
		SocketPath:      socket,
		SocketMtime:     sockInfo.ModTime().UnixNano(),
		ManagerCgroup:   mgrCgroup,
		InUserManager:   inMgr,
		Props:           propsCopy,
	}, true
}

func userManagerSocketPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	}
	return filepath.Join(dir, "systemd", "private")
}
