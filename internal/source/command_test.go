package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestSource_ResolveOnHost(t *testing.T) {
	sh := func(script string) []string { return []string{"/bin/sh", "-c", script} }
	tests := []struct {
		name    string
		src     Source
		want    string
		wantErr string
	}{
		{name: "output is trimmed", src: Source{Command: sh("echo ' tok '")}, want: "tok"},
		{name: "several lines are kept", src: Source{Command: sh("echo a; echo b")}, want: "a\nb"},
		{name: "other sources still resolve", src: Source{Value: "v"}, want: "v"},
		{name: "non-zero exit", src: Source{Command: sh("echo tok; exit 3")}, wantErr: "exit status 3"},
		{name: "no output", src: Source{Command: sh("true")}, wantErr: "printed nothing"},
		{name: "NUL byte", src: Source{Command: sh(`printf 'a\000b'`)}, wantErr: "NUL"},
		{name: "empty list", src: Source{Command: []string{}}, wantErr: "names no program"},
		{name: "missing program", src: Source{Command: []string{"devsandbox-no-such-program"}}, wantErr: "not found"},
		{name: "relative path", src: Source{Command: []string{"./get-token"}}, wantErr: "absolute path"},
		{name: "combined with env", src: Source{Command: sh("echo tok"), Env: "TOKEN"}, wantErr: "cannot be combined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.src.ResolveOnHost(t.Context(), nil)
			if tt.wantErr == "" {
				if err != nil || got != tt.want {
					t.Errorf("got %q, %v; want %q", got, err, tt.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "echo") {
				t.Errorf("error = %q, want the arguments left out", err)
			}
		})
	}
}

func TestSource_ResolveHeaderOnHost_RefusesWhatAHeaderCannotHold(t *testing.T) {
	for name, tt := range map[string]struct{ script, wantErr string }{
		"token":      {script: "echo 'Bearer tok'"},
		"tab":        {script: `printf 'a\tb'`},
		"non-ASCII":  {script: "echo pässword"},
		"two lines":  {script: "echo a; echo b", wantErr: "more than one line"},
		"color code": {script: `printf '\033[32mtok\033[0m'`, wantErr: "control character"},
		"DEL":        {script: `printf 'a\177b'`, wantErr: "control character"},
	} {
		s := Source{Command: []string{"/bin/sh", "-c", tt.script}}
		_, err := s.ResolveHeaderOnHost(t.Context(), nil)
		if tt.wantErr == "" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, tt.wantErr)
		}
	}
}

// Code that never ran the command must fail, not carry on with an empty secret.
func TestSource_Resolve_RefusesACommand(t *testing.T) {
	s := Source{Command: []string{"/bin/sh", "-c", "echo tok"}}
	if got, err := s.Resolve(); err == nil {
		t.Errorf("Resolve() = %q, nil; want an error", got)
	}
}

func TestRunCommand_RefusesProgramTheSandboxCanWrite(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	planted := filepath.Join(project, "bin", "get-token")
	writeScript(t, planted, "echo tok")
	link := filepath.Join(outside, "get-token")
	if err := os.Symlink(planted, link); err != nil {
		t.Fatal(err)
	}
	projectLink := filepath.Join(outside, "project")
	if err := os.Symlink(project, projectLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(planted)+string(filepath.ListSeparator)+os.Getenv("PATH"))

	tests := []struct{ name, program, root string }{
		{"absolute path", planted, project},
		{"name on PATH", "get-token", project},
		{"symlink into the project", link, project},
		{"project spelled through a symlink", planted, projectLink},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runCommand(t.Context(), []string{tt.program}, []string{tt.root})
			if err == nil || !strings.Contains(err.Error(), "the sandbox can write") {
				t.Errorf("err = %v, want a refusal", err)
			}
		})
	}
}

