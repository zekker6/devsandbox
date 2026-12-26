package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/overlay"
)

const overlayDirName = "overlay"

// OverlayDir returns the directory holding every overlay upper and work dir of
// the sandbox rooted at sandboxRoot.
//
// It sits beside the sandbox home, not in it. The home is bound read-write
// into the sandbox, so an upper dir there is a path sandboxed code can replace
// with a symlink, and bwrap mounts the link's target read-write on the next
// launch.
func OverlayDir(sandboxRoot string) string {
	return filepath.Join(sandboxRoot, overlayDirName)
}

// overlayRelDir returns the overlay tree for dest, relative to the sandbox
// root: "overlay/[sessions/<sessionID>/][subdir/]<safePath>".
func overlayRelDir(dest, subdir, sessionID string) (string, error) {
	safePath, err := overlay.SafePath(dest)
	if err != nil {
		return "", fmt.Errorf("overlay dest invalid: %w", err)
	}
	parts := []string{overlayDirName}
	if sessionID != "" {
		parts = append(parts, "sessions", sessionID)
	}
	if subdir != "" {
		parts = append(parts, subdir)
	}
	return filepath.Join(append(parts, safePath)...), nil
}

// createOverlayDirs creates upper and work directories for an overlay mount.
// Returns the paths to upper and work directories.
// subdir is an optional subdirectory under "overlay/" (e.g., "custom").
// sessionID, when non-empty, routes the overlay under "overlay/sessions/<sessionID>/[subdir/]<safePath>"
// instead of the default "overlay/[subdir/]<safePath>".
//
// A tree moved in by MigrateLegacyOverlayDir was once writable from inside the
// sandbox, so a symlink at any component is refused instead of followed.
func createOverlayDirs(sandboxRoot, dest, subdir, sessionID string) (upper, work string, err error) {
	if !filepath.IsAbs(sandboxRoot) {
		return "", "", fmt.Errorf("sandbox root %q is not an absolute path", sandboxRoot)
	}
	rel, err := overlayRelDir(dest, subdir, sessionID)
	if err != nil {
		return "", "", err
	}

	upperRel := filepath.Join(rel, "upper")
	workRel := filepath.Join(rel, "work")
	if err := fsutil.MkdirAllNoSymlink(sandboxRoot, upperRel, 0o755); err != nil {
		return "", "", fmt.Errorf("failed to create overlay upper dir: %w", err)
	}
	if err := fsutil.MkdirAllNoSymlink(sandboxRoot, workRel, 0o755); err != nil {
		return "", "", fmt.Errorf("failed to create overlay work dir: %w", err)
	}

	return filepath.Join(sandboxRoot, upperRel), filepath.Join(sandboxRoot, workRel), nil
}

// persistentOverlayUpperDir returns the path to the primary session's persistent
// upper directory for a given overlay destination. Does not create any directories.
func persistentOverlayUpperDir(sandboxRoot, dest, subdir string) (string, error) {
	rel, err := overlayRelDir(dest, subdir, "")
	if err != nil {
		return "", err
	}
	return filepath.Join(sandboxRoot, rel, "upper"), nil
}

// existingPersistentUpperDir returns the primary session's upper directory for
// dest when it exists, and "" when it does not. A symlink on the way to it is
// an error, for the reason createOverlayDirs gives.
func existingPersistentUpperDir(sandboxRoot, dest, subdir string) (string, error) {
	rel, err := overlayRelDir(dest, subdir, "")
	if err != nil {
		return "", err
	}
	upperRel := filepath.Join(rel, "upper")
	ok, err := fsutil.DirNoSymlink(sandboxRoot, upperRel)
	if err != nil || !ok {
		return "", err
	}
	return filepath.Join(sandboxRoot, upperRel), nil
}

// LegacyOverlay is what MigrateLegacyOverlayDir found where versions before
// the move out of the sandbox home kept the overlay tree.
type LegacyOverlay int

const (
	// LegacyOverlayNone: nothing was there, or OverlayDir exists already.
	LegacyOverlayNone LegacyOverlay = iota
	// LegacyOverlayMoved: the tree was moved to OverlayDir.
	LegacyOverlayMoved
	// LegacyOverlayNotDir: a symlink or a file is there. It stays where it
	// is and nothing was moved.
	LegacyOverlayNotDir
)

// MigrateLegacyOverlayDir moves the overlay tree of a sandbox created before
// overlay state left the sandbox home to OverlayDir. Every launch calls it and
// only the first one after the upgrade looks at the home: it leaves OverlayDir
// behind whatever it found, and does nothing once that exists. A directory the
// sandbox creates as ~/overlay later is therefore never read as overlay state.
//
// Something other than a directory at the legacy path is reported, not
// followed and not an error: an error would let the sandbox block its next
// launch with one file.
func MigrateLegacyOverlayDir(sandboxRoot string) (LegacyOverlay, error) {
	current := OverlayDir(sandboxRoot)
	if _, err := os.Lstat(current); err == nil {
		return LegacyOverlayNone, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return LegacyOverlayNone, err
	}

	found := LegacyOverlayNone
	legacy := filepath.Join(SandboxHomePath(sandboxRoot), overlayDirName)
	switch fi, err := os.Lstat(legacy); {
	case err == nil && fi.IsDir():
		err := os.Rename(legacy, current)
		if err == nil {
			return LegacyOverlayMoved, nil
		}
		// A concurrent launch moved the tree first.
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) && !errors.Is(err, syscall.ENOTEMPTY) {
			return LegacyOverlayNone, err
		}
	case err == nil:
		found = LegacyOverlayNotDir
	case !errors.Is(err, fs.ErrNotExist):
		return LegacyOverlayNone, err
	}

	if err := os.Mkdir(current, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return LegacyOverlayNone, err
	}
	return found, nil
}
