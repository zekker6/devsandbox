package sandbox

import (
	"fmt"
	"os"
	"path/filepath"

	"devsandbox/internal/fsutil"
)

// SessionOverlayDir returns the directory holding one overlay tree per
// concurrent session. It is the path internal/reclaim reports for the
// location, taken from here so the catalogue cannot drift from the directory
// CleanupStaleSessionDirs sweeps.
func SessionOverlayDir(sandboxRoot string) string {
	return filepath.Join(OverlayDir(sandboxRoot), "sessions")
}

// sessionOverlayDirExists reports whether SessionOverlayDir is a directory
// reached through directories only. A symlink on the way is an error, so a
// cleanup never deletes through one.
func sessionOverlayDirExists(sandboxRoot string) (bool, error) {
	return fsutil.DirNoSymlink(sandboxRoot, filepath.Join(overlayDirName, "sessions"))
}

// CleanupSessionOverlays removes the overlay directories for a specific session.
//
// Session overlays may contain read-only directories (e.g. Go module caches
// created by tooling running inside the sandbox), so removal must use
// fsutil.RemoveAllForce rather than a plain os.RemoveAll.
func CleanupSessionOverlays(sandboxRoot, sessionID string) error {
	if ok, err := sessionOverlayDirExists(sandboxRoot); err != nil {
		return fmt.Errorf("failed to remove session overlay dir: %w", err)
	} else if !ok {
		return nil
	}
	sessionDir := filepath.Join(SessionOverlayDir(sandboxRoot), sessionID)
	if err := fsutil.RemoveAllForce(sessionDir); err != nil {
		return fmt.Errorf("failed to remove session overlay dir: %w", err)
	}
	return nil
}

// legacyReadonlyBindOverlayDests lists paths that used to be persistent overlays
// but are now mounted as read-only bind mounts. Their per-project overlay
// upper-dirs can contain stale shadow files (e.g. 0-byte copies of a tool's
// binary from a failed in-sandbox self-update) that override the real host
// content even after the code switched to a bind mount. Values are joined
// with the caller-supplied homeDir at cleanup time.
var legacyReadonlyBindOverlayDests = []string{
	".local/bin",
	".local/share/claude",
}

// CleanupLegacyReadonlyBindOverlays removes persistent overlay upper-dirs for
// paths that were migrated from persistent overlays to read-only bind mounts.
// Safe to call on every primary-session startup — it is a no-op once the
// legacy dirs are gone. Missing sandboxRoot is not an error. Returns the
// number of legacy dirs removed.
func CleanupLegacyReadonlyBindOverlays(sandboxRoot, homeDir string) (int, error) {
	removed := 0
	for _, rel := range legacyReadonlyBindOverlayDests {
		dest := filepath.Join(homeDir, rel)
		// Derive the overlay dir path from persistentOverlayUpperDir so both
		// the cleanup and the mount code use the same safePath encoding.
		// dest comes from legacyReadonlyBindOverlayDests (hardcoded valid
		// relative paths), so SafePath errors here indicate a bad entry in
		// that list — surface it rather than silently skipping.
		upperDir, err := persistentOverlayUpperDir(sandboxRoot, dest, "")
		if err != nil {
			return removed, fmt.Errorf("legacy overlay path for %s: %w", dest, err)
		}
		overlayDir := filepath.Dir(upperDir)
		relDir, err := filepath.Rel(sandboxRoot, overlayDir)
		if err != nil {
			return removed, fmt.Errorf("legacy overlay path for %s: %w", dest, err)
		}
		// Lstat every component: os.Stat would follow a symlink and hand its
		// target to RemoveAllForce.
		ok, err := fsutil.DirNoSymlink(sandboxRoot, relDir)
		if err != nil {
			return removed, fmt.Errorf("stat legacy overlay %s: %w", overlayDir, err)
		}
		if !ok {
			continue
		}
		if err := fsutil.RemoveAllForce(overlayDir); err != nil {
			return removed, fmt.Errorf("remove legacy overlay %s: %w", overlayDir, err)
		}
		removed++
	}
	return removed, nil
}

// CleanupStaleSessionDirs removes all session overlay directories.
// Called by the primary session on startup when no other sessions are active.
// Returns the number of session dirs removed.
func CleanupStaleSessionDirs(sandboxRoot string) (int, error) {
	if ok, err := sessionOverlayDirExists(sandboxRoot); err != nil {
		return 0, fmt.Errorf("failed to read sessions dir: %w", err)
	} else if !ok {
		return 0, nil
	}
	sessionsDir := SessionOverlayDir(sandboxRoot)
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to read sessions dir: %w", err)
	}

	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionDir := filepath.Join(sessionsDir, entry.Name())
		if err := fsutil.RemoveAllForce(sessionDir); err != nil {
			return removed, fmt.Errorf("failed to remove stale session %s: %w", entry.Name(), err)
		}
		removed++
	}
	return removed, nil
}
