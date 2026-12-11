package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/fsutil"
	"devsandbox/internal/procstate"
)

// sharedTmpRelPath is the root of the per-session directory shared read-write
// between the host and the sandbox. It is used as BOTH the bind source and the
// bind destination: helpers that run on the host receive paths under it as
// literal strings, so it has to resolve identically in both mount namespaces —
// hence the same string on both sides.
//
// The same path is exported as $TMPDIR for every sandboxed process. That is not
// a preference. The launchers that need the directory are third-party shell
// scripts which resolve their scratch base as "${TMPDIR:-/tmp}" and expose no
// other hook, so nothing narrower reaches them. The cost is that every
// temporary file in the sandbox lands here rather than on the tmpfs /tmp the
// builder mounts: persistent, host-visible and disk-backed instead of
// ephemeral. prepareSharedTmp is what keeps that bounded.
const sharedTmpRelPath = ".cache/devsandbox/tmp"

// legacySharedTmpRelPath is where this directory lived when it was owned by the
// revdiff tool alone. Nothing binds it any more; prepareSharedTmp reclaims it.
const legacySharedTmpRelPath = ".cache/devsandbox/revdiff-ipc"

// sharedTmpStaleAge bounds an entry's lifetime when the contents cannot simply
// be wiped because a sibling session is live. Anything untouched for this long
// cannot belong to work in progress.
const sharedTmpStaleAge = 7 * 24 * time.Hour

// ToolWithSharedTmp marks a tool that needs the host↔sandbox shared temp
// directory. Declaring it is all a tool has to do: the directory, its bind
// mount, its $TMPDIR export and its cleanup are owned here. Several tools can
// therefore depend on it without duplicating the lifecycle or racing to emit
// the same mount, which the builder refuses outright.
type ToolWithSharedTmp interface {
	Tool

	// SharedTmp is a marker with no behavior. It exists so the dependency is
	// declared in the type system rather than inferred from a tool's bindings.
	SharedTmp()
}

// NeedsSharedTmp reports whether any tool available on this host depends on the
// shared temp directory.
func NeedsSharedTmp(homeDir string) bool {
	return AnyNeedsSharedTmp(Available(homeDir))
}

// AnyNeedsSharedTmp reports whether any tool in the already-discovered slice
// depends on the shared temp directory, avoiding a redundant Available() scan.
func AnyNeedsSharedTmp(avail []Tool) bool {
	for _, t := range avail {
		if _, ok := t.(ToolWithSharedTmp); ok {
			return true
		}
	}
	return false
}

// SharedTmpBinding returns the bind mount for the shared temp directory.
//
// It must stay a real bind with Source equal to Dest: an overlay would keep the
// sandbox's writes from reaching the host, which is the entire point of the
// directory, and a differing destination would break the literal paths host
// helpers are handed.
func SharedTmpBinding(homeDir, sandboxHome string) []Binding {
	if homeDir == "" || sandboxHome == "" {
		return nil
	}
	shared := SharedTmpPath(homeDir, sandboxHome)
	return []Binding{{
		Source:   shared,
		Dest:     shared,
		Type:     MountBind,
		Category: CategoryRuntime,
	}}
}

// SharedTmpEnv returns the $TMPDIR export pointing at the shared directory.
func SharedTmpEnv(homeDir, sandboxHome string) []EnvVar {
	if homeDir == "" || sandboxHome == "" {
		return nil
	}
	return []EnvVar{{Name: "TMPDIR", Value: SharedTmpPath(homeDir, sandboxHome)}}
}

// SharedTmpPath returns the shared directory for one sandbox home — an
// identical string on the host and inside the sandbox.
func SharedTmpPath(homeDir, sandboxHome string) string {
	return filepath.Join(homeDir, sharedTmpRelPath, sharedTmpSessionID(sandboxHome))
}

// sharedTmpForPatterns returns the shared directory for use as a bound inside a
// launch pattern, or "" when it cannot be derived.
//
// It guards on the same inputs SharedTmpBinding does, so a pattern bounds
// exactly the directory the bind mount creates and never a path built from an
// empty home. A pattern receiving "" must deny rather than fall back to an
// unbounded check.
func sharedTmpForPatterns(homeDir, sandboxHome string) string {
	if homeDir == "" || sandboxHome == "" {
		return ""
	}
	return SharedTmpPath(homeDir, sandboxHome)
}

