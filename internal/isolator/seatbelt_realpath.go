package isolator

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// nativeRealPath returns name as the kernel spells it: symlinks resolved, and
// each component written as its directory stores it. Seatbelt compares a rule
// path with that spelling byte for byte, while the usual macOS volume opens a
// file under any letter case. A rule built from $PWD or from a config value
// can therefore match nothing, and nothing reports it.
func nativeRealPath(name string) (string, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	return nativeSpelling(resolved)
}

// nativeSpelling corrects the spelling of each component of name and follows
// no symlink at the last one. The stored name comes from the listing of the
// parent directory, not from the file itself: to open a folder that macOS
// protects asks the user for access.
func nativeSpelling(name string) (string, error) {
	if !filepath.IsAbs(name) {
		return "", fmt.Errorf("%s is not an absolute path", name)
	}
	out := string(filepath.Separator)
	for part := range strings.SplitSeq(filepath.Clean(name), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(out, part))
		if err != nil {
			return "", err
		}
		names, err := nativeDirNames(out, part)
		if err != nil {
			return "", err
		}
		stored, err := nativeStoredName(out, part, info, names)
		if err != nil {
			return "", err
		}
		out = filepath.Join(out, stored)
	}
	return out, nil
}

// nativeListings keeps directory listings while a launch is prepared. Most
// paths of a launch share their ancestors, and a Nix store has many thousands
// of entries.
var nativeListings sync.Map

// nativeDirNames returns the sorted entry names of dir. A kept listing answers
// only when it has name, because one without it can be out of date.
func nativeDirNames(dir, name string) ([]string, error) {
	if kept, ok := nativeListings.Load(dir); ok {
		names := kept.([]string)
		if _, found := slices.BinarySearch(names, name); found {
			return names, nil
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	if err := errors.Join(err, d.Close()); err != nil {
		return nil, err
	}
	slices.Sort(names)
	nativeListings.Store(dir, names)
	return names, nil
}

// nativeStoredName returns the entry of dir that is the file info describes,
// which the volume found under name.
func nativeStoredName(dir, name string, info fs.FileInfo, names []string) (string, error) {
	if _, found := slices.BinarySearch(names, name); found {
		return name, nil
	}
	// A hard link gives one file two names, so the name that differs from the
	// request in letter case only comes first.
	for _, foldOnly := range []bool{true, false} {
		for _, candidate := range names {
			if strings.EqualFold(candidate, name) != foldOnly {
				continue
			}
			if other, err := os.Lstat(filepath.Join(dir, candidate)); err == nil && os.SameFile(info, other) {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%s has no entry for %s", dir, name)
}
