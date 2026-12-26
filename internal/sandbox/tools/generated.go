package tools

import (
	"os"
	"path/filepath"

	"devsandbox/internal/fsutil"
)

const generatedDirName = "generated"

// GeneratedDir returns the host directory for files devsandbox writes and then
// binds into the sandbox: the sanitized git configs, the prompt configs that
// carry the sandbox indicator, the portal's .flatpak-info.
//
// It sits beside the sandbox home, not in it. A bind source in the home is a
// path the sandbox can replace with a symlink to a host file, and a launch
// that does not rewrite the source then binds that file in.
//
// filepath.Dir inverts sandbox.SandboxHomePath, as in HostRunDirRoot.
func GeneratedDir(sandboxHome string) string {
	return filepath.Join(filepath.Dir(sandboxHome), generatedDirName)
}

// generatedPath returns the path of one generated file or directory.
func generatedPath(sandboxHome string, elem ...string) string {
	return filepath.Join(append([]string{GeneratedDir(sandboxHome)}, elem...)...)
}

// writeGenerated writes one generated file, creating its directory first. The
// write is a rename, so a kept container's bind of the previous copy never
// sees a half-written file.
func writeGenerated(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomicIfChanged(path, data, 0o644)
}
