package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MkdirAllNoSymlink creates the directory rel under base one component at a
// time and refuses a component that exists as anything but a directory. base
// is trusted: it is created with os.MkdirAll when missing.
//
// os.MkdirAll follows a symlink at any component. A tree that sandboxed code
// could ever write can therefore steer it, and whatever is mounted or written
// there afterwards, to a directory the caller never named.
func MkdirAllNoSymlink(base, rel string, perm fs.FileMode) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%q is not a path under %s", rel, base)
	}
	if err := os.MkdirAll(base, perm); err != nil {
		return err
	}
	cur := base
	for part := range strings.SplitSeq(filepath.Clean(rel), string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		err := os.Mkdir(cur, perm)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := requireDir(cur); err != nil {
			return err
		}
	}
	return nil
}

// DirNoSymlink reports whether rel under base is a directory reached through
// directories only. A missing component answers (false, nil). A symlink, or
// any other non-directory, at a component is an error: os.Stat would follow it
// and report the target as if the caller had named it.
func DirNoSymlink(base, rel string) (bool, error) {
	if !filepath.IsLocal(rel) {
		return false, fmt.Errorf("%q is not a path under %s", rel, base)
	}
	cur := base
	for part := range strings.SplitSeq(filepath.Clean(rel), string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if err := requireDir(cur); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

func requireDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink, not a directory", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}
