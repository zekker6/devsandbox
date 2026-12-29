//go:build !darwin

package isolator

import (
	"errors"
	"os"
)

// nativeCloneFile is the copy-on-write clone of macOS. Elsewhere the caller
// copies the bytes.
func nativeCloneFile(_, _ *os.File, _ string) error {
	return errors.ErrUnsupported
}
