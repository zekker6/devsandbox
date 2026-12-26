package overlay

import (
	"os"
	"path/filepath"
	"sort"
	"time"

	"devsandbox/internal/fsutil"
)

// UpperKind distinguishes the primary persistent upper from per-session uppers.
type UpperKind int

const (
	UpperPrimary UpperKind = iota
	UpperSession
)

// UpperSource is one upper directory participating in a merge.
type UpperSource struct {
	Kind        UpperKind
	Path        string    // absolute path to the upper dir
	SessionID   string    // empty for UpperPrimary
	SandboxID   string    // set by callers that aggregate across sandboxes; left empty here
	SourceLabel string    // human-readable label used in preview output
	ModTime     time.Time // directory mtime used for session ordering
}

const treeName = "overlay"

// LegacyTreeRel is where versions before the move out of the sandbox home kept
// the overlay tree, relative to the sandbox root. This package cannot import
// sandbox; TestLegacyOverlayTree_MatchesLocator there pins the two together.
var LegacyTreeRel = filepath.Join("home", treeName)

// treeRel returns the overlay tree to read, relative to sandboxRoot. A sandbox
// that no launch has touched since overlay state left the sandbox home still
// has its tree there. The next launch moves it. A reader must not, or a
// preview would change the sandbox.
func treeRel(sandboxRoot string) string {
	if _, err := os.Lstat(filepath.Join(sandboxRoot, treeName)); err == nil {
		return treeName
	}
	if fi, err := os.Lstat(filepath.Join(sandboxRoot, LegacyTreeRel)); err == nil && fi.IsDir() {
		return LegacyTreeRel
	}
	return treeName
}

// LocateUppers returns the ordered list of upper directories for hostPath
// under sandboxRoot. Primary is always first (if it exists); sessions follow
// in ascending session-dir mtime order.
//
// A symlink on the way to an upper directory is an error. The caller copies
// what it finds to the host path, and a tree that predates the move out of the
// sandbox home was writable from inside the sandbox.
func LocateUppers(sandboxRoot, hostPath string, primaryOnly bool) ([]UpperSource, error) {
	safe, err := SafePath(hostPath)
	if err != nil {
		return nil, err
	}

	var sources []UpperSource

	tree := treeRel(sandboxRoot)
	primaryRel := filepath.Join(tree, safe, "upper")
	if ok, err := fsutil.DirNoSymlink(sandboxRoot, primaryRel); err != nil {
		return nil, err
	} else if ok {
		primary := filepath.Join(sandboxRoot, primaryRel)
		fi, err := os.Lstat(primary)
		if err != nil {
			return nil, err
		}
		sources = append(sources, UpperSource{
			Kind:    UpperPrimary,
			Path:    primary,
			ModTime: fi.ModTime(),
		})
	}

	if primaryOnly {
		return sources, nil
	}

	sessionsRel := filepath.Join(tree, "sessions")
	if ok, err := fsutil.DirNoSymlink(sandboxRoot, sessionsRel); err != nil {
		return nil, err
	} else if !ok {
		return sources, nil
	}
	entries, err := os.ReadDir(filepath.Join(sandboxRoot, sessionsRel))
	if err != nil {
		return nil, err
	}

	var sessions []UpperSource
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sessionRel := filepath.Join(sessionsRel, e.Name(), safe)
		if ok, err := fsutil.DirNoSymlink(sandboxRoot, filepath.Join(sessionRel, "upper")); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		sessionDir := filepath.Join(sandboxRoot, sessionRel)
		sessDirFI, err := os.Lstat(sessionDir)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, UpperSource{
			Kind:      UpperSession,
			Path:      filepath.Join(sessionDir, "upper"),
			SessionID: e.Name(),
			ModTime:   sessDirFI.ModTime(),
		})
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModTime.Before(sessions[j].ModTime)
	})
	return append(sources, sessions...), nil
}
