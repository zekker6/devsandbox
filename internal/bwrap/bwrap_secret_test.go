package bwrap

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveSecretArgsRM(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "standard Linux", path: "/bin/rm"},
		{name: "NixOS", path: "/run/current-system/sw/bin/rm"},
		{name: "no trusted rm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSecretArgsRM(func(path string) (string, error) {
				if path != "/bin/rm" && path != "/run/current-system/sw/bin/rm" {
					t.Fatalf("lookup of untrusted rm path %q", path)
				}
				if path == tc.path {
					return path, nil
				}
				return "", os.ErrNotExist
			})
			if tc.path == "" {
				if err == nil || !strings.Contains(err.Error(), "private bwrap argument file") {
					t.Fatalf("want a cleanup dependency error, got %v", err)
				}
			} else if err != nil || got != tc.path {
				t.Fatalf("resolveSecretArgsRM() = (%q, %v), want (%q, nil)", got, err, tc.path)
			}
		})
	}
}

func testSecretArgsRM(t *testing.T) string {
	t.Helper()
	path, err := resolveSecretArgsRM(exec.LookPath)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSecretArgsPrologue_IgnoresPoisonedPATH(t *testing.T) {
	// The space is in the directory, not the link name: NixOS's rm is the
	// coreutils multicall binary, which dispatches on its invoked basename.
	rmDir := filepath.Join(t.TempDir(), "system bin")
	if err := os.Mkdir(rmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rmPath := filepath.Join(rmDir, "rm")
	if err := os.Symlink(testSecretArgsRM(t), rmPath); err != nil {
		t.Fatal(err)
	}
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	file, err := writeSecretArgs([]string{"private-value"})
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "rm-invoked")
	if err := os.WriteFile(filepath.Join(bin, "rm"), []byte("#!/bin/sh\nprintf invoked > \"$RM_MARKER\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("RM_MARKER", marker)

	cmd := exec.Command("/bin/sh", "-c", secretArgsPrologue+`printf '%s\n' "$1"; "$2" <&3`, "_", file, rmPath, "bwrap", catPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("prologue failed: %v\n%s", err, out)
	}
	if string(out) != "bwrap\nprivate-value\x00" {
		t.Errorf("output = %q, want shifted argv and private data on fd 3", out)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("PATH-supplied rm was invoked: stat marker = %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("private argument file survived: stat = %v", err)
	}
}

func TestSecretArgsPrologue_AbortsOnRemovalFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("opening a directory on fd 3 exercises the Linux proxy prologue")
	}
	// A directory can be opened for reading on Linux but rm -f cannot unlink it,
	// giving a deterministic failure even when tests run as root.
	file := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", secretArgsPrologue+`echo reached-bwrap`, "_", file, testSecretArgsRM(t), "bwrap")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("prologue error = %v, want exit status 1\n%s", err, out)
	}
	if !strings.Contains(string(out), "devsandbox: cannot remove the private bwrap argument file "+file) {
		t.Errorf("output = %q, want removal failure naming the private file", out)
	}
	if strings.Contains(string(out), "reached-bwrap") {
		t.Error("prologue continued after removal failed")
	}
}
