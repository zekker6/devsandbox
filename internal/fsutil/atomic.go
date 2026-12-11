package fsutil

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data to path so that no reader ever observes a partial
// file. It writes a temporary file in the same directory, flushes it to disk, and
// renames it over path - a rename within one directory is atomic, so path either
// still holds the previous content or holds all of the new content.
//
// This matters wherever a file is written while something else may read it, which
// is every state file devsandbox keeps: a torn write leaves unparseable JSON, and
// the readers treat that as absence rather than as an error - a half-written
// sandbox metadata file reads as an orphaned sandbox, which is what `prune`
// removes by default.
//
// It is not a crash-durability guarantee. The data is fsynced but the parent
// directory is not, so a power loss immediately after the rename can leave path
// with its old content. Every caller writes state that is rebuilt on the next run,
// and claiming a guarantee that is not enforced is worse than documenting the
// narrower one.
//
// The temporary file is removed on every failure path, so a failed write leaves
// nothing behind for a listing to trip over.
func WriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	return writeFileAtomic(path, data, perm, true)
}

// WriteFileAtomicNoSync writes data atomically via a temporary file and rename
// without calling fsync. Use this for per-launch regenerated files where atomic
// visibility and symlink replacement are required, but power-loss durability is
// not.
func WriteFileAtomicNoSync(path string, data []byte, perm fs.FileMode) error {
	return writeFileAtomic(path, data, perm, false)
}

// WriteFileAtomicIfChanged writes data atomically (without fsync) only when
// path is absent, not a regular file (including symlinks), has different
// permissions, or holds different content. Using os.Lstat guarantees a planted
// symlink is never skipped or followed — it is always replaced by a fresh inode.
func WriteFileAtomicIfChanged(path string, data []byte, perm fs.FileMode) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == perm && fi.Size() == int64(len(data)) {
		if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
			return nil
		}
	}
	return writeFileAtomic(path, data, perm, false)
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode, sync bool) error {
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}

	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpPath := tmp.Name()

	if err := writeTmp(tmp, data, perm, sync); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit %s: %w", path, err)
	}
	return nil
}

// writeTmp sets the mode, writes the content and optionally fsyncs it.
//
// The mode is set on the descriptor rather than left to CreateTemp's 0600: the
// temporary file becomes the real one, so it has to carry the caller's permissions
// before the rename, not after it.
func writeTmp(f *os.File, data []byte, perm fs.FileMode, sync bool) error {
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if sync {
		return f.Sync()
	}
	return nil
}
