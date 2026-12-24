package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devsandbox/internal/cmdpattern"
)

// commandTimeout bounds one source command. It leaves room for a secret manager
// that waits for the user to unlock it.
const commandTimeout = 60 * time.Second

// ResolveOnHost is Resolve for a source that may name a command, which it runs.
// See runCommand for untrustedRoots. A command that fails or prints nothing is
// an error, unlike an unset Env.
func (s *Source) ResolveOnHost(ctx context.Context, untrustedRoots []string) (string, error) {
	if s == nil || s.Command == nil {
		return s.Resolve()
	}
	if s.Value != "" || s.Env != "" || s.File != "" {
		return "", errors.New("command cannot be combined with value, env or file")
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	return runCommand(ctx, s.Command, untrustedRoots)
}

// ResolveHeaderOnHost is ResolveOnHost for a value that goes into an HTTP
// header. A header cannot hold a line break or another control character, so a
// command that printed more than the secret, or colored it, is reported here and
// not as a failure of every request.
func (s *Source) ResolveHeaderOnHost(ctx context.Context, untrustedRoots []string) (string, error) {
	value, err := s.ResolveOnHost(ctx, untrustedRoots)
	if err != nil {
		return "", err
	}
	if s == nil || s.Command == nil {
		return value, nil
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("command: %q printed more than one line, expected only the secret", s.Command[0])
	}
	if strings.ContainsFunc(value, func(r rune) bool { return r != '\t' && (r < 0x20 || r == 0x7f) }) {
		return "", fmt.Errorf("command: %q printed a control character, such as a color code, which a header cannot hold", s.Command[0])
	}
	return value, nil
}

// runCommand runs argv on the host and returns what it printed, with surrounding
// whitespace trimmed.
//
// untrustedRoots are the host directories sandboxed code can write. An earlier
// session may have left anything there, so the program must not come from one,
// no variable the child gets may point into one, and the working directory is the
// home directory: fnox, for one, loads fnox.toml from the current directory,
// and that file can name a plugin to run.
func runCommand(ctx context.Context, argv, untrustedRoots []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", errors.New("command names no program")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("command: %w", err)
	}

	args := make([]string, len(argv))
	for i, a := range argv {
		args[i] = ExpandHome(a)
	}
	program := args[0]
	if strings.ContainsRune(program, '/') && !filepath.IsAbs(program) {
		return "", fmt.Errorf("command: program %q must be a name on PATH or an absolute path", argv[0])
	}

	paths := cmdpattern.HostProgramPaths(program)
	if len(paths) == 0 {
		return "", fmt.Errorf("command: program %q not found or not executable", argv[0])
	}
	roots := cmdpattern.ResolveRoots(untrustedRoots)
	for _, p := range paths {
		if root, under := cmdpattern.PathUnderRoot(p, roots); under {
			return "", fmt.Errorf("command: program %q resolves to %s, inside %s, which the sandbox can write", argv[0], p, root)
		}
	}

	// The unresolved path: a mise shim is a symlink to mise that reads its own
	// name to pick the tool.
	cmd := exec.CommandContext(ctx, paths[0], args[1:]...)
	cmd.Dir = home
	env, dropped := trustedEnv(cmd.Environ(), roots, home)
	cmd.Env = env
	hint := ""
	if len(dropped) > 0 {
		hint = fmt.Sprintf(" (it ran without %s, which point into a directory the sandbox can write)", strings.Join(dropped, ", "))
	}
	// Stderr goes to the terminal so an unlock prompt is visible. Stdin stays
	// closed because it belongs to the workload.
	cmd.Stderr = os.Stderr
	// Without this, a grandchild holding stdout outlives the timeout.
	cmd.WaitDelay = time.Second

	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("command: %q did not finish: %w", argv[0], ctxErr)
	}
	if err != nil {
		return "", fmt.Errorf("command: %q failed: %w%s", argv[0], err, hint)
	}

	value := strings.TrimSpace(string(out))
	if value == "" {
		return "", fmt.Errorf("command: %q printed nothing%s", argv[0], hint)
	}
	if strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("command: %q printed a NUL byte", argv[0])
	}
	return value, nil
}

// trustedEnv returns env without the variables that name a path inside one of
// roots, and the names it dropped. PYTHONPATH, BASH_ENV and NODE_OPTIONS each
// make a program load code from such a path, and more names do than a list could
// hold, so the value decides. PATH keeps its other entries.
func trustedEnv(env, roots []string, home string) (kept, dropped []string) {
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		switch {
		case name == "PATH":
			kept = append(kept, "PATH="+trustedPath(value, roots))
		case namesPathUnder(value, roots, home):
			dropped = append(dropped, name)
		default:
			kept = append(kept, entry)
		}
	}
	return kept, dropped
}

// namesPathUnder reports whether value contains a path inside one of roots:
// spelled out anywhere in it, as in "-I/repo/src", or as a list element that
// leads there through a symlink, "..", "~" or the home directory the command
// runs in.
func namesPathUnder(value string, roots []string, home string) bool {
	for _, root := range roots {
		for rest := value; ; {
			_, after, found := strings.Cut(rest, root)
			if !found {
				break
			}
			// "/repo" is not named by "/repository".
			if after == "" || !isNameByte(after[0]) {
				return true
			}
			rest = after
		}
	}
	elements := strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(":;,='\" \t\n", r) })
	return slices.ContainsFunc(append(elements, value), func(p string) bool {
		if !strings.ContainsRune(p, filepath.Separator) {
			return false
		}
		p = ExpandHome(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, p)
		}
		return slices.ContainsFunc(cmdpattern.ResolvedSpellings(p), func(s string) bool {
			return cmdpattern.PathUnder(s, roots)
		})
	})
}

func isNameByte(b byte) bool {
	return b == '.' || b == '_' || b == '-' || b >= 0x80 ||
		'0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// trustedPath drops the entries of a PATH value that are relative or that lead
// into one of roots.
func trustedPath(path string, roots []string) string {
	kept := slices.DeleteFunc(filepath.SplitList(path), func(dir string) bool {
		return !filepath.IsAbs(dir) || slices.ContainsFunc(cmdpattern.ResolvedSpellings(dir), func(p string) bool {
			return cmdpattern.PathUnder(p, roots)
		})
	})
	return strings.Join(kept, string(filepath.ListSeparator))
}
