package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func resolveNixOSDir(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", target)
	}
	return target, nil
}

// Use only paths already visible through the read-only store. In particular,
// do not follow a profile by mounting the host home or /nix/var.
func (b *Builder) addNixOSPaths(resolve func(string) (string, error)) {
	storeDir := func(path string) string {
		target, err := resolve(path)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			if b.err == nil {
				b.err = fmt.Errorf("resolve %s: %w", path, err)
			}
			return ""
		}
		if !isParentPath(nixStore, target) || strings.ContainsRune(target, os.PathListSeparator) {
			return ""
		}
		return target
	}

	const zoneinfo = "/etc/zoneinfo"
	target := storeDir(zoneinfo)
	if target == "" && b.err == nil {
		target = storeDir(nixOSEtcStatic + "/zoneinfo")
	}
	if target != "" {
		b.Symlink(target, zoneinfo)
		// libc, Python and Go each look up named zones independently.
		b.SetEnv("TZDIR", zoneinfo)
		b.SetEnv("PYTHONTZPATH", zoneinfo)
		b.SetEnv("ZONEINFO", zoneinfo)
	}

	home := b.cfg.HomeDir
	profiles := []string{filepath.Join(home, ".nix-profile")}
	state := os.Getenv("XDG_STATE_HOME")
	defaultState := filepath.Join(home, ".local", "state")
	if filepath.IsAbs(state) && filepath.Clean(state) != defaultState {
		profiles = append(profiles, filepath.Join(state, "nix", "profile"))
	}
	profiles = append(profiles, filepath.Join(defaultState, "nix", "profile"))
	if user := os.Getenv("USER"); user != "" && user != "." && user != ".." && filepath.Base(user) == user {
		profiles = append(profiles, filepath.Join("/etc/profiles/per-user", user))
	}

	for _, profile := range profiles {
		bin := filepath.Join(profile, "bin")
		target := storeDir(bin)
		if target == "" {
			continue
		}
		if !slices.Contains(b.nixUserBins, target) {
			b.nixUserBins = append(b.nixUserBins, target)
		}
		// The initial shell is executed by absolute path, before PATH lookup.
		if filepath.Dir(b.cfg.ShellPath) == bin {
			b.cfg.ShellPath = filepath.Join(target, filepath.Base(b.cfg.ShellPath))
		}
	}
}
