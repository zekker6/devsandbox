package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/sandbox"
)

// confirmAfter runs cmd, calls during while cmd waits at its confirmation prompt,
// then answers yes. It returns what cmd printed after the prompt.
func confirmAfter(t *testing.T, cmd *cobra.Command, during func()) string {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	done := make(chan error, 1)
	go func() {
		done <- cmd.Execute()
		_ = outW.Close()
	}()
	out := bufio.NewReader(outR)
	if printed, err := out.ReadString(']'); err != nil {
		t.Fatalf("no prompt: %v\n%s", err, printed)
	}
	during()
	if _, err := inW.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("command failed: %v\n%s", err, rest)
	}
	return string(rest)
}

func holdSandbox(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := fsutil.TrySharedFileLock(filepath.Join(root, sandbox.LockFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
}

func TestPrune_KeepsSessionStartedDuringPrompt(t *testing.T) {
	_, root, _, wtPath := preparePruneWorktree(t)
	cmd := newPruneCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs(nil)
	out := confirmAfter(t, cmd, func() { holdSandbox(t, root) })
	if !strings.Contains(out, "Removed 0 sandbox(es), 1 skipped") {
		t.Errorf("output does not report the skipped sandbox:\n%s", out)
	}
	for _, path := range []string{root, wtPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a session uses this, but prune removed it: %v", err)
		}
	}
}

func TestScratchpadRm_KeepsSessionStartedDuringPrompt(t *testing.T) {
	home := prepareHome(t)
	workDir := sandbox.ScratchpadDir(home, "test")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The scratchpad has no state until the session creates it.
	root, err := sandbox.ResolveSandboxRoot(sandbox.SandboxBasePath(home), workDir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := newScratchpadRmCmd()
	cmd.SetArgs([]string{"test"})
	out := confirmAfter(t, cmd, func() { holdSandbox(t, root) })
	if !strings.Contains(out, "1 skipped") {
		t.Errorf("output does not report the skipped scratchpad:\n%s", out)
	}
	for _, path := range []string{root, workDir} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a session uses this, but scratchpad rm removed it: %v", err)
		}
	}
}
