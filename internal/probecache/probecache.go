// Package probecache records successful host-capability probes so a repeat
// launch can skip an expensive live check whose answer cannot have changed.
//
// An entry is the JSON encoding of a caller-defined key that carries a
// "boot_id" field. A hit requires the stored bytes to equal the encoding of
// the key the caller builds now, so every input the key names - binaries,
// rule set, properties - invalidates it by changing. The boot id is the
// entry's owner: a reboot can load or drop kernel modules and restart the
// user manager, so an entry from another boot is abandoned and Sweep removes
// it. Failures are never stored; callers only Store after a probe passed.
//
// The directory is host-owned state under $XDG_STATE_HOME, which the sandbox
// repoints at its synthetic home, so sandboxed code cannot plant a hit.
package probecache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/notice"
)

// Dir returns the cache directory: $XDG_STATE_HOME/devsandbox/probe-cache,
// falling back to <homeDir>/.local/state/devsandbox/probe-cache when
// XDG_STATE_HOME is unset. It does not create the directory.
func Dir(homeDir string) string {
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = filepath.Join(homeDir, ".local", "state")
	}
	return filepath.Join(stateHome, "devsandbox", "probe-cache")
}

// Path returns the cache file for name in the current user's cache
// directory, or "" when no home directory can be resolved and XDG_STATE_HOME
// is unset. An empty path disables caching for that call.
func Path(name string) string {
	home := ""
	if os.Getenv("XDG_STATE_HOME") == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return ""
		}
		home = h
	}
	return filepath.Join(Dir(home), name)
}

// BootID returns the kernel boot id, or "" where it cannot be read. An empty
// boot id disables caching: without an owner an entry could never expire.
func BootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Hit reports whether path holds exactly the encoding of key.
func Hit(path string, key any) bool {
	want, err := json.Marshal(key)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(got, want)
}

// Store records key at path. A failure costs the next launch a live probe and
// nothing else, so it is reported at info level rather than failing the launch.
func Store(path string, key any) {
	if err := store(path, key); err != nil {
		notice.Info("probe cache: %v", err)
	}
}

func store(path string, key any) error {
	data, err := json.Marshal(key)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	return fsutil.WriteFileAtomicNoSync(path, data, 0o600)
}

// Remove deletes the entry at path so the next launch probes live.
func Remove(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		notice.Info("probe cache: %v", err)
	}
}

// Sweep removes every *.json entry under dir that belongs to another boot or
// cannot be decoded, and reports how many it removed. When the current boot
// id is unknown nothing is removed, because an unknown owner never authorizes
// a deletion. A missing directory is not an error.
func Sweep(dir string) (int, error) {
	return sweep(dir, BootID())
}

func sweep(dir, bootID string) (int, error) {
	if bootID == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("probe cache: read %s: %w", dir, err)
	}
	removed := 0
	var errs []error
	for _, e := range entries {
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("probe cache: read %s: %w", path, err))
			continue
		}
		var owner struct {
			BootID string `json:"boot_id"`
		}
		if json.Unmarshal(data, &owner) == nil && owner.BootID == bootID {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("probe cache: remove %s: %w", path, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
