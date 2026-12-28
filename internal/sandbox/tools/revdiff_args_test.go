package tools

import (
	"testing"

	"devsandbox/internal/cmdpattern"
)

func revdiffArgBounds() cmdpattern.LaunchBounds {
	return cmdpattern.LaunchBounds{SharedTmp: "/shared/tmp", ProjectDir: "/work/project"}
}

func TestMatchRevdiffArgs_AcceptsLauncherForms(t *testing.T) {
	match := matchRevdiffArgs(revdiffArgBounds())

	tests := []struct {
		name string
		args []string
	}{
		{"no arguments", nil},
		{"launcher output only", []string{"--output=/shared/tmp/revdiff-output-abc"}},
		{"staged review", []string{"--output=/shared/tmp/revdiff-output-abc", "--staged"}},
		{"one revision", []string{"--output=/shared/tmp/o", "main"}},
		{"two revisions", []string{"--output=/shared/tmp/o", "main", "feature/x"}},
		{"revision range", []string{"main..HEAD~2"}},
		{"jj revset", []string{"trunk()..@"}},
		{"hg working parent", []string{"."}},
		{"all files with a filter", []string{"--all-files", "--exclude=src/vendor", "--exclude=mocks"}},
		{"single file, relative", []string{"--only=docs/plan.md"}},
		{"plan review, absolute", []string{"--only=/work/project/docs/plans/a.md", "--output=/shared/tmp/o", "--wrap"}},
		{"plan compare", []string{"--compare-old=/shared/tmp/plan-old", "--compare-new=/work/project/docs/plans/a.md"}},
		{"in-session review", []string{"--annotations=/shared/tmp/revdiff-review-1.md", "--description=round 2"}},
		{"description file", []string{"--description-file=/shared/tmp/desc.md"}},
		{"every switch the skill passes", []string{
			"--staged", "--untracked", "--word-diff", "--filter-unreviewed",
			"--cross-file-motion", "--stop-at-annotations", "--start-at-change",
		}},
		{"plan compare, collapsed", []string{"--compare-old=/shared/tmp/a", "--compare-new=/shared/tmp/b", "--output=/shared/tmp/o", "--wrap", "--collapsed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !match(tt.args) {
				t.Errorf("rejected %q", tt.args)
			}
		})
	}
}

func TestMatchRevdiffArgs_Rejects(t *testing.T) {
	match := matchRevdiffArgs(revdiffArgBounds())

	tests := []struct {
		name string
		args []string
	}{
		// The options that turn the pinned binary into host code execution.
		{"post-flush command", []string{"--post-flush-command=sh /shared/tmp/x.sh"}},
		{"post-flush command, separate value", []string{"--post-flush-command", "sh /shared/tmp/x.sh"}},
		{"keybindings file", []string{"--keys=/shared/tmp/keys"}},
		{"config file", []string{"--config=/work/project/.revdiff"}},
		{"history directory", []string{"--history-dir=/home/u/.config/fish/conf.d"}},
		{"theme install", []string{"--install-theme=/shared/tmp/t"}},
		{"theme", []string{"--theme=../../../../shared/tmp/t"}},
		{"theme init", []string{"--init-all-themes"}},
		{"unknown option", []string{"--not-a-revdiff-option"}},

		// Real revdiff options the skill does not pass.
		{"stdin", []string{"--stdin"}},
		{"stdin name", []string{"--stdin-name=plan.md"}},
		{"include filter", []string{"--include=src"}},
		{"display switch", []string{"--line-numbers"}},
		{"blame", []string{"--blame"}},
		{"mouse switch", []string{"--no-mouse"}},
		{"numeric option", []string{"--tree-width=30"}},
		{"chroma style", []string{"--chroma-style=dracula"}},
		{"annotation marker", []string{"--annotation-marker=x"}},
		{"exit code switch", []string{"--exit-code-on-annotations"}},
		{"short switch", []string{"-A"}},
		{"short option with =", []string{"-F=README.md"}},
		{"short output", []string{"-o=/shared/tmp/o"}},
		{"separate value", []string{"--only", "docs/plan.md"}},
		{"separate output value", []string{"--output", "/shared/tmp/o"}},
		{"abbreviated option", []string{"--post-flush=sh x"}},

		// Files the host writes.
		{"output to a host rc file", []string{"--output=/home/u/.bashrc"}},
		{"output to a host rc file, separate value", []string{"--output", "/home/u/.config/fish/conf.d/x.fish"}},
		{"output in the project", []string{"--output=/work/project/out.md"}},
		{"output below a shared subdirectory", []string{"--output=/shared/tmp/sub/out"}},
		{"output escaping the root", []string{"--output=/shared/tmp/../../home/u/.bashrc"}},
		{"output, relative", []string{"--output=out.md"}},
		{"second output overrides the first", []string{"--output=/shared/tmp/o", "--output=/home/u/.bashrc"}},

		// Files the host reads.
		{"annotations from a host file", []string{"--annotations=/home/u/.ssh/id_ed25519"}},
		{"only a host file", []string{"--only=/etc/shadow"}},
		{"compare a host file", []string{"--compare-old=/home/u/.netrc", "--compare-new=/work/project/a"}},
		{"description from a host file", []string{"--description-file=/home/u/.netrc"}},
		{"relative path leaving the project", []string{"--only=../../.ssh/id_ed25519"}},
		{"absolute path through a parent component", []string{"--only=/work/project/../../etc/shadow"}},
		{"sibling of the project", []string{"--only=/work/project-other/a"}},
		{"empty path", []string{"--only="}},

		// Spellings go-flags would read differently from the table.
		{"short option cluster", []string{"-Ao/home/u/.bashrc"}},
		{"short option with attached value", []string{"-o/home/u/.bashrc"}},
		{"switch with a value", []string{"--staged=true"}},
		{"value missing", []string{"--only"}},
		{"option as a value", []string{"--exclude", "--post-flush-command=x"}},
		{"double dash", []string{"--", "--post-flush-command=x"}},
		{"bare dash", []string{"-"}},

		// Revisions git would read as paths.
		{"absolute path as a revision", []string{"/etc/hostname", "/etc/shadow"}},
		{"parent path as a revision", []string{"../a", "../b"}},
		{"three revisions", []string{"a", "b", "c"}},
		{"empty revision", []string{""}},

		// go-flags unquotes a value that opens with a double quote.
		{"quoted host path", []string{`--only="/etc/shadow"`}},
		{"quoted host path, separate value", []string{"--only", `"/etc/shadow"`}},
		{"quoted escapes spelling a parent path", []string{`--only="\u002e./\u002e./etc/shadow"`}},
		{"quoted escape spelling a control character", []string{`--description="\x1b]0;x\x07"`}},
		{"quoted text", []string{`--description="plain"`}},

		{"control character in a value", []string{"--description=a\x1b[2Jb"}},
		{"C1 control in a value", []string{"--description=a\u009bb"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if match(tt.args) {
				t.Errorf("accepted %q", tt.args)
			}
		})
	}
}