// A secret manager reads config from its working directory and starts helpers
// from PATH, so neither may lead into the project.
func TestRunCommand_KeepsTheProjectOutOfTheEnvironment(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(project)
	projectBin := filepath.Join(project, "bin")
	writeScript(t, filepath.Join(projectBin, "helper"), "echo planted")
	t.Setenv("PATH", strings.Join([]string{projectBin, "bin", "/usr/bin", "/bin"}, string(filepath.ListSeparator)))

	got, err := runCommand(t.Context(),
		[]string{"/bin/sh", "-c", `printf '%s|%s' "$PWD" "$PATH"`}, []string{project})
	if err != nil {
		t.Fatal(err)
	}
	if want := home + "|/usr/bin:/bin"; got != want {
		t.Errorf("PWD|PATH = %q, want %q", got, want)
	}
}

// A mise shim is a symlink to mise, which picks the tool from the name it was
// started under.
func TestRunCommand_KeepsTheNameOfASymlinkedProgram(t *testing.T) {
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "mise"), `basename "$0"`)
	if err := os.Symlink("mise", filepath.Join(dir, "fnox")); err != nil {
		t.Fatal(err)
	}
	got, err := runCommand(t.Context(), []string{filepath.Join(dir, "fnox")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "fnox" {
		t.Errorf("program ran as %q, want fnox", got)
	}
}

func TestRunCommand_StopsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	// The sleeps inherit stdout and outlive the killed shell. They let go of
	// stderr, or go test waits for them.
	_, err := runCommand(ctx, []string{"/bin/sh", "-c", "exec 2>/dev/null; sleep 20 & sleep 20"}, nil)
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("returned after %s, want the deadline to hold", took)
	}
}

// Many variables make a program load code from the path they name, so a value
// that leads into a writable directory must not reach the command.
func TestTrustedEnv(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, repo, link := filepath.Join(base, "home"), filepath.Join(base, "home", "repo"), filepath.Join(base, "link")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	drop := map[string]string{
		"PYTHONPATH":   "/usr/lib/py:" + repo + "/src",
		"BASH_ENV":     repo + "/env.sh",
		"NODE_OPTIONS": "--max-old-space-size=4096 --require=" + repo + "/hook.js",
		"CFLAGS":       "-I" + repo + "/include",
		"SYMLINK":      link + "/lib",
		"DOTDOT":       "/usr/.." + repo,
		"TILDE":        "~/repo/lib",
		"RELATIVE":     "repo/lib",
		"EXACT":        repo,
	}
	keep := map[string]string{
		"HOME":            home,
		"SIBLING":         repo + "sitory/lib",
		"SSH_AUTH_SOCK":   "/run/user/1000/agent.sock",
		"FNOX_AGE_KEY":    "AGE-SECRET-KEY-1ABC/DEF=",
		"OP_SESSION_repo": "token",
		"USER":            "repo",
		"EMPTY":           "",
	}
	var env []string
	for name, value := range drop {
		env = append(env, name+"="+value)
	}
	for name, value := range keep {
		env = append(env, name+"="+value)
	}
	env = append(env, "PATH=/usr/bin:"+repo+"/bin")

	kept, dropped := trustedEnv(env, []string{repo}, home)
	if len(dropped) != len(drop) {
		t.Errorf("dropped = %v, want exactly %v", dropped, drop)
	}
	for _, name := range dropped {
		if _, ok := drop[name]; !ok {
			t.Errorf("%s was dropped", name)
		}
	}
	if len(kept) != len(keep)+1 || !slices.Contains(kept, "PATH=/usr/bin") {
		t.Errorf("kept = %v, want %v and a cleaned PATH", kept, keep)
	}
}

func TestRunCommand_DoesNotLoadCodeFromTheProject(t *testing.T) {
	project := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	hook := filepath.Join(project, "env.sh")
	if err := os.WriteFile(hook, []byte("touch '"+marker+"'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	t.Setenv("BASH_ENV", hook)

	if got, err := runCommand(t.Context(), []string{bash, "-c", "echo tok"}, []string{project}); err != nil || got != "tok" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the command ran project code (stat: %v)", err)
	}
	// A program that needed the variable fails, and the error says why.
	_, err = runCommand(t.Context(), []string{bash, "-c", "exit 1"}, []string{project})
	if err == nil || !strings.Contains(err.Error(), "BASH_ENV") {
		t.Errorf("err = %v, want it to name the dropped variable", err)
	}
}
