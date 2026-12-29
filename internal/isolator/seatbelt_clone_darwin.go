//go:build darwin

package isolator

import (
	"os"

	"golang.org/x/sys/unix"
)

// nativeCloneFile creates name in dir as a copy-on-write clone of src. It
// fails if name exists.
func nativeCloneFile(src, dir *os.File, name string) error {
	return unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), name, 0)
}