// launchBoundsFor returns the host-derived directories a launch validator
// anchors to, built in one place so the two proxies cannot disagree about what
// the sandbox can reach.
func launchBoundsFor(homeDir, sandboxHome, projectDir string) cmdpattern.LaunchBounds {
	return cmdpattern.LaunchBounds{
		SharedTmp:  sharedTmpForPatterns(homeDir, sandboxHome),
		ProjectDir: projectDir,
	}
}

// SharedTmpRoot returns the directory holding one entry per sandbox home. It is
// bind-mounted into the sandbox at this same path, so anything the host must be
// able to trust has to live somewhere else.
func SharedTmpRoot(homeDir string) string {
	return filepath.Join(homeDir, sharedTmpRelPath)
}

func legacySharedTmpPath(homeDir, sandboxHome string) string {
	return filepath.Join(homeDir, legacySharedTmpRelPath, sharedTmpSessionID(sandboxHome))
}

// sharedTmpSessionID derives a stable, collision-resistant tag from the
// host-side sandbox home path, keeping sibling projects isolated under the
// shared root.
func sharedTmpSessionID(sandboxHome string) string {
	h := sha256.Sum256([]byte(sandboxHome))
	return hex.EncodeToString(h[:6]) // 12 hex chars is plenty for per-user collision resistance
}

// prepareSharedTmp creates the shared temp directory and bounds its growth.
//
// Because $TMPDIR points here, the directory collects far more than the IPC
// files it exists for: Go build temporaries, test scratch trees, agent
// scratchpads. On the tmpfs /tmp those would vanish at exit; here they survive
// on disk indefinitely unless something removes them.
//
// A cold start — no other devsandbox process sharing this sandbox home — empties
// the directory, which restores the lifetime a caller expects of $TMPDIR. When
// a sibling session is live the contents may be its working files, so only
// entries untouched for sharedTmpStaleAge are removed. Wiping unconditionally is
// what an earlier version got wrong: it yanked state out from under a running
// tenant, and a subsequent non-recursive mkdir then failed with ENOENT.
//
// This process registers itself in the run directory BEFORE looking for
// siblings. Announcing first means two sessions starting together each observe
// the other and both fall back to the conservative prune; observing first lets
// both conclude they are alone and delete each other's files.
//
// Failures that leave the directory unusable are returned. Cleanup failures are
// reported through the logger instead: they waste disk, but refusing to launch
// over them helps nobody.
func prepareSharedTmp(homeDir, sandboxHome string, logger ErrorLogger) error {
	return prepareSharedTmpWithBg(homeDir, sandboxHome, logger, nil)
}

