package tools

import (
	"path/filepath"
	"slices"
	"strings"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/termsafe"
)

// revdiffArgKind says what the host does with an option's value.
type revdiffArgKind int

const (
	// revdiffArgNone is a switch; it takes no value.
	revdiffArgNone revdiffArgKind = iota
	// revdiffArgText is a value revdiff parses or displays and never opens.
	revdiffArgText
	// revdiffArgRead names a file, or a path filter, the host reads.
	revdiffArgRead
	// revdiffArgWrite names a file the host writes.
	revdiffArgWrite
)

// revdiffOptions is every option a sandbox may pass to the host's revdiff: the
// ones the revdiff skill passes today and no other. It was read from plugin
// 0.8.26 - what launch-revdiff.sh and launch-plan-review.sh add themselves, and
// what SKILL.md tells the agent to hand the launcher - and the kinds from
// revdiff 1.15.0. Anything else is refused, which includes an option that is
// harmless today: an unused option is a risk nobody is watching.
//
// The pattern used to pin the program and accept any arguments, and revdiff's
// own options undo the pin: --post-flush-command is a shell command, --keys and
// --config load files that bind a key to it or set it, and --output names a
// file the host writes. A request for the pinned binary with those was host
// code execution on the next key the user pressed.
//
// --stdin is absent although the skill has a flow for it: that flow feeds
// revdiff through a `<file` redirect, which no launch pattern accepts.
var revdiffOptions = map[string]revdiffArgKind{
	// launch-revdiff.sh passes these through from the skill.
	"--staged":              revdiffArgNone,
	"--untracked":           revdiffArgNone,
	"--all-files":           revdiffArgNone,
	"--word-diff":           revdiffArgNone,
	"--filter-unreviewed":   revdiffArgNone,
	"--cross-file-motion":   revdiffArgNone,
	"--stop-at-annotations": revdiffArgNone,
	"--start-at-change":     revdiffArgNone,
	"--description":         revdiffArgText,
	"--only":                revdiffArgRead,
	"--exclude":             revdiffArgRead,
	"--annotations":         revdiffArgRead,
	"--description-file":    revdiffArgRead,

	// launch-plan-review.sh adds these.
	"--wrap":        revdiffArgNone,
	"--collapsed":   revdiffArgNone,
	"--compare-old": revdiffArgRead,
	"--compare-new": revdiffArgRead,

	// Both launchers add this.
	"--output": revdiffArgWrite,
}

// matchRevdiffArgs returns the argument matcher for the host's revdiff: every
// option must be in revdiffOptions, and every value must fit its kind.
//
// An option is one word, `--name` or `--name=value`, which is the only form
// the launchers emit. `--name value`, a short option and a cluster such as
// `-Ao/path` are refused: each is a spelling go-flags (revdiff's parser) could
// read differently from this. A value that opens with a double quote is refused
// for the same reason: go-flags runs strconv.Unquote on it, so revdiff would
// act on `/etc/shadow` or a raw ESC where this saw `"/etc/shadow"` or
// `"\x1b"`.
func matchRevdiffArgs(bounds cmdpattern.LaunchBounds) func([]string) bool {
	return func(args []string) bool {
		if slices.ContainsFunc(args, termsafe.HasControlRune) {
			return false
		}
		revisions := 0
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") {
				// revdiff takes at most [base] [against].
				revisions++
				if revisions > 2 || !revdiffRevisionAllowed(arg) {
					return false
				}
				continue
			}
			name, value, attached := strings.Cut(arg, "=")
			kind, ok := revdiffOptions[name]
			if !ok || attached != (kind != revdiffArgNone) {
				return false
			}
			if kind == revdiffArgNone {
				continue
			}
			if strings.HasPrefix(value, `"`) || !revdiffValueAllowed(kind, value, bounds) {
				return false
			}
		}
		return true
	}
}

func revdiffValueAllowed(kind revdiffArgKind, value string, bounds cmdpattern.LaunchBounds) bool {
	switch kind {
	case revdiffArgText:
		return true
	case revdiffArgRead:
		return revdiffReadPathAllowed(value, bounds)
	case revdiffArgWrite:
		return bounds.HostWriteAllowed(value)
	default:
		return false
	}
}

// revdiffReadPathAllowed reports whether the host's revdiff may read value.
//
// An absolute path must name the project or the shared temp directory - the
// two trees the sandbox can already read at the path the host knows them by.
// Anything else is a host file the sandbox cannot see, and revdiff's error text
// for an unreadable or malformed file comes back through the stderr capture. A
// relative path has to stay below the directory revdiff starts in.
//
// This narrows; it does not confine. The check is lexical, like every bound on
// these trees, so a link the sandbox plants inside the project is followed by
// the host. And the start directory is the terminal's to pick: herdr's is
// bounded to the project, kitty's comes from the window (`--cwd=current`),
// which is wherever the sandboxed process stands. What either reaches is shown
// on the user's own terminal, and at most one line of it returns in an error.
// Nothing here bounds a write: --output takes no relative path.
func revdiffReadPathAllowed(value string, bounds cmdpattern.LaunchBounds) bool {
	if value == "" || hasParentComponent(value) {
		return false
	}
	if !filepath.IsAbs(value) {
		return true
	}
	if !cmdpattern.IsCanonicalPath(value) {
		return false
	}
	var roots []string
	for _, root := range []string{bounds.SharedTmp, bounds.ProjectDir} {
		if root != "" {
			roots = append(roots, root)
		}
	}
	return cmdpattern.PathUnder(value, roots)
}

// revdiffRevisionAllowed reports whether arg may be a positional revision.
//
// revdiff hands it to `git diff` unseparated, and git reads a word that is not
// a revision as a path - two paths outside the repository switch it to
// --no-index, which diffs any two host files. A revision never starts with `/`
// and never has a `..` path component, so refusing those costs nothing. A
// leading `-` never gets here: the caller reads that as an option.
func revdiffRevisionAllowed(arg string) bool {
	return arg != "" && !filepath.IsAbs(arg) && !hasParentComponent(arg)
}

func hasParentComponent(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}
