package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"devsandbox/internal/sandbox"
	"devsandbox/internal/worktree"
)

// With --rm --worktree the teardown force-removes the checkout, so a source that
// fails after the teardown is registered costs the user uncommitted work in a
// worktree the launch only reused.
func TestRunSandbox_FailedSourceKeepsWorktree(t *testing.T) {
	tests := []struct{ name, config, want string }{
		{"credential", "[proxy.credentials.svc]\nenabled = true\nhost = \"example.com\"\nheader = \"X-Key\"\n[proxy.credentials.svc.source]\n" + failing, "svc"},
		{"redaction", "[proxy.redaction]\nenabled = true\n[[proxy.redaction.rules]]\nname = \"api-key\"\n[proxy.redaction.rules.source]\n" + failing, "api-key"},
		{"header", "[[logging.receivers]]\ntype = \"otlp\"\nendpoint = \"http://127.0.0.1:1\"\n[logging.receivers.header_sources.Authorization]\n" + failing, "Authorization"},
		{"environment", "[sandbox.environment.DB_PASSWORD]\n" + failing, "DB_PASSWORD"},
		{"reserved name", "[sandbox.environment.DOCKER_HOST]\ncommand = [\"/bin/sh\", \"-c\", \"echo x\"]\n", "DOCKER_HOST"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, base := setupLaunch(t, tt.config)
			t.Chdir(repo)
			root, err := sandbox.ResolveSandboxRoot(base, repo)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := worktree.NewManager().Ensure(t.Context(), worktree.EnsureRequest{RepoRoot: repo, SandboxRoot: root, Branch: "feat"})
			if err != nil {
				t.Fatal(err)
			}
			unsaved := filepath.Join(handle.Path, "unsaved.txt")
			writeTestFile(t, unsaved, "work")

			err = launch(t, "--proxy", "--rm", "--worktree=feat")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to name %q", err, tt.want)
			}
			if _, err := os.Stat(unsaved); err != nil {
				t.Errorf("the failed launch removed uncommitted work: %v", err)
			}
		})
	}
}

const failing = "command = [\"/bin/sh\", \"-c\", \"exit 3\"]\n"

// An earlier session in the repository could plant a program that a session in
// a subdirectory would find on PATH.
func TestRunSandbox_RefusesAProgramFromTheRepository(t *testing.T) {
	repo, _ := setupLaunch(t, "[sandbox.environment.DB_PASSWORD]\ncommand = [\"planted\"]\n")
	marker := filepath.Join(t.TempDir(), "ran")
	for _, dir := range []string{filepath.Join(repo, "bin"), filepath.Join(repo, "sub")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "bin", "planted"), []byte("#!/bin/sh\ntouch '"+marker+"'\necho x\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(repo, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(filepath.Join(repo, "sub"))

	if err := launch(t); err == nil || !strings.Contains(err.Error(), "which the sandbox can write") {
		t.Errorf("err = %v, want the program refused", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the planted program ran on the host (stat: %v)", err)
	}
}

// setupLaunch points a launch at a temporary home with this global config and
// returns a new repository and the sandbox base.
func setupLaunch(t *testing.T, config string) (repo, base string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("DEVSANDBOX", "")
	for _, name := range []string{"CONFIG", "STATE", "DATA", "CACHE"} {
		t.Setenv("XDG_"+name+"_HOME", filepath.Join(home, strings.ToLower(name)))
	}
	// A stand-in engine: the launch must end before it needs a real one.
	bin := filepath.Join(home, "bin")
	configDir := filepath.Join(home, "config", "devsandbox")
	for _, dir := range []string{bin, configDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho 127.0.0.1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	base = filepath.Join(home, "sandboxes")
	writeTestFile(t, filepath.Join(configDir, "config.toml"), "[sandbox]\nbase_path = \""+base+"\"\n"+config)

	repo = filepath.Join(home, "repo")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo, base
}

func launch(t *testing.T, flags ...string) error {
	t.Helper()
	cmd := &cobra.Command{RunE: runSandbox, SilenceErrors: true, SilenceUsage: true}
	addSandboxFlags(cmd)
	cmd.SetArgs(append(append([]string{"--isolation=docker", "--yes"}, flags...), "true"))
	return cmd.ExecuteContext(t.Context())
}