// prepareSharedTmpWithBg is prepareSharedTmp with an optional async removal
// callback. When bgRemove is non-nil and a cold start finds a non-empty shared
// temp directory, the old directory is atomically renamed aside (same staged
// naming as StageSharedTmpForRemoval) and recreated empty in O(1), handing the
// recursive delete to bgRemove so sandbox launch is not blocked on wiping large
// build/test temp trees. When bgRemove is nil, removal runs synchronously.
func prepareSharedTmpWithBg(homeDir, sandboxHome string, logger ErrorLogger, bgRemove func(path string)) error {
	if homeDir == "" || sandboxHome == "" {
		return nil
	}

	if _, err := ensureRunDir(sandboxHome); err != nil {
		return fmt.Errorf("shared tmp: register session: %w", err)
	}

	if err := recordSharedTmpOwner(homeDir, sandboxHome); err != nil {
		return err
	}

	dir := SharedTmpPath(homeDir, sandboxHome)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("shared tmp: create %s: %w", dir, err)
	}
	// MkdirAll leaves an existing directory's mode alone, so tighten it here.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("shared tmp: chmod %s: %w", dir, err)
	}

	var errs []error
	if hasLiveSiblingSession(sandboxHome) {
		_, err := pruneStaleEntries(dir, time.Now().Add(-sharedTmpStaleAge))
		errs = append(errs, err)
	} else {
		if bgRemove != nil && dirHasEntries(dir) {
			if staged, err := StageSharedTmpForRemoval(homeDir, sandboxHome); err == nil && staged != "" {
				if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
					return fmt.Errorf("shared tmp: recreate %s: %w", dir, mkErr)
				}
				if chErr := os.Chmod(dir, 0o700); chErr != nil {
					return fmt.Errorf("shared tmp: chmod %s: %w", dir, chErr)
				}
				bgRemove(staged)
			} else {
				errs = append(errs, err, removeContents(dir))
			}
		} else {
			errs = append(errs, removeContents(dir))
		}
		// The pre-rename directory for this same sandbox home is dead the
		// moment we run: no current devsandbox binds it.
		legacy := legacySharedTmpPath(homeDir, sandboxHome)
		if _, err := os.Stat(legacy); err == nil {
			if bgRemove != nil {
				bgRemove(legacy)
			} else if err := fsutil.RemoveAllForce(legacy); err != nil {
				errs = append(errs, fmt.Errorf("shared tmp: remove legacy dir: %w", err))
			}
		}
	}
	errs = append(errs, removeEmptyDir(filepath.Join(homeDir, legacySharedTmpRelPath)))

	if err := errors.Join(errs...); err != nil && logger != nil {
		logger.LogErrorf("tools", "shared tmp cleanup: %v", err)
	}
	return nil
}

// dirHasEntries reports whether dir contains at least one entry.
func dirHasEntries(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	return err == nil
}

// hasLiveSiblingSession reports whether another devsandbox process is using this
// sandbox home. Run directories are keyed on PID, the caller has already
// registered its own, and cleanupStaleRunDirs has removed the ones belonging to
// processes that are gone — so anything else still alive is a sibling.
func hasLiveSiblingSession(sandboxHome string) bool {
	entries, err := os.ReadDir(filepath.Join(sandboxHome, runDirName))
	if err != nil {
		// A missing run directory means nothing registered. Any other read
		// error leaves the question unanswered, and an unanswered question must
		// not authorize a wipe.
		return !os.IsNotExist(err)
	}
	self := os.Getpid()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		if procstate.Alive(pid) {
			return true
		}
	}
	return false
}

// removeContents empties dir without removing dir itself. The bind mount set up
// after this resolves the source path, so replacing the inode underneath it
// would be pointless churn.
func removeContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	var errs []error
	for _, e := range entries {
		if err := fsutil.RemoveAllForce(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", e.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// pruneStaleEntries removes top-level entries under dir with nothing modified
// since cutoff and reports how many it removed.
func pruneStaleEntries(dir string, cutoff time.Time) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", dir, err)
	}
	removed := 0
	var errs []error
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if fsutil.ModifiedSince(path, cutoff) {
			continue
		}
		if err := fsutil.RemoveAllForce(path); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", e.Name(), err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// removeEmptyDir removes dir only when it holds nothing, so a root left over
// from an older layout disappears once its last entry is reclaimed. A
// non-empty directory, a missing one, and a directory in use all leave it
// alone.
func removeEmptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", dir, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	return nil
}

// PruneSharedTmpStale removes the entries of one sandbox's shared temp
// directory with nothing modified for sharedTmpStaleAge and reports how many
// it removed. It is the age branch of prepareSharedTmp and nothing more: it
// never empties the directory, because a caller that has not registered in
// the sandbox's run directory cannot tell "no siblings" from "siblings that
// have not registered yet" - and it does not register, so it never reads as a
// sibling to a launch either. A directory that does not exist holds nothing
// and is not an error. Empty arguments are refused rather than resolved
// against a path built from "".
func PruneSharedTmpStale(homeDir, sandboxHome string) (int, error) {
	if homeDir == "" || sandboxHome == "" {
		return 0, errors.New("shared tmp: prune needs the home directory and the sandbox home")
	}
	dir := SharedTmpPath(homeDir, sandboxHome)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("shared tmp: stat %s: %w", dir, err)
	}
	return pruneStaleEntries(dir, time.Now().Add(-sharedTmpStaleAge))
}