// TestMatchRevdiffArgs_NoBoundsDeniesPaths pins that a caller which could not
// derive the shared directory gets no file written and no absolute path read.
func TestMatchRevdiffArgs_NoBoundsDeniesPaths(t *testing.T) {
	match := matchRevdiffArgs(cmdpattern.LaunchBounds{})

	for _, args := range [][]string{
		{"--output=/tmp/o"},
		{"--only=/tmp/a"},
		{"--annotations=/a"},
	} {
		if match(args) {
			t.Errorf("accepted %q with empty bounds", args)
		}
	}
	if !match([]string{"--staged"}) {
		t.Error("rejected an option that names no path")
	}
}

// TestRevdiff_KittyPatternsBoundArguments runs the audit's request through the
// patterns the kitty proxy actually consults, in each wrapper form.
func TestRevdiff_KittyPatternsBoundArguments(t *testing.T) {
	bin := testRevdiffBin
	patterns := kittyLaunchPatternsFor(bin, testBounds())
	accepted := func(argv []string) bool {
		for _, p := range patterns {
			if p.MatchesArgv(argv) {
				return true
			}
		}
		return false
	}

	evil := []string{"--annotations=/tmp/a.md", "--keys=/tmp/k", "--post-flush-command=sh /tmp/x.sh"}
	quoted := "'" + bin + "'"
	for _, a := range evil {
		quoted += " '" + a + "'"
	}

	if accepted(append([]string{bin}, evil...)) {
		t.Error("direct argv with --post-flush-command accepted")
	}
	if accepted([]string{"sh", "-c", quoted + "; touch '/tmp/revdiff-done-x'"}) {
		t.Error("sentinel form with --post-flush-command accepted")
	}
	if accepted([]string{"sh", "-c", "/usr/bin/env 'EDITOR=nvim' " + quoted + "; touch '/tmp/revdiff-done-x'"}) {
		t.Error("env sentinel form with --post-flush-command accepted")
	}
	if accepted([]string{"sh", "-c", bin + " --keys=/tmp/k"}) {
		t.Error("plain shell form with --keys accepted")
	}
	// The shell removes the quotes and expands the tilde; a matcher that splits
	// the text without them saw revisions and a relative path.
	for _, script := range []string{
		bin + " '--post-flush-command=sh x.sh'",
		bin + " ''--config=.revdiff",
		bin + " ''--keys=k",
		bin + " ''--history-dir=/home/u/.config/fish/conf.d",
		bin + " ''--output=/home/u/.bashrc ''--annotations=a.md",
		bin + " --only ~/.ssh/id_ed25519",
		"exec " + bin + " '--post-flush-command=sh x.sh'",
	} {
		for _, shell := range []string{"sh", "/bin/sh"} {
			if accepted([]string{shell, "-c", script}) {
				t.Errorf("plain shell form accepted %q", script)
			}
		}
	}
	if accepted([]string{"sh", "-c", "\u00a0'" + bin + "' '--staged'; touch '/tmp/revdiff-done-x'"}) {
		t.Error("sentinel form with a no-break space ahead of the program accepted")
	}
	if accepted([]string{"sh", "-c", "'" + bin + "' '--annotations=\"/home/u/.ssh/id_ed25519\"'; touch '/tmp/revdiff-done-x'"}) {
		t.Error("sentinel form with a quoted host path accepted")
	}
	if accepted([]string{"sh", "-c", "'" + bin + "' '-o' '/home/u/.config/fish/conf.d/x.fish'; touch '/tmp/revdiff-done-x'"}) {
		t.Error("output outside the shared temp directory accepted")
	}
}