// StageSharedTmpForRemoval renames the shared temp directory of sandboxHome
// aside and returns the staged path, or "" when there was nothing to stage.
// The rename is what a caller holding a sandbox's exclusive lock needs: the
// directory is keyed on a hash of the sandbox home path and not on its inode,
// so the name has to be taken away before the lock is released or the launch
// that takes the sandbox's place recreates the home at the same path, hashes
// to this same directory and has its $TMPDIR deleted underneath it. The delete
// itself is a chmod walk over whatever the sandbox left in $TMPDIR - build
// temporaries, test scratch trees - which is unbounded, and holding the lock
// across it exhausts the retry budget of a launch racing the teardown.
//
// The staged name is not a session hash, so the orphan sweep reclaims one a
// kill strands between the rename and the delete, once it has been untouched
// for sharedTmpStaleAge like any other orphan.
func StageSharedTmpForRemoval(homeDir, sandboxHome string) (string, error) {
	if homeDir == "" || sandboxHome == "" {
		return "", errors.New("shared tmp: staging for removal needs the home directory and the sandbox home")
	}
	dir := SharedTmpPath(homeDir, sandboxHome)
	staged := fmt.Sprintf("%s.removing-%d-%d", dir, os.Getpid(), time.Now().UnixNano())
	if err := os.Rename(dir, staged); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("shared tmp: stage %s for removal: %w", dir, err)
	}
	return staged, nil
}

// SweepOrphanSharedTmp removes shared temp directories whose sandbox no longer
// exists, under both the current root and the legacy revdiff-ipc root, and
// reports how many it removed.
//
// liveHomes protects the currently configured base and backfills ownership
// for existing directories there. Other hashes are removed only when their
// host-owned record proves the owning sandbox is gone, including under a
// previous base. Unknown ownership is kept. Every removal also requires the
// whole subtree to be untouched for sharedTmpStaleAge.
//
// A missing root holds nothing and is not an error. A directory that cannot
// be removed is reported and the sweep continues. The legacy root is removed
// once it is empty; the current root stays.
func SweepOrphanSharedTmp(homeDir string, liveHomes []string) (int, error) {
	if homeDir == "" {
		return 0, errors.New("shared tmp: orphan sweep needs the home directory")
	}
	live := make(map[string]bool, len(liveHomes))
	for _, home := range liveHomes {
		id := sharedTmpSessionID(home)
		live[id] = true
		absent, err := sharedTmpDirsAbsent(homeDir, id)
		if err != nil {
			return 0, err
		}
		if !absent {
			if err := recordSharedTmpOwner(homeDir, home); err != nil {
				return 0, err
			}
		}
	}
	cutoff := time.Now().Add(-sharedTmpStaleAge)

	removed := 0
	var errs []error
	legacyRoot := filepath.Join(homeDir, legacySharedTmpRelPath)
	for _, root := range []string{SharedTmpRoot(homeDir), legacyRoot} {
		n, err := sweepOrphanRoot(homeDir, root, live, cutoff)
		removed += n
		errs = append(errs, err)
	}
	errs = append(errs, removeEmptyDir(legacyRoot))
	return removed, errors.Join(errs...)
}

// sweepOrphanRoot removes the directories directly under root whose name is
// not in live and whose subtree has nothing modified since cutoff. An entry
// that is not a directory - a symlink included - is not a shared temp
// directory and is neither followed nor removed.
func sweepOrphanRoot(homeDir, root string, live map[string]bool, cutoff time.Time) (int, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("shared tmp: read %s: %w", root, err)
	}
	removed := 0
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || live[e.Name()] {
			continue
		}
		if !stagedSharedTmpName.MatchString(e.Name()) {
			gone, err := sharedTmpOwnerGone(homeDir, e.Name())
			if err != nil || !gone {
				errs = append(errs, err)
				continue
			}
		}
		path := filepath.Join(root, e.Name())
		if fsutil.ModifiedSince(path, cutoff) {
			continue
		}
		if err := fsutil.RemoveAllForce(path); err != nil {
			errs = append(errs, fmt.Errorf("shared tmp: remove orphan %s: %w", path, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
